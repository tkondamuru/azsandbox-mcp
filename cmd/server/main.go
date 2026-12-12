// azsandbox-mcp: MCP server for managing containers in a personal Azure
// sandbox (Milestone 1).
//
// Test tools (no Azure needed):
//   - echo: proves tool calls work end to end
//   - wait: sleeps N seconds, to test client timeouts and approval prompts
//
// Container tools (Azure SDK for Go, scoped to AZURE_SANDBOX_RESOURCE_GROUP):
//   - list_apps, get_app, get_app_images, swap_image, create_app
//   - import_public_image, tag_image, get_image, build_image_from_repo, get_job
//   - get_logs (needs AZURE_LOG_ANALYTICS_WORKSPACE_ID)
//   - get_domain_verification_id, bind_custom_domain, get_domain_status
//     (custom domains + managed certificates; the managed certificate
//     itself is created via a direct ARM call, see tools_domains.go)
//
// Endpoints:
//
//	GET  /healthz  - unauthenticated, used to wake the app from scale-to-zero
//	POST /mcp      - MCP endpoint, requires "Authorization: Bearer <MCP_TOKEN>"
package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

var version = "0.1.0" // overridden at build time via -ldflags

type EchoIn struct {
	Message string `json:"message" jsonschema:"text to echo back"`
}

type EchoOut struct {
	Echo     string `json:"echo"`
	Hostname string `json:"hostname"`
	Time     string `json:"time"`
	Version  string `json:"version"`
}

type WaitIn struct {
	Seconds int `json:"seconds" jsonschema:"how long to wait, 1-120 seconds"`
}

type WaitOut struct {
	WaitedSeconds int    `json:"waited_seconds"`
	Status        string `json:"status"`
}

func echo(ctx context.Context, req *mcp.CallToolRequest, in EchoIn) (*mcp.CallToolResult, EchoOut, error) {
	host, _ := os.Hostname()
	log.Printf("tool=echo message=%q", in.Message)
	return nil, EchoOut{
		Echo:     in.Message,
		Hostname: host,
		Time:     time.Now().UTC().Format(time.RFC3339),
		Version:  version,
	}, nil
}

func wait(ctx context.Context, req *mcp.CallToolRequest, in WaitIn) (*mcp.CallToolResult, WaitOut, error) {
	if in.Seconds < 1 || in.Seconds > 120 {
		return nil, WaitOut{}, fmt.Errorf("seconds must be between 1 and 120, got %d", in.Seconds)
	}
	log.Printf("tool=wait seconds=%d", in.Seconds)
	start := time.Now()
	select {
	case <-time.After(time.Duration(in.Seconds) * time.Second):
		return nil, WaitOut{WaitedSeconds: in.Seconds, Status: "completed"}, nil
	case <-ctx.Done():
		return nil, WaitOut{WaitedSeconds: int(time.Since(start).Seconds()), Status: "cancelled"}, ctx.Err()
	}
}

// requireBearer rejects requests without the expected bearer token.
func requireBearer(token string, next http.Handler) http.Handler {
	expected := []byte("Bearer " + token)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		if subtle.ConstantTimeCompare(got, expected) != 1 {
			log.Printf("auth=denied remote=%s", r.RemoteAddr)
			w.Header().Set("WWW-Authenticate", `Bearer realm="azsandbox-mcp"`)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func main() {
	token := strings.TrimSpace(os.Getenv("MCP_TOKEN"))
	if len(token) < 32 {
		log.Fatal("MCP_TOKEN must be set and at least 32 characters")
	}
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	server := mcp.NewServer(&mcp.Implementation{Name: "azsandbox-mcp", Version: version}, nil)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "echo",
		Description: "Echo a message back with the server hostname, time and version. Use to test connectivity.",
	}, echo)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "wait",
		Description: "Wait the given number of seconds (1-120) then return. Use to test timeouts and approvals.",
	}, wait)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "list_apps",
		Description: "List all Container Apps in the sandbox resource group (AZURE_SANDBOX_RESOURCE_GROUP only). For each: transport (http/tcp), public_url (empty = internal-only), internal_url (what other apps use: https://<fqdn> for http, <name>:<port> for tcp), custom_domains with TLS status, current image, latest revision, replicas and CPU/memory.",
	}, listApps)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_app",
		Description: "Get one Container App's detail: status, transport, public_url, internal_url, custom_domains with TLS status, current revision/image, ingress, replicas, scale, and environment variable names (never values).",
	}, getApp)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_app_images",
		Description: "For one app, show the current image (tag + digest) and all previous images from its revision history, newest first, with revision name, active/traffic weight, health and created time. This is the poll target after create_app / swap_image / attach_storage: a revision is ready when provisioning_state is Succeeded and health_state is Healthy, or None (provisioned and scaled to zero, which is normal with min_replicas 0). Unhealthy or Failed means check get_logs.",
	}, getAppImages)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "swap_image",
		Description: "Start swapping an app to a new image (repo:tag or repo@sha256:<digest>; tags resolve to a digest so the swap is always digest-pinned). Returns immediately with the new revision name as the indicator — it does not wait for provisioning or health, and never rolls back on its own. Updating is two detached steps: build_image_from_repo returns a job_id to poll with get_job; only swap on build success, then poll get_app_images until the new revision is healthy and serving. Rollback is just a swap to the previous image's tag (get_app_images shows the tags). Never deploys an untagged digest: a digest-only image must already have a tag in ACR (use tag_image first).",
	}, swapImage)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "create_app",
		Description: "Create a new Container App in the sandbox resource group from an image already in this ACR. transport http (default) for websites/web APIs: HTTPS only (http redirects); other apps call the returned internal_url, and external_ingress (default true) also makes it public. transport tcp for Redis/databases: internal only, other apps connect to <app>:<exposed_port>. Sandbox defaults: 0.25 vCPU / 0.5Gi, scale to zero (min 0, max 1); caps 1 vCPU, 3 replicas. env_vars for settings, secrets for passwords (never returned). Runs with a pull-only identity. Refuses if the app exists (use swap_image). Returns immediately with the app and first revision names; poll get_app_images until the revision is healthy.",
	}, createApp)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "import_public_image",
		Description: "Start copying a public image (e.g. redis:7.4, postgres:16-alpine) from docker.io, mcr.microsoft.com, ghcr.io or quay.io into this ACR under an explicit version tag (never :latest), so sandbox apps can run it with create_app. Never overwrites an existing tag. Returns immediately with the target repo:tag; poll get_image until it exists.",
	}, importPublicImage)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "tag_image",
		Description: "Start tagging an image in ACR by name: copy an existing tag or digest to a new versioned tag. The new tag must not be 'latest'. Every image must have a tag so it can be tracked. Returns immediately with the target repo:tag; poll get_image until it exists.",
	}, tagImage)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "build_image_from_repo",
		Description: "Build an image from a public GitHub repo with ACR Tasks (no local Docker). Inputs: repo URL, ref (default main), Dockerfile path (default Dockerfile), repository, and a REQUIRED versioned tag — every image must have a tag. Returns a job_id immediately; poll it with get_job. Digest is reported once the build succeeds.",
	}, buildImageFromRepo)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_job",
		Description: "Get the status of an ACR build job started by build_image_from_repo: status, terminal or not, output images with tags and digests, created/finished times.",
	}, getJob)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_image",
		Description: "Look up one repo:tag in ACR: whether it exists yet, and the digest it points at. Poll this after tag_image / import_public_image until the image exists, or use it anytime to check what a tag points at.",
	}, getImage)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_logs",
		Description: "Console logs for a Container App (optionally one revision), newest-first reversed to chronological order. Needs AZURE_LOG_ANALYTICS_WORKSPACE_ID.",
	}, getLogs)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_domain_verification_id",
		Description: "Get the domain verification id for a Container App plus the exact DNS records to create: TXT asuid.<domain> carrying the verification id, and a CNAME from the subdomain to the app's generated FQDN (or an A record to the environment's static IP for an apex domain). Create those records, then call bind_custom_domain.",
	}, getDomainVerificationID)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "bind_custom_domain",
		Description: "Bind a subdomain to a Container App. DNS must already be created (see get_domain_verification_id) — Azure verifies it first. By default creates a free Azure-managed certificate for the domain and binds it (SNI); the certificate issues in the background, so the call returns immediately with bound_pending_certificate unless wait_seconds is given. Use certificate_mode byo with certificate_id for an existing environment certificate, or none for a TLS-disabled binding. Idempotent: call again to flip a pending binding to SNI once the certificate is ready.",
	}, bindCustomDomain)
	mcp.AddTool(server, &mcp.Tool{
		Name:        "get_domain_status",
		Description: "Status of a custom-domain binding: not_bound, dns_pending, certificate_pending, secured, failed, or bound_no_tls, with the certificate's provisioning state and the DNS verification Azure can see. Read-only — poll it while a managed certificate is being issued (it takes minutes). With wait_seconds (0-300) it polls in-process until secured or failed.",
	}, getDomainStatus)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "attach_storage",
		Description: "Give a sandbox app a persistent SQLite database. The app just opens DATABASE_PATH (/data/app.db; DATABASE_URL also set) — no storage code. Behind it: a per-app storage account, and Litestream (restore on start + continuous replication to Blob, ~1s) added as an init container and sidecar; the storage key goes only to those two containers. Forces max_replicas 1 (single writer). Needs a Litestream image in this ACR: import_public_image source litestream/litestream:<0.5.x tag>, then pass litestream_image. Never waits: if the new storage account is still provisioning it says so — call again (idempotent); otherwise it starts the update and returns the new revision name to poll with get_app_images.",
	}, attachStorage)

	// Stateless + JSON responses: no server-side sessions, so a restart or
	// scale-to-zero never strands a client with a dead session ID.
	mcpHandler := mcp.NewStreamableHTTPHandler(
		func(*http.Request) *mcp.Server { return server },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "ok %s\n", version)
	})
	mux.Handle("/mcp", requireBearer(token, mcpHandler))

	srv := &http.Server{
		Addr:              ":" + port,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("azsandbox-mcp %s listening on :%s", version, port)
	log.Fatal(srv.ListenAndServe())
}
