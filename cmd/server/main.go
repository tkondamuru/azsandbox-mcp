// azsandbox-mcp: hello-world milestone.
//
// A minimal MCP server (Streamable HTTP) with two test tools:
//   - echo: proves tool calls work end to end
//   - wait: sleeps N seconds, to test client timeouts and approval prompts
//
// Endpoints:
//   GET  /healthz  - unauthenticated, used to wake the app from scale-to-zero
//   POST /mcp      - MCP endpoint, requires "Authorization: Bearer <MCP_TOKEN>"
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
