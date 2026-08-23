// Package integration exercises the full stack over the real wire: a real
// net/http server, the real MCP Streamable HTTP transport (both client and
// server sides from the go-sdk), and internal/httpserver's real auth
// middleware — as opposed to internal/mcpserver's unit tests, which call the
// tool handler directly with a fake executor and never touch HTTP or the MCP
// protocol at all.
package integration

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/filestage"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/httpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/mcpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sandbox"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sessions"
)

const testToken = "test-token"

type fakeExecutor struct {
	result sandbox.Result
}

func (f *fakeExecutor) Execute(context.Context, sandbox.Request) (sandbox.Result, error) {
	return f.result, nil
}

// startTestServer builds the same handler chain main.go wires up in
// production (mcpserver.New -> StreamableHTTPHandler -> httpserver.New) and
// serves it over a real httptest.Server. No session tools are registered here
// (sessions require a real Docker setup); the test only exercises execute_code.
func startTestServer(t *testing.T, executor sandbox.Executor, cfg config.SandboxConfig, token string) *httptest.Server {
	t.Helper()
	mcpSrv := mcpserver.New(executor, cfg, "", nil)
	mcpHandler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return mcpSrv }, nil)
	// nil download handler: the file download endpoint isn't wired in this
	// helper (it requires a real filestage.Stager and sessions.Manager) — see
	// startSessionTestServer below for the test that does wire it up.
	handler := httpserver.New(mcpHandler, nil, token)
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// bearerTransport mirrors Miranda's own client-side transport
// (internal/mcp/sdkclient.go's bearerTransport) — this is exactly what a
// real MCP client (Miranda or otherwise) does to authenticate.
type bearerTransport struct {
	token string
	base  http.RoundTripper
}

func (t bearerTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Header.Set("Authorization", "Bearer "+t.token)
	return t.base.RoundTrip(req)
}

func connectClient(t *testing.T, endpoint, token string) (*sdkmcp.ClientSession, error) {
	t.Helper()
	httpClient := &http.Client{Transport: bearerTransport{token: token, base: http.DefaultTransport}}
	transport := &sdkmcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: httpClient}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "integration-test", Version: "0.0.1"}, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	session, err := client.Connect(ctx, transport, nil)
	if session != nil {
		t.Cleanup(func() { _ = session.Close() })
	}
	return session, err
}

func TestServer_ListTools(t *testing.T) {
	srv := startTestServer(t, &fakeExecutor{}, config.Default().Sandbox, testToken)
	session, err := connectClient(t, srv.URL+"/mcp", testToken)
	require.NoError(t, err)

	res, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)
	require.Len(t, res.Tools, 2)
	names := []string{res.Tools[0].Name, res.Tools[1].Name}
	assert.Contains(t, names, "execute_code")
	assert.Contains(t, names, "list_scripts")
}

func TestServer_CallTool_ValidCode(t *testing.T) {
	fake := &fakeExecutor{result: sandbox.Result{ExitCode: 0, Stdout: "hello\n"}}
	srv := startTestServer(t, fake, config.Default().Sandbox, testToken)
	session, err := connectClient(t, srv.URL+"/mcp", testToken)
	require.NoError(t, err)

	args, err := json.Marshal(map[string]any{"language": "python", "code": "print('hello')"})
	require.NoError(t, err)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "execute_code",
		Arguments: json.RawMessage(args),
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	require.Len(t, res.Content, 1)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, text.Text, "exit_code: 0")
	assert.Contains(t, text.Text, "hello")
}

func TestServer_CallTool_InvalidLanguage_ReturnsToolError(t *testing.T) {
	srv := startTestServer(t, &fakeExecutor{}, config.Default().Sandbox, testToken)
	session, err := connectClient(t, srv.URL+"/mcp", testToken)
	require.NoError(t, err)

	args, err := json.Marshal(map[string]any{"language": "ruby", "code": "puts 1"})
	require.NoError(t, err)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "execute_code",
		Arguments: json.RawMessage(args),
	})
	// The transport-level call succeeds; invalid input is a tool-level error
	// (IsError), not a protocol error — see mcpserver.toRequest.
	require.NoError(t, err)
	assert.True(t, res.IsError)
}

func TestServer_WrongToken_ConnectFails(t *testing.T) {
	srv := startTestServer(t, &fakeExecutor{}, config.Default().Sandbox, testToken)
	_, err := connectClient(t, srv.URL+"/mcp", "wrong-token")
	assert.Error(t, err)
}

func TestServer_MissingToken_ConnectFails(t *testing.T) {
	srv := startTestServer(t, &fakeExecutor{}, config.Default().Sandbox, testToken)
	_, err := connectClient(t, srv.URL+"/mcp", "")
	assert.Error(t, err)
}

func TestServer_Healthz_DoesNotRequireAuth(t *testing.T) {
	srv := startTestServer(t, &fakeExecutor{}, config.Default().Sandbox, testToken)

	resp, err := http.Get(srv.URL + "/healthz")
	require.NoError(t, err)
	defer resp.Body.Close()

	assert.NotEqual(t, http.StatusUnauthorized, resp.StatusCode)
}

// TestServer_CallTool_RealDockerExecutor exercises the full stack — real
// HTTP transport, real MCP wire protocol, real sandbox.Runner spawning a
// real container — skipping if Docker or the sandbox runtime image isn't
// available locally (same gate as internal/sandbox's runner tests).
func TestServer_CallTool_RealDockerExecutor(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found on PATH, skipping")
	}
	image := config.Default().Sandbox.Image
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("sandbox image %q not built locally (run `docker compose build sandbox`), skipping", image)
	}

	runner := sandbox.NewRunner(config.Default().Sandbox)
	srv := startTestServer(t, runner, config.Default().Sandbox, testToken)
	session, err := connectClient(t, srv.URL+"/mcp", testToken)
	require.NoError(t, err)

	args, err := json.Marshal(map[string]any{"language": "bash", "code": "echo integration-ok"})
	require.NoError(t, err)

	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "execute_code",
		Arguments: json.RawMessage(args),
	})
	require.NoError(t, err)
	require.False(t, res.IsError)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, text.Text, "integration-ok")
}

// startSessionTestServer builds the same handler chain main.go wires up when
// sessions.enabled — a real sessions.Manager plus the download filestage.Stager
// and the GET /files/{id} download endpoint — so download_file (and, via a
// caller-hosted fixture server, upload_file) can be exercised end-to-end over
// the real wire. Skips if Docker or the sandbox runtime image isn't available
// locally, same gate as TestServer_CallTool_RealDockerExecutor.
func startSessionTestServer(t *testing.T, token string) *httptest.Server {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found on PATH, skipping")
	}
	sandboxCfg := config.Default().Sandbox
	if err := exec.Command("docker", "image", "inspect", sandboxCfg.Image).Run(); err != nil {
		t.Skipf("sandbox image %q not built locally (run `docker compose build sandbox`), skipping", sandboxCfg.Image)
	}
	sessCfg := config.Default().Sessions

	mcpSrv := mcpserver.New(sandbox.NewRunner(sandboxCfg), sandboxCfg, "", nil)

	downloadStager, err := filestage.NewStager(
		t.TempDir()+"/downloads", sessCfg.StagedFiles.MaxDownloadSizeBytes, sessCfg.StagedFiles.MaxStagedFiles, time.Hour, nil)
	require.NoError(t, err)
	t.Cleanup(downloadStager.Close)

	mgr := sessions.NewManager(sessCfg, sandboxCfg, nil)
	t.Cleanup(mgr.Close)

	mcpserver.RegisterSessionTools(mcpSrv, mgr, downloadStager, sessCfg, "", "", nil)

	mcpHandler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return mcpSrv }, nil)
	fileDownloadHandler := mcpserver.NewFileDownloadHandler(downloadStager, nil)
	handler := httpserver.New(mcpHandler, fileDownloadHandler, token)

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	return srv
}

// extractField parses a "key: value" line out of a CallToolResult's text
// content — the session tool handlers (internal/mcpserver/sessions.go)
// format their results this way for readability, which doubles as an easy
// way to pull out a specific field (e.g. session_id, file_id) in a test
// without depending on StructuredContent's exact decoded Go type.
func extractField(t *testing.T, res *sdkmcp.CallToolResult, key string) string {
	t.Helper()
	require.NotEmpty(t, res.Content)
	text, ok := res.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	prefix := key + ": "
	for _, line := range strings.Split(text.Text, "\n") {
		if v, ok := strings.CutPrefix(line, prefix); ok {
			return v
		}
	}
	return ""
}

// TestServer_DownloadFile_EndToEnd exercises the full download_file flow
// over the real wire: create_session -> execute_in_session (write a file)
// -> download_file (docker cp + stage) -> a real, deliberately
// *unauthenticated* HTTP GET to /files/{file_id} (see server.go's newMux —
// file_id's own randomness + TTL is the security boundary there, not the
// /mcp bearer token) -> byte-for-byte comparison against what was written
// inside the container.
func TestServer_DownloadFile_EndToEnd(t *testing.T) {
	srv := startSessionTestServer(t, testToken)
	session, err := connectClient(t, srv.URL+"/mcp", testToken)
	require.NoError(t, err)

	createRes, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "create_session",
		Arguments: json.RawMessage("{}"),
	})
	require.NoError(t, err)
	require.False(t, createRes.IsError)
	sessionID := extractField(t, createRes, "session_id")
	require.NotEmpty(t, sessionID)
	defer func() {
		destroyArgs, _ := json.Marshal(map[string]any{"session_id": sessionID})
		_, _ = session.CallTool(context.Background(), &sdkmcp.CallToolParams{
			Name: "destroy_session", Arguments: json.RawMessage(destroyArgs),
		})
	}()

	execArgs, err := json.Marshal(map[string]any{
		"session_id": sessionID,
		"language":   "bash",
		"code":       `echo "download-content" > /workspace/out.txt`,
	})
	require.NoError(t, err)
	execRes, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name: "execute_in_session", Arguments: json.RawMessage(execArgs),
	})
	require.NoError(t, err)
	require.False(t, execRes.IsError)

	dlArgs, err := json.Marshal(map[string]any{"session_id": sessionID, "path": "out.txt"})
	require.NoError(t, err)
	dlRes, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name: "download_file", Arguments: json.RawMessage(dlArgs),
	})
	require.NoError(t, err)
	require.False(t, dlRes.IsError)
	fileID := extractField(t, dlRes, "file_id")
	require.NotEmpty(t, fileID)

	req, err := http.NewRequest(http.MethodGet, srv.URL+"/files/"+fileID, nil)
	require.NoError(t, err)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	assert.Equal(t, "download-content\n", string(body))
}

// TestServer_UploadFile_EndToEnd exercises the fetch-by-URI upload_file flow
// (see internal/filestage's package doc for why it replaced the old
// file_id/POST-/files design): a plain httptest.Server stands in for "a
// caller hosting a file" (e.g. Miranda's GET /files/{id}), upload_file is
// given that server's URL as file_uri, and the sandbox server is expected to
// fetch the bytes itself and docker cp them into the session — verified by
// cat'ing the file back out via execute_in_session.
func TestServer_UploadFile_EndToEnd(t *testing.T) {
	const wantContent = "upload-content\n"
	fileSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = w.Write([]byte(wantContent))
	}))
	t.Cleanup(fileSrv.Close)

	srv := startSessionTestServer(t, testToken)
	session, err := connectClient(t, srv.URL+"/mcp", testToken)
	require.NoError(t, err)

	createRes, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "create_session",
		Arguments: json.RawMessage("{}"),
	})
	require.NoError(t, err)
	require.False(t, createRes.IsError)
	sessionID := extractField(t, createRes, "session_id")
	require.NotEmpty(t, sessionID)
	defer func() {
		destroyArgs, _ := json.Marshal(map[string]any{"session_id": sessionID})
		_, _ = session.CallTool(context.Background(), &sdkmcp.CallToolParams{
			Name: "destroy_session", Arguments: json.RawMessage(destroyArgs),
		})
	}()

	ulArgs, err := json.Marshal(map[string]any{
		"session_id": sessionID,
		"file_uri":   fileSrv.URL + "/in.txt",
	})
	require.NoError(t, err)
	ulRes, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name: "upload_file", Arguments: json.RawMessage(ulArgs),
	})
	require.NoError(t, err)
	require.False(t, ulRes.IsError)
	assert.Equal(t, "in.txt", extractField(t, ulRes, "filename"))
	assert.Equal(t, "/workspace/in.txt", extractField(t, ulRes, "path"))

	execArgs, err := json.Marshal(map[string]any{
		"session_id": sessionID,
		"language":   "bash",
		"code":       "cat /workspace/in.txt",
	})
	require.NoError(t, err)
	execRes, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name: "execute_in_session", Arguments: json.RawMessage(execArgs),
	})
	require.NoError(t, err)
	require.False(t, execRes.IsError)
	execText, ok := execRes.Content[0].(*sdkmcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, execText.Text, wantContent)
}
