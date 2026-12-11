package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm/runtime"
	azruntime "github.com/Azure/azure-sdk-for-go/sdk/azcore/runtime"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/appcontainers/armappcontainers"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// ---------------------------------------------------------------------------
// Custom domains: verification id, bind, status.
//
// Flow (Azure Container Apps, managed certificate):
//   1. get_domain_verification_id(app, domain) — returns the app's
//      verification id plus the exact DNS records to create at your DNS
//      provider: a TXT record at asuid.<domain> carrying the verification
//      id, and a CNAME from the subdomain to the app's generated FQDN
//      (or, for an apex domain, an A record to the environment's static IP).
//   2. Create those DNS records, wait for them to propagate, then
//      bind_custom_domain(app, domain) — Azure checks the DNS records,
//      the tool creates a free managed certificate in the environment,
//      binds it to the hostname (SNI), and returns immediately. The
//      certificate is NOT issued instantly: DigiCert has to validate the
//      domain, which takes minutes.
//   3. get_domain_status(app, domain) — polls the binding and the
//      certificate until it reports "secured" (or "failed"). Call it
//      again later if it says certificate_pending; it is read-only and
//      never mutates anything.
//
// SDK limits (armappcontainers v1.1.0, ARM api-version 2022-03-01 —
// best knowledge, verify live; see "Still to verify" in docs/design.md):
//   - BindingType has only Disabled / SniEnabled. There is no "Auto"
//     binding (that arrived in api-version 2025-07-01), and this SDK has
//     no typed ManagedCertificate client. So the managed certificate is
//     created with a direct ARM REST call, the same pattern
//     build_image_from_repo already uses for ACR scheduleRun: PUT
//     .../managedEnvironments/{env}/managedCertificates/{name} with
//     api-version 2024-03-01. If Azure rejects that call (wrong api
//     version for the subscription/region), bind_custom_domain leaves
//     the hostname bound with TLS disabled and returns the exact CLI
//     fallback (az containerapp hostname bind) instead of failing
//     silently — the domain is never left half-registered without a
//     clear next step.
//   - The verification id is per-app: properties.customDomainVerificationId
//     on the Container App, the same value `az containerapp show
//     --query properties.customDomainVerificationId` returns. It is the
//     TXT value, not a secret — it only proves you can publish DNS for
//     the domain, so it is safe to show to the agent.
//   - DNS verification itself is read through
//     ListCustomHostNameAnalysis (POST .../listCustomHostNameAnalysis),
//     which reports the CNAME/TXT records Azure can see, whether the
//     hostname is already verified, and any conflict on the environment.
//     It is called direct over ARM at api-version 2024-03-01, not
//     through the SDK: the SDK pins 2022-03-01 for it, and on Dec 10,
//     2026 that analysis kept reporting "not verified" for
//     pata.kondulabs.app while the portal's validation passed
//     instantly for the same DNS records. A failed check now also
//     surfaces Azure's failure detail and the records Azure can see,
//     so the error says why instead of just repeating the records.
//     Note the 2024-03-01 response is FLAT (x-ms-client-flatten) —
//     the fields are top-level, not under "properties", so the tool
//     parses them with its own struct and maps them onto the SDK
//     Properties shape; unmarshalling into the SDK type silently
//     yields nil Properties and a false "not verified".
//
// Permissions note: the MCP identity has Contributor on the sandbox
// resource group only (setup.ps1). The Container App lives there, so
// reading it and PATCHing its ingress works. But the managed
// environment — and the managed certificate inside it — live in the
// HOST resource group, so creating a managed certificate or reading
// the environment's static IP needs the identity to also have access
// there (at least Reader on the environment to read it, and permission
// to create managed certificates in it). If those calls come back 403,
// grant the identity a role on the environment (e.g. Contributor on
// the managed environment resource) and retry; the error messages say
// which call was denied.
// ---------------------------------------------------------------------------

const (
	// managedCertAPIVersion is the ARM api-version used for the direct
	// managedCertificates REST calls. 2024-03-01 is the first stable
	// version I believe carries managedCertificates; if live Azure
	// rejects it, the error from Azure is surfaced verbatim and the
	// next version to try is 2025-07-01.
	managedCertAPIVersion = "2024-03-01"

	// hostnameAnalysisAPIVersion is the ARM api-version used for the
	// direct listCustomHostNameAnalysis REST call. The generated SDK
	// pins 2022-03-01 for it, and on Dec 10, 2026 that analysis kept
	// reporting "not verified" for pata.kondulabs.app while the Azure
	// portal's validation passed instantly for the same DNS records —
	// so the analysis goes direct at a current version instead. If
	// live Azure rejects 2024-03-01, the error is surfaced verbatim
	// and the next version to try is 2025-07-01.
	hostnameAnalysisAPIVersion = "2024-03-01"
)

// --- domain validation -------------------------------------------------------

var domainRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// validateDomainName lowercases the domain and rejects wildcards, bare
// hostnames and malformed names. It returns true when the domain is an
// apex domain (exactly two labels, e.g. example.com). That is a
// heuristic — it cannot know the real DNS zone (app.example.co.uk is a
// subdomain, but looks like three labels either way) — so the caller
// always reports both the FQDN form of every record and, for
// subdomains, the relative host form, and the agent should treat the
// apex/subdomain label as guidance, not gospel.
func validateDomainName(domain string) (normalized string, isApex bool, err error) {
	normalized = strings.ToLower(strings.TrimSpace(strings.TrimSuffix(domain, ".")))
	if normalized == "" {
		return "", false, fmt.Errorf("domain is required: give a fully qualified domain name, e.g. app.example.com")
	}
	if strings.Contains(normalized, "*") {
		return "", false, fmt.Errorf("domain %q is a wildcard: bind one concrete hostname at a time (e.g. app.example.com)", domain)
	}
	if len(normalized) > 253 || !domainRe.MatchString(normalized) {
		return "", false, fmt.Errorf("invalid domain %q: use a fully qualified domain name, lowercase letters, digits, hyphens and dots only", domain)
	}
	labels := strings.Split(normalized, ".")
	return normalized, len(labels) == 2, nil
}

// --- DNS records -------------------------------------------------------------

type DNSRecord struct {
	Type         string `json:"type"`
	Host         string `json:"host"`
	HostRelative string `json:"host_relative,omitempty"`
	Name         string `json:"name"`
	Value        string `json:"value"`
	Purpose      string `json:"purpose"`
}

// dnsRecordsFor builds the exact DNS records for a domain. For a
// subdomain the CNAME must point DIRECTLY at the app's generated FQDN —
// a proxy in front (Cloudflare's orange-cloud proxy, Front Door, Traffic
// Manager) or an intermediate CNAME blocks managed-certificate issuance and
// renewal. A Cloudflare record set to "DNS only" (grey cloud) is fine.
func dnsRecordsFor(domain, verificationID, appFQDN, staticIP string, isApex bool) []DNSRecord {
	zone := domain
	if parts := strings.Split(domain, "."); len(parts) > 2 {
		zone = strings.Join(parts[len(parts)-2:], ".")
	}
	sub := strings.TrimSuffix(domain, "."+zone)
	var records []DNSRecord
	if isApex {
		records = append(records, DNSRecord{
			Type: "A", Host: domain, HostRelative: "@", Name: domain, Value: staticIP,
			Purpose: "Apex domain: points the domain at the Container Apps environment's static IP. If the value is empty, the environment's static IP could not be read — get it with `az containerapp env show` and fill it in.",
		})
		records = append(records, DNSRecord{
			Type: "TXT", Host: "asuid." + domain, HostRelative: "asuid", Name: "asuid." + domain, Value: verificationID,
			Purpose: "Proves you own the domain: a TXT record carrying the domain verification code.",
		})
		return records
	}
	records = append(records, DNSRecord{
		Type: "CNAME", Host: domain, HostRelative: sub, Name: domain, Value: appFQDN,
		Purpose: "Points the subdomain directly at the Container App's generated domain name. Any DNS provider works, including Cloudflare, but the record must not be proxied: in Cloudflare set it to \"DNS only\" (grey cloud), not \"Proxied\" (orange cloud). Do not chain it through another CNAME or a proxy (Front Door, Traffic Manager), or managed-certificate issuance and renewal will fail.",
	})
	records = append(records, DNSRecord{
		Type: "TXT", Host: "asuid." + domain, HostRelative: "asuid." + sub, Name: "asuid." + domain, Value: verificationID,
		Purpose: "Proves you own the domain: a TXT record carrying the domain verification code.",
	})
	return records
}

// --- environment / certificate resource-id parsing ---------------------------

// parseEnvironmentID splits a ManagedEnvironment resource id into its
// resource group and environment name:
// /subscriptions/<sub>/resourceGroups/<rg>/providers/Microsoft.App/
// managedEnvironments/<env>
func parseEnvironmentID(id string) (resourceGroup, envName string, err error) {
	parts := strings.Split(strings.Trim(id, "/"), "/")
	for i, p := range parts {
		if strings.EqualFold(p, "resourceGroups") && i+1 < len(parts) {
			resourceGroup = parts[i+1]
		}
		if strings.EqualFold(p, "managedEnvironments") && i+1 < len(parts) {
			envName = parts[i+1]
		}
	}
	if resourceGroup == "" || envName == "" {
		return "", "", fmt.Errorf("could not parse managed environment id %q (expected .../resourceGroups/<rg>/providers/Microsoft.App/managedEnvironments/<env>)", id)
	}
	return resourceGroup, envName, nil
}

// parseCertificateID splits an environment certificate resource id. kind
// is "managed" for .../managedCertificates/<name> and "byo" for
// .../certificates/<name>. It also returns the environment's resource
// group and name, which are needed to read a BYO certificate.
func parseCertificateID(id string) (kind, envRG, envName, certName string, err error) {
	parts := strings.Split(strings.Trim(id, "/"), "/")
	for i, p := range parts {
		if strings.EqualFold(p, "resourceGroups") && i+1 < len(parts) {
			envRG = parts[i+1]
		}
		if strings.EqualFold(p, "managedEnvironments") && i+1 < len(parts) {
			envName = parts[i+1]
		}
		if strings.EqualFold(p, "managedCertificates") && i+1 < len(parts) {
			kind, certName = "managed", parts[i+1]
		}
		if strings.EqualFold(p, "certificates") && i+1 < len(parts) {
			kind, certName = "byo", parts[i+1]
		}
	}
	if kind == "" || envRG == "" || envName == "" || certName == "" {
		return "", "", "", "", fmt.Errorf("certificate id %q is not an environment certificate id (expected .../managedEnvironments/<env>/managedCertificates/<name> or .../certificates/<name>)", id)
	}
	return kind, envRG, envName, certName, nil
}

// managedCertNameForDomain derives the managed-certificate resource name
// for a domain, e.g. app.example.com -> app-example-com. The same name
// is used by bind and by status, so a re-bind finds the cert it created.
func managedCertNameForDomain(domain string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(domain) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	name := strings.Trim(b.String(), "-")
	if len(name) > 64 {
		name = name[:64]
	}
	if name == "" {
		name = "cert"
	}
	return name
}

// --- shared reads ------------------------------------------------------------

// appForDomain loads an app and returns it plus its FQDN, whether its
// ingress is external, and its verification id.
type appDomainInfo struct {
	app            armappcontainers.ContainerApp
	fqdn           string
	external       bool
	verificationID string
	envID          string
}

func loadAppForDomain(ctx context.Context, clients *azureClients, app string) (*appDomainInfo, error) {
	appsClient, err := clients.appsClient()
	if err != nil {
		return nil, err
	}
	resp, err := appsClient.Get(ctx, clients.cfg.SandboxRG, app, nil)
	if err != nil {
		return nil, fmt.Errorf("could not get app %q in %s: %w", app, clients.cfg.SandboxRG, err)
	}
	info := &appDomainInfo{app: resp.ContainerApp}
	if resp.Properties != nil {
		info.verificationID = strVal(resp.Properties.CustomDomainVerificationID)
		info.envID = strVal(resp.Properties.ManagedEnvironmentID)
		if resp.Properties.Configuration != nil && resp.Properties.Configuration.Ingress != nil {
			info.fqdn = strVal(resp.Properties.Configuration.Ingress.Fqdn)
			info.external = boolVal(resp.Properties.Configuration.Ingress.External)
		}
	}
	return info, nil
}

// environmentStaticIP reads the environment's static IP (apex A record
// target). Best effort: the environment lives in the host RG, which the
// MCP identity may not be able to read — the caller reports the failure
// instead of failing the whole tool.
func (c *azureClients) environmentStaticIP(ctx context.Context, envID string) (staticIP, location string, err error) {
	envRG, envName, err := parseEnvironmentID(envID)
	if err != nil {
		return "", "", err
	}
	envsClient, err := c.envsClient()
	if err != nil {
		return "", "", err
	}
	resp, err := envsClient.Get(ctx, envRG, envName, nil)
	if err != nil {
		return "", "", fmt.Errorf("could not read Container Apps environment %q in %s (the MCP identity may not have access to the host resource group): %w", envName, envRG, err)
	}
	if resp.Properties != nil {
		staticIP = strVal(resp.Properties.StaticIP)
	}
	return staticIP, strVal(resp.Location), nil
}

// hostnameAnalysisResult is the wire shape of listCustomHostNameAnalysis
// at api-version 2024-03-01. Unlike the SDK's 2022-03-01 type, the
// 2024-03-01 result is FLAT (x-ms-client-flatten in the swagger): the
// fields sit at the top level, not under a "properties" object, and
// the failure info is a flat {code, message} object, not wrapped in
// "error". Unmarshalling the 2024-03-01 response into the SDK type
// silently yields nil Properties — which the tool then reads as "not
// verified" with no detail at all. That is exactly what happened on
// Dec 10, 2026 for pata.kondulabs.app: the first direct-ARM fix
// (6a1d3ea) changed the api-version but kept the SDK type, so the
// bind still failed with the same bare error and the verification
// tool showed no test result or records. Parse flat, then map onto
// the SDK Properties shape so the callers stay unchanged.
type hostnameAnalysisResult struct {
	HostName                            string `json:"hostName"`
	IsHostnameAlreadyVerified           bool   `json:"isHostnameAlreadyVerified"`
	CustomDomainVerificationTest        string `json:"customDomainVerificationTest"`
	CustomDomainVerificationFailureInfo *struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"customDomainVerificationFailureInfo"`
	HasConflictOnManagedEnvironment   bool     `json:"hasConflictOnManagedEnvironment"`
	ConflictingContainerAppResourceID string   `json:"conflictingContainerAppResourceId"`
	CNameRecords                      []string `json:"cNameRecords"`
	TxtRecords                        []string `json:"txtRecords"`
	ARecords                          []string `json:"aRecords"`
	AlternateCNameRecords             []string `json:"alternateCNameRecords"`
	AlternateTxtRecords               []string `json:"alternateTxtRecords"`
}

// analyzeHostname runs ListCustomHostNameAnalysis for a domain via a
// direct ARM call — NOT the generated SDK. The SDK (armappcontainers
// v1.1.0) pins api-version 2022-03-01 for this call, and on Dec 10,
// 2026 that analysis kept reporting "not verified" for
// pata.kondulabs.app while the Azure portal's own validation passed
// instantly for the same DNS records. The direct call uses a current
// api-version so the tool sees the same verdict the portal does.
// Best effort: a failure is returned as an error for the caller to
// record, never as a reason to fail a read-only tool outright.
func (c *azureClients) analyzeHostname(ctx context.Context, app, domain string) (*armappcontainers.CustomHostnameAnalysisResultProperties, error) {
	endpoint := fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.App/containerApps/%s/listCustomHostNameAnalysis?api-version=%s&customHostname=%s",
		c.cfg.SubscriptionID, c.cfg.SandboxRG, app, hostnameAnalysisAPIVersion, url.QueryEscape(domain))
	status, raw, err := c.armDo(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("hostname analysis for %q failed: %w", domain, err)
	}
	if status < 200 || status >= 300 {
		return nil, armError(status, raw, fmt.Sprintf("hostname analysis for %q", domain))
	}
	var flat hostnameAnalysisResult
	if err := json.Unmarshal(raw, &flat); err != nil {
		return nil, fmt.Errorf("hostname analysis for %q returned an unreadable response: %w", domain, err)
	}
	return mapHostnameAnalysis(flat), nil
}

// mapHostnameAnalysis maps the flat 2024-03-01 analysis response onto
// the SDK Properties shape the callers already use.
func mapHostnameAnalysis(flat hostnameAnalysisResult) *armappcontainers.CustomHostnameAnalysisResultProperties {
	props := &armappcontainers.CustomHostnameAnalysisResultProperties{
		HostName:                          to.Ptr(flat.HostName),
		IsHostnameAlreadyVerified:         to.Ptr(flat.IsHostnameAlreadyVerified),
		HasConflictOnManagedEnvironment:   to.Ptr(flat.HasConflictOnManagedEnvironment),
		ConflictingContainerAppResourceID: to.Ptr(flat.ConflictingContainerAppResourceID),
		CNameRecords:                      strPtrSlice(flat.CNameRecords),
		TxtRecords:                        strPtrSlice(flat.TxtRecords),
		ARecords:                          strPtrSlice(flat.ARecords),
		AlternateCNameRecords:             strPtrSlice(flat.AlternateCNameRecords),
		AlternateTxtRecords:               strPtrSlice(flat.AlternateTxtRecords),
	}
	if flat.CustomDomainVerificationTest != "" {
		props.CustomDomainVerificationTest = to.Ptr(armappcontainers.DNSVerificationTestResult(flat.CustomDomainVerificationTest))
	}
	if fi := flat.CustomDomainVerificationFailureInfo; fi != nil && (fi.Code != "" || fi.Message != "") {
		props.CustomDomainVerificationFailureInfo = &armappcontainers.DefaultErrorResponse{
			Error: &armappcontainers.DefaultErrorResponseError{
				Code:    to.Ptr(fi.Code),
				Message: to.Ptr(fi.Message),
			},
		}
	}
	return props
}

// analysisDetail renders what Azure's hostname analysis actually saw —
// the verification test result, Azure's failure reason, and the records
// visible to it — so a "not verified" error says why instead of just
// repeating the records to create.
func analysisDetail(props *armappcontainers.CustomHostnameAnalysisResultProperties) string {
	if props == nil {
		return ""
	}
	var parts []string
	if props.CustomDomainVerificationTest != nil {
		parts = append(parts, fmt.Sprintf("Azure verification test: %s", string(*props.CustomDomainVerificationTest)))
	}
	if props.CustomDomainVerificationFailureInfo != nil && props.CustomDomainVerificationFailureInfo.Error != nil {
		e := props.CustomDomainVerificationFailureInfo.Error
		if strVal(e.Message) != "" {
			parts = append(parts, fmt.Sprintf("Azure failure detail: %s (%s)", strVal(e.Message), strVal(e.Code)))
		} else if strVal(e.Code) != "" {
			parts = append(parts, fmt.Sprintf("Azure failure detail: %s", strVal(e.Code)))
		}
	}
	if len(props.CNameRecords) > 0 {
		parts = append(parts, fmt.Sprintf("CNAME records Azure sees: %s", strings.Join(strSlice(props.CNameRecords), ", ")))
	}
	if len(props.TxtRecords) > 0 {
		parts = append(parts, fmt.Sprintf("TXT records Azure sees: %s", strings.Join(strSlice(props.TxtRecords), ", ")))
	}
	if len(props.ARecords) > 0 {
		parts = append(parts, fmt.Sprintf("A records Azure sees: %s", strings.Join(strSlice(props.ARecords), ", ")))
	}
	return strings.Join(parts, "\n")
}

func strSlice(in []*string) []string {
	out := []string{}
	for _, s := range in {
		if s != nil {
			out = append(out, *s)
		}
	}
	return out
}

// strPtrSlice is the reverse of strSlice: plain strings to []*string,
// for mapping the flat analysis response onto the SDK Properties shape.
func strPtrSlice(in []string) []*string {
	out := []*string{}
	for _, s := range in {
		s := s
		out = append(out, &s)
	}
	return out
}

// --- get_domain_verification_id ----------------------------------------------

type GetDomainVerificationIn struct {
	App    string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
	Domain string `json:"domain" jsonschema:"Subdomain to map, e.g. app.example.com (apex domains like example.com also work, with an A record instead of a CNAME)"`
}

type GetDomainVerificationOut struct {
	App                 string      `json:"app"`
	Domain              string      `json:"domain"`
	DomainType          string      `json:"domain_type"`
	VerificationID      string      `json:"verification_id"`
	AppFQDN             string      `json:"app_fqdn"`
	AppURL              string      `json:"app_url"`
	ExternalIngress     bool        `json:"external_ingress"`
	EnvironmentStaticIP string      `json:"environment_static_ip,omitempty"`
	EnvironmentReadErr  string      `json:"environment_read_error,omitempty"`
	DNSRecords          []DNSRecord `json:"dns_records"`
	DNSAlreadyVerified  bool        `json:"dns_already_verified"`
	DNSVerificationTest string      `json:"dns_verification_test,omitempty"`
	CNameRecordsSeen    []string    `json:"cname_records_seen,omitempty"`
	TxtRecordsSeen      []string    `json:"txt_records_seen,omitempty"`
	HasConflict         bool        `json:"has_conflict_on_environment"`
	NextStep            string      `json:"next_step"`
}

func getDomainVerificationID(ctx context.Context, req *mcp.CallToolRequest, in GetDomainVerificationIn) (*mcp.CallToolResult, GetDomainVerificationOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, GetDomainVerificationOut{}, err
	}
	domain, isApex, err := validateDomainName(in.Domain)
	if err != nil {
		return nil, GetDomainVerificationOut{}, err
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, GetDomainVerificationOut{}, err
	}
	info, err := loadAppForDomain(ctx, clients, in.App)
	if err != nil {
		return nil, GetDomainVerificationOut{}, err
	}
	if info.verificationID == "" {
		return nil, GetDomainVerificationOut{}, fmt.Errorf("Azure returned no custom domain verification id for app %q: the app may predate verification ids, or the API version in use does not expose it — check the app in the Azure portal under Custom domains", in.App)
	}
	domainType := "subdomain"
	if isApex {
		domainType = "apex"
	}
	out := GetDomainVerificationOut{
		App: in.App, Domain: domain, DomainType: domainType,
		VerificationID: info.verificationID, AppFQDN: info.fqdn, ExternalIngress: info.external,
		DNSRecords: []DNSRecord{},
	}
	if info.fqdn != "" {
		out.AppURL = "https://" + info.fqdn
	}
	if info.envID != "" {
		if ip, _, err := clients.environmentStaticIP(ctx, info.envID); err != nil {
			out.EnvironmentReadErr = err.Error()
		} else {
			out.EnvironmentStaticIP = ip
		}
	}
	out.DNSRecords = dnsRecordsFor(domain, info.verificationID, info.fqdn, out.EnvironmentStaticIP, isApex)
	// Best effort: has the DNS already been created? A failure here must
	// not fail the tool — the records above are the point of the call.
	if props, err := clients.analyzeHostname(ctx, in.App, domain); err == nil && props != nil {
		out.DNSAlreadyVerified = boolVal(props.IsHostnameAlreadyVerified)
		if props.CustomDomainVerificationTest != nil {
			out.DNSVerificationTest = string(*props.CustomDomainVerificationTest)
		}
		out.CNameRecordsSeen = strSlice(props.CNameRecords)
		out.TxtRecordsSeen = strSlice(props.TxtRecords)
		out.HasConflict = boolVal(props.HasConflictOnManagedEnvironment)
	}
	if !info.external {
		out.NextStep = "Ingress is not external on this app, so a custom domain cannot serve traffic yet — enable external HTTP ingress first, then create the DNS records above, then call bind_custom_domain."
	} else if out.DNSAlreadyVerified {
		out.NextStep = "DNS is already verified for this domain — call bind_custom_domain with app " + in.App + " and domain " + domain + " now."
	} else {
		out.NextStep = "Create the DNS records above at your DNS provider, wait for them to propagate, then call bind_custom_domain with app " + in.App + " and domain " + domain + "."
	}
	return nil, out, nil
}

// --- managed certificates (direct ARM, no typed SDK client) ------------------

// managedCertificateARM is the wire shape of a managedCertificates
// resource, for both the PUT that creates it and the GET that polls it.
type managedCertificateARM struct {
	ID         string `json:"id,omitempty"`
	Name       string `json:"name,omitempty"`
	Location   string `json:"location,omitempty"`
	Properties *struct {
		SubjectName             string `json:"subjectName,omitempty"`
		DomainControlValidation string `json:"domainControlValidation,omitempty"`
		ProvisioningState       string `json:"provisioningState,omitempty"`
	} `json:"properties,omitempty"`
}

func (m *managedCertificateARM) provisioningState() string {
	if m == nil || m.Properties == nil {
		return ""
	}
	return m.Properties.ProvisioningState
}

// armManagedCertURL is the direct-ARM URL for a managed certificate.
func (c *azureClients) armManagedCertURL(envRG, envName, certName string) string {
	return fmt.Sprintf("https://management.azure.com/subscriptions/%s/resourceGroups/%s/providers/Microsoft.App/managedEnvironments/%s/managedCertificates/%s?api-version=%s",
		c.cfg.SubscriptionID, envRG, envName, certName, managedCertAPIVersion)
}

// armDo performs one authenticated ARM request and returns the HTTP
// status and body. It is the same direct-pipeline pattern scheduleRun
// uses in tools_images.go.
func (c *azureClients) armDo(ctx context.Context, method, url string, body any) (int, []byte, error) {
	pl, err := runtime.NewPipeline("azsandbox-mcp", version, c.cred, azruntime.PipelineOptions{}, nil)
	if err != nil {
		return 0, nil, err
	}
	httpReq, err := azruntime.NewRequest(ctx, method, url)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		if err := azruntime.MarshalAsJSON(httpReq, body); err != nil {
			return 0, nil, err
		}
	}
	resp, err := pl.Do(httpReq)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	var raw []byte
	if resp.Body != nil {
		// Read the body fully: on error it carries Azure's message.
		buf := make([]byte, 0, 4096)
		chunk := make([]byte, 4096)
		for {
			n, rerr := resp.Body.Read(chunk)
			buf = append(buf, chunk[:n]...)
			if rerr != nil {
				break
			}
		}
		raw = buf
	}
	return resp.StatusCode, raw, nil
}

func armError(status int, raw []byte, what string) error {
	var body struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &body)
	if body.Error.Message != "" {
		return fmt.Errorf("%s returned HTTP %d: %s %s", what, status, body.Error.Code, body.Error.Message)
	}
	return fmt.Errorf("%s returned HTTP %d: %s", what, status, strings.TrimSpace(string(raw)))
}

// createManagedCertificate PUTs (creates or returns the existing)
// managed certificate for a domain. The call returns as soon as the
// resource exists — the certificate itself is issued asynchronously,
// so the provisioning state is usually still in progress.
func (c *azureClients) createManagedCertificate(ctx context.Context, envRG, envName, location, domain, validationMethod string) (*managedCertificateARM, error) {
	certName := managedCertNameForDomain(domain)
	body := map[string]any{
		"location": location,
		"properties": map[string]any{
			"subjectName":             domain,
			"domainControlValidation": validationMethod,
		},
	}
	status, raw, err := c.armDo(ctx, http.MethodPut, c.armManagedCertURL(envRG, envName, certName), body)
	if err != nil {
		return nil, fmt.Errorf("could not create managed certificate %q: %w", certName, err)
	}
	if status != http.StatusOK && status != http.StatusCreated {
		return nil, armError(status, raw, "creating managed certificate "+certName)
	}
	var cert managedCertificateARM
	if err := json.Unmarshal(raw, &cert); err != nil {
		return nil, fmt.Errorf("could not parse managed certificate response: %w", err)
	}
	if cert.ID == "" {
		return nil, fmt.Errorf("managed certificate %q was created but Azure returned no resource id", certName)
	}
	return &cert, nil
}

// getManagedCertificate GETs a managed certificate by name. A 404 means
// no such certificate exists yet (nil, nil).
func (c *azureClients) getManagedCertificate(ctx context.Context, envRG, envName, certName string) (*managedCertificateARM, error) {
	status, raw, err := c.armDo(ctx, http.MethodGet, c.armManagedCertURL(envRG, envName, certName), nil)
	if err != nil {
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, nil
	}
	if status != http.StatusOK {
		return nil, armError(status, raw, "reading managed certificate "+certName)
	}
	var cert managedCertificateARM
	if err := json.Unmarshal(raw, &cert); err != nil {
		return nil, fmt.Errorf("could not parse managed certificate response: %w", err)
	}
	return &cert, nil
}

// waitManagedCertificate polls a managed certificate until its
// provisioning state is Succeeded or Failed, or the timeout expires.
// It returns the last state seen and whether it timed out.
func (c *azureClients) waitManagedCertificate(ctx context.Context, envRG, envName, certName string, timeout time.Duration) (state string, timedOut bool, err error) {
	deadline := time.Now().Add(timeout)
	for {
		cert, err := c.getManagedCertificate(ctx, envRG, envName, certName)
		if err != nil {
			return "", false, err
		}
		if cert != nil {
			state = cert.provisioningState()
			switch state {
			case "Succeeded", "Failed", "Canceled":
				return state, false, nil
			}
		}
		if time.Now().After(deadline) {
			return state, true, nil
		}
		select {
		case <-ctx.Done():
			return state, false, ctx.Err()
		case <-time.After(15 * time.Second):
		}
	}
}

// --- patching the app's custom domains ---------------------------------------

// patchCustomDomain adds or replaces one custom-domain entry on an app
// and waits for the PATCH to finish. It preserves every other domain
// already bound to the app. Like ensureRevisionTraffic, it sends a
// minimal envelope: Container Apps Update is a PATCH, so fields it does
// not mention are preserved.
func (c *azureClients) patchCustomDomain(ctx context.Context, app, domain string, bindingType armappcontainers.BindingType, certificateID string) error {
	// Direct ARM at containerAppsAPIVersion, not the SDK (which pins
	// 2022-03-01): read the app's FULL ingress object, change only its
	// customDomains, and PATCH the whole ingress back. Sending the complete
	// ingress keeps fields the old SDK cannot see (tcp transport,
	// exposedPort, additional ports, IP rules) exactly as they are.
	appURL := c.armAppURL(app)
	status, raw, err := c.armDo(ctx, http.MethodGet, appURL, nil)
	if err != nil {
		return fmt.Errorf("could not get app %q in %s: %w", app, c.cfg.SandboxRG, err)
	}
	if status != http.StatusOK {
		return armError(status, raw, "reading app "+app)
	}
	var current struct {
		Properties struct {
			Configuration struct {
				Ingress map[string]any `json:"ingress"`
			} `json:"configuration"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(raw, &current); err != nil {
		return fmt.Errorf("could not parse app %q: %w", app, err)
	}
	ingress := current.Properties.Configuration.Ingress
	if ingress == nil {
		return fmt.Errorf("app %q has no ingress, so a custom domain cannot be bound: enable ingress first", app)
	}
	delete(ingress, "fqdn") // read-only

	entry := customDomainEntry(domain, bindingType, certificateID)
	var domains []any
	found := false
	if existing, ok := ingress["customDomains"].([]any); ok {
		for _, d := range existing {
			if m, ok := d.(map[string]any); ok {
				if name, _ := m["name"].(string); strings.EqualFold(name, domain) {
					if !found {
						domains = append(domains, entry)
						found = true
					}
					continue
				}
			}
			domains = append(domains, d)
		}
	}
	if !found {
		domains = append(domains, entry)
	}
	ingress["customDomains"] = domains

	body := map[string]any{"properties": map[string]any{"configuration": map[string]any{"ingress": ingress}}}
	status, raw, err = c.armDo(ctx, http.MethodPatch, appURL, body)
	if err != nil {
		return fmt.Errorf("could not start custom-domain update for app %q: %w", app, err)
	}
	if status != http.StatusOK && status != http.StatusAccepted && status != http.StatusCreated {
		return armError(status, raw, fmt.Sprintf("binding %q to app %q", domain, app))
	}
	// A Disabled entry carries no certificateId (see customDomainEntry),
	// so wait for the entry without one — waiting for a certificate on
	// a Disabled binding would time out.
	waitCertID := certificateID
	if bindingType == armappcontainers.BindingTypeDisabled {
		waitCertID = ""
	}
	return c.waitCustomDomainApplied(ctx, app, domain, string(bindingType), waitCertID, 5*time.Minute)
}

// customDomainEntry builds one custom-domain entry for the ingress
// customDomains list. Azure rejects a certificateId on a Disabled
// binding ("CertificateId is not allowed when binding is disabled"),
// so the id is only sent with SNI — a Disabled entry never carries
// one, even while its managed certificate is still issuing.
func customDomainEntry(domain string, bindingType armappcontainers.BindingType, certificateID string) map[string]any {
	entry := map[string]any{"name": domain, "bindingType": string(bindingType)}
	if certificateID != "" && bindingType != armappcontainers.BindingTypeDisabled {
		entry["certificateId"] = certificateID
	}
	return entry
}

// waitCustomDomainApplied polls the app (direct ARM) until the PATCH has
// landed: provisioning Succeeded AND the domain shows the requested binding
// and certificate. Checking the entry, not just the state, avoids returning
// early on the app's previous "Succeeded" before the update starts.
func (c *azureClients) waitCustomDomainApplied(ctx context.Context, app, domain, bindingType, certificateID string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	last := ""
	for {
		status, raw, err := c.armDo(ctx, http.MethodGet, c.armAppURL(app), nil)
		if err == nil && status == http.StatusOK {
			var a struct {
				Properties struct {
					ProvisioningState string `json:"provisioningState"`
					Configuration     struct {
						Ingress struct {
							CustomDomains []struct {
								Name          string `json:"name"`
								BindingType   string `json:"bindingType"`
								CertificateID string `json:"certificateId"`
							} `json:"customDomains"`
						} `json:"ingress"`
					} `json:"configuration"`
				} `json:"properties"`
			}
			if json.Unmarshal(raw, &a) == nil {
				state := a.Properties.ProvisioningState
				last = state
				if strings.EqualFold(state, "Failed") || strings.EqualFold(state, "Canceled") {
					return fmt.Errorf("custom-domain update for app %q ended in state %s", app, state)
				}
				if strings.EqualFold(state, "Succeeded") {
					for _, d := range a.Properties.Configuration.Ingress.CustomDomains {
						if strings.EqualFold(d.Name, domain) && strings.EqualFold(d.BindingType, bindingType) &&
							(certificateID == "" || strings.EqualFold(d.CertificateID, certificateID)) {
							return nil
						}
					}
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("custom-domain update for app %q did not complete within %s (last state %q): check get_domain_status", app, timeout, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
		}
	}
}

// findCustomDomain returns the app's current entry for a domain, or nil.
func findCustomDomain(app *armappcontainers.ContainerApp, domain string) *armappcontainers.CustomDomain {
	if app.Properties == nil || app.Properties.Configuration == nil || app.Properties.Configuration.Ingress == nil {
		return nil
	}
	for _, d := range app.Properties.Configuration.Ingress.CustomDomains {
		if d != nil && d.Name != nil && strings.EqualFold(*d.Name, domain) {
			return d
		}
	}
	return nil
}

// --- bind_custom_domain --------------------------------------------------------
// Binds a subdomain to a Container App. DNS must already be created
// (get_domain_verification_id tells you what) — Azure verifies it before
// the bind, and the tool fails fast with the exact records if it has
// not propagated yet. The tool is idempotent: calling it again for a
// domain that is already bound re-applies the binding, which is also how
// a pending managed certificate gets attached once it is issued.

type BindCustomDomainIn struct {
	App              string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
	Domain           string `json:"domain" jsonschema:"Subdomain to bind, e.g. app.example.com"`
	CertificateMode  string `json:"certificate_mode,omitempty" jsonschema:"managed (default): create a free Azure-managed certificate for the domain. byo: use an existing environment certificate given in certificate_id. none: bind the hostname with TLS disabled (resolves, but no certificate)."`
	CertificateID    string `json:"certificate_id,omitempty" jsonschema:"For certificate_mode byo: full ARM resource id of an existing certificate in the Container Apps environment."`
	ValidationMethod string `json:"validation_method,omitempty" jsonschema:"CNAME (default for subdomains) or HTTP (for apex domains). Defaults from the domain type when omitted."`
	WaitSeconds      int    `json:"wait_seconds,omitempty" jsonschema:"How long to wait for a managed certificate to finish issuing, 0-300 seconds. Default 0: bind now and return immediately — the certificate issues in the background, so poll get_domain_status afterwards."`
}

type BindCustomDomainOut struct {
	App               string `json:"app"`
	Domain            string `json:"domain"`
	URL               string `json:"url"`
	BindingType       string `json:"binding_type"`
	CertificateID     string `json:"certificate_id,omitempty"`
	CertificateName   string `json:"certificate_name,omitempty"`
	CertificateStatus string `json:"certificate_status,omitempty"`
	DNSVerified       bool   `json:"dns_verified"`
	Status            string `json:"status"`
	PollWith          string `json:"poll_with"`
	NextStep          string `json:"next_step"`
}

func bindCustomDomain(ctx context.Context, req *mcp.CallToolRequest, in BindCustomDomainIn) (*mcp.CallToolResult, BindCustomDomainOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, BindCustomDomainOut{}, err
	}
	domain, isApex, err := validateDomainName(in.Domain)
	if err != nil {
		return nil, BindCustomDomainOut{}, err
	}
	mode := strings.ToLower(strings.TrimSpace(in.CertificateMode))
	if mode == "" {
		mode = "managed"
	}
	if mode != "managed" && mode != "byo" && mode != "none" {
		return nil, BindCustomDomainOut{}, fmt.Errorf("certificate_mode %q is not supported: use managed, byo or none", in.CertificateMode)
	}
	validation := strings.ToUpper(strings.TrimSpace(in.ValidationMethod))
	if validation == "" {
		if isApex {
			validation = "HTTP"
		} else {
			validation = "CNAME"
		}
	}
	if validation != "CNAME" && validation != "HTTP" {
		return nil, BindCustomDomainOut{}, fmt.Errorf("validation_method %q is not supported: use CNAME (subdomains) or HTTP (apex domains)", in.ValidationMethod)
	}
	if in.WaitSeconds < 0 || in.WaitSeconds > 300 {
		return nil, BindCustomDomainOut{}, fmt.Errorf("wait_seconds must be between 0 and 300, got %d", in.WaitSeconds)
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, BindCustomDomainOut{}, err
	}
	info, err := loadAppForDomain(ctx, clients, in.App)
	if err != nil {
		return nil, BindCustomDomainOut{}, err
	}
	if !info.external {
		return nil, BindCustomDomainOut{}, fmt.Errorf("app %q does not have external HTTP ingress enabled: enable external ingress first, then bind the domain", in.App)
	}
	out := BindCustomDomainOut{App: in.App, Domain: domain, URL: "https://" + domain}
	out.PollWith = "get_domain_status with app " + in.App + " and domain " + domain

	alreadyBound := findCustomDomain(&info.app, domain) != nil
	// DNS check first (unless the domain is already bound — then Azure
	// has verified it before, and a transient DNS failure must not
	// unbind a working domain).
	if !alreadyBound {
		props, err := clients.analyzeHostname(ctx, in.App, domain)
		if err != nil {
			return nil, out, fmt.Errorf("could not check DNS for %q: %w — create the records from get_domain_verification_id first, then retry", domain, err)
		}
		if props != nil {
			out.DNSVerified = boolVal(props.IsHostnameAlreadyVerified)
			if props.CustomDomainVerificationTest != nil && string(*props.CustomDomainVerificationTest) == string(armappcontainers.DNSVerificationTestResultPassed) {
				out.DNSVerified = true
			}
		}
		if !out.DNSVerified {
			records := dnsRecordsFor(domain, info.verificationID, info.fqdn, "", isApex)
			var lines []string
			for _, r := range records {
				lines = append(lines, fmt.Sprintf("%s %s -> %s", r.Type, r.Host, r.Value))
			}
			msg := fmt.Sprintf("DNS for %q is not verified yet: Azure cannot see the records it needs. Create these DNS records and wait for propagation, then call bind_custom_domain again:\n%s", domain, strings.Join(lines, "\n"))
			if detail := analysisDetail(props); detail != "" {
				msg += "\n" + detail
			}
			return nil, out, fmt.Errorf("%s", msg)
		}
	} else {
		out.DNSVerified = true
	}

	// Resolve the certificate, then bind.
	var certID, certName, certStatus string
	binding := armappcontainers.BindingTypeDisabled
	switch mode {
	case "none":
		// No certificate: Disabled binding, domain resolves, no TLS.
	case "byo":
		if strings.TrimSpace(in.CertificateID) == "" {
			return nil, out, fmt.Errorf("certificate_mode byo needs certificate_id: the full ARM resource id of an existing certificate in the Container Apps environment")
		}
		kind, envRG, envName, name, err := parseCertificateID(in.CertificateID)
		if err != nil {
			return nil, out, err
		}
		if kind != "byo" {
			return nil, out, fmt.Errorf("certificate_id %q is a managed certificate, not a bring-your-own certificate: use certificate_mode managed for it, or pass a .../certificates/<name> id", in.CertificateID)
		}
		certsClient, err := clients.certsClient()
		if err != nil {
			return nil, out, err
		}
		certResp, err := certsClient.Get(ctx, envRG, envName, name, nil)
		if err != nil {
			return nil, out, fmt.Errorf("could not read bring-your-own certificate %q in environment %q: %w", name, envName, err)
		}
		certID, certName = in.CertificateID, name
		if certResp.Properties != nil && certResp.Properties.ProvisioningState != nil {
			certStatus = string(*certResp.Properties.ProvisioningState)
		}
		binding = armappcontainers.BindingTypeSniEnabled
	case "managed":
		if info.envID == "" {
			return nil, out, fmt.Errorf("app %q has no managed environment id, so a managed certificate cannot be created for it", in.App)
		}
		envRG, envName, err := parseEnvironmentID(info.envID)
		if err != nil {
			return nil, out, err
		}
		_, location, err := clients.environmentStaticIP(ctx, info.envID)
		if err != nil {
			// Location is needed for the PUT body; without read access
			// to the environment we cannot create the cert. Say so
			// plainly instead of guessing a location.
			return nil, out, fmt.Errorf("cannot create a managed certificate: %v", err)
		}
		// Register the hostname on the app first (TLS disabled), the same
		// order `az containerapp hostname bind` uses: Azure issues a managed
		// certificate only for a hostname already added to an app.
		if !alreadyBound {
			if err := clients.patchCustomDomain(ctx, in.App, domain, armappcontainers.BindingTypeDisabled, ""); err != nil {
				return nil, out, fmt.Errorf("could not add hostname %q to app %q before requesting its certificate: %w", domain, in.App, err)
			}
		}
		certName = managedCertNameForDomain(domain)
		cert, err := clients.createManagedCertificate(ctx, envRG, envName, location, domain, validation)
		if err != nil {
			// The hostname is already registered with TLS disabled (above);
			// hand back the CLI fallback.
			return nil, out, fmt.Errorf("managed certificate creation failed (%v). The hostname has been added with TLS disabled; check the error, then finish the binding with: az containerapp hostname bind -g %s -n %s --hostname %s --environment %s --validation-method %s — or call bind_custom_domain again once the cause is fixed", err, clients.cfg.SandboxRG, in.App, domain, envName, validation)
		}
		certID, certStatus = cert.ID, cert.provisioningState()
		if certStatus == "Succeeded" {
			binding = armappcontainers.BindingTypeSniEnabled
		}
	}

	if err := clients.patchCustomDomain(ctx, in.App, domain, binding, certID); err != nil {
		return nil, out, err
	}
	out.BindingType = string(binding)
	out.CertificateID = certID
	out.CertificateName = certName
	out.CertificateStatus = certStatus

	// Optionally wait for the managed certificate to finish issuing,
	// then flip the binding to SNI if it did.
	if mode == "managed" && in.WaitSeconds > 0 && certStatus != "Succeeded" {
		envRG, envName, _ := parseEnvironmentID(info.envID)
		state, timedOut, err := clients.waitManagedCertificate(ctx, envRG, envName, certName, time.Duration(in.WaitSeconds)*time.Second)
		if err != nil {
			return nil, out, fmt.Errorf("bound with TLS disabled, but waiting for the managed certificate failed: %w — poll get_domain_status and call bind_custom_domain again when it is Succeeded", err)
		}
		out.CertificateStatus = state
		if state == "Succeeded" && !timedOut {
			if err := clients.patchCustomDomain(ctx, in.App, domain, armappcontainers.BindingTypeSniEnabled, certID); err != nil {
				return nil, out, fmt.Errorf("managed certificate is Succeeded but the SNI binding could not be applied (%v) — call bind_custom_domain again", err)
			}
			out.BindingType = string(armappcontainers.BindingTypeSniEnabled)
			binding = armappcontainers.BindingTypeSniEnabled
		}
	}

	switch {
	case binding == armappcontainers.BindingTypeSniEnabled && certStatus == "Succeeded":
		out.Status = "bound: domain is bound with a certificate and serving traffic"
		out.NextStep = "Verify https://" + domain + " in a browser, or call get_domain_status to confirm it reports secured."
	case mode == "none":
		out.Status = "bound_no_tls: domain is bound with TLS disabled — it resolves, but serves no certificate"
		out.NextStep = "To secure it, call bind_custom_domain again with certificate_mode managed once DNS is in place."
	case mode == "byo":
		out.Status = "bound: domain is bound to the bring-your-own certificate"
		out.NextStep = "Verify https://" + domain + " in a browser, or call get_domain_status to confirm it reports secured."
	default:
		out.Status = "bound_pending_certificate: domain is bound with TLS disabled while the managed certificate is being issued"
		out.NextStep = "Poll get_domain_status (it reports secured once the certificate is Succeeded), then call bind_custom_domain again to flip the binding to SNI — or wait for a later status check to tell you it is ready."
	}
	return nil, out, nil
}

// --- get_domain_status ---------------------------------------------------------
// Read-only status for a custom-domain binding. Certificate issuance
// takes minutes (DigiCert validation), so this is the tool to poll:
// it reports not_bound, dns_pending, certificate_pending, secured,
// failed, or bound_no_tls, and — unlike bind — it never mutates
// anything. With wait_seconds it polls in-process up to that long;
// with 0 (the default) it does a single read and returns immediately.

type GetDomainStatusIn struct {
	App         string `json:"app" jsonschema:"Container App name in the sandbox resource group"`
	Domain      string `json:"domain" jsonschema:"Custom domain to check, e.g. app.example.com"`
	WaitSeconds int    `json:"wait_seconds,omitempty" jsonschema:"How long to wait for the domain to become secured, 0-300 seconds. Default 0: read the status once and return immediately."`
}

type GetDomainStatusOut struct {
	App                 string   `json:"app"`
	Domain              string   `json:"domain"`
	URL                 string   `json:"url"`
	Bound               bool     `json:"bound"`
	BindingType         string   `json:"binding_type,omitempty"`
	CertificateID       string   `json:"certificate_id,omitempty"`
	CertificateKind     string   `json:"certificate_kind,omitempty"`
	CertificateName     string   `json:"certificate_name,omitempty"`
	CertificateStatus   string   `json:"certificate_status,omitempty"`
	CertificateSubject  string   `json:"certificate_subject,omitempty"`
	CertificateExpiry   string   `json:"certificate_expiry,omitempty"`
	DNSVerified         bool     `json:"dns_verified"`
	DNSVerificationTest string   `json:"dns_verification_test,omitempty"`
	CNameRecordsSeen    []string `json:"cname_records_seen,omitempty"`
	TxtRecordsSeen      []string `json:"txt_records_seen,omitempty"`
	HasConflict         bool     `json:"has_conflict_on_environment"`
	OverallStatus       string   `json:"overall_status"`
	NextAction          string   `json:"next_action"`
	WaitedSeconds       int      `json:"waited_seconds"`
	TimedOut            bool     `json:"timed_out"`
}

// certificateStatus reads a certificate by its ARM id and returns its
// kind, provisioning state, subject and expiry. A 404 (managed cert
// not found) returns an empty state with no error — the caller treats
// that as "no certificate yet".
func (c *azureClients) certificateStatus(ctx context.Context, certID string) (kind, status, subject, expiry string, err error) {
	kind, envRG, envName, certName, err := parseCertificateID(certID)
	if err != nil {
		return "", "", "", "", err
	}
	if kind == "managed" {
		cert, err := c.getManagedCertificate(ctx, envRG, envName, certName)
		if err != nil {
			return kind, "", "", "", err
		}
		if cert == nil {
			return kind, "", "", "", nil
		}
		if cert.Properties != nil {
			subject = cert.Properties.SubjectName
			status = cert.Properties.ProvisioningState
		}
		return kind, status, subject, "", nil
	}
	certsClient, err := c.certsClient()
	if err != nil {
		return kind, "", "", "", err
	}
	resp, err := certsClient.Get(ctx, envRG, envName, certName, nil)
	if err != nil {
		return kind, "", "", "", fmt.Errorf("could not read certificate %q: %w", certName, err)
	}
	if resp.Properties != nil {
		if resp.Properties.ProvisioningState != nil {
			status = string(*resp.Properties.ProvisioningState)
		}
		subject = strVal(resp.Properties.SubjectName)
		expiry = timeVal(resp.Properties.ExpirationDate)
	}
	return kind, status, subject, expiry, nil
}

// readDomainStatus does one status read (no waiting, no mutation).
func readDomainStatus(ctx context.Context, clients *azureClients, app, domain string) (GetDomainStatusOut, error) {
	out := GetDomainStatusOut{App: app, Domain: domain, URL: "https://" + domain}
	info, err := loadAppForDomain(ctx, clients, app)
	if err != nil {
		return out, err
	}
	entry := findCustomDomain(&info.app, domain)
	if entry == nil {
		out.OverallStatus = "not_bound"
		out.NextAction = "Call get_domain_verification_id for app " + app + " and domain " + domain + ", create the DNS records it returns, then call bind_custom_domain."
		return out, nil
	}
	out.Bound = true
	if entry.BindingType != nil {
		out.BindingType = string(*entry.BindingType)
	}
	out.CertificateID = strVal(entry.CertificateID)
	// DNS analysis, best effort.
	if props, err := clients.analyzeHostname(ctx, app, domain); err == nil && props != nil {
		out.DNSVerified = boolVal(props.IsHostnameAlreadyVerified)
		if props.CustomDomainVerificationTest != nil {
			out.DNSVerificationTest = string(*props.CustomDomainVerificationTest)
			if out.DNSVerificationTest == string(armappcontainers.DNSVerificationTestResultPassed) {
				out.DNSVerified = true
			}
		}
		out.CNameRecordsSeen = strSlice(props.CNameRecords)
		out.TxtRecordsSeen = strSlice(props.TxtRecords)
		out.HasConflict = boolVal(props.HasConflictOnManagedEnvironment)
	}
	// Certificate state, best effort — a read failure is reported in
	// the status, not as a hard error, so a transient ARM blip does
	// not hide the binding state.
	if out.CertificateID != "" {
		kind, status, subject, expiry, err := clients.certificateStatus(ctx, out.CertificateID)
		if err != nil {
			out.CertificateKind, out.CertificateStatus = kind, "unknown: "+err.Error()
		} else {
			_, _, _, certName, _ := parseCertificateID(out.CertificateID)
			out.CertificateKind, out.CertificateStatus, out.CertificateSubject, out.CertificateExpiry, out.CertificateName = kind, status, subject, expiry, certName
		}
	} else if info.envID != "" {
		// No certificate bound yet: is there a managed certificate for
		// this domain sitting in the environment, still issuing? That
		// is the common "bound, waiting for DigiCert" state.
		if envRG, envName, err := parseEnvironmentID(info.envID); err == nil {
			if cert, err := clients.getManagedCertificate(ctx, envRG, envName, managedCertNameForDomain(domain)); err == nil && cert != nil {
				out.CertificateKind = "managed"
				out.CertificateID = cert.ID
				out.CertificateName = managedCertNameForDomain(domain)
				out.CertificateStatus = cert.provisioningState()
				if cert.Properties != nil {
					out.CertificateSubject = cert.Properties.SubjectName
				}
			}
		}
	}

	switch {
	case out.BindingType == string(armappcontainers.BindingTypeSniEnabled) && out.CertificateStatus == "Succeeded":
		out.OverallStatus = "secured"
		out.NextAction = "Done — https://" + domain + " should serve the app with a valid certificate. Verify it in a browser."
	case out.CertificateStatus == "Failed" || out.CertificateStatus == "Canceled":
		out.OverallStatus = "failed"
		out.NextAction = "Certificate issuance failed (" + out.CertificateStatus + "). Check the DNS records from get_domain_verification_id are still in place (CNAME directly at the app FQDN, TXT asuid." + domain + "), confirm the app is running, then call bind_custom_domain again to retry."
	case out.BindingType == string(armappcontainers.BindingTypeDisabled) && out.CertificateStatus != "" && out.CertificateStatus != "Succeeded":
		out.OverallStatus = "certificate_pending"
		out.NextAction = "The managed certificate is still being issued (" + out.CertificateStatus + "). Wait and call get_domain_status again; when it reports the certificate Succeeded, call bind_custom_domain again to flip the binding to SNI."
	case out.BindingType == string(armappcontainers.BindingTypeDisabled):
		out.OverallStatus = "bound_no_tls"
		out.NextAction = "The domain is bound with TLS disabled. Call bind_custom_domain with certificate_mode managed to secure it."
	case !out.DNSVerified && out.DNSVerificationTest == string(armappcontainers.DNSVerificationTestResultFailed):
		out.OverallStatus = "dns_pending"
		out.NextAction = "DNS verification is failing for this domain now. Re-check the records from get_domain_verification_id (CNAME directly at the app FQDN, TXT asuid." + domain + " carrying the verification id) and wait for propagation."
	case out.CertificateStatus == "":
		out.OverallStatus = "certificate_pending"
		out.NextAction = "No certificate is attached yet. Call bind_custom_domain with certificate_mode managed to start one, then poll get_domain_status."
	default:
		out.OverallStatus = "certificate_pending"
		out.NextAction = "Certificate state is " + out.CertificateStatus + " — wait and call get_domain_status again."
	}
	return out, nil
}

func getDomainStatus(ctx context.Context, req *mcp.CallToolRequest, in GetDomainStatusIn) (*mcp.CallToolResult, GetDomainStatusOut, error) {
	if err := validateAppName(in.App); err != nil {
		return nil, GetDomainStatusOut{}, err
	}
	domain, _, err := validateDomainName(in.Domain)
	if err != nil {
		return nil, GetDomainStatusOut{}, err
	}
	if in.WaitSeconds < 0 || in.WaitSeconds > 300 {
		return nil, GetDomainStatusOut{}, fmt.Errorf("wait_seconds must be between 0 and 300, got %d", in.WaitSeconds)
	}
	clients, err := getAzureClients(os.Getenv)
	if err != nil {
		return nil, GetDomainStatusOut{}, err
	}
	out, err := readDomainStatus(ctx, clients, in.App, domain)
	if err != nil {
		return nil, GetDomainStatusOut{}, err
	}
	if in.WaitSeconds == 0 || out.OverallStatus == "secured" || out.OverallStatus == "failed" {
		return nil, out, nil
	}
	// Poll until secured / failed, or the wait runs out. not_bound,
	// dns_pending and bound_no_tls are not waited on: no amount of
	// waiting fixes them — they need the agent to act (create DNS, or
	// call bind_custom_domain), so return immediately with the action.
	if out.OverallStatus != "certificate_pending" {
		return nil, out, nil
	}
	deadline := time.Now().Add(time.Duration(in.WaitSeconds) * time.Second)
	waited := 0
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return nil, out, ctx.Err()
		case <-time.After(15 * time.Second):
			waited += 15
		}
		out, err = readDomainStatus(ctx, clients, in.App, domain)
		if err != nil {
			return nil, GetDomainStatusOut{}, err
		}
		out.WaitedSeconds = waited
		if out.OverallStatus == "secured" || out.OverallStatus == "failed" {
			return nil, out, nil
		}
		if out.OverallStatus != "certificate_pending" {
			return nil, out, nil
		}
	}
	out.WaitedSeconds = waited
	out.TimedOut = true
	return nil, out, nil
}
