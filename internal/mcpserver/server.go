// Package mcpserver wires internal/sandbox up as a single MCP tool,
// execute_code. It depends only on sandbox.Executor, not on Docker
// specifics, so its tests can use a fake executor instead of shelling out to
// a real container.
package mcpserver

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sandbox"
)

const (
	serverName    = "code-execution-sandbox"
	serverVersion = "0.1.0"
)

// ExecuteCodeInput is execute_code's input. Its JSON schema is derived
// automatically from these struct tags by the go-sdk (via jsonschema-go);
// Language's enum constraint can't be expressed that way — jsonschema-go
// rejects "key=value"-shaped tags, and the `jsonschema` tag is used purely
// as a free-text Description — so it's validated by hand in toRequest
// instead.
type ExecuteCodeInput struct {
	Language string `json:"language" jsonschema:"Interpreter to run the code with: must be \"python\" or \"bash\"."`
	Code     string `json:"code" jsonschema:"The source code to execute."`
	// TimeoutSeconds is optional (omitempty makes it non-required in the
	// generated schema): 0/unset means "use the server's configured
	// default", and any value is clamped to the server's configured
	// maximum — see toRequest.
	TimeoutSeconds int `json:"timeout_seconds,omitempty" jsonschema:"Maximum seconds to let the code run before it is killed. Defaults to the server's configured default and is clamped to its configured maximum."`
}

// ExecuteCodeOutput mirrors sandbox.Result as the tool's structured output.
type ExecuteCodeOutput struct {
	ExitCode        int    `json:"exit_code"`
	TimedOut        bool   `json:"timed_out"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
}

// New builds the MCP server exposing execute_code, backed by executor (a
// *sandbox.Runner in production, a fake in tests). cfg supplies the
// request-shaping limits (default/max timeout, max code size) that toRequest
// enforces before a call ever reaches executor. scriptsDir is scanned once
// here for pre-installed scripts (config.Config.ScriptsDir in production;
// see scripts.go's doc comment — pass "" if there are none, e.g. from a
// test that doesn't care) to register list_scripts and to fold a short,
// constant-cost pointer at it into execute_code's own description. logger
// follows Miranda's constructor convention (see e.g.
// internal/httpapi.NewServer): a nil logger falls back to slog.Default()
// rather than requiring every caller, including tests, to supply one.
func New(executor sandbox.Executor, cfg config.SandboxConfig, scriptsDir string, logger *slog.Logger) *mcp.Server {
	if logger == nil {
		logger = slog.Default()
	}
	server := mcp.NewServer(&mcp.Implementation{Name: serverName, Version: serverVersion}, nil)

	scripts := loadScripts(scriptsDir, logger)
	registerListScriptsTool(server, scripts)

	mcp.AddTool(server, &mcp.Tool{
		Name: "execute_code",
		Description: "Execute a short bash or python program in an isolated " +
			"sandbox container and return its stdout, stderr, and exit code. " +
			"Use this for calculations, data processing, text analysis, or " +
			"anything more reliably done by actually running code than by " +
			"reasoning about it in text. " +
			"Prefer this over create_session whenever a single execution is " +
			"enough — no setup or cleanup required, and the container has " +
			"outbound network access (e.g. for a pre-installed script that " +
			"calls another service on the LAN or internet — see list_scripts). " +
			"The sandbox has no access to any host filesystem, and nothing " +
			"persists between calls — use create_session instead if you need " +
			"state to survive across multiple calls or need to upload/download files. " +
			scriptCatalogHint(scripts),
	}, newHandler(executor, cfg, logger))

	return server
}

func newHandler(executor sandbox.Executor, cfg config.SandboxConfig, logger *slog.Logger) mcp.ToolHandlerFor[ExecuteCodeInput, ExecuteCodeOutput] {
	if logger == nil {
		logger = slog.Default()
	}
	return func(ctx context.Context, _ *mcp.CallToolRequest, in ExecuteCodeInput) (*mcp.CallToolResult, ExecuteCodeOutput, error) {
		req, err := toRequest(in, cfg)
		if err != nil {
			return nil, ExecuteCodeOutput{}, err
		}

		// Debug-only, and deliberately logs the full code (not just its
		// size) unlike Miranda's usual Debug-level convention of logging
		// summarized fields — seeing exactly what a client ran is the whole
		// point of turning this on, so truncating it here would defeat the
		// purpose. It's gated behind logging.level=debug because it's too
		// verbose (and too sensitive, if the sandbox is ever exposed beyond
		// trusted MCP clients) to emit on every call at "info".
		logger.Debug("execute_code: request",
			"language", req.Language,
			"timeout_seconds", req.TimeoutSeconds,
			"code_bytes", len(req.Code),
			"code", req.Code,
		)

		start := time.Now()
		res, err := executor.Execute(ctx, req)
		if err != nil {
			// Info-level, unlike the verbose Debug logging above: this is the
			// operational record of "execute_code was called" that should
			// reach the journal even when logging.level=info, without the
			// code content that makes the Debug line too sensitive/verbose
			// for that (see buildLogger in cmd/code-execution-sandbox/main.go).
			logger.Info("execute_code: call",
				"language", req.Language,
				"duration_ms", time.Since(start).Milliseconds(),
				"error", err,
			)
			logger.Debug("execute_code: response", "error", err, "duration_ms", time.Since(start).Milliseconds())
			return nil, ExecuteCodeOutput{}, err
		}

		out := ExecuteCodeOutput{
			ExitCode:        res.ExitCode,
			TimedOut:        res.TimedOut,
			Stdout:          res.Stdout,
			Stderr:          res.Stderr,
			StdoutTruncated: res.StdoutTruncated,
			StderrTruncated: res.StderrTruncated,
		}
		logger.Info("execute_code: call",
			"language", req.Language,
			"duration_ms", time.Since(start).Milliseconds(),
			"exit_code", out.ExitCode,
			"timed_out", out.TimedOut,
		)
		logger.Debug("execute_code: response",
			"exit_code", out.ExitCode,
			"timed_out", out.TimedOut,
			"duration_ms", time.Since(start).Milliseconds(),
			"stdout_bytes", len(out.Stdout),
			"stderr_bytes", len(out.Stderr),
		)
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatResult(out)}},
		}
		return result, out, nil
	}
}

// toRequest turns raw tool input into a sandbox.Request, validating
// Language (the one constraint the generated schema can't enforce) and
// defaulting/clamping TimeoutSeconds against cfg. sandbox.Runner
// independently re-validates its own invariants (see
// sandbox.validateRequest) as a defense-in-depth boundary — this function is
// about producing a sensible, in-range request, not the last line of
// defense.
func toRequest(in ExecuteCodeInput, cfg config.SandboxConfig) (sandbox.Request, error) {
	lang := sandbox.Language(strings.ToLower(strings.TrimSpace(in.Language)))
	switch lang {
	case sandbox.LanguagePython, sandbox.LanguageBash:
	default:
		return sandbox.Request{}, fmt.Errorf(
			"execute_code: language must be %q or %q, got %q",
			sandbox.LanguagePython, sandbox.LanguageBash, in.Language)
	}

	if strings.TrimSpace(in.Code) == "" {
		return sandbox.Request{}, fmt.Errorf("execute_code: code must not be empty")
	}
	if len(in.Code) > cfg.MaxCodeBytes {
		return sandbox.Request{}, fmt.Errorf(
			"execute_code: code is %d bytes, which exceeds the %d byte limit", len(in.Code), cfg.MaxCodeBytes)
	}

	timeout := in.TimeoutSeconds
	if timeout <= 0 {
		timeout = cfg.DefaultTimeoutSeconds
	}
	if timeout > cfg.MaxTimeoutSeconds {
		timeout = cfg.MaxTimeoutSeconds
	}

	return sandbox.Request{Language: lang, Code: in.Code, TimeoutSeconds: timeout}, nil
}

// formatResult renders a human/model-readable text block. MCP tool results
// are primarily consumed as text content by the calling model, so this is
// what it actually reads — the same data is also available structurally via
// ExecuteCodeOutput for clients that prefer that.
func formatResult(out ExecuteCodeOutput) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit_code: %d\n", out.ExitCode)
	fmt.Fprintf(&b, "timed_out: %t\n", out.TimedOut)
	if out.StdoutTruncated {
		b.WriteString("stdout_truncated: true\n")
	}
	if out.StderrTruncated {
		b.WriteString("stderr_truncated: true\n")
	}
	b.WriteString("--- stdout ---\n")
	writeWithTrailingNewline(&b, out.Stdout)
	b.WriteString("--- stderr ---\n")
	writeWithTrailingNewline(&b, out.Stderr)
	return b.String()
}

func writeWithTrailingNewline(b *strings.Builder, s string) {
	b.WriteString(s)
	if !strings.HasSuffix(s, "\n") {
		b.WriteString("\n")
	}
}
