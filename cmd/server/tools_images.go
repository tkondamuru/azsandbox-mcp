package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/runtime"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerregistry/armcontainerregistry"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// Images: tag_image, build_image_from_repo, get_job, wait_job
//
// Builds run as ACR Tasks in Azure (no local Docker, no `az` CLI). A build
// is long-running, so build_image_from_repo returns a job_id immediately and
// the caller polls it with get_job / wait_job. The job itself lives in
// Azure (the ACR run), so it survives this server scaling to zero —
// exactly the job pattern from docs/design.md.
// ---------------------------------------------------------------------------

// --- tag_image ---------------------------------------------------------------
// Retag an image inside the same ACR via the ARM ImportImage operation
// (server-side manifest copy, no Docker pull/push needed).

type TagImageIn struct {
	Repository   string `json:"repository" jsonschema:"ACR repository name, e.g. myapp"`
	SourceTag    string `json:"source_tag,omitempty" jsonschema:"Existing tag to copy from, e.g. v1.2.3. Give source_tag or source_digest."`
	SourceDigest string `json:"source_digest,omitempty" jsonschema:"Existing manifest digest to copy from, sha256:<hex>. Give source_tag or source_digest."`
	NewTag       string `json:"new_tag" jsonschema:"New versioned tag to create, e.g. v1.2.4. Must not be 'latest'."`
}

type TagImageOut struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag"`
	Digest     string `json:"digest"`
	Source     string `json:"source"`
	CreatedOn  string `json:"created_on"`
}

func tagImage(ctx context.Context, req *mcp.CallToolRequest, in TagImageIn) (*mcp.CallToolResult, TagImageOut, error) {
	if err := validateRepository(in.Repository); err != nil {
		return nil, TagImageOut{}, err
	}
	if err := validateTag(in.NewTag); err != nil {
		return nil, TagImageOut{}, err
	}
	var source string
	switch {
	case in.SourceTag != "" && in.SourceDigest != "":
		return nil, TagImageOut{}, fmt.Errorf("give exactly one of source_tag or source_digest")
	case in.SourceTag != "":
		if !tagRe.MatchString(in.SourceTag) {
			return nil, TagImageOut{}, fmt.Errorf("invalid source tag %q", in.SourceTag)
		}
		source = in.Repository + ":" + in.SourceTag
	case in.SourceDigest != "":
		if err := validateDigest(in.SourceDigest); err != nil {
			return nil, TagImageOut{}, err
		}
		source = in.Repository + "@" + in.SourceDigest
	default:
		return nil, TagImageOut{}, fmt.Errorf("give source_tag or source_digest: tag_image copies an existing image to a new tag")
	}

	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, TagImageOut{}, err
	}
	if err := clients.cfg.checkWritableRepo(in.Repository); err != nil {
		return nil, TagImageOut{}, err
	}
	registriesClient, err := clients.registriesClient()
	if err != nil {
		return nil, TagImageOut{}, err
	}
	poller, err := registriesClient.BeginImportImage(ctx, clients.cfg.ACRResourceGrp, clients.cfg.ACRName,
		armcontainerregistry.ImportImageParameters{
			// ResourceID = this registry: copy within our own ACR. Without it
			// the import source defaults to Docker Hub.
			Source: &armcontainerregistry.ImportSource{
				ResourceID:  to.Ptr(clients.cfg.acrResourceID()),
				SourceImage: to.Ptr(source),
			},
			Mode:       to.Ptr(armcontainerregistry.ImportModeForce),
			TargetTags: []*string{to.Ptr(in.Repository + ":" + in.NewTag)},
		}, nil)
	if err != nil {
		return nil, TagImageOut{}, fmt.Errorf("could not start import of %s to %s:%s: %w", source, in.Repository, in.NewTag, err)
	}
	importCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	if _, err := poller.PollUntilDone(importCtx, nil); err != nil {
		return nil, TagImageOut{}, fmt.Errorf("import of %s to %s:%s did not complete: %w", source, in.Repository, in.NewTag, err)
	}
	// Verify the new tag exists and report its digest (the tag is only
	// useful if we can prove what it points at).
	digest, createdOn, err := tagDigest(ctx, clients, in.Repository, in.NewTag)
	if err != nil {
		return nil, TagImageOut{}, err
	}
	return nil, TagImageOut{
		Repository: in.Repository, Tag: in.NewTag, Digest: digest,
		Source: source, CreatedOn: createdOn,
	}, nil
}

func tagDigest(ctx context.Context, clients *azureClients, repo, tag string) (digest, createdOn string, err error) {
	acr, err := clients.acrClient()
	if err != nil {
		return "", "", err
	}
	resp, err := acr.GetTagProperties(ctx, repo, tag, nil)
	if err != nil {
		return "", "", fmt.Errorf("tag %s:%s was not found after tagging: %w", repo, tag, err)
	}
	if resp.Tag == nil || resp.Tag.Digest == nil {
		return "", "", fmt.Errorf("ACR returned no digest for %s:%s", repo, tag)
	}
	return *resp.Tag.Digest, timeVal(resp.Tag.CreatedOn), nil
}

// --- build_image_from_repo ---------------------------------------------------

type BuildImageIn struct {
	RepoURL    string `json:"repo_url" jsonschema:"Public https://github.com/<owner>/<repo> URL"`
	Ref        string `json:"ref,omitempty" jsonschema:"Branch, tag or commit to build. Default: main."`
	Dockerfile string `json:"dockerfile,omitempty" jsonschema:"Dockerfile path relative to the repo root. Default: Dockerfile."`
	Context    string `json:"context,omitempty" jsonschema:"Build context. Default: '.' (repo root). Only '.' is supported for git sources."`
	Repository string `json:"repository" jsonschema:"ACR repository/image name, e.g. myapp"`
	Tag        string `json:"tag" jsonschema:"REQUIRED versioned tag for the built image, e.g. v1.2.3. Never 'latest'."`
}

type BuildImageOut struct {
	Job      JobStatus `json:"job"`
	Image    string    `json:"image"`
	PollWith string    `json:"poll_with"`
}

func buildImageFromRepo(ctx context.Context, req *mcp.CallToolRequest, in BuildImageIn) (*mcp.CallToolResult, BuildImageOut, error) {
	if _, _, err := validateRepoURL(in.RepoURL); err != nil {
		return nil, BuildImageOut{}, err
	}
	if err := validateRepository(in.Repository); err != nil {
		return nil, BuildImageOut{}, err
	}
	// The tag rule, enforced at build time: no tag, no build.
	if err := validateTag(in.Tag); err != nil {
		return nil, BuildImageOut{}, err
	}
	ref := strings.TrimSpace(in.Ref)
	if ref == "" {
		ref = "main"
	}
	if !refRe.MatchString(ref) || strings.Contains(ref, "..") {
		return nil, BuildImageOut{}, fmt.Errorf("invalid ref %q: use a branch, tag or commit name", in.Ref)
	}
	dockerfile := strings.TrimSpace(in.Dockerfile)
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	if strings.HasPrefix(dockerfile, "/") || strings.Contains(dockerfile, "..") {
		return nil, BuildImageOut{}, fmt.Errorf("invalid dockerfile path %q: must be relative to the repo root, e.g. Dockerfile or docker/Dockerfile", in.Dockerfile)
	}
	contextPath := strings.TrimSpace(in.Context)
	if contextPath == "" {
		contextPath = "."
	}
	if contextPath != "." {
		return nil, BuildImageOut{}, fmt.Errorf("build context %q is not supported for git sources: ACR Tasks builds from the repo root, so context must be '.' (put the Dockerfile path in dockerfile instead)", in.Context)
	}

	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, BuildImageOut{}, err
	}
	if err := clients.cfg.checkWritableRepo(in.Repository); err != nil {
		return nil, BuildImageOut{}, err
	}

	// ACR Tasks git source: <repo-url>#<ref>. The run is scheduled with a
	// direct ARM call (not the generated poller) because the poller hides
	// the initial response, and we need the run's ID right away to return
	// a job_id without blocking for the whole build.
	sourceLocation := strings.TrimSuffix(strings.TrimSpace(in.RepoURL), "/") + "#" + ref
	imageName := in.Repository + ":" + in.Tag
	buildReq := &armcontainerregistry.DockerBuildRequest{
		Type:           to.Ptr("DockerBuildRequest"),
		SourceLocation: to.Ptr(sourceLocation),
		DockerFilePath: to.Ptr(dockerfile),
		ImageNames:     []*string{to.Ptr(imageName)},
		Platform: &armcontainerregistry.PlatformProperties{
			OS:           to.Ptr(armcontainerregistry.OSLinux),
			Architecture: to.Ptr(armcontainerregistry.ArchitectureAmd64),
		},
		IsPushEnabled: to.Ptr(true),
	}
	run, err := clients.scheduleRun(ctx, buildReq)
	if err != nil {
		return nil, BuildImageOut{}, fmt.Errorf("could not schedule ACR build of %s (%s): %w", imageName, sourceLocation, err)
	}
	job := jobFromRun(run, in.Repository, in.Tag)
	return nil, BuildImageOut{
		Job:      job,
		Image:    clients.cfg.acrLoginServer() + "/" + imageName,
		PollWith: "get_job with job_id " + job.JobID + " (or wait_job to block up to 45s per call)",
	}, nil
}

// scheduleRun POSTs scheduleRun to ARM and returns the created Run resource
// (with its ID) synchronously. The build itself keeps running in Azure.
func (c *azureClients) scheduleRun(ctx context.Context, req *armcontainerregistry.DockerBuildRequest) (*armcontainerregistry.Run, error) {
	pl, err := runtime.NewPipeline("azsandbox-mcp", version, c.cred, azruntime.PipelineOptions{}, nil)
	if err != nil {
		return nil, err
	}
	endpoint := fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.ContainerRegistry/registries/%s/scheduleRun?api-version=%s",
		c.cfg.SubscriptionID, c.cfg.ACRResourceGrp, c.cfg.ACRName, acrScheduleRunAPIVersion)
	httpReq, err := azruntime.NewRequest(ctx, http.MethodPost, endpoint)
	if err != nil {
		return nil, err
	}
	if err := azruntime.MarshalAsJSON(httpReq, req); err != nil {
		return nil, err
	}
	resp, err := pl.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusAccepted {
		var body struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&body)
		return nil, fmt.Errorf("ACR scheduleRun returned HTTP %d: %s %s", resp.StatusCode, body.Error.Code, body.Error.Message)
	}
	var run armcontainerregistry.Run
	if err := azruntime.UnmarshalAsJSON(resp, &run); err != nil {
		return nil, fmt.Errorf("could not parse ACR scheduleRun response: %w", err)
	}
	if run.Name == nil || *run.Name == "" {
		return nil, fmt.Errorf("ACR scheduleRun returned no run ID")
	}
	return &run, nil
}

// --- get_job / wait_job --------------------------------------------------------
// A job is an ACR run. Its ID is the run name (a GUID); get_job also accepts
// the full ARM resource ID or "runs/<id>".

type JobImage struct {
	Repository string `json:"repository"`
	Tag        string `json:"tag,omitempty"`
	Digest     string `json:"digest,omitempty"`
	Registry   string `json:"registry"`
}

type JobStatus struct {
	JobID        string     `json:"job_id"`
	ResourceID   string     `json:"resource_id"`
	Status       string     `json:"status"`
	Terminal     bool       `json:"terminal"`
	Repository   string     `json:"repository,omitempty"`
	Tag          string     `json:"tag,omitempty"`
	Digest       string     `json:"digest,omitempty"`
	CreatedTime  string     `json:"created_time"`
	FinishedTime string     `json:"finished_time"`
	OutputImages []JobImage `json:"output_images,omitempty"`
}

type GetJobIn struct {
	JobID string `json:"job_id" jsonschema:"ACR run ID returned by build_image_from_repo (bare ID, runs/<id>, or full ARM resource ID)"`
}

type WaitJobIn struct {
	JobID          string `json:"job_id" jsonschema:"ACR run ID returned by build_image_from_repo"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"How long to wait, 5-300 seconds. Default: 45."`
}

type WaitJobOut struct {
	JobStatus
	WaitedSeconds int  `json:"waited_seconds"`
	TimedOut      bool `json:"timed_out"`
}

func jobFromRun(run *armcontainerregistry.Run, repo, tag string) JobStatus {
	job := JobStatus{Repository: repo, Tag: tag}
	if run == nil {
		return job
	}
	job.JobID = strVal(run.Name)
	job.ResourceID = strVal(run.ID)
	if run.Properties != nil {
		p := run.Properties
		if p.Status != nil {
			job.Status = string(*p.Status)
		}
		job.Terminal = isTerminalRunStatus(job.Status)
		job.CreatedTime = timeVal(p.CreateTime)
		job.FinishedTime = timeVal(p.FinishTime)
		for _, img := range p.OutputImages {
			if img == nil {
				continue
			}
			job.OutputImages = append(job.OutputImages, JobImage{
				Repository: strVal(img.Repository),
				Tag:        strVal(img.Tag),
				Digest:     strVal(img.Digest),
				Registry:   strVal(img.Registry),
			})
		}
		// Surface the built image's digest once the run has produced it.
		for _, img := range job.OutputImages {
			if img.Repository == repo && (tag == "" || img.Tag == tag) && img.Digest != "" {
				job.Digest = img.Digest
				break
			}
		}
	}
	return job
}

func isTerminalRunStatus(status string) bool {
	switch status {
	case "Succeeded", "Failed", "Canceled", "Error", "Timeout":
		return true
	default:
		return false
	}
}

func parseJobID(jobID string) (string, error) {
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return "", fmt.Errorf("job_id is required")
	}
	if i := strings.LastIndex(jobID, "/runs/"); i >= 0 {
		jobID = jobID[i+len("/runs/"):]
	} else if i := strings.LastIndex(jobID, "/"); i >= 0 {
		jobID = jobID[i+1:]
	}
	if !refRe.MatchString(jobID) {
		return "", fmt.Errorf("invalid job_id %q", jobID)
	}
	return jobID, nil
}

func (c *azureClients) fetchJob(ctx context.Context, jobID string) (JobStatus, error) {
	runID, err := parseJobID(jobID)
	if err != nil {
		return JobStatus{}, err
	}
	runsClient, err := c.runsClient()
	if err != nil {
		return JobStatus{}, err
	}
	resp, err := runsClient.Get(ctx, c.cfg.ACRResourceGrp, c.cfg.ACRName, runID, nil)
	if err != nil {
		return JobStatus{}, fmt.Errorf("could not get ACR run %q: %w", runID, err)
	}
	return jobFromRun(&resp.Run, "", ""), nil
}

func getJob(ctx context.Context, req *mcp.CallToolRequest, in GetJobIn) (*mcp.CallToolResult, JobStatus, error) {
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, JobStatus{}, err
	}
	job, err := clients.fetchJob(ctx, in.JobID)
	if err != nil {
		return nil, JobStatus{}, err
	}
	return nil, job, nil
}

func waitJob(ctx context.Context, req *mcp.CallToolRequest, in WaitJobIn) (*mcp.CallToolResult, WaitJobOut, error) {
	timeout := in.TimeoutSeconds
	if timeout == 0 {
		timeout = 45
	}
	if timeout < 5 || timeout > 300 {
		return nil, WaitJobOut{}, fmt.Errorf("timeout_seconds must be between 5 and 300, got %d", timeout)
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, WaitJobOut{}, err
	}
	deadline := time.Now().Add(time.Duration(timeout) * time.Second)
	var job JobStatus
	waited := 0
	for {
		var err error
		job, err = clients.fetchJob(ctx, in.JobID)
		if err != nil {
			return nil, WaitJobOut{}, err
		}
		if job.Terminal {
			return nil, WaitJobOut{JobStatus: job, WaitedSeconds: waited, TimedOut: false}, nil
		}
		if time.Now().After(deadline) {
			return nil, WaitJobOut{JobStatus: job, WaitedSeconds: waited, TimedOut: true}, nil
		}
		select {
		case <-ctx.Done():
			return nil, WaitJobOut{}, ctx.Err()
		case <-time.After(5 * time.Second):
			waited += 5
		}
	}
}
