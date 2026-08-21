// Package httpserver wires the MCP Streamable HTTP handler (bearer-auth-
// gated) and two unauthenticated endpoints — /healthz and the optional
// /files download route — behind a single mux.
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
//   - GET /files/{id} — optional file download endpoint, deliberately NOT
//     bearer-gated (see below); serving files staged by the download_file
//     MCP tool. Pass nil to disable it (when sessions are disabled in
//     config).
//
// There is deliberately no POST /files upload endpoint: upload_file fetches
// a caller-hosted file_uri directly instead of having files pushed here —
// see internal/filestage's package doc.
//
// token is the shared secret Miranda's mcp.servers[].token_env is configured
// with on the client side; it protects /mcp (the one endpoint that runs
// code) but is never checked against /files/{id} requests.
func New(mcpHandler, fileDownloadHandler http.Handler, token string) http.Handler {
	return newMux(mcpHandler, fileDownloadHandler, token, dockerVersionCheck)
}

func newMux(mcpHandler, fileDownloadHandler http.Handler, token string, dockerCheck func(context.Context) error) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", healthzHandler(dockerCheck))
	mux.Handle("/mcp", requireBearerToken(token, mcpHandler))
	if fileDownloadHandler != nil {
		// GET /files/{id} is intentionally not wrapped in
		// requireBearerToken: file_id is a 16-byte crypto/rand value
		// (filestage.newStageID), TTL-bound (sessions.staged_files.
		// ttl_minutes), the exact same "id randomness + TTL is the
		// security boundary" model Miranda's own unauthenticated GET
		// /files/{id} attachment store already relies on (see that repo's
		// internal/attachments/CLAUDE.md) — and that one is reachable over
		// the whole LAN via PublicBaseURL, unlike this server, which is
		// only ever bound to localhost. Requiring the /mcp bearer token
		// here too was actively harmful: it meant only whoever already
		// held that token — i.e. Miranda itself — could ever fetch a
		// download_file result, so no *other* MCP tool a model chained a
		// file into (e.g. a document-upload tool on a different server)
		// could ever fetch it directly; it would have to go through
		// Miranda first, which nothing does today — Miranda only ever
		// reads this endpoint itself, to re-proxy a file to the browser
		// (GET /api/files/{id}, see ../miranda's internal/attachments/
		// CLAUDE.md), never on a model's behalf mid-turn.
		mux.Handle("GET /files/{id}", fileDownloadHandler)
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
