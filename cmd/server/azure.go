// Azure wiring for azsandbox-mcp (Milestone 1).
//
// All Azure access goes through the Azure SDK for Go — never the `az` CLI,
// which is not present in the distroless runtime image. Authentication is
// DefaultAzureCredential: in Azure that resolves to the user-assigned
// managed identity (set AZURE_CLIENT_ID to the identity's client ID when
// more than one identity is attached); locally it falls back to Azure CLI /
// environment credentials, which is how TJ tests from a dev machine.
//
// Hard scope rule: Container Apps are only ever touched inside
// AZURE_SANDBOX_RESOURCE_GROUP. The ACR lives in the host resource group
// (AZURE_ACR_RESOURCE_GROUP), because that is where setup.ps1 creates it.
package main

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azidentity"
	"github.com/Azure/azure-sdk-for-go/sdk/containers/azcontainerregistry"
	"github.com/Azure/azure-sdk-for-go/sdk/monitor/azquery"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/containerregistry/armcontainerregistry"
)

const (
	// acrAPIVersion is the api-version the generated ACR SDK uses for
	// scheduleRun (2019-06-01-preview). Kept in sync with the SDK.
	acrScheduleRunAPIVersion = "2019-06-01-preview"
)

// azureConfig is everything the Milestone 1 tools need from the environment.
// No subscription, resource group or registry name is ever hardcoded.
type azureConfig struct {
	SubscriptionID string
	SandboxRG      string // only RG the server may manage Container Apps in
	ACRName        string
	ACRResourceGrp string // host RG: where setup.ps1 created the registry
	WorkspaceID    string // optional; get_logs only
	EnvName        string // optional; create_app joins this environment
	EnvRG          string // resource group of EnvName (default: ACRResourceGrp)
	// AppsIdentityID is the PULL-ONLY user-assigned identity create_app gives
	// every new app (AZURE_APPS_IDENTITY_ID). Never the MCP server's own
	// identity: app code can request tokens for whatever identity it runs
	// with, and sandbox apps run untrusted code.
	AppsIdentityID string
	// ProtectedRepos are ACR repositories the agent must never write to
	// (tag_image / build_image_from_repo). The MCP server's own image lives
	// in the same registry as the sandbox images, so it is protected by
	// default. AZURE_PROTECTED_REPOSITORIES (comma-separated) overrides it.
	ProtectedRepos []string
}

func (c *azureConfig) acrLoginServer() string { return c.ACRName + ".azurecr.io" }

// acrResourceID is the registry's ARM resource id (used as the import source
// so tag_image copies within this registry, never from Docker Hub).
func (c *azureConfig) acrResourceID() string {
	return fmt.Sprintf("/subscriptions/%s/resourceGroups/%s/providers/Microsoft.ContainerRegistry/registries/%s",
		c.SubscriptionID, c.ACRResourceGrp, c.ACRName)
}

// checkWritableRepo refuses writes to a protected repository.
func (c *azureConfig) checkWritableRepo(repo string) error {
	for _, p := range c.ProtectedRepos {
		if strings.EqualFold(p, repo) {
			return fmt.Errorf("repository %q is protected (it holds this MCP server's own image): the agent may not build or tag into it — use a different repository name", repo)
		}
	}
	return nil
}

func loadAzureConfig(getenv func(string) string) (*azureConfig, error) {
	cfg := &azureConfig{
		SubscriptionID: strings.TrimSpace(getenv("AZURE_SUBSCRIPTION_ID")),
		SandboxRG:      strings.TrimSpace(getenv("AZURE_SANDBOX_RESOURCE_GROUP")),
		ACRName:        strings.TrimSpace(getenv("AZURE_ACR_NAME")),
		ACRResourceGrp: strings.TrimSpace(getenv("AZURE_ACR_RESOURCE_GROUP")),
		WorkspaceID:    strings.TrimSpace(getenv("AZURE_LOG_ANALYTICS_WORKSPACE_ID")),
		EnvName:        strings.TrimSpace(getenv("AZURE_CONTAINERAPPS_ENVIRONMENT")),
		EnvRG:          strings.TrimSpace(getenv("AZURE_CONTAINERAPPS_ENVIRONMENT_RESOURCE_GROUP")),
		AppsIdentityID: strings.TrimSpace(getenv("AZURE_APPS_IDENTITY_ID")),
	}
	if cfg.EnvRG == "" {
		cfg.EnvRG = cfg.ACRResourceGrp
	}
	protected := strings.TrimSpace(getenv("AZURE_PROTECTED_REPOSITORIES"))
	if protected == "" {
		protected = "azsandbox-mcp"
	}
	for _, r := range strings.Split(protected, ",") {
		if r = strings.TrimSpace(r); r != "" {
			cfg.ProtectedRepos = append(cfg.ProtectedRepos, r)
		}
	}
	var missing []string
	if cfg.SubscriptionID == "" {
		missing = append(missing, "AZURE_SUBSCRIPTION_ID")
	}
	if cfg.SandboxRG == "" {
		missing = append(missing, "AZURE_SANDBOX_RESOURCE_GROUP")
	}
	if cfg.ACRName == "" {
		missing = append(missing, "AZURE_ACR_NAME")
	}
	if cfg.ACRResourceGrp == "" {
		missing = append(missing, "AZURE_ACR_RESOURCE_GROUP")
	}
	// Inside Container Apps (CONTAINER_APP_NAME is set by the platform) the
	// only identity is user-assigned, and DefaultAzureCredential cannot pick
	// it without its client id — so there it is required, not optional.
	if getenv("CONTAINER_APP_NAME") != "" && strings.TrimSpace(getenv("AZURE_CLIENT_ID")) == "" {
		missing = append(missing, "AZURE_CLIENT_ID")
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("Azure is not configured: missing environment variable(s): %s", strings.Join(missing, ", "))
	}
	return cfg, nil
}

// azureClients lazily builds SDK clients on first use so that echo/wait/
// healthz keep working on a machine with no Azure config at all.
type azureClients struct {
	cfg  *azureConfig
	cred azcore.TokenCredential

	mu         sync.Mutex
	apps       *armappcontainers.ContainerAppsClient
	revisions  *armappcontainers.ContainerAppsRevisionsClient
	registries *armcontainerregistry.RegistriesClient
	runs       *armcontainerregistry.RunsClient
	acr        *azcontainerregistry.Client
	logs       *azquery.LogsClient
	envs       *armappcontainers.ManagedEnvironmentsClient
	certs      *armappcontainers.CertificatesClient
}

var (
	azureOnce    sync.Once
	azureShared  *azureClients
	azureInitErr error
)

// getAzureClients returns the shared clients, or a clear error naming the
// missing environment variable(s). Safe to call from every Azure tool.
func getAzureClients(getenv func(string) string) (*azureClients, error) {
	azureOnce.Do(func() {
		cfg, err := loadAzureConfig(getenv)
		if err != nil {
			azureInitErr = err
			return
		}
		cred, err := azidentity.NewDefaultAzureCredential(nil)
		if err != nil {
			azureInitErr = fmt.Errorf("could not create Azure credential: %w", err)
			return
		}
		azureShared = &azureClients{cfg: cfg, cred: cred}
	})
	if azureInitErr != nil {
		return nil, azureInitErr
	}
	return azureShared, nil
}

func (c *azureClients) appsClient() (*armappcontainers.ContainerAppsClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.apps != nil {
		return c.apps, nil
	}
	factory, err := armappcontainers.NewClientFactory(c.cfg.SubscriptionID, c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.apps = factory.NewContainerAppsClient()
	return c.apps, nil
}

func (c *azureClients) revisionsClient() (*armappcontainers.ContainerAppsRevisionsClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.revisions != nil {
		return c.revisions, nil
	}
	factory, err := armappcontainers.NewClientFactory(c.cfg.SubscriptionID, c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.revisions = factory.NewContainerAppsRevisionsClient()
	return c.revisions, nil
}

func (c *azureClients) registriesClient() (*armcontainerregistry.RegistriesClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.registries != nil {
		return c.registries, nil
	}
	factory, err := armcontainerregistry.NewClientFactory(c.cfg.SubscriptionID, c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.registries = factory.NewRegistriesClient()
	return c.registries, nil
}

func (c *azureClients) runsClient() (*armcontainerregistry.RunsClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs != nil {
		return c.runs, nil
	}
	factory, err := armcontainerregistry.NewClientFactory(c.cfg.SubscriptionID, c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.runs = factory.NewRunsClient()
	return c.runs, nil
}

func (c *azureClients) acrClient() (*azcontainerregistry.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.acr != nil {
		return c.acr, nil
	}
	client, err := azcontainerregistry.NewClient("https://"+c.cfg.acrLoginServer(), c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.acr = client
	return c.acr, nil
}

func (c *azureClients) envsClient() (*armappcontainers.ManagedEnvironmentsClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.envs != nil {
		return c.envs, nil
	}
	factory, err := armappcontainers.NewClientFactory(c.cfg.SubscriptionID, c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.envs = factory.NewManagedEnvironmentsClient()
	return c.envs, nil
}

func (c *azureClients) certsClient() (*armappcontainers.CertificatesClient, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.certs != nil {
		return c.certs, nil
	}
	factory, err := armappcontainers.NewClientFactory(c.cfg.SubscriptionID, c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.certs = factory.NewCertificatesClient()
	return c.certs, nil
}

func (c *azureClients) logsClient() (*azquery.LogsClient, error) {
	if c.cfg.WorkspaceID == "" {
		return nil, errors.New("get_logs needs AZURE_LOG_ANALYTICS_WORKSPACE_ID (the Log Analytics workspace the Container Apps environment writes to)")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logs != nil {
		return c.logs, nil
	}
	client, err := azquery.NewLogsClient(c.cred, nil)
	if err != nil {
		return nil, err
	}
	c.logs = client
	return c.logs, nil
}

// ---------------------------------------------------------------------------
// Validation + the tag rule
//
// TJ's rule: EVERY image — first image or any new image — must always have a
// tag so it can be tracked. Enforced in three places:
//   - build_image_from_repo requires a non-empty, versioned tag.
//   - tag_image validates the new tag and refuses "latest".
//   - swap_image refuses the "latest" tag and, when given a digest only,
//     looks the digest's tags up in ACR and refuses to deploy it untagged.
// A digest is always what actually gets deployed; the tag is what makes it
// trackable. Never deploy an image you cannot name.
// ---------------------------------------------------------------------------

var (
	appNameRe  = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]{0,30}[a-z0-9])?$`)
	repoNameRe = regexp.MustCompile(`^[a-z0-9]+([._/-][a-z0-9]+)*$`)
	tagRe      = regexp.MustCompile(`^[a-z0-9][a-z0-9_.-]{0,127}$`)
	digestRe   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	refRe      = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)
)

func validateAppName(name string) error {
	if !appNameRe.MatchString(name) {
		return fmt.Errorf("invalid app name %q: Container App names must be 1-32 chars, lowercase letters, digits and hyphens, starting and ending with a letter or digit", name)
	}
	return nil
}

func validateRepository(repo string) error {
	if len(repo) > 255 || !repoNameRe.MatchString(repo) {
		return fmt.Errorf("invalid repository name %q: must be lowercase letters, digits, '.', '_' or '/', no leading/trailing separator", repo)
	}
	return nil
}

// validateTag enforces the tag rule for a new tag: non-empty, well-formed,
// and never "latest" on its own — "latest" says nothing about which build
// is running, so it cannot be the only tag an image carries.
func validateTag(tag string) error {
	if tag == "" {
		return errors.New("a tag is required: every image must have a tag so it can be tracked")
	}
	if tag == "latest" {
		return errors.New(`tag "latest" is not allowed on its own: use an explicit versioned tag (e.g. v1.2.3, 20261209-abc1234) so the image can be tracked`)
	}
	if !tagRe.MatchString(tag) {
		return fmt.Errorf("invalid tag %q: tags must be 1-128 chars, lowercase letters, digits, '_', '.' or '-', starting with a letter or digit", tag)
	}
	return nil
}

func validateDigest(digest string) error {
	if !digestRe.MatchString(digest) {
		return fmt.Errorf("invalid digest %q: expected sha256:<64 hex chars>", digest)
	}
	return nil
}

// imageRef is a parsed image reference inside our own ACR.
type imageRef struct {
	Repository string
	Tag        string // set when referenced by tag
	Digest     string // set when referenced by digest (sha256:...)
}

// String returns the registry-qualified reference an agent can copy/paste.
func (r imageRef) String(loginServer string) string {
	if r.Digest != "" {
		return loginServer + "/" + r.Repository + "@" + r.Digest
	}
	return loginServer + "/" + r.Repository + ":" + r.Tag
}

// parseImageRef parses a user-supplied image reference. Accepted forms:
//
//	repo:tag, repo@sha256:..., <acr>.azurecr.io/repo:tag,
//	<acr>.azurecr.io/repo@sha256:...
//
// A bare repo with no tag or digest is rejected — the tag rule. Any other
// registry host is rejected: this server only manages its own ACR.
func parseImageRef(s, loginServer string) (imageRef, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return imageRef{}, errors.New("image is required: give repo:tag or repo@sha256:<digest>")
	}
	rest := s
	if i := strings.Index(rest, "/"); i >= 0 {
		host := rest[:i]
		if strings.Contains(host, ".") || strings.Contains(host, ":") {
			if !strings.EqualFold(host, loginServer) {
				return imageRef{}, fmt.Errorf("image %q is in registry %q, not this server's ACR (%s)", s, host, loginServer)
			}
			rest = rest[i+1:]
		}
	}
	var ref imageRef
	if i := strings.Index(rest, "@"); i >= 0 {
		ref.Repository, ref.Digest = rest[:i], rest[i+1:]
		if err := validateRepository(ref.Repository); err != nil {
			return imageRef{}, err
		}
		if err := validateDigest(ref.Digest); err != nil {
			return imageRef{}, err
		}
		return ref, nil
	}
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		ref.Repository, ref.Tag = rest[:i], rest[i+1:]
		if err := validateRepository(ref.Repository); err != nil {
			return imageRef{}, err
		}
		if err := validateTag(ref.Tag); err != nil {
			return imageRef{}, err
		}
		return ref, nil
	}
	return imageRef{}, fmt.Errorf("image %q has no tag or digest: give repo:tag (e.g. myapp:v1.2.3) or repo@sha256:<digest> — every image must have a tag so it can be tracked", s)
}

// parseStoredImage parses an image string as stored on a Container App
// revision. It is lenient about the registry host (an app could in theory
// reference another registry) and about a missing tag, because its job is
// reporting what is running, not accepting new input.
func parseStoredImage(s string) imageRef {
	rest := strings.TrimSpace(s)
	if i := strings.Index(rest, "/"); i >= 0 {
		host := rest[:i]
		if strings.Contains(host, ".") || strings.Contains(host, ":") {
			rest = rest[i+1:]
		}
	}
	if i := strings.Index(rest, "@"); i >= 0 {
		return imageRef{Repository: rest[:i], Digest: rest[i+1:]}
	}
	if i := strings.LastIndex(rest, ":"); i >= 0 {
		return imageRef{Repository: rest[:i], Tag: rest[i+1:]}
	}
	return imageRef{Repository: rest}
}

// resolveTagToDigest looks a tag up in ACR and returns its manifest digest.
// This is what makes every swap/deploy digest-pinned even when the agent
// asked for the image by tag.
func (c *azureClients) resolveTagToDigest(ctx context.Context, repo, tag string) (string, error) {
	acr, err := c.acrClient()
	if err != nil {
		return "", err
	}
	resp, err := acr.GetTagProperties(ctx, repo, tag, nil)
	if err != nil {
		return "", fmt.Errorf("could not resolve %s:%s in ACR: %w", repo, tag, err)
	}
	if resp.Tag == nil || resp.Tag.Digest == nil || *resp.Tag.Digest == "" {
		return "", fmt.Errorf("ACR returned no digest for %s:%s", repo, tag)
	}
	return *resp.Tag.Digest, nil
}

// tagsForDigest returns every tag in ACR that points at the given digest.
// Used when an agent hands us a digest-only image: if the digest has no tag,
// the tag rule says we must not deploy it untagged. The tag listing already
// carries each tag's digest, so this is one paged list call per repository
// (with a per-tag lookup only as a fallback if a digest is missing).
func (c *azureClients) tagsForDigest(ctx context.Context, repo, digest string) ([]string, error) {
	acr, err := c.acrClient()
	if err != nil {
		return nil, err
	}
	var tags []string
	pager := acr.NewListTagsPager(repo, nil)
	checked := 0
	for pager.More() && checked < 500 {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("could not list tags for %s in ACR: %w", repo, err)
		}
		for _, t := range page.Tags {
			if t == nil || t.Name == nil {
				continue
			}
			checked++
			d := strVal(t.Digest)
			if d == "" {
				props, err := acr.GetTagProperties(ctx, repo, *t.Name, nil)
				if err != nil || props.Tag == nil {
					continue
				}
				d = strVal(props.Tag.Digest)
			}
			if d == digest {
				tags = append(tags, *t.Name)
			}
		}
	}
	return tags, nil
}

// validateRepoURL accepts only public https GitHub URLs with no embedded
// credentials. Private repos are a later step (they need a stored token).
func validateRepoURL(raw string) (owner, repo string, err error) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "github.com" || u.User != nil {
		return "", "", fmt.Errorf("repo URL %q must be a public https://github.com/<owner>/<repo> URL with no credentials in it", raw)
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("repo URL %q must be https://github.com/<owner>/<repo>", raw)
	}
	repo = strings.TrimSuffix(parts[1], ".git")
	if !refRe.MatchString(parts[0]) || !refRe.MatchString(repo) {
		return "", "", fmt.Errorf("repo URL %q has an invalid owner or repo name", raw)
	}
	return parts[0], repo, nil
}

// --- small deref helpers (never leak a nil pointer into output) ----------

func strVal(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func boolVal(p *bool) bool { return p != nil && *p }

func intVal(p *int32) int32 {
	if p == nil {
		return 0
	}
	return *p
}

func floatVal(p *float64) float64 {
	if p == nil {
		return 0
	}
	return *p
}

func timeVal(t *time.Time) string {
	if t == nil {
		return ""
	}
	return t.UTC().Format(time.RFC3339)
}
