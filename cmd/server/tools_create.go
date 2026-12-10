package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// Container Apps: create_app
//
// Creates a new Container App in AZURE_SANDBOX_RESOURCE_GROUP from an image
// already in our ACR (build it first with build_image_from_repo), joined to
// the shared Container Apps environment (AZURE_CONTAINERAPPS_ENVIRONMENT in
// the host resource group). The app runs with the same user-assigned
// managed identity as this MCP server (AZURE_IDENTITY_ID, set by
// deploy.ps1), which is also the registry identity so the app can pull
// from ACR without a password. External ingress is on by default, HTTP
// redirects to HTTPS, scale-to-zero is on (min 0, max 1) unless told
// otherwise.
//
// Like swap_image this call blocks until the app is up: create (up to
// ~5 min) plus waiting for the first revision to report healthy (up to
// ~3 min). A client with a short timeout may see a timeout while Azure
// keeps creating — check get_app before retrying, and if the app now
// exists use swap_image instead of creating it again.
//
// Permissions the MCP identity needs (grant-roles.ps1): Contributor on
// the sandbox RG (create the app), Contributor on the environment
// (join it), AcrPull on the registry (the app pulls its image), and
// Managed Identity Operator on the identity itself (assign the identity
// to the new app).
// ---------------------------------------------------------------------------

var (
	memoryRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(Mi|Gi)$`)
	envVarRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

type CreateAppIn struct {
	App             string            `json:"app" jsonschema:"Container App name in the sandbox resource group"`
	Image           string            `json:"image" jsonschema:"Image as repo:tag or repo@sha256:<digest>, already in this ACR. Tags resolve to a digest so the deploy is always digest-pinned."`
	TargetPort      int32             `json:"target_port,omitempty" jsonschema:"Container port ingress sends traffic to. Default 8080."`
	CPUCores        float64           `json:"cpu_cores,omitempty" jsonschema:"CPU cores for the container, 0.25-2.0. Default 0.25."`
	Memory          string            `json:"memory,omitempty" jsonschema:"Memory for the container, e.g. 0.5Gi or 512Mi. Default 0.5Gi."`
	MinReplicas     int32             `json:"min_replicas,omitempty" jsonschema:"Minimum replicas. Default 0 (scale to zero)."`
	MaxReplicas     int32             `json:"max_replicas,omitempty" jsonschema:"Maximum replicas. Default 1."`
	ExternalIngress *bool             `json:"external_ingress,omitempty" jsonschema:"Expose the app on a public URL. Default true; set false for an internal-only app."`
	EnvVars         map[string]string `json:"env_vars,omitempty" jsonschema:"Plain (non-secret) environment variables for the container, name to value. Secrets are not supported yet."`
}

type CreateAppOut struct {
	App      string `json:"app"`
	URL      string `json:"url"`
	Image    string `json:"image"`
	Tag      string `json:"tag,omitempty"`
	Digest   string `json:"digest"`
	Revision string `json:"revision"`
	FQDN     string `json:"fqdn"`
	Status   string `json:"status"`
}

func createApp(ctx context.Context, req *mcp.CallToolRequest, in CreateAppIn) (*mcp.CallToolResult, CreateAppOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, CreateAppOut{}, err
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, CreateAppOut{}, err
	}
	if clients.cfg.EnvName == "" {
		return nil, CreateAppOut{}, fmt.Errorf("create_app needs AZURE_CONTAINERAPPS_ENVIRONMENT (the shared Container Apps environment name): deploy.ps1 sets it — redeploy the MCP server and try again")
	}
	if clients.cfg.IdentityID == "" {
		return nil, CreateAppOut{}, fmt.Errorf("create_app needs AZURE_IDENTITY_ID (the user-assigned managed identity's resource id): deploy.ps1 sets it — redeploy the MCP server and try again")
	}

	// --- image: resolve to a digest first, always (same rule as swap) ------
	ref, err := parseImageRef(in.Image, clients.cfg.acrLoginServer())
	if err != nil {
		return nil, CreateAppOut{}, err
	}
	if ref.Digest == "" {
		digest, err := clients.resolveTagToDigest(ctx, ref.Repository, ref.Tag)
		if err != nil {
			return nil, CreateAppOut{}, err
		}
		ref.Digest = digest
	} else {
		// Digest-only: the tag rule — the image must have a tag to be
		// tracked. Look its tags up; refuse to deploy it untagged.
		tags, err := clients.tagsForDigest(ctx, ref.Repository, ref.Digest)
		if err != nil {
			return nil, CreateAppOut{}, err
		}
		if len(tags) == 0 {
			return nil, CreateAppOut{}, fmt.Errorf("image %s@%s has no tag in ACR: run tag_image first to give this digest a versioned tag, then create the app from repo:tag", ref.Repository, ref.Digest)
		}
		ref.Tag = tags[0]
	}
	newImage := ref.String(clients.cfg.acrLoginServer())

	// --- inputs: defaults + bounds ------------------------------------------
	targetPort := in.TargetPort
	if targetPort == 0 {
		targetPort = 8080
	}
	if targetPort < 1 || targetPort > 65535 {
		return nil, CreateAppOut{}, fmt.Errorf("target_port must be between 1 and 65535, got %d", targetPort)
	}
	cpu := in.CPUCores
	if cpu == 0 {
		cpu = 0.25
	}
	if cpu < 0.25 || cpu > 2.0 {
		return nil, CreateAppOut{}, fmt.Errorf("cpu_cores must be between 0.25 and 2.0, got %v", cpu)
	}
	memory := strings.TrimSpace(in.Memory)
	if memory == "" {
		memory = "0.5Gi"
	}
	if !memoryRe.MatchString(memory) {
		return nil, CreateAppOut{}, fmt.Errorf("invalid memory %q: expected a size like 0.5Gi or 512Mi", memory)
	}
	maxReplicas := in.MaxReplicas
	if maxReplicas == 0 {
		maxReplicas = 1
	}
	if maxReplicas < 1 || maxReplicas > 30 {
		return nil, CreateAppOut{}, fmt.Errorf("max_replicas must be between 1 and 30, got %d", maxReplicas)
	}
	minReplicas := in.MinReplicas
	if minReplicas < 0 || minReplicas > maxReplicas {
		return nil, CreateAppOut{}, fmt.Errorf("min_replicas must be between 0 and max_replicas (%d), got %d", maxReplicas, minReplicas)
	}
	external := true
	if in.ExternalIngress != nil {
		external = *in.ExternalIngress
	}
	envVars, err := buildEnvVars(in.EnvVars)
	if err != nil {
		return nil, CreateAppOut{}, err
	}

	appsClient, err := clients.appsClient()
	if err != nil {
		return nil, CreateAppOut{}, err
	}

	// --- refuse to create over an existing app -------------------------------
	if _, err := appsClient.Get(ctx, clients.cfg.SandboxRG, in.App, nil); err == nil {
		return nil, CreateAppOut{}, fmt.Errorf("app %q already exists in %s: use swap_image to deploy a new image to it, not create_app", in.App, clients.cfg.SandboxRG)
	} else {
		var respErr *azcore.ResponseError
		if !errors.As(err, &respErr) || respErr.StatusCode != 404 {
			return nil, CreateAppOut{}, fmt.Errorf("could not check whether app %q already exists: %w", in.App, err)
		}
	}

	// --- environment: location + resource id (host RG) -----------------------
	envsClient, err := clients.envsClient()
	if err != nil {
		return nil, CreateAppOut{}, err
	}
	envResp, err := envsClient.Get(ctx, clients.cfg.ACRResourceGrp, clients.cfg.EnvName, nil)
	if err != nil {
		return nil, CreateAppOut{}, fmt.Errorf("could not read Container Apps environment %q in %s (the MCP identity needs a role on it — re-run deploy/grant-roles.ps1): %w", clients.cfg.EnvName, clients.cfg.ACRResourceGrp, err)
	}
	location := strVal(envResp.Location)
	if location == "" {
		return nil, CreateAppOut{}, fmt.Errorf("environment %q returned no location", clients.cfg.EnvName)
	}
	envID := strVal(envResp.ID)
	if envID == "" {
		envID = fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.App/managedEnvironments/%s",
			clients.cfg.SubscriptionID, clients.cfg.ACRResourceGrp, clients.cfg.EnvName)
	}
	identityID := clients.cfg.IdentityID
	loginServer := clients.cfg.acrLoginServer()

	envelope := armappcontainers.ContainerApp{
		Location: to.Ptr(location),
		Identity: &armappcontainers.ManagedServiceIdentity{
			Type: to.Ptr(armappcontainers.ManagedServiceIdentityTypeUserAssigned),
			UserAssignedIdentities: map[string]*armappcontainers.UserAssignedIdentity{
				identityID: {},
			},
		},
		Properties: &armappcontainers.ContainerAppProperties{
			ManagedEnvironmentID: to.Ptr(envID),
			Configuration: &armappcontainers.Configuration{
				Ingress: &armappcontainers.Ingress{
					External:      to.Ptr(external),
					TargetPort:    to.Ptr(targetPort),
					Transport:     to.Ptr(armappcontainers.IngressTransportMethodAuto),
					AllowInsecure: to.Ptr(false),
				},
				Registries: []*armappcontainers.RegistryCredentials{
					{Server: to.Ptr(loginServer), Identity: to.Ptr(identityID)},
				},
			},
			Template: &armappcontainers.Template{
				Containers: []*armappcontainers.Container{
					{
						Name:  to.Ptr(in.App),
						Image: to.Ptr(newImage),
						Resources: &armappcontainers.ContainerResources{
							CPU:    to.Ptr(cpu),
							Memory: to.Ptr(memory),
						},
						Env: envVars,
					},
				},
				Scale: &armappcontainers.Scale{
					MinReplicas: to.Ptr(minReplicas),
					MaxReplicas: to.Ptr(maxReplicas),
				},
			},
		},
	}

	// --- create, then wait for the first revision to be healthy --------------
	createCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	poller, err := appsClient.BeginCreateOrUpdate(createCtx, clients.cfg.SandboxRG, in.App, envelope, nil)
	if err != nil {
		return nil, CreateAppOut{}, fmt.Errorf("could not start creating app %q: %w (if the identity lacks a role, re-run deploy/grant-roles.ps1)", in.App, err)
	}
	if _, err := poller.PollUntilDone(createCtx, nil); err != nil {
		return nil, CreateAppOut{}, fmt.Errorf("creating app %q did not complete (%v): check get_app — the app may exist in a failed state, in which case delete it in Azure and try again, or swap_image if it is actually running", in.App, err)
	}
	readCtx := context.WithoutCancel(ctx)
	createdResp, err := appsClient.Get(readCtx, clients.cfg.SandboxRG, in.App, nil)
	if err != nil {
		return nil, CreateAppOut{}, fmt.Errorf("app %q was created but could not be re-read: %w", in.App, err)
	}
	revision := ""
	url := ""
	fqdn := ""
	if createdResp.Properties != nil {
		revision = strVal(createdResp.Properties.LatestRevisionName)
		if createdResp.Properties.Configuration != nil && createdResp.Properties.Configuration.Ingress != nil {
			fqdn = strVal(createdResp.Properties.Configuration.Ingress.Fqdn)
			if fqdn != "" {
				url = "https://" + fqdn
			}
		}
	}
	if revision == "" {
		return nil, CreateAppOut{}, fmt.Errorf("app %q was created but has no revision yet: check get_app before retrying", in.App)
	}
	healthy, healthErr := waitRevisionHealthy(ctx, clients, in.App, revision, 3*time.Minute)
	if !healthy {
		return nil, CreateAppOut{}, fmt.Errorf("app %q was created but revision %q did not become healthy (%v): check get_logs for %q", in.App, revision, healthErr, in.App)
	}
	return nil, CreateAppOut{
		App: in.App, URL: url, Image: newImage, Tag: ref.Tag, Digest: ref.Digest,
		Revision: revision, FQDN: fqdn,
		Status: "created: app is healthy and serving traffic",
	}, nil
}

// buildEnvVars turns the agent's env_vars map into Container App env vars,
// sorted by name so the envelope is deterministic. Values are plain text
// only — there is no secret support here yet.
func buildEnvVars(in map[string]string) ([]*armappcontainers.EnvironmentVar, error) {
	if len(in) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(in))
	for name := range in {
		names = append(names, name)
	}
	sort.Strings(names)
	vars := make([]*armappcontainers.EnvironmentVar, 0, len(names))
	for _, name := range names {
		if !envVarRe.MatchString(name) {
			return nil, fmt.Errorf("invalid environment variable name %q: must start with a letter or underscore, then letters, digits or underscores", name)
		}
		vars = append(vars, &armappcontainers.EnvironmentVar{
			Name:  to.Ptr(name),
			Value: to.Ptr(in[name]),
		})
	}
	return vars, nil
}
