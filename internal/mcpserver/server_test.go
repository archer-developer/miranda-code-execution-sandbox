package mcpserver

import (
	"context"
	"errors"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sandbox"
)

type fakeExecutor struct {
	lastReq sandbox.Request
	result  sandbox.Result
	err     error
}

func (f *fakeExecutor) Execute(_ context.Context, req sandbox.Request) (sandbox.Result, error) {
	f.lastReq = req
	return f.result, f.err
}

func testConfig() config.SandboxConfig {
	return config.Default().Sandbox
}

func TestToRequest_ValidPython(t *testing.T) {
	req, err := toRequest(ExecuteCodeInput{Language: "python", Code: "print(1)"}, testConfig())
	require.NoError(t, err)
	assert.Equal(t, sandbox.LanguagePython, req.Language)
	assert.Equal(t, "print(1)", req.Code)
	assert.Equal(t, testConfig().DefaultTimeoutSeconds, req.TimeoutSeconds)
}

func TestToRequest_NormalizesLanguageCase(t *testing.T) {
	req, err := toRequest(ExecuteCodeInput{Language: " Bash ", Code: "echo hi"}, testConfig())
	require.NoError(t, err)
	assert.Equal(t, sandbox.LanguageBash, req.Language)
}

func TestToRequest_RejectsUnknownLanguage(t *testing.T) {
	_, err := toRequest(ExecuteCodeInput{Language: "ruby", Code: "puts 1"}, testConfig())
	assert.Error(t, err)
}

func TestToRequest_RejectsEmptyCode(t *testing.T) {
	_, err := toRequest(ExecuteCodeInput{Language: "python", Code: "   "}, testConfig())
	assert.Error(t, err)
}

func TestToRequest_RejectsOversizedCode(t *testing.T) {
	cfg := testConfig()
	cfg.MaxCodeBytes = 10
	_, err := toRequest(ExecuteCodeInput{Language: "python", Code: "01234567890123"}, cfg)
	assert.Error(t, err)
}

func TestToRequest_ClampsTimeoutToMax(t *testing.T) {
	cfg := testConfig()
	req, err := toRequest(ExecuteCodeInput{Language: "python", Code: "1", TimeoutSeconds: cfg.MaxTimeoutSeconds + 1000}, cfg)
	require.NoError(t, err)
	assert.Equal(t, cfg.MaxTimeoutSeconds, req.TimeoutSeconds)
}

func TestToRequest_DefaultsZeroTimeout(t *testing.T) {
	cfg := testConfig()
	req, err := toRequest(ExecuteCodeInput{Language: "python", Code: "1", TimeoutSeconds: 0}, cfg)
	require.NoError(t, err)
	assert.Equal(t, cfg.DefaultTimeoutSeconds, req.TimeoutSeconds)
}

func TestToRequest_NegativeTimeoutFallsBackToDefault(t *testing.T) {
	cfg := testConfig()
	req, err := toRequest(ExecuteCodeInput{Language: "python", Code: "1", TimeoutSeconds: -5}, cfg)
	require.NoError(t, err)
	assert.Equal(t, cfg.DefaultTimeoutSeconds, req.TimeoutSeconds)
}

func TestHandler_ValidCall_ReturnsStructuredAndTextOutput(t *testing.T) {
	fake := &fakeExecutor{result: sandbox.Result{ExitCode: 0, Stdout: "hi\n"}}
	handler := newHandler(fake, testConfig(), nil)

	result, out, err := handler(context.Background(), nil, ExecuteCodeInput{Language: "python", Code: "print('hi')"})
	require.NoError(t, err)
	assert.Equal(t, 0, out.ExitCode)
	require.Len(t, result.Content, 1)
	text, ok := result.Content[0].(*mcp.TextContent)
	require.True(t, ok)
	assert.Contains(t, text.Text, "exit_code: 0")
	assert.Contains(t, text.Text, "hi")

	assert.Equal(t, sandbox.LanguagePython, fake.lastReq.Language)
}

func TestHandler_InvalidInput_NeverCallsExecutor(t *testing.T) {
	fake := &fakeExecutor{}
	handler := newHandler(fake, testConfig(), nil)

	_, _, err := handler(context.Background(), nil, ExecuteCodeInput{Language: "ruby", Code: "puts 1"})
	assert.Error(t, err)
	assert.Equal(t, sandbox.Request{}, fake.lastReq)
}

func TestHandler_ExecutorError_Propagates(t *testing.T) {
	fake := &fakeExecutor{err: errors.New("boom")}
	handler := newHandler(fake, testConfig(), nil)

	_, _, err := handler(context.Background(), nil, ExecuteCodeInput{Language: "python", Code: "1"})
	assert.Error(t, err)
}

func TestFormatResult_IncludesTruncationFlags(t *testing.T) {
	text := formatResult(ExecuteCodeOutput{
		ExitCode: 1, TimedOut: true,
		Stdout: "out", Stderr: "err",
		StdoutTruncated: true, StderrTruncated: true,
	})
	assert.Contains(t, text, "exit_code: 1")
	assert.Contains(t, text, "timed_out: true")
	assert.Contains(t, text, "stdout_truncated: true")
	assert.Contains(t, text, "stderr_truncated: true")
	assert.Contains(t, text, "--- stdout ---\nout")
	assert.Contains(t, text, "--- stderr ---\nerr")
}

func TestFormatResult_OmitsTruncationFlagsWhenNotTruncated(t *testing.T) {
	text := formatResult(ExecuteCodeOutput{ExitCode: 0, Stdout: "ok", Stderr: ""})
	assert.NotContains(t, text, "truncated")
}

func TestNew_BuildsServerWithoutPanicking(t *testing.T) {
	server := New(&fakeExecutor{}, testConfig(), "", nil)
	assert.NotNil(t, server)
}
