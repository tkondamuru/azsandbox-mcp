package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strconv"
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
	Name string `json:"name"`
	// How to reach the app (see tools_endpoints.go). public_url is empty for
	// internal-only apps; internal_url is what other apps in the environment
	// use (https://<fqdn> for http, <name>:<port> for tcp).
	Transport         string             `json:"transport"`
	PublicURL         string             `json:"public_url"`
	InternalURL       string             `json:"internal_url"`
	ExposedPort       int32              `json:"exposed_port,omitempty"`
	CustomDomains     []CustomDomainInfo `json:"custom_domains"`
	EndpointsNote     string             `json:"endpoints_note,omitempty"`
	FQDN              string             `json:"fqdn"`
	ProvisioningState string             `json:"provisioning_state"`
	CurrentImage      string             `json:"current_image"`
	CurrentTag        string             `json:"current_tag,omitempty"`
	CurrentDigest     string             `json:"current_digest,omitempty"`
	LatestRevision    string             `json:"latest_revision"`
	Replicas          int32              `json:"replicas"`
	CPU               float64            `json:"cpu_cores"`
	Memory            string             `json:"memory"`
	MinReplicas       int32              `json:"min_replicas"`
	MaxReplicas       int32              `json:"max_replicas"`
	ExternalIngress   bool               `json:"external_ingress"`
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
	// Endpoints for every app in one call (best effort: a failure must not
	// fail the whole list).
	endpoints, epErr := clients.allAppEndpoints(ctx)
	for i := range out.Apps {
		if ep, ok := endpoints[strings.ToLower(out.Apps[i].Name)]; epErr == nil && ok {
			out.Apps[i].applyEndpoints(ep)
		} else {
			reason := "app not in endpoint list"
			if epErr != nil {
				reason = epErr.Error()
			}
			out.Apps[i].applyFallbackEndpoints(reason)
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
	if ep, err := clients.appEndpoints(ctx, in.App); err == nil {
		out.applyEndpoints(ep)
	} else {
		out.applyFallbackEndpoints(err.Error())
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
	if appResp.Properties == nil {
		return nil, SwapImageOut{}, fmt.Errorf("app %q has no properties to update", in.App)
	}
	oldImage := currentAppImage(&appResp.ContainerApp)
	oldRef := parseStoredImage(oldImage)
	oldRevision := strVal(appResp.Properties.LatestRevisionName)
	url := ""
	if appResp.Properties.Configuration != nil && appResp.Properties.Configuration.Ingress != nil {
		if fqdn := strVal(appResp.Properties.Configuration.Ingress.Fqdn); fqdn != "" {
			url = "https://" + fqdn
		}
	}
	multipleMode := appResp.Properties.Configuration != nil &&
		appResp.Properties.Configuration.ActiveRevisionsMode != nil &&
		strings.EqualFold(string(*appResp.Properties.Configuration.ActiveRevisionsMode), "Multiple")

	// --- rollback path -------------------------------------------------------
	if in.RollbackToRevision != "" {
		if in.Image != "" {
			return nil, SwapImageOut{}, fmt.Errorf("give either image or rollback_to_revision, not both")
		}
		revResp, err := revisionsClient.GetRevision(ctx, clients.cfg.SandboxRG, in.App, in.RollbackToRevision, nil)
		if err != nil {
			return nil, SwapImageOut{}, fmt.Errorf("revision %q not found for app %q: %w", in.RollbackToRevision, in.App, err)
		}
		rollbackImage := ""
		if revResp.Properties != nil && revResp.Properties.Template != nil && len(revResp.Properties.Template.Containers) > 0 && revResp.Properties.Template.Containers[0] != nil {
			rollbackImage = strVal(revResp.Properties.Template.Containers[0].Image)
		}
		rollbackRef := parseStoredImage(rollbackImage)
		out := SwapImageOut{
			App: in.App, URL: url,
			OldImage: oldImage, OldTag: oldRef.Tag, OldDigest: oldRef.Digest, OldRevision: oldRevision,
			NewImage: rollbackImage, NewTag: rollbackRef.Tag, NewDigest: rollbackRef.Digest,
			RolledBack: true,
		}

		if multipleMode {
			// Multiple mode: reactivate the old revision and give it 100% traffic.
			if _, err := revisionsClient.ActivateRevision(ctx, clients.cfg.SandboxRG, in.App, in.RollbackToRevision, nil); err != nil {
				return nil, SwapImageOut{}, fmt.Errorf("could not activate revision %q: %w", in.RollbackToRevision, err)
			}
			if err := clients.shiftRevisionTraffic(ctx, in.App, in.RollbackToRevision); err != nil {
				return nil, SwapImageOut{}, fmt.Errorf("revision %q activated but traffic could not be shifted to it (old revision may still serve traffic): %w", in.RollbackToRevision, err)
			}
			out.NewRevision = in.RollbackToRevision
			out.Status = "rolled back: previous revision reactivated and traffic shifted to it; confirm with get_app_images"
			return nil, out, nil
		}

		// Single mode: traffic always follows the latest revision, so
		// reactivating an old one does not route traffic to it. Roll back by
		// rolling the old revision's image out as a NEW revision instead.
		if rollbackImage == "" {
			return nil, SwapImageOut{}, fmt.Errorf("revision %q has no container image to roll back to", in.RollbackToRevision)
		}
		suffixTag := rollbackRef.Tag
		if suffixTag == "" {
			suffixTag = "rollback"
		}
		newRevision, err := clients.startRollout(ctx, appResp.ContainerApp, in.App, rollbackImage, suffixTag, false)
		if err != nil {
			return nil, SwapImageOut{}, err
		}
		out.NewRevision = newRevision
		out.Status = "rollback started: the image of revision " + in.RollbackToRevision + " is rolling out as new revision " + newRevision + " (single revision mode); confirm health with get_app_images"
		return nil, out, nil
	}

	// --- deploy path: resolve to a digest first, always. --------------------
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

	newRevision, err := clients.startRollout(ctx, appResp.ContainerApp, in.App, newImage, ref.Tag, multipleMode)
	if err != nil {
		return nil, SwapImageOut{}, err
	}
	return nil, SwapImageOut{
		App: in.App, URL: url,
		OldImage: oldImage, OldTag: oldRef.Tag, OldDigest: oldRef.Digest, OldRevision: oldRevision,
		NewImage: newImage, NewTag: ref.Tag, NewDigest: ref.Digest, NewRevision: newRevision,
		Status: "rollout started: new revision " + newRevision + " is provisioning; confirm it is healthy and serving with get_app_images, and roll back with rollback_to_revision if it is not. Old revision kept for rollback",
	}, nil
}

// startRollout begins swapping an app to a new image and returns as soon
// as Azure accepts the update — it does not wait for the new revision to
// provision or go healthy, and it never rolls anything back on its own.
//
// Updating a container is two detached steps (TJ's design, Dec 11, 2026,
// after two silent rollbacks): build_image_from_repo returns a job_id to
// poll with get_job, and swap_image returns the new revision name to
// poll with get_app_images. The caller checks status between steps and
// only swaps on success; if the new revision turns out unhealthy, the
// caller rolls back explicitly with rollback_to_revision. No step blocks
// on a hard-coded wait, so no client timeout can strand or undo a swap:
// the previous blocking design waited on Azure's app provisioning state,
// which lags the revision itself, timed out, and its restore path
// reactivated the old revision minutes after a verified-good swap
// (pata-website rich-v2 and rich-v3, Dec 11, 2026).
//
// The returned revision name is "<app>--<suffix>" with the suffix this
// call generated, so it is known without polling Azure for it.
func (c *azureClients) startRollout(ctx context.Context, live armappcontainers.ContainerApp, app, image, suffixTag string, multipleMode bool) (newRevision string, err error) {
	// PATCH only the template (fetched live, image changed, revision suffix
	// bumped so a new revision is created). Configuration is left out of the
	// body entirely, so ingress (including TCP exposedPort, which this older
	// SDK cannot represent), registries, secrets and custom domains are
	// untouched. Env vars, resources and scale come from the live template.
	if live.Properties == nil || live.Properties.Template == nil || len(live.Properties.Template.Containers) == 0 || live.Properties.Template.Containers[0] == nil {
		return "", fmt.Errorf("app %q has no container template to update", app)
	}
	template := *live.Properties.Template
	template.Containers[0].Image = to.Ptr(image)
	suffix := revisionSuffix(suffixTag)
	template.RevisionSuffix = to.Ptr(suffix)
	newRevision = app + "--" + suffix

	// Direct ARM PATCH at containerAppsAPIVersion (2024-03-01), NOT the
	// SDK's BeginUpdate: the SDK pins 2022-03-01, and Azure rejects
	// writes at that version for apps carrying workload-profile
	// configuration (WorkloadProfilePropertyNotSupportedInApiVersion).
	// That is what pata-website hit on Dec 11, 2026 swapping to
	// rich-v1. Fields the PATCH does not mention are preserved, so the
	// app's workload profile, ingress, registries, secrets and custom
	// domains stay exactly as they are.
	log.Printf("swap app=%s image=%s new_revision=%q starting rollout", app, image, newRevision)
	if err := c.patchAppTemplate(ctx, app, &template); err != nil {
		log.Printf("swap app=%s patch failed: %v", app, err)
		return "", fmt.Errorf("could not start image swap for app %q: %w", app, err)
	}
	if multipleMode {
		// Multiple mode: point ingress traffic at the new revision now
		// (one PATCH, no confirmation poll — get_app_images shows the
		// weights). Single mode needs nothing: traffic follows the
		// latest revision.
		if err := c.shiftRevisionTraffic(ctx, app, newRevision); err != nil {
			log.Printf("swap app=%s new_revision=%q started but traffic shift failed: %v", app, newRevision, err)
			return newRevision, fmt.Errorf("rollout of revision %q started but traffic could not be shifted to it (%v); check get_app_images", newRevision, err)
		}
	}
	log.Printf("swap app=%s new_revision=%q rollout started", app, newRevision)
	return newRevision, nil
}

// templatePatchBody builds the direct-ARM PATCH body for a template
// update: only the template, nothing else. The template is marshalled
// from the SDK type, which has no workload-profile field, so the PATCH
// cannot send one — and at 2024-03-01 fields it does not mention are
// preserved on the app.
func templatePatchBody(template *armappcontainers.Template) (map[string]any, error) {
	tmplJSON, err := json.Marshal(template)
	if err != nil {
		return nil, fmt.Errorf("could not encode the app template: %w", err)
	}
	return map[string]any{
		"properties": map[string]any{
			"template": json.RawMessage(tmplJSON),
		},
	}, nil
}

// patchAppTemplate PATCHes an app's template via direct ARM at
// containerAppsAPIVersion. See startRollout for why the SDK's
// BeginUpdate (2022-03-01) must not be used for this write.
func (c *azureClients) patchAppTemplate(ctx context.Context, app string, template *armappcontainers.Template) error {
	body, err := templatePatchBody(template)
	if err != nil {
		return err
	}
	status, raw, err := c.armDo(ctx, http.MethodPatch, c.armAppURL(app), body)
	if err != nil {
		return fmt.Errorf("could not patch app %q: %w", app, err)
	}
	if status != http.StatusOK && status != http.StatusAccepted && status != http.StatusCreated {
		return armError(status, raw, fmt.Sprintf("updating app %q", app))
	}
	return nil
}

func currentAppImage(app *armappcontainers.ContainerApp) string {
	if app.Properties == nil || app.Properties.Template == nil || len(app.Properties.Template.Containers) == 0 || app.Properties.Template.Containers[0] == nil {
		return ""
	}
	return strVal(app.Properties.Template.Containers[0].Image)
}

// revisionSuffix makes a short new revision-name suffix from a tag, e.g.
// "v1-2-3-m4x9k2" (tag trimmed to 16 chars + base-36 timestamp). Kept short
// because the full revision name is "<app>--<suffix>" and Azure limits its
// length; with a 32-char app name this stays well under the limit.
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
	if len(s) > 16 {
		s = strings.TrimRight(s[:16], "-")
	}
	if s == "" {
		s = "rev"
	}
	return s + "-" + strconv.FormatInt(time.Now().Unix(), 36)
}

// waitRevisionHealthy polls a revision until it is Succeeded and Healthy
// (or None: provisioned, scaled to zero), or the timeout expires.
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
			// "None" is what an idle / scaled-to-zero revision reports: it
			// provisioned fine but has no replica to probe. With
			// min_replicas 0 (the sandbox default) that is the normal
			// healthy state, so it counts as healthy here. "Unhealthy"
			// keeps waiting until the timeout.
			if state == "Succeeded" && (health == "Healthy" || health == "None" || health == "") {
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

// shiftRevisionTraffic points 100% of ingress traffic at the given
// revision with one PATCH and returns — no confirmation poll, matching
// the detached-steps design: get_app_images shows the resulting weights.
// Only meaningful in Multiple revisions mode; in Single mode traffic
// follows the latest revision and callers skip this.
func (c *azureClients) shiftRevisionTraffic(ctx context.Context, app, revision string) error {
	// Direct ARM PATCH, not the SDK's BeginUpdate (2022-03-01): the
	// same workload-profile rejection as startRollout — a write at
	// that version is refused for apps created at 2024-03-01.
	status, raw, err := c.armDo(ctx, http.MethodPatch, c.armAppURL(app), trafficPatchBody(revision))
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusAccepted && status != http.StatusCreated {
		return armError(status, raw, fmt.Sprintf("shifting traffic for app %q", app))
	}
	return nil
}

// trafficPatchBody builds the direct-ARM PATCH body that gives one
// revision 100% of ingress traffic.
func trafficPatchBody(revision string) map[string]any {
	return map[string]any{
		"properties": map[string]any{
			"configuration": map[string]any{
				"ingress": map[string]any{
					"traffic": []any{
						map[string]any{"revisionName": revision, "weight": 100},
					},
				},
			},
		},
	}
}
