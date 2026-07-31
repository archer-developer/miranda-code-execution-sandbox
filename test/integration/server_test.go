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
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/httpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/mcpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sandbox"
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
	mcpSrv := mcpserver.New(executor, cfg, nil)
	mcpHandler := sdkmcp.NewStreamableHTTPHandler(func(*http.Request) *sdkmcp.Server { return mcpSrv }, nil)
	// nil fileHandler: file upload endpoint is not wired in integration tests
	// (it requires a real filestage.Stager and sessions.Manager).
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
	require.Len(t, res.Tools, 1)
	assert.Equal(t, "execute_code", res.Tools[0].Name)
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
