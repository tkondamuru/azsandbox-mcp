package main

import (
	"context"
	"encoding/json"
	"errors"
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
			if err := clients.ensureRevisionTraffic(ctx, in.App, in.RollbackToRevision); err != nil {
				return nil, SwapImageOut{}, fmt.Errorf("revision %q activated but traffic could not be shifted to it (old revision may still serve traffic): %w", in.RollbackToRevision, err)
			}
			out.NewRevision = in.RollbackToRevision
			out.Status = "rolled back: previous revision reactivated and given 100% traffic"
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
		newRevision, newRevURL, err := clients.rolloutImage(ctx, appResp.ContainerApp, in.App, rollbackImage, suffixTag, oldRevision)
		if err != nil {
			return nil, SwapImageOut{}, err
		}
		out.NewRevision, out.NewRevisionURL = newRevision, newRevURL
		out.Status = "rolled back: the image of revision " + in.RollbackToRevision + " was redeployed as a new revision (single revision mode)"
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

	newRevision, newRevURL, err := clients.rolloutImage(ctx, appResp.ContainerApp, in.App, newImage, ref.Tag, oldRevision)
	if err != nil {
		return nil, SwapImageOut{}, err
	}
	return nil, SwapImageOut{
		App: in.App, URL: url,
		OldImage: oldImage, OldTag: oldRef.Tag, OldDigest: oldRef.Digest, OldRevision: oldRevision,
		NewImage: newImage, NewTag: ref.Tag, NewDigest: ref.Digest, NewRevision: newRevision,
		NewRevisionURL: newRevURL, Status: "swapped: new revision healthy and serving traffic, old revision kept for rollback",
	}, nil
}

// errProvisioningFailed marks the one rollout outcome that justifies
// reactivating the old revision: Azure positively reported the update or
// the new revision as Failed/Canceled. Every other failure — a wait
// timing out, a traffic poll not confirming, the detached context
// expiring — leaves the new revision in place, because by then it is
// usually already serving (pata-website rich-v3, Dec 11, 2026: verified
// live, then silently rolled back when a wait timed out and the old
// restore-on-any-error path reactivated the previous revision).
var errProvisioningFailed = errors.New("provisioning failed")

// rolloutImage PATCHes the app's template to a new image (creating a new
// revision), waits for it to be healthy and serving, and reactivates the
// old revision ONLY if Azure reports the update or the new revision as
// Failed/Canceled (errProvisioningFailed). The whole rollout runs on a
// context detached from the MCP request: a swap takes longer than a
// client timeout, and a client disconnect must not cancel it mid-flight.
// Like create_app, the work continues server-side after a client
// timeout; verify the outcome with get_app_images. Every stage is logged
// because the client often is not there to receive the result.
func (c *azureClients) rolloutImage(ctx context.Context, live armappcontainers.ContainerApp, app, image, suffixTag, oldRevision string) (newRevision, newRevURL string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 8*time.Minute)
	defer cancel()
	revisionsClient, err := c.revisionsClient()
	if err != nil {
		return "", "", err
	}

	// PATCH only the template (fetched live, image changed, revision suffix
	// bumped so a new revision is created). Configuration is left out of the
	// body entirely, so ingress (including TCP exposedPort, which this older
	// SDK cannot represent), registries, secrets and custom domains are
	// untouched. Env vars, resources and scale come from the live template.
	if live.Properties == nil || live.Properties.Template == nil || len(live.Properties.Template.Containers) == 0 || live.Properties.Template.Containers[0] == nil {
		return "", "", fmt.Errorf("app %q has no container template to update", app)
	}
	template := *live.Properties.Template
	template.Containers[0].Image = to.Ptr(image)
	template.RevisionSuffix = to.Ptr(revisionSuffix(suffixTag))

	restore := func(reason error) {
		log.Printf("swap app=%s restoring old revision %q: %v", app, oldRevision, reason)
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Minute)
		defer cancel()
		if oldRevision != "" {
			_, _ = revisionsClient.ActivateRevision(cctx, c.cfg.SandboxRG, app, oldRevision, nil)
			_ = c.ensureRevisionTraffic(cctx, app, oldRevision)
		}
	}

	// Direct ARM PATCH at containerAppsAPIVersion (2024-03-01), NOT the
	// SDK's BeginUpdate: the SDK pins 2022-03-01, and Azure rejects
	// writes at that version for apps carrying workload-profile
	// configuration (WorkloadProfilePropertyNotSupportedInApiVersion).
	// That is what pata-website hit on Dec 11, 2026 swapping to
	// rich-v1. Fields the PATCH does not mention are preserved, so the
	// app's workload profile, ingress, registries, secrets and custom
	// domains stay exactly as they are.
	log.Printf("swap app=%s image=%s old_revision=%q starting", app, image, oldRevision)
	if err := c.patchAppTemplate(ctx, app, &template); err != nil {
		log.Printf("swap app=%s patch failed: %v", app, err)
		return "", "", fmt.Errorf("could not start image swap for app %q: %w", app, err)
	}
	newRevision, err = waitAppRevision(ctx, c, app, oldRevision, 5*time.Minute)
	if err != nil {
		if errors.Is(err, errProvisioningFailed) {
			restore(err)
			return "", "", fmt.Errorf("image swap for app %q failed in Azure (old revision %q was reactivated): %w", app, oldRevision, err)
		}
		// A wait that merely timed out must not undo the swap: the new
		// revision may already be serving even though Azure's
		// provisioning state lagged behind it.
		log.Printf("swap app=%s revision wait ended without a verdict, leaving swap in place: %v", app, err)
		return "", "", fmt.Errorf("image swap for app %q started but could not be confirmed (%v); the new revision was left in place — check get_app_images before retrying", app, err)
	}
	log.Printf("swap app=%s new_revision=%q appeared", app, newRevision)

	// Wait until the new revision reports healthy, then make sure it is the
	// one serving traffic. Only a positively failed revision reactivates
	// the old one; a health wait that times out leaves the new revision
	// serving rather than rolling back a swap that may be fine.
	healthy, healthErr := waitRevisionHealthy(ctx, c, app, newRevision, 3*time.Minute)
	if !healthy {
		if errors.Is(healthErr, errProvisioningFailed) {
			restore(healthErr)
			return "", "", fmt.Errorf("new revision %q failed to provision (%v); old revision %q was reactivated", newRevision, healthErr, oldRevision)
		}
		log.Printf("swap app=%s new_revision=%q health unconfirmed, leaving swap in place: %v", app, newRevision, healthErr)
		return newRevision, "", fmt.Errorf("new revision %q was created but its health could not be confirmed (%v); it was left in place — check get_app_images before retrying", newRevision, healthErr)
	}
	log.Printf("swap app=%s new_revision=%q healthy", app, newRevision)
	if err := c.ensureRevisionTraffic(ctx, app, newRevision); err != nil {
		// The revision is healthy; a traffic bookkeeping failure is not a
		// reason to roll back to the old image.
		log.Printf("swap app=%s new_revision=%q healthy but traffic shift unconfirmed: %v", app, newRevision, err)
		return newRevision, "", fmt.Errorf("new revision %q is healthy but the traffic shift could not be confirmed (%v); it was left in place — check get_app_images before retrying", newRevision, err)
	}
	log.Printf("swap app=%s new_revision=%q serving", app, newRevision)

	readCtx := context.WithoutCancel(ctx)
	if rev, err := revisionsClient.GetRevision(readCtx, c.cfg.SandboxRG, app, newRevision, nil); err == nil && rev.Properties != nil {
		if fqdn := strVal(rev.Properties.Fqdn); fqdn != "" {
			newRevURL = "https://" + fqdn
		}
	}
	return newRevision, newRevURL, nil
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
// containerAppsAPIVersion. See rolloutImage for why the SDK's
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

// waitAppRevision polls the app until a new revision appears
// (latestRevisionName changes from oldRevision), or the timeout expires.
// It does NOT wait for the app provisioning state to reach Succeeded:
// that state lags the revision itself, which can already be healthy and
// serving while the app still reports Updating — waiting on it timed out
// and (via the old restore path) rolled back good swaps. A Failed or
// Canceled provisioning state is the only fatal outcome and wraps
// errProvisioningFailed. A GET works at the SDK's 2022-03-01 — only
// writes are rejected at that version.
func waitAppRevision(ctx context.Context, clients *azureClients, app, oldRevision string, timeout time.Duration) (string, error) {
	appsClient, err := clients.appsClient()
	if err != nil {
		return "", err
	}
	deadline := time.Now().Add(timeout)
	var last string
	for time.Now().Before(deadline) {
		resp, err := appsClient.Get(ctx, clients.cfg.SandboxRG, app, nil)
		if err == nil && resp.Properties != nil {
			state := ""
			if resp.Properties.ProvisioningState != nil {
				state = string(*resp.Properties.ProvisioningState)
			}
			latest := strVal(resp.Properties.LatestRevisionName)
			last = latest + " (" + state + ")"
			if strings.EqualFold(state, "Failed") || strings.EqualFold(state, "Canceled") {
				return "", fmt.Errorf("%w: app %q update ended in state %s", errProvisioningFailed, app, state)
			}
			if latest != "" && latest != oldRevision {
				return latest, nil
			}
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return "", fmt.Errorf("no new revision appeared for app %q within %s (latest %q); check get_app_images before retrying", app, timeout, last)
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
				return false, fmt.Errorf("%w: revision provisioning state is %s (health %s): %s", errProvisioningFailed, state, health, strVal(resp.Properties.ProvisioningError))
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
	// Direct ARM PATCH, not the SDK's BeginUpdate (2022-03-01): the
	// same workload-profile rejection as rolloutImage — a write at
	// that version is refused for apps created at 2024-03-01.
	body := trafficPatchBody(revision)
	status, raw, err := c.armDo(ctx, http.MethodPatch, c.armAppURL(app), body)
	if err != nil {
		return err
	}
	if status != http.StatusOK && status != http.StatusAccepted && status != http.StatusCreated {
		return armError(status, raw, fmt.Sprintf("shifting traffic for app %q", app))
	}
	// Poll until the ingress traffic shows this revision at 100%.
	deadline := time.Now().Add(2 * time.Minute)
	for time.Now().Before(deadline) {
		resp, err := appsClient.Get(ctx, c.cfg.SandboxRG, app, nil)
		if err == nil && resp.Properties != nil && resp.Properties.Configuration != nil &&
			resp.Properties.Configuration.Ingress != nil {
			for _, t := range resp.Properties.Configuration.Ingress.Traffic {
				if t != nil && t.RevisionName != nil && strings.EqualFold(*t.RevisionName, revision) &&
					t.Weight != nil && *t.Weight == 100 {
					return nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
	return fmt.Errorf("traffic for app %q did not shift to revision %q within 2m", app, revision)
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
