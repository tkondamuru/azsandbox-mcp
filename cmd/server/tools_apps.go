package main

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// Container Apps: list / detail / images / swap
//
// Everything here is scoped to AZURE_SANDBOX_RESOURCE_GROUP. There is no
// input that can point the tools at another resource group.
// ---------------------------------------------------------------------------

type AppSummary struct {
	Name              string  `json:"name"`
	FQDN              string  `json:"fqdn"`
	URL               string  `json:"url"`
	ProvisioningState string  `json:"provisioning_state"`
	CurrentImage      string  `json:"current_image"`
	CurrentTag        string  `json:"current_tag,omitempty"`
	CurrentDigest     string  `json:"current_digest,omitempty"`
	LatestRevision    string  `json:"latest_revision"`
	Replicas          int32   `json:"replicas"`
	CPU               float64 `json:"cpu_cores"`
	Memory            string  `json:"memory"`
	MinReplicas       int32   `json:"min_replicas"`
	MaxReplicas       int32   `json:"max_replicas"`
	ExternalIngress   bool    `json:"external_ingress"`
}

type ListAppsIn struct{}

type ListAppsOut struct {
	ResourceGroup string       `json:"resource_group"`
	Apps          []AppSummary `json:"apps"`
	Count         int          `json:"count"`
}

func listApps(ctx context.Context, req *mcp.CallToolRequest, in ListAppsIn) (*mcp.CallToolResult, ListAppsOut, error) {
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, ListAppsOut{}, err
	}
	appsClient, err := clients.appsClient()
	if err != nil {
		return nil, ListAppsOut{}, err
	}
	revisionsClient, err := clients.revisionsClient()
	if err != nil {
		return nil, ListAppsOut{}, err
	}

	out := ListAppsOut{ResourceGroup: clients.cfg.SandboxRG, Apps: []AppSummary{}}
	pager := appsClient.NewListByResourceGroupPager(clients.cfg.SandboxRG, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, ListAppsOut{}, fmt.Errorf("could not list Container Apps in %s: %w", clients.cfg.SandboxRG, err)
		}
		for _, app := range page.Value {
			summary := summarizeApp(app)
			// Replica count lives on the revision, not the app: best effort,
			// a failure here must not fail the whole list.
			if summary.LatestRevision != "" {
				if rev, err := revisionsClient.GetRevision(ctx, clients.cfg.SandboxRG, summary.Name, summary.LatestRevision, nil); err == nil && rev.Properties != nil {
					summary.Replicas = intVal(rev.Properties.Replicas)
				}
			}
			out.Apps = append(out.Apps, summary)
		}
	}
	out.Count = len(out.Apps)
	return nil, out, nil
}

func summarizeApp(app *armappcontainers.ContainerApp) AppSummary {
	s := AppSummary{Name: strVal(app.Name)}
	if app.Properties == nil {
		return s
	}
	if app.Properties.ProvisioningState != nil {
		s.ProvisioningState = string(*app.Properties.ProvisioningState)
	}
	s.LatestRevision = strVal(app.Properties.LatestRevisionName)
	if app.Properties.Configuration != nil && app.Properties.Configuration.Ingress != nil {
		s.FQDN = strVal(app.Properties.Configuration.Ingress.Fqdn)
		s.ExternalIngress = boolVal(app.Properties.Configuration.Ingress.External)
	}
	if s.FQDN != "" {
		s.URL = "https://" + s.FQDN
	}
	if app.Properties.Template != nil {
		if app.Properties.Template.Scale != nil {
			s.MinReplicas = intVal(app.Properties.Template.Scale.MinReplicas)
			s.MaxReplicas = intVal(app.Properties.Template.Scale.MaxReplicas)
		}
		if len(app.Properties.Template.Containers) > 0 && app.Properties.Template.Containers[0] != nil {
			c := app.Properties.Template.Containers[0]
			s.CurrentImage = strVal(c.Image)
			if ref := parseStoredImage(s.CurrentImage); ref.Tag != "" || ref.Digest != "" {
				s.CurrentTag, s.CurrentDigest = ref.Tag, ref.Digest
			}
			if c.Resources != nil {
				s.CPU = floatVal(c.Resources.CPU)
				s.Memory = strVal(c.Resources.Memory)
			}
		}
	}
	return s
}

// --- get_app ---------------------------------------------------------------

type GetAppIn struct {
	App string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
}

type GetAppOut struct {
	AppSummary
	EnvironmentID string   `json:"environment_id"`
	TargetPort    int32    `json:"target_port"`
	EnvVarNames   []string `json:"env_var_names"`
}

func getApp(ctx context.Context, req *mcp.CallToolRequest, in GetAppIn) (*mcp.CallToolResult, GetAppOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, GetAppOut{}, err
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, GetAppOut{}, err
	}
	appsClient, err := clients.appsClient()
	if err != nil {
		return nil, GetAppOut{}, err
	}
	resp, err := appsClient.Get(ctx, clients.cfg.SandboxRG, in.App, nil)
	if err != nil {
		return nil, GetAppOut{}, fmt.Errorf("could not get app %q in %s: %w", in.App, clients.cfg.SandboxRG, err)
	}
	out := GetAppOut{AppSummary: summarizeApp(&resp.ContainerApp)}
	out.EnvVarNames = []string{}
	if resp.Properties != nil {
		out.EnvironmentID = strVal(resp.Properties.ManagedEnvironmentID)
		if resp.Properties.Configuration != nil && resp.Properties.Configuration.Ingress != nil {
			out.TargetPort = intVal(resp.Properties.Configuration.Ingress.TargetPort)
		}
		// Env var NAMES only — never values, and never secret contents.
		if resp.Properties.Template != nil && len(resp.Properties.Template.Containers) > 0 && resp.Properties.Template.Containers[0] != nil {
			for _, e := range resp.Properties.Template.Containers[0].Env {
				if e != nil && e.Name != nil {
					out.EnvVarNames = append(out.EnvVarNames, *e.Name)
				}
			}
		}
	}
	// Replica count from the latest revision (best effort).
	if out.LatestRevision != "" {
		if revClient, err := clients.revisionsClient(); err == nil {
			if rev, err := revClient.GetRevision(ctx, clients.cfg.SandboxRG, in.App, out.LatestRevision, nil); err == nil && rev.Properties != nil {
				out.Replicas = intVal(rev.Properties.Replicas)
			}
		}
	}
	return nil, out, nil
}

// --- get_app_images ----------------------------------------------------------

type RevisionImage struct {
	RevisionName      string   `json:"revision_name"`
	Image             string   `json:"image"`
	Tag               string   `json:"tag,omitempty"`
	Digest            string   `json:"digest,omitempty"`
	TagsForDigest     []string `json:"tags_for_digest,omitempty"`
	Active            bool     `json:"active"`
	TrafficWeight     int32    `json:"traffic_weight"`
	HealthState       string   `json:"health_state"`
	ProvisioningState string   `json:"provisioning_state"`
	Replicas          int32    `json:"replicas"`
	FQDN              string   `json:"fqdn"`
	CreatedTime       string   `json:"created_time"`
}

type GetAppImagesIn struct {
	App string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
}

type GetAppImagesOut struct {
	App           string          `json:"app"`
	Current       *RevisionImage  `json:"current"`
	Previous      []RevisionImage `json:"previous"`
	RevisionCount int             `json:"revision_count"`
}

func getAppImages(ctx context.Context, req *mcp.CallToolRequest, in GetAppImagesIn) (*mcp.CallToolResult, GetAppImagesOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, GetAppImagesOut{}, err
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, GetAppImagesOut{}, err
	}
	appsClient, err := clients.appsClient()
	if err != nil {
		return nil, GetAppImagesOut{}, err
	}
	appResp, err := appsClient.Get(ctx, clients.cfg.SandboxRG, in.App, nil)
	if err != nil {
		return nil, GetAppImagesOut{}, fmt.Errorf("could not get app %q in %s: %w", in.App, clients.cfg.SandboxRG, err)
	}
	revisionsClient, err := clients.revisionsClient()
	if err != nil {
		return nil, GetAppImagesOut{}, err
	}

	var revisions []RevisionImage
	pager := revisionsClient.NewListRevisionsPager(clients.cfg.SandboxRG, in.App, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, GetAppImagesOut{}, fmt.Errorf("could not list revisions for app %q: %w", in.App, err)
		}
		for _, r := range page.Value {
			revisions = append(revisions, summarizeRevision(r))
		}
	}
	// Newest first.
	sort.Slice(revisions, func(i, j int) bool { return revisions[i].CreatedTime > revisions[j].CreatedTime })

	latestName := ""
	if appResp.Properties != nil {
		latestName = strVal(appResp.Properties.LatestRevisionName)
	}
	out := GetAppImagesOut{App: in.App, Previous: []RevisionImage{}, RevisionCount: len(revisions)}
	for i := range revisions {
		rev := revisions[i]
		// Fill in the tags that point at this revision's digest, so a
		// digest-deployed image is still trackable by name. Best effort:
		// a lookup failure must not fail the whole call.
		if rev.Digest != "" {
			if tags, err := clients.tagsForDigest(ctx, revImageRepo(rev.Image), rev.Digest); err == nil && len(tags) > 0 {
				rev.TagsForDigest = tags
				if rev.Tag == "" {
					rev.Tag = tags[0]
				}
			}
		}
		revisions[i] = rev
		if rev.RevisionName == latestName || (out.Current == nil && rev.Active) {
			c := rev
			out.Current = &c
		} else {
			out.Previous = append(out.Previous, rev)
		}
	}
	// Fallback: no revision matched latest/active — take the newest.
	if out.Current == nil && len(revisions) > 0 {
		c := revisions[0]
		out.Current = &c
		out.Previous = revisions[1:]
	}
	return nil, out, nil
}

func revImageRepo(image string) string {
	return parseStoredImage(image).Repository
}

func summarizeRevision(r *armappcontainers.Revision) RevisionImage {
	rev := RevisionImage{RevisionName: strVal(r.Name)}
	if r.Properties == nil {
		return rev
	}
	p := r.Properties
	rev.Active = boolVal(p.Active)
	rev.TrafficWeight = intVal(p.TrafficWeight)
	if p.HealthState != nil {
		rev.HealthState = string(*p.HealthState)
	}
	if p.ProvisioningState != nil {
		rev.ProvisioningState = string(*p.ProvisioningState)
	}
	rev.Replicas = intVal(p.Replicas)
	rev.FQDN = strVal(p.Fqdn)
	rev.CreatedTime = timeVal(p.CreatedTime)
	if p.Template != nil && len(p.Template.Containers) > 0 && p.Template.Containers[0] != nil {
		rev.Image = strVal(p.Template.Containers[0].Image)
		if ref := parseStoredImage(rev.Image); ref.Tag != "" || ref.Digest != "" {
			rev.Tag, rev.Digest = ref.Tag, ref.Digest
		}
	}
	return rev
}

// --- swap_image ------------------------------------------------------------
// Swap = new revision running a new image, digest-pinned, old revision kept.
// Rollback = reactivate a previous revision (same tool, rollback_to_revision).
// This is the "slot swap": in Multiple revisions mode the new revision is
// also given 100% of the traffic; in Single mode activation alone is enough.

type SwapImageIn struct {
	App                string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
	Image              string `json:"image,omitempty" jsonschema:"New image as repo:tag or repo@sha256:<digest>. Required unless rollback_to_revision is given."`
	RollbackToRevision string `json:"rollback_to_revision,omitempty" jsonschema:"Optional: name of a previous revision to reactivate instead of deploying a new image."`
}

type SwapImageOut struct {
	App            string `json:"app"`
	URL            string `json:"url"`
	OldImage       string `json:"old_image"`
	OldTag         string `json:"old_tag,omitempty"`
	OldDigest      string `json:"old_digest,omitempty"`
	OldRevision    string `json:"old_revision"`
	NewImage       string `json:"new_image"`
	NewTag         string `json:"new_tag,omitempty"`
	NewDigest      string `json:"new_digest"`
	NewRevision    string `json:"new_revision"`
	NewRevisionURL string `json:"new_revision_url"`
	RolledBack     bool   `json:"rolled_back"`
	Status         string `json:"status"`
}

func swapImage(ctx context.Context, req *mcp.CallToolRequest, in SwapImageIn) (*mcp.CallToolResult, SwapImageOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, SwapImageOut{}, err
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, SwapImageOut{}, err
	}
	appsClient, err := clients.appsClient()
	if err != nil {
		return nil, SwapImageOut{}, err
	}
	revisionsClient, err := clients.revisionsClient()
	if err != nil {
		return nil, SwapImageOut{}, err
	}

	appResp, err := appsClient.Get(ctx, clients.cfg.SandboxRG, in.App, nil)
	if err != nil {
		return nil, SwapImageOut{}, fmt.Errorf("could not get app %q in %s: %w", in.App, clients.cfg.SandboxRG, err)
	}
	oldImage := currentAppImage(&appResp.ContainerApp)
	oldRef := parseStoredImage(oldImage)
	oldRevision := strVal(appResp.Properties.LatestRevisionName)
	url := ""
	if appResp.Properties != nil && appResp.Properties.Configuration != nil && appResp.Properties.Configuration.Ingress != nil {
		if fqdn := strVal(appResp.Properties.Configuration.Ingress.Fqdn); fqdn != "" {
			url = "https://" + fqdn
		}
	}

	// --- rollback path: reactivate a previous revision, deploy nothing new.
	if in.RollbackToRevision != "" {
		if in.Image != "" {
			return nil, SwapImageOut{}, fmt.Errorf("give either image or rollback_to_revision, not both")
		}
		revResp, err := revisionsClient.GetRevision(ctx, clients.cfg.SandboxRG, in.App, in.RollbackToRevision, nil)
		if err != nil {
			return nil, SwapImageOut{}, fmt.Errorf("revision %q not found for app %q: %w", in.RollbackToRevision, in.App, err)
		}
		newImage := ""
		newRef := imageRef{}
		if revResp.Properties != nil && revResp.Properties.Template != nil && len(revResp.Properties.Template.Containers) > 0 {
			newImage = strVal(revResp.Properties.Template.Containers[0].Image)
			newRef = parseStoredImage(newImage)
		}
		if _, err := revisionsClient.ActivateRevision(ctx, clients.cfg.SandboxRG, in.App, in.RollbackToRevision, nil); err != nil {
			return nil, SwapImageOut{}, fmt.Errorf("could not activate revision %q: %w", in.RollbackToRevision, err)
		}
		if err := clients.ensureRevisionTraffic(ctx, in.App, in.RollbackToRevision); err != nil {
			return nil, SwapImageOut{}, fmt.Errorf("revision %q activated but traffic could not be shifted to it (old revision may still serve traffic): %w", in.RollbackToRevision, err)
		}
		return nil, SwapImageOut{
			App: in.App, URL: url,
			OldImage: oldImage, OldTag: oldRef.Tag, OldDigest: oldRef.Digest, OldRevision: oldRevision,
			NewImage: newImage, NewTag: newRef.Tag, NewDigest: newRef.Digest, NewRevision: in.RollbackToRevision,
			RolledBack: true, Status: "rolled back: previous revision reactivated, old revision kept",
		}, nil
	}

	// --- deploy path: resolve to a digest first, always.
	if strings.TrimSpace(in.Image) == "" {
		return nil, SwapImageOut{}, fmt.Errorf("image is required unless rollback_to_revision is given")
	}
	ref, err := parseImageRef(in.Image, clients.cfg.acrLoginServer())
	if err != nil {
		return nil, SwapImageOut{}, err
	}
	if ref.Digest == "" {
		digest, err := clients.resolveTagToDigest(ctx, ref.Repository, ref.Tag)
		if err != nil {
			return nil, SwapImageOut{}, err
		}
		ref.Digest = digest
	} else {
		// Digest-only: the tag rule — the image must have a tag to be
		// tracked. Look its tags up; refuse to deploy it untagged.
		tags, err := clients.tagsForDigest(ctx, ref.Repository, ref.Digest)
		if err != nil {
			return nil, SwapImageOut{}, err
		}
		if len(tags) == 0 {
			return nil, SwapImageOut{}, fmt.Errorf("image %s@%s has no tag in ACR: run tag_image first to give this digest a versioned tag, then swap to repo:tag", ref.Repository, ref.Digest)
		}
		ref.Tag = tags[0]
	}
	newImage := ref.String(clients.cfg.acrLoginServer())

	// PATCH the full template (fetched live, image changed, revision suffix
	// bumped so a new revision is created). Secrets are stripped from the
	// PATCH body so they are preserved as-is; the merge-patch only changes
	// what we send. Env vars, resources, probes and scale come from the
	// live app, so nothing else about the app changes.
	envelope := appResp.ContainerApp
	if envelope.Properties == nil {
		return nil, SwapImageOut{}, fmt.Errorf("app %q has no properties to update", in.App)
	}
	if envelope.Properties.Template == nil || len(envelope.Properties.Template.Containers) == 0 || envelope.Properties.Template.Containers[0] == nil {
		return nil, SwapImageOut{}, fmt.Errorf("app %q has no container template to update", in.App)
	}
	envelope.Properties.Template.Containers[0].Image = to.Ptr(newImage)
	envelope.Properties.Template.RevisionSuffix = to.Ptr(revisionSuffix(ref.Tag))
	if envelope.Properties.Configuration != nil {
		envelope.Properties.Configuration.Secrets = nil
	}

	updateCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	poller, err := appsClient.BeginUpdate(updateCtx, clients.cfg.SandboxRG, in.App, envelope, nil)
	if err != nil {
		return nil, SwapImageOut{}, fmt.Errorf("could not start image swap for app %q: %w", in.App, err)
	}
	if _, err := poller.PollUntilDone(updateCtx, nil); err != nil {
		return nil, SwapImageOut{}, fmt.Errorf("image swap for app %q did not complete (old revision %q is still active): %w", in.App, oldRevision, err)
	}
	// PATCH returns no body, so re-read the app for the new revision name.
	updatedResp, err := appsClient.Get(ctx, clients.cfg.SandboxRG, in.App, nil)
	if err != nil {
		return nil, SwapImageOut{}, fmt.Errorf("image swap for app %q completed but the app could not be re-read to find the new revision: %w", in.App, err)
	}
	newRevision := ""
	if updatedResp.Properties != nil {
		newRevision = strVal(updatedResp.Properties.LatestRevisionName)
	}
	if newRevision == "" || newRevision == oldRevision {
		return nil, SwapImageOut{}, fmt.Errorf("image swap for app %q completed but no new revision appeared (latest is still %q); check get_app_images before retrying", in.App, oldRevision)
	}

	// Wait until the new revision reports healthy, then make sure it is the
	// one serving traffic. On failure, reactivate the old revision and
	// report — never leave a broken revision as the live one.
	healthy, healthErr := waitRevisionHealthy(ctx, clients, in.App, newRevision, 3*time.Minute)
	if !healthy {
		_, _ = revisionsClient.ActivateRevision(ctx, clients.cfg.SandboxRG, in.App, oldRevision, nil)
		_ = clients.ensureRevisionTraffic(ctx, in.App, oldRevision)
		return nil, SwapImageOut{}, fmt.Errorf("new revision %q did not become healthy (%v); old revision %q was reactivated", newRevision, healthErr, oldRevision)
	}
	if err := clients.ensureRevisionTraffic(ctx, in.App, newRevision); err != nil {
		_, _ = revisionsClient.ActivateRevision(ctx, clients.cfg.SandboxRG, in.App, oldRevision, nil)
		_ = clients.ensureRevisionTraffic(ctx, in.App, oldRevision)
		return nil, SwapImageOut{}, fmt.Errorf("new revision %q is healthy but traffic could not be shifted to it (%v); old revision %q was reactivated", newRevision, err, oldRevision)
	}

	newRevURL := ""
	if rev, err := revisionsClient.GetRevision(ctx, clients.cfg.SandboxRG, in.App, newRevision, nil); err == nil && rev.Properties != nil {
		newRevURL = strVal(rev.Properties.Fqdn)
		if newRevURL != "" {
			newRevURL = "https://" + newRevURL
		}
	}
	return nil, SwapImageOut{
		App: in.App, URL: url,
		OldImage: oldImage, OldTag: oldRef.Tag, OldDigest: oldRef.Digest, OldRevision: oldRevision,
		NewImage: newImage, NewTag: ref.Tag, NewDigest: ref.Digest, NewRevision: newRevision,
		NewRevisionURL: newRevURL, Status: "swapped: new revision healthy and serving traffic, old revision kept for rollback",
	}, nil
}

func currentAppImage(app *armappcontainers.ContainerApp) string {
	if app.Properties == nil || app.Properties.Template == nil || len(app.Properties.Template.Containers) == 0 || app.Properties.Template.Containers[0] == nil {
		return ""
	}
	return strVal(app.Properties.Template.Containers[0].Image)
}

// revisionSuffix makes a new revision name suffix from a tag, e.g.
// "v1.2.3-1790000000". Lowercase alphanumerics and hyphens only.
func revisionSuffix(tag string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(tag) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if len(s) > 30 {
		s = s[:30]
	}
	if s == "" {
		s = "rev"
	}
	return fmt.Sprintf("%s-%d", s, time.Now().Unix())
}

// waitRevisionHealthy polls a revision until it is Succeeded + Healthy, or
// the timeout expires.
func waitRevisionHealthy(ctx context.Context, clients *azureClients, app, revision string, timeout time.Duration) (bool, error) {
	revisionsClient, err := clients.revisionsClient()
	if err != nil {
		return false, err
	}
	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		resp, err := revisionsClient.GetRevision(ctx, clients.cfg.SandboxRG, app, revision, nil)
		if err != nil {
			lastErr = err
		} else if resp.Properties != nil {
			state := ""
			if resp.Properties.ProvisioningState != nil {
				state = string(*resp.Properties.ProvisioningState)
			}
			health := ""
			if resp.Properties.HealthState != nil {
				health = string(*resp.Properties.HealthState)
			}
			if state == "Succeeded" && (health == "Healthy" || health == "") {
				return true, nil
			}
			if state == "Failed" || state == "Canceled" {
				return false, fmt.Errorf("revision provisioning state is %s (health %s): %s", state, health, strVal(resp.Properties.ProvisioningError))
			}
			lastErr = fmt.Errorf("provisioning state %s, health %s", state, health)
		}
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
	return false, fmt.Errorf("timed out after %s waiting for revision to become healthy: %v", timeout, lastErr)
}

// ensureRevisionTraffic makes sure the given revision is the one serving
// traffic. In Single revisions mode activation alone does it, so this is a
// no-op there. In Multiple mode it shifts 100% of ingress traffic to the
// revision (the slot swap).
func (c *azureClients) ensureRevisionTraffic(ctx context.Context, app, revision string) error {
	appsClient, err := c.appsClient()
	if err != nil {
		return err
	}
	resp, err := appsClient.Get(ctx, c.cfg.SandboxRG, app, nil)
	if err != nil {
		return err
	}
	if resp.Properties == nil || resp.Properties.Configuration == nil {
		return nil
	}
	mode := ""
	if resp.Properties.Configuration.ActiveRevisionsMode != nil {
		mode = string(*resp.Properties.Configuration.ActiveRevisionsMode)
	}
	if !strings.EqualFold(mode, "Multiple") {
		return nil // Single mode: activation is enough.
	}
	envelope := armappcontainers.ContainerApp{
		Properties: &armappcontainers.ContainerAppProperties{
			Configuration: &armappcontainers.Configuration{
				Ingress: &armappcontainers.Ingress{
					Traffic: []*armappcontainers.TrafficWeight{
						{RevisionName: to.Ptr(revision), Weight: to.Ptr[int32](100)},
					},
				},
			},
		},
	}
	poller, err := appsClient.BeginUpdate(ctx, c.cfg.SandboxRG, app, envelope, nil)
	if err != nil {
		return err
	}
	updateCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	_, err = poller.PollUntilDone(updateCtx, nil)
	return err
}
