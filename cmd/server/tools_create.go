package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// Container Apps: create_app
//
// Creates a new Container App in AZURE_SANDBOX_RESOURCE_GROUP from an image
// already in our ACR (build it with build_image_from_repo, or copy a public
// image in with import_public_image), joined to the shared Container Apps
// environment.
//
// Two kinds of app:
//   - transport "http" (default): websites and web APIs. HTTPS everywhere:
//     other apps call it on the HTTPS internal_url (its environment FQDN,
//     valid certificate); external_ingress true (default) also makes that
//     URL public. Plain http:// redirects to https://.
//   - transport "tcp": Redis, PostgreSQL and other non-HTTP services. Always
//     internal: other apps connect to <app>:<exposed_port>.
//
// Sandbox defaults ("basic config most apps run on"): 0.25 vCPU / 0.5Gi,
// min 0 / max 1 replicas (scale to zero). Change per app in the portal if
// needed. Hard caps keep a single call inside the $75/month budget.
//
// Identity: every app gets the PULL-ONLY identity AZURE_APPS_IDENTITY_ID
// (AcrPull on the registry and nothing else) — never the MCP server's own
// identity, because app code can request tokens for whatever identity it
// runs with. App-to-app traffic needs no Azure permissions at all.
//
// Why a direct ARM call: the armappcontainers SDK in go.mod (v1.1.0)
// predates TCP ingress (no exposedPort), so the app is created with a PUT
// at containerAppsAPIVersion, the same direct-ARM pattern scheduleRun and
// managed certificates use. Reads/polls still go through the SDK.
//
// Blocks until the first revision is healthy (create up to ~5 min, then up
// to ~3 min for health). An idle scale-to-zero revision reports health
// "None", which counts as healthy.
// ---------------------------------------------------------------------------

const containerAppsAPIVersion = "2024-03-01"

// Sandbox caps: one create_app call can never exceed these.
const (
	defaultCPU     = 0.25
	maxCPU         = 1.0
	maxMaxReplicas = 3
)

var (
	envVarRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	secretNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]{0,251}[a-z0-9])?$`)
)

type CreateAppIn struct {
	App             string            `json:"app" jsonschema:"Container App name in the sandbox resource group (lowercase letters, digits, hyphens; max 32). Other apps reach it by the returned internal_url (HTTPS) or <app>:<exposed_port> for tcp."`
	Image           string            `json:"image" jsonschema:"Image as repo:tag or repo@sha256:<digest>, already in this ACR (use import_public_image for public images like redis). Tags resolve to a digest so the deploy is always digest-pinned."`
	Transport       string            `json:"transport,omitempty" jsonschema:"http (default) for websites and web APIs, or tcp for Redis, PostgreSQL and other non-HTTP services. tcp apps are always internal."`
	TargetPort      int32             `json:"target_port,omitempty" jsonschema:"Port the container listens on. Default 8080 for http. Required for tcp (e.g. 6379 for Redis, 5432 for PostgreSQL)."`
	ExposedPort     int32             `json:"exposed_port,omitempty" jsonschema:"tcp only: port other apps connect to. Default: same as target_port. Cannot be 80 or 443."`
	ExternalIngress *bool             `json:"external_ingress,omitempty" jsonschema:"http only: true (default) also gives the app a public https URL; false keeps it reachable only from other apps in the environment."`
	CPUCores        float64           `json:"cpu_cores,omitempty" jsonschema:"0.25 (default), 0.5, 0.75 or 1.0. Memory is set to 2x CPU in Gi (0.25 -> 0.5Gi), the pairing Container Apps requires."`
	MinReplicas     int32             `json:"min_replicas,omitempty" jsonschema:"Default 0 (scale to zero). Max: max_replicas."`
	MaxReplicas     int32             `json:"max_replicas,omitempty" jsonschema:"Default 1. Max 3 in the sandbox."`
	EnvVars         map[string]string `json:"env_vars,omitempty" jsonschema:"Plain environment variables, name to value (e.g. REDIS_HOST: redis). Override the image's Dockerfile ENV defaults. Not for passwords: use secrets."`
	Secrets         map[string]string `json:"secrets,omitempty" jsonschema:"Secret environment variables, name to value (e.g. POSTGRES_PASSWORD). Stored as Container Apps secrets and exposed to the container as env vars; values are never returned by any tool."`
}

type CreateAppOut struct {
	App         string   `json:"app"`
	Transport   string   `json:"transport"`
	URL         string   `json:"url,omitempty"`
	InternalURL string   `json:"internal_url"`
	Image       string   `json:"image"`
	Tag         string   `json:"tag,omitempty"`
	Digest      string   `json:"digest"`
	Revision    string   `json:"revision"`
	CPU         float64  `json:"cpu_cores"`
	Memory      string   `json:"memory"`
	MinReplicas int32    `json:"min_replicas"`
	MaxReplicas int32    `json:"max_replicas"`
	EnvVarNames []string `json:"env_var_names"`
	SecretNames []string `json:"secret_env_var_names"`
	Status      string   `json:"status"`
	ConnectHint string   `json:"connect_hint"`
}

func createApp(ctx context.Context, req *mcp.CallToolRequest, in CreateAppIn) (*mcp.CallToolResult, CreateAppOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, CreateAppOut{}, err
	}

	// --- inputs: defaults, sandbox caps, transport rules (no Azure calls yet)
	transport := strings.ToLower(strings.TrimSpace(in.Transport))
	if transport == "" {
		transport = "http"
	}
	if transport != "http" && transport != "tcp" {
		return nil, CreateAppOut{}, fmt.Errorf("transport %q is not supported: use http (websites, web APIs) or tcp (Redis, databases)", in.Transport)
	}
	targetPort := in.TargetPort
	if targetPort == 0 {
		if transport == "tcp" {
			return nil, CreateAppOut{}, errors.New("target_port is required for tcp apps: the port the service listens on, e.g. 6379 for Redis or 5432 for PostgreSQL")
		}
		targetPort = 8080
	}
	if targetPort < 1 || targetPort > 65535 {
		return nil, CreateAppOut{}, fmt.Errorf("target_port must be between 1 and 65535, got %d", targetPort)
	}
	external := transport == "http"
	exposedPort := int32(0)
	if transport == "http" {
		if in.ExternalIngress != nil {
			external = *in.ExternalIngress
		}
		if in.ExposedPort != 0 {
			return nil, CreateAppOut{}, errors.New("exposed_port is for tcp apps only: http apps are always reached over HTTPS on port 443 at their internal_url")
		}
	} else {
		if in.ExternalIngress != nil && *in.ExternalIngress {
			return nil, CreateAppOut{}, errors.New("tcp apps are internal-only in the sandbox (external TCP needs a custom VNet): leave external_ingress unset or false")
		}
		external = false
		exposedPort = in.ExposedPort
		if exposedPort == 0 {
			exposedPort = targetPort
		}
		if exposedPort < 1 || exposedPort > 65535 || exposedPort == 80 || exposedPort == 443 {
			return nil, CreateAppOut{}, fmt.Errorf("exposed_port must be 1-65535 and not 80 or 443, got %d", exposedPort)
		}
	}
	cpu := in.CPUCores
	if cpu == 0 {
		cpu = defaultCPU
	}
	if cpu < 0.25 || cpu > maxCPU || int(cpu*100)%25 != 0 {
		return nil, CreateAppOut{}, fmt.Errorf("cpu_cores must be 0.25, 0.5, 0.75 or 1.0 in the sandbox, got %v", cpu)
	}
	memory := strconv.FormatFloat(cpu*2, 'f', -1, 64) + "Gi"
	maxReplicas := in.MaxReplicas
	if maxReplicas == 0 {
		maxReplicas = 1
	}
	if maxReplicas < 1 || maxReplicas > maxMaxReplicas {
		return nil, CreateAppOut{}, fmt.Errorf("max_replicas must be between 1 and %d in the sandbox, got %d", maxMaxReplicas, maxReplicas)
	}
	minReplicas := in.MinReplicas
	if minReplicas < 0 || minReplicas > maxReplicas {
		return nil, CreateAppOut{}, fmt.Errorf("min_replicas must be between 0 and max_replicas (%d), got %d", maxReplicas, minReplicas)
	}
	env, secrets, envNames, secretNames, err := buildEnvAndSecrets(in.EnvVars, in.Secrets)
	if err != nil {
		return nil, CreateAppOut{}, err
	}

	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, CreateAppOut{}, err
	}
	if clients.cfg.EnvName == "" {
		return nil, CreateAppOut{}, errors.New("create_app needs AZURE_CONTAINERAPPS_ENVIRONMENT: deploy.ps1 sets it — redeploy the MCP server and try again")
	}
	if clients.cfg.AppsIdentityID == "" {
		return nil, CreateAppOut{}, errors.New("create_app needs AZURE_APPS_IDENTITY_ID (the pull-only identity for sandbox apps): run deploy/grant-roles.ps1, then deploy.ps1, and try again")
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
		tags, err := clients.tagsForDigest(ctx, ref.Repository, ref.Digest)
		if err != nil {
			return nil, CreateAppOut{}, err
		}
		if len(tags) == 0 {
			return nil, CreateAppOut{}, fmt.Errorf("image %s@%s has no tag in ACR: run tag_image first to give this digest a versioned tag, then create the app from repo:tag", ref.Repository, ref.Digest)
		}
		ref.Tag = tags[0]
	}
	image := ref.String(clients.cfg.acrLoginServer())

	appsClient, err := clients.appsClient()
	if err != nil {
		return nil, CreateAppOut{}, err
	}

	// --- refuse to create over an existing app -------------------------------
	if _, err := appsClient.Get(ctx, clients.cfg.SandboxRG, in.App, nil); err == nil {
		return nil, CreateAppOut{}, fmt.Errorf("app %q already exists in %s: use swap_image to deploy a new image to it, not create_app", in.App, clients.cfg.SandboxRG)
	} else {
		var respErr *azcore.ResponseError
		if !errors.As(err, &respErr) || respErr.StatusCode != http.StatusNotFound {
			return nil, CreateAppOut{}, fmt.Errorf("could not check whether app %q already exists: %w", in.App, err)
		}
	}

	// --- environment: location + id ------------------------------------------
	envsClient, err := clients.envsClient()
	if err != nil {
		return nil, CreateAppOut{}, err
	}
	envResp, err := envsClient.Get(ctx, clients.cfg.EnvRG, clients.cfg.EnvName, nil)
	if err != nil {
		return nil, CreateAppOut{}, fmt.Errorf("could not read Container Apps environment %q in %s (the MCP identity needs a role on it — re-run deploy/grant-roles.ps1): %w", clients.cfg.EnvName, clients.cfg.EnvRG, err)
	}
	location := strVal(envResp.Location)
	envID := strVal(envResp.ID)
	if location == "" || envID == "" {
		return nil, CreateAppOut{}, fmt.Errorf("environment %q returned no location or id", clients.cfg.EnvName)
	}

	// --- the app, as an ARM body ---------------------------------------------
	ingress := map[string]any{"external": external, "targetPort": targetPort}
	if transport == "tcp" {
		ingress["transport"] = "tcp"
		ingress["exposedPort"] = exposedPort
	} else {
		ingress["transport"] = "auto"
		// HTTPS everywhere: public and internal apps both redirect HTTP to
		// HTTPS. Apps call each other on the HTTPS FQDN returned as
		// internal_url (<app>.internal.<env-domain> for internal apps,
		// <app>.<env-domain> for public ones), which carries a valid
		// certificate from the environment — one rule, no http/https mix.
		ingress["allowInsecure"] = false
	}
	configuration := map[string]any{
		"activeRevisionsMode": "Single",
		"ingress":             ingress,
		"registries": []map[string]any{
			{"server": clients.cfg.acrLoginServer(), "identity": clients.cfg.AppsIdentityID},
		},
	}
	if len(secrets) > 0 {
		configuration["secrets"] = secrets
	}
	container := map[string]any{
		"name":      in.App,
		"image":     image,
		"resources": map[string]any{"cpu": cpu, "memory": memory},
	}
	if len(env) > 0 {
		container["env"] = env
	}
	imageTag := ref.Repository + ":" + ref.Tag
	if len(imageTag) > 256 {
		imageTag = imageTag[:256]
	}
	body := map[string]any{
		"location": location,
		"tags": map[string]string{
			"createdBy": "azsandbox-mcp",
			"image":     imageTag,
		},
		"identity": map[string]any{
			"type":                   "UserAssigned",
			"userAssignedIdentities": map[string]any{clients.cfg.AppsIdentityID: map[string]any{}},
		},
		"properties": map[string]any{
			"environmentId":        envID,
			"managedEnvironmentId": envID,
			"configuration":        configuration,
			"template": map[string]any{
				"containers": []any{container},
				"scale":      map[string]any{"minReplicas": minReplicas, "maxReplicas": maxReplicas},
			},
		},
	}

	appURL := fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.App/containerApps/%s?api-version=%s",
		clients.cfg.SubscriptionID, clients.cfg.SandboxRG, in.App, containerAppsAPIVersion)
	status, raw, err := clients.armDo(ctx, http.MethodPut, appURL, body)
	if err != nil {
		return nil, CreateAppOut{}, fmt.Errorf("could not start creating app %q: %w", in.App, err)
	}
	if status != http.StatusOK && status != http.StatusCreated && status != http.StatusAccepted {
		return nil, CreateAppOut{}, fmt.Errorf("%w (if this is a permission error, re-run deploy/grant-roles.ps1)", armError(status, raw, "creating app "+in.App))
	}

	// --- wait for provisioning, then for the first revision ------------------
	// Azure keeps creating even if this MCP request is cancelled, so the
	// waits run on a context detached from it (bounded by their own timeouts).
	waitCtx := context.WithoutCancel(ctx)
	revision, fqdn, err := waitAppProvisioned(waitCtx, clients, in.App, 5*time.Minute)
	if err != nil {
		return nil, CreateAppOut{}, err
	}
	healthy, healthErr := waitRevisionHealthy(waitCtx, clients, in.App, revision, 3*time.Minute)
	if !healthy {
		return nil, CreateAppOut{}, fmt.Errorf("app %q was created but revision %q did not become healthy (%v): check get_logs for %q, then swap_image to a fixed image", in.App, revision, healthErr, in.App)
	}

	out := CreateAppOut{
		App: in.App, Transport: transport, Image: image, Tag: ref.Tag, Digest: ref.Digest,
		Revision: revision, CPU: cpu, Memory: memory, MinReplicas: minReplicas, MaxReplicas: maxReplicas,
		EnvVarNames: envNames, SecretNames: secretNames,
		Status: "created: app is provisioned and healthy",
	}
	if transport == "tcp" {
		out.InternalURL = fmt.Sprintf("%s:%d", in.App, exposedPort)
		out.ConnectHint = fmt.Sprintf("Other apps in the environment connect to host %q, port %d (e.g. set HOST=%s and PORT=%d in their env_vars). Not reachable from the internet.", in.App, exposedPort, in.App, exposedPort)
	} else {
		if fqdn != "" {
			out.InternalURL = "https://" + fqdn
		} else {
			out.InternalURL = "https://" + in.App
		}
		if external {
			out.URL = out.InternalURL
			out.ConnectHint = "Public and for other apps: " + out.URL + " (HTTPS only; http:// redirects)."
		} else {
			out.ConnectHint = "Internal only: other apps in the environment call " + out.InternalURL + " (HTTPS; http:// redirects). Not reachable from the internet."
		}
	}
	return nil, out, nil
}

// waitAppProvisioned polls the app until its provisioning state is
// Succeeded (returns the latest revision and FQDN) or Failed/Canceled.
func waitAppProvisioned(ctx context.Context, clients *azureClients, app string, timeout time.Duration) (revision, fqdn string, err error) {
	appsClient, err := clients.appsClient()
	if err != nil {
		return "", "", err
	}
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		resp, err := appsClient.Get(ctx, clients.cfg.SandboxRG, app, nil)
		if err == nil && resp.Properties != nil {
			state := ""
			if resp.Properties.ProvisioningState != nil {
				state = string(*resp.Properties.ProvisioningState)
			}
			last = state
			switch state {
			case "Succeeded":
				revision = strVal(resp.Properties.LatestRevisionName)
				if resp.Properties.Configuration != nil && resp.Properties.Configuration.Ingress != nil {
					fqdn = strVal(resp.Properties.Configuration.Ingress.Fqdn)
				}
				if revision != "" {
					return revision, fqdn, nil
				}
			case "Failed", "Canceled":
				return "", "", fmt.Errorf("creating app %q ended in state %s: check get_logs and the image's port; the app exists in a failed state — fix it with swap_image, or delete it in the portal and create again", app, state)
			}
		}
		if time.Now().After(deadline) {
			return "", "", fmt.Errorf("app %q is still provisioning after %s (last state %q): Azure keeps going — check get_app in a minute before retrying", app, timeout, last)
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(10 * time.Second):
		}
	}
}

// buildEnvAndSecrets turns the agent's env_vars and secrets maps into the
// ARM env list and secrets list, sorted by name so the body is
// deterministic. A secret env var FOO_BAR is stored as Container Apps
// secret "foo-bar" and referenced with secretRef.
func buildEnvAndSecrets(plain, secret map[string]string) (env []map[string]any, secrets []map[string]any, envNames, secretNames []string, err error) {
	envNames, secretNames = []string{}, []string{}
	seen := map[string]bool{}
	for name := range plain {
		if !envVarRe.MatchString(name) {
			return nil, nil, nil, nil, fmt.Errorf("invalid environment variable name %q: letters, digits and underscores, not starting with a digit", name)
		}
		seen[strings.ToUpper(name)] = true
		envNames = append(envNames, name)
	}
	usedSecretNames := map[string]string{}
	for name, value := range secret {
		if !envVarRe.MatchString(name) {
			return nil, nil, nil, nil, fmt.Errorf("invalid secret variable name %q: letters, digits and underscores, not starting with a digit", name)
		}
		if seen[strings.ToUpper(name)] {
			return nil, nil, nil, nil, fmt.Errorf("%q is in both env_vars and secrets: give it once", name)
		}
		if value == "" {
			return nil, nil, nil, nil, fmt.Errorf("secret %q has an empty value", name)
		}
		sName := strings.Trim(strings.ReplaceAll(strings.ToLower(name), "_", "-"), "-")
		if !secretNameRe.MatchString(sName) {
			return nil, nil, nil, nil, fmt.Errorf("secret variable name %q cannot be turned into a valid secret name", name)
		}
		if other, dup := usedSecretNames[sName]; dup {
			return nil, nil, nil, nil, fmt.Errorf("secret names %q and %q collide (both become %q): rename one", name, other, sName)
		}
		usedSecretNames[sName] = name
		secretNames = append(secretNames, name)
	}
	sort.Strings(envNames)
	sort.Strings(secretNames)
	for _, name := range envNames {
		env = append(env, map[string]any{"name": name, "value": plain[name]})
	}
	for _, name := range secretNames {
		sName := strings.Trim(strings.ReplaceAll(strings.ToLower(name), "_", "-"), "-")
		secrets = append(secrets, map[string]any{"name": sName, "value": secret[name]})
		env = append(env, map[string]any{"name": name, "secretRef": sName})
	}
	return env, secrets, envNames, secretNames, nil
}
