// Package httpserver wires the MCP Streamable HTTP handler and an
// unauthenticated /healthz endpoint behind a single mux, with the MCP
// endpoint and the optional /files upload endpoint both gated by a bearer
// token.
package httpserver

import (
	"context"
	"net/http"
	"os/exec"
	"time"
)

// New builds the top-level HTTP handler:
//   - GET /healthz — unauthenticated, checks the local Docker daemon.
//   - /mcp — the MCP Streamable HTTP endpoint, bearer-auth-gated.
//   - POST /files — optional file upload endpoint (bearer-auth-gated);
//     pass nil to disable it (when sessions are disabled in config).
//
// token is the shared secret Miranda's mcp.servers[].token_env is configured
// with on the client side.
func New(mcpHandler http.Handler, fileHandler http.Handler, token string) http.Handler {
	return newMux(mcpHandler, fileHandler, token, dockerVersionCheck)
}

func newMux(mcpHandler http.Handler, fileHandler http.Handler, token string, dockerCheck func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthzHandler(dockerCheck))
	mux.Handle("/mcp", requireBearerToken(token, mcpHandler))
	if fileHandler != nil {
		// POST /files accepts a multipart file upload and returns a JSON
		// file_id that can be passed to the upload_file MCP tool.
		mux.Handle("POST /files", requireBearerToken(token, fileHandler))
	}
	return mux
}

// healthzHandler reports 200 only when check succeeds, so a broken Docker
// install (daemon down, socket permission denied, etc.) shows up in the
// health check itself rather than only on the first execute_code call.
func healthzHandler(check func(context.Context) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()

		if err := check(ctx); err != nil {
			http.Error(w, "docker unreachable: "+err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	}
}

func dockerVersionCheck(ctx context.Context) error {
	return exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}").Run()
}