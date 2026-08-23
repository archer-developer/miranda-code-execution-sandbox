package mcpserver

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/filestage"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sessions"
)

// RegisterSessionTools adds the five session-management MCP tools to server:
//
//   - create_session: starts a long-lived container workspace
//   - upload_file: fetches a caller-hosted file by URI into a session
//   - download_file: copies a file out of a session into staging, for GET /files/{id}
//   - execute_in_session: runs code in a session container, preserving state
//   - destroy_session: stops and removes a session container
//
// mgr and downloadStager must be non-nil (caller should only call this when
// sessions are enabled). Unlike downloadStager, upload_file has no Stager of
// its own — see filestage's package doc for why the upload path was changed
// to fetch-by-URI instead of push-then-stage. logger follows the same
// nil-falls-back-to-slog.Default() convention as New. publicURL is this
// server's own externally-reachable base URL (config.Config.PublicBaseURL,
// e.g. "http://192.168.1.50:8788") — may be empty, in which case
// download_file omits its file_uri field; see filesBaseURL. scriptsDir is
// scanned for `# catalog:`-marked scripts to list by name in
// execute_in_session's description — see New's equivalent parameter and
// scripts.go's doc comment.
func RegisterSessionTools(
	server *mcp.Server,
	mgr *sessions.Manager,
	downloadStager *filestage.Stager,
	cfg config.SessionsConfig,
	publicURL string,
	scriptsDir string,
	logger *slog.Logger,
) {
	if logger == nil {
		logger = slog.Default()
	}

	mcp.AddTool(server, &mcp.Tool{
		Name: "create_session",
		Description: "Start a long-lived container workspace (a session). " +
			"ONLY use this when you genuinely need to persist state across MULTIPLE " +
			"code executions — e.g. install a package once and use it in subsequent " +
			"calls, or build up data across several steps. " +
			"If you only need to run code ONCE (a single calculation, a text search, " +
			"a quick transformation), use execute_code instead — it requires no setup " +
			"or cleanup. " +
			"Sessions have network access (pip install works). " +
			"Use upload_file to copy data files into the workspace, and download_file " +
			"to retrieve files the session created (e.g. a converted video or image). " +
			"Always call destroy_session immediately when you are done with the session — " +
			"do not rely on the idle timeout. " +
			"Returns a session_id to pass to the other session tools.",
	}, createSessionHandler(mgr, logger))

	mcp.AddTool(server, &mcp.Tool{
		Name: "upload_file",
		Description: "Fetch a file the caller is hosting at file_uri and copy it into a " +
			"session container's /workspace directory. This tool fetches the bytes " +
			"itself via an HTTP GET — never pass file content directly as an " +
			"argument (e.g. as base64) to this or any other tool; if you don't " +
			"have a URI for the file, this tool cannot be used for it. " +
			"Returns the path inside the container and any capability notes about " +
			"what tools may be needed to process the file type.",
	}, uploadFileHandler(mgr, cfg.StagedFiles, logger))

	mcp.AddTool(server, &mcp.Tool{
		Name: "download_file",
		Description: "Copy a file out of a session container (e.g. a video or image " +
			"you just converted with ffmpeg/Pillow) so the caller can retrieve it. " +
			"Give the path inside the container (e.g. \"output.mp4\", resolved " +
			"relative to /workspace, or an absolute path). Only a single regular " +
			"file is supported, not a directory — tar/zip a directory first via " +
			"execute_in_session if you need to return multiple files. " +
			"Returns a file_id (and, when this server is configured with a public " +
			"URL, a ready-to-fetch file_uri too); the caller must then make an " +
			"authenticated HTTP GET request to /files/<file_id> on this MCP server " +
			"to fetch the actual bytes — file content never travels through this " +
			"tool call itself, the same way upload_file avoids putting file content " +
			"in the LLM context.",
	}, downloadFileHandler(mgr, downloadStager, publicURL, logger))

	mcp.AddTool(server, &mcp.Tool{
		Name: "execute_in_session",
		Description: "Run bash or Python code inside an existing session container. " +
			"State is preserved between calls: installed packages, created files, " +
			"and environment persist. Working directory is /workspace, where " +
			"uploaded files land. Use pip install (bash) to install packages before " +
			"using them. Returns stdout, stderr, exit code, and timed_out. " +
			"Check /opt/scripts/ before hand-writing code for a common " +
			"repeated task — a pre-installed script there has usually " +
			"already been tuned to this sandbox's resource limits, and for " +
			"long-running tasks may support chunking across multiple calls. " +
			scriptCatalog(scriptsDir, logger) +
			"For PDF generation: reportlab, weasyprint, pypdf, and pillow are " +
			"already pip-installed — no need to install another PDF library. " +
			"Cyrillic/Unicode-capable fonts (DejaVu, Liberation, Noto) are " +
			"already baked into the image at fixed, well-known paths — do not " +
			"glob /usr/share/fonts to discover them. For reportlab, register " +
			"/usr/share/fonts/truetype/dejavu/DejaVuSans.ttf (and " +
			"DejaVuSans-Bold.ttf) directly via pdfbase.ttfonts.TTFont; " +
			"weasyprint needs no manual font registration at all — fontconfig " +
			"resolves Cyrillic text automatically from CSS font-family names.",
	}, executeInSessionHandler(mgr, cfg, logger))

	mcp.AddTool(server, &mcp.Tool{
		Name: "destroy_session",
		Description: "Stop and remove a session container, freeing its resources immediately. " +
			"Call this as soon as you are finished with a session — do not leave it " +
			"running and rely on the idle timeout. " +
			"All files in /workspace and installed packages are lost when destroyed. " +
			"The session is also destroyed automatically after " +
			fmt.Sprintf("%d minutes of inactivity if destroy_session is not called.", cfg.IdleTimeoutMinutes),
	}, destroySessionHandler(mgr, logger))
}

// ── create_session ────────────────────────────────────────────────────────────

// CreateSessionInput is create_session's input schema. No parameters are
// required — the server's configured defaults (image, resource limits) apply.
type CreateSessionInput struct{}

// CreateSessionOutput is what create_session returns on success.
type CreateSessionOutput struct {
	SessionID     string `json:"session_id"`
	WorkspacePath string `json:"workspace_path"`
}

func createSessionHandler(mgr *sessions.Manager, logger *slog.Logger) mcp.ToolHandlerFor[CreateSessionInput, CreateSessionOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, _ CreateSessionInput) (*mcp.CallToolResult, CreateSessionOutput, error) {
		start := time.Now()
		sess, err := mgr.Create(ctx)
		if err != nil {
			logger.Debug("create_session: failed", "error", err, "duration_ms", time.Since(start).Milliseconds())
			return nil, CreateSessionOutput{}, err
		}

		out := CreateSessionOutput{
			SessionID:     sess.ID,
			WorkspacePath: sess.WorkspacePath,
		}
		logger.Debug("create_session: created",
			"session_id", sess.ID,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
				"session_id: %s\nworkspace_path: %s\n"+
					"Session is ready. Use execute_in_session to run code, "+
					"upload_file to copy files into /workspace, "+
					"download_file to retrieve files the session created, "+
					"and destroy_session when done.",
				out.SessionID, out.WorkspacePath,
			)}},
		}
		return result, out, nil
	}
}

// ── upload_file ───────────────────────────────────────────────────────────────

// UploadFileInput is upload_file's input schema. FileURI is a URL the caller
// (e.g. Miranda) is hosting the file's bytes at; this server fetches it
// directly with an HTTP GET, so the file content never travels through the
// MCP tool call itself. See internal/filestage's package doc for why this
// replaced an earlier file_id/POST-/files design.
type UploadFileInput struct {
	// SessionID identifies the target session container.
	SessionID string `json:"session_id" jsonschema:"The session_id returned by create_session."`
	// FileURI is an http(s) URL this server fetches the file's bytes from.
	FileURI string `json:"file_uri" jsonschema:"An http(s) URL this server can GET the file's bytes from — never the file's raw content itself."`
}

// UploadFileOutput is what upload_file returns on success.
type UploadFileOutput struct {
	// Path is the file's location inside the container (/workspace/<filename>).
	Path string `json:"path"`
	// Filename is the sanitized filename used inside the container.
	Filename string `json:"filename"`
	// SizeBytes is the file's size.
	SizeBytes int64 `json:"size_bytes"`
	// MIMEType is the detected MIME type.
	MIMEType string `json:"mime_type"`
	// CapabilityNote is a non-empty human-readable hint when the file type
	// requires additional tools not pre-installed in the container. Empty for
	// common data types (text, JSON, CSV). Informational only — never blocks
	// the upload.
	CapabilityNote string `json:"capability_note,omitempty"`
}

func uploadFileHandler(
	mgr *sessions.Manager,
	sfCfg config.StagedFilesConfig,
	logger *slog.Logger,
) mcp.ToolHandlerFor[UploadFileInput, UploadFileOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in UploadFileInput) (*mcp.CallToolResult, UploadFileOutput, error) {
		if strings.TrimSpace(in.SessionID) == "" {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: session_id must not be empty")
		}
		if strings.TrimSpace(in.FileURI) == "" {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: file_uri must not be empty")
		}

		// Verify session exists before fetching anything.
		if _, ok := mgr.Get(in.SessionID); !ok {
			return nil, UploadFileOutput{}, fmt.Errorf(
				"upload_file: session %q not found — it may have expired or been destroyed", in.SessionID)
		}

		start := time.Now()
		tempPath, filename, mimeType, err := fetchFileToTemp(ctx, in.FileURI, sfCfg.MaxFileSizeBytes)
		if err != nil {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: %w", err)
		}
		defer os.RemoveAll(filepath.Dir(tempPath))

		containerPath, err := mgr.Upload(ctx, in.SessionID, filename, tempPath)
		if err != nil {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: %w", err)
		}

		info, err := os.Stat(tempPath)
		if err != nil {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: stat fetched file: %w", err)
		}

		note := filestage.CapabilityNote(mimeType)
		out := UploadFileOutput{
			Path:           containerPath,
			Filename:       filename,
			SizeBytes:      info.Size(),
			MIMEType:       mimeType,
			CapabilityNote: note,
		}
		logger.Debug("upload_file: fetched and copied to container",
			"session_id", in.SessionID,
			"file_uri", in.FileURI,
			"container_path", containerPath,
			"size_bytes", out.SizeBytes,
			"duration_ms", time.Since(start).Milliseconds(),
		)

		text := fmt.Sprintf("path: %s\nfilename: %s\nsize_bytes: %d\nmime_type: %s\n",
			out.Path, out.Filename, out.SizeBytes, out.MIMEType)
		if note != "" {
			text += "capability_note: " + note + "\n"
		}
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: text}},
		}
		return result, out, nil
	}
}

// uploadFetchTimeout bounds how long upload_file will wait on the GET to
// fileURI, independent of the calling context's own deadline (which may be
// absent or very long) — a slow or hanging caller-hosted endpoint shouldn't
// be able to tie up a session-tool call indefinitely.
const uploadFetchTimeout = 30 * time.Second

// fetchFileToTemp GETs fileURI and writes the response body to a new file
// under a fresh temp directory, returning that file's path, a sanitized
// filename, and a MIME type. The caller owns the returned temp directory and
// must remove it (e.g. via os.RemoveAll(filepath.Dir(path))) once done.
//
// The response body is capped at maxSizeBytes: fetchFileToTemp reads at most
// one byte past the limit so it can distinguish "exactly at the limit" from
// "over it" without ever buffering more than maxSizeBytes+1 bytes to disk.
func fetchFileToTemp(ctx context.Context, fileURI string, maxSizeBytes int64) (tempPath, filename, mimeType string, err error) {
	parsed, err := url.Parse(fileURI)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return "", "", "", fmt.Errorf("file_uri must be a valid http(s) URL, got %q", fileURI)
	}

	reqCtx, cancel := context.WithTimeout(ctx, uploadFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fileURI, nil)
	if err != nil {
		return "", "", "", fmt.Errorf("build request for %s: %w", fileURI, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", "", "", fmt.Errorf("fetch %s: %w", fileURI, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", "", fmt.Errorf("fetch %s: unexpected status %s", fileURI, resp.Status)
	}

	filename = filenameFromResponse(resp, parsed)

	tempDir, err := os.MkdirTemp("", "sandbox-upload-*")
	if err != nil {
		return "", "", "", fmt.Errorf("create temp dir: %w", err)
	}
	destPath := filepath.Join(tempDir, filename)

	out, err := os.Create(destPath)
	if err != nil {
		os.RemoveAll(tempDir)
		return "", "", "", fmt.Errorf("create temp file: %w", err)
	}
	n, copyErr := io.Copy(out, io.LimitReader(resp.Body, maxSizeBytes+1))
	closeErr := out.Close()
	if copyErr != nil {
		os.RemoveAll(tempDir)
		return "", "", "", fmt.Errorf("download body of %s: %w", fileURI, copyErr)
	}
	if closeErr != nil {
		os.RemoveAll(tempDir)
		return "", "", "", fmt.Errorf("write temp file: %w", closeErr)
	}
	if n > maxSizeBytes {
		os.RemoveAll(tempDir)
		return "", "", "", fmt.Errorf(
			"file at %s exceeds the %d-byte limit", fileURI, maxSizeBytes)
	}

	mimeType = resp.Header.Get("Content-Type")
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = filestage.SniffMIME(destPath)
	}

	return destPath, filename, mimeType, nil
}

// filenameFromResponse picks a sanitized filename for a fetched file:
// Content-Disposition's filename param when present and parseable, otherwise
// the last path segment of the request URL, falling back to "upload" if
// neither yields anything usable.
func filenameFromResponse(resp *http.Response, u *url.URL) string {
	if cd := resp.Header.Get("Content-Disposition"); cd != "" {
		if _, params, err := mime.ParseMediaType(cd); err == nil && params["filename"] != "" {
			return filestage.SanitizeFilename(params["filename"], "upload")
		}
	}
	return filestage.SanitizeFilename(path.Base(u.Path), "upload")
}

// ── download_file ─────────────────────────────────────────────────────────────

// DownloadFileInput is download_file's input schema.
type DownloadFileInput struct {
	// SessionID identifies the session container to copy the file out of.
	SessionID string `json:"session_id" jsonschema:"The session_id returned by create_session."`
	// Path is the file's location inside the container. A relative path
	// (no leading "/") is resolved against /workspace, so "output.mp4" and
	// "/workspace/output.mp4" are equivalent.
	Path string `json:"path" jsonschema:"Path to the file inside the session container to download, e.g. \"output.mp4\" (resolved relative to /workspace) or an absolute path. Must be a single regular file, not a directory."`
}

// DownloadFileOutput is what download_file returns on success. The file's
// bytes are NOT included — the caller retrieves them with a separate
// authenticated GET /files/{file_id} HTTP request, keeping file content out
// of the LLM context the same way upload_file's fetch-by-URI design does.
type DownloadFileOutput struct {
	// FileID identifies the staged file for the follow-up GET /files/{file_id}.
	FileID string `json:"file_id"`
	// FileURI is the complete, externally-reachable URL for the same file
	// (filesBaseURL(publicURL) + "/" + FileID) — omitted when the server
	// has no configured public_base_url. Callers that already know this
	// server's own URL-suffix convention can keep using the bare FileID;
	// this exists for generic callers (e.g. Miranda's URL-rooted-at-/files
	// download detector) that expect a ready-to-fetch address instead.
	FileURI string `json:"file_uri,omitempty"`
	// Filename is the sanitized base name of the downloaded file.
	Filename string `json:"filename"`
	// SizeBytes is the file's size.
	SizeBytes int64 `json:"size_bytes"`
	// MIMEType is the detected MIME type.
	MIMEType string `json:"mime_type"`
}

// filesBaseURL derives the base URL for this server's GET /files/{id}
// endpoint from config.Config.PublicBaseURL — a plain scheme+host+port
// prefix, unrelated to the MCP endpoint path — by appending "/files".
// Returns "" when publicURL is unset, so callers can treat that as "no
// file_uri available" rather than emitting a host-less, unusable URL.
func filesBaseURL(publicURL string) string {
	if publicURL == "" {
		return ""
	}
	return strings.TrimSuffix(publicURL, "/") + "/files"
}

func downloadFileHandler(
	mgr *sessions.Manager,
	downloadStager *filestage.Stager,
	publicURL string,
	logger *slog.Logger,
) mcp.ToolHandlerFor[DownloadFileInput, DownloadFileOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in DownloadFileInput) (*mcp.CallToolResult, DownloadFileOutput, error) {
		if strings.TrimSpace(in.SessionID) == "" {
			return nil, DownloadFileOutput{}, fmt.Errorf("download_file: session_id must not be empty")
		}
		if strings.TrimSpace(in.Path) == "" {
			return nil, DownloadFileOutput{}, fmt.Errorf("download_file: path must not be empty")
		}

		start := time.Now()
		hostTempPath, err := mgr.Download(ctx, in.SessionID, in.Path, downloadStager.MaxSize())
		if err != nil {
			return nil, DownloadFileOutput{}, fmt.Errorf("download_file: %w", err)
		}
		// hostTempPath's containing temp directory must be cleaned up on every
		// path out of this function — AdoptFile moves the file out on success,
		// but leaves the (now-empty) temp dir behind either way, and leaves the
		// file itself in place on its own error path.
		defer os.RemoveAll(filepath.Dir(hostTempPath))

		rec, err := downloadStager.AdoptFile(filepath.Base(in.Path), hostTempPath, "")
		if err != nil {
			return nil, DownloadFileOutput{}, fmt.Errorf("download_file: %w", err)
		}

		var fileURI string
		if base := filesBaseURL(publicURL); base != "" {
			fileURI = base + "/" + rec.ID
		}

		out := DownloadFileOutput{
			FileID:    rec.ID,
			FileURI:   fileURI,
			Filename:  rec.Filename,
			SizeBytes: rec.Size,
			MIMEType:  rec.MIMEType,
		}
		logger.Debug("download_file: staged from container",
			"session_id", in.SessionID,
			"container_path", in.Path,
			"file_id", rec.ID,
			"size_bytes", rec.Size,
			"duration_ms", time.Since(start).Milliseconds(),
		)

		// file_uri is inserted between file_id and filename only when
		// known — Miranda's existing plain-text parser reads each line by
		// its "key: " prefix, not by fixed position, so an extra line here
		// doesn't disturb the file_id/filename/size_bytes/mime_type fields
		// it already relies on.
		var fileURILine string
		if out.FileURI != "" {
			fileURILine = fmt.Sprintf("file_uri: %s\n", out.FileURI)
		}
		text := fmt.Sprintf(
			"file_id: %s\n%sfilename: %s\nsize_bytes: %d\nmime_type: %s\n"+
				"To retrieve the file content, make an authenticated HTTP GET request "+
				"to /files/%s (Authorization: Bearer <token>) on this MCP server's host.",
			out.FileID, fileURILine, out.Filename, out.SizeBytes, out.MIMEType, out.FileID,
		)
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: text}},
		}
		return result, out, nil
	}
}

// ── execute_in_session ────────────────────────────────────────────────────────

// ExecuteInSessionInput is execute_in_session's input schema, mirroring
// ExecuteCodeInput but with the addition of session_id.
type ExecuteInSessionInput struct {
	SessionID      string `json:"session_id" jsonschema:"The session_id returned by create_session."`
	Language       string `json:"language" jsonschema:"Interpreter to run the code with: must be \"python\" or \"bash\"."`
	Code           string `json:"code" jsonschema:"The source code to execute."`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" jsonschema:"Maximum seconds to let the code run before it is killed. Defaults to the server's configured default and is clamped to its configured maximum."`
}

// ExecuteInSessionOutput mirrors ExecuteCodeOutput for session-based execution.
type ExecuteInSessionOutput struct {
	ExitCode        int    `json:"exit_code"`
	TimedOut        bool   `json:"timed_out"`
	Stdout          string `json:"stdout"`
	Stderr          string `json:"stderr"`
	StdoutTruncated bool   `json:"stdout_truncated"`
	StderrTruncated bool   `json:"stderr_truncated"`
}

func executeInSessionHandler(mgr *sessions.Manager, cfg config.SessionsConfig, logger *slog.Logger) mcp.ToolHandlerFor[ExecuteInSessionInput, ExecuteInSessionOutput] {
	// Reuse the sandbox defaults for timeout defaulting/clamping — session
	// exec uses the same sandbox config for resource limits.
	return func(ctx context.Context, _ *mcp.CallToolRequest, in ExecuteInSessionInput) (*mcp.CallToolResult, ExecuteInSessionOutput, error) {
		if strings.TrimSpace(in.SessionID) == "" {
			return nil, ExecuteInSessionOutput{}, fmt.Errorf("execute_in_session: session_id must not be empty")
		}

		// Validate language the same way toRequest does for execute_code.
		lang := sessions.Language(strings.ToLower(strings.TrimSpace(in.Language)))
		switch lang {
		case sessions.LanguagePython, sessions.LanguageBash:
		default:
			return nil, ExecuteInSessionOutput{}, fmt.Errorf(
				"execute_in_session: language must be %q or %q, got %q",
				sessions.LanguagePython, sessions.LanguageBash, in.Language)
		}

		if strings.TrimSpace(in.Code) == "" {
			return nil, ExecuteInSessionOutput{}, fmt.Errorf("execute_in_session: code must not be empty")
		}

		// Reuse sandbox MaxCodeBytes/MaxTimeoutSeconds/DefaultTimeoutSeconds
		// from the same config that governs execute_code, so session execs are
		// bounded the same way as ephemeral execs (see toRequest in server.go).
		sandboxCfg := sandboxConfigFromManager(mgr)
		if len(in.Code) > sandboxCfg.MaxCodeBytes {
			return nil, ExecuteInSessionOutput{}, fmt.Errorf(
				"execute_in_session: code is %d bytes, which exceeds the %d byte limit", len(in.Code), sandboxCfg.MaxCodeBytes)
		}

		timeout := in.TimeoutSeconds
		if timeout <= 0 {
			timeout = sandboxCfg.DefaultTimeoutSeconds
		}
		if timeout > sandboxCfg.MaxTimeoutSeconds {
			timeout = sandboxCfg.MaxTimeoutSeconds
		}

		logger.Debug("execute_in_session: request",
			"session_id", in.SessionID,
			"language", lang,
			"timeout_seconds", timeout,
			"code_bytes", len(in.Code),
		)

		start := time.Now()
		res, err := mgr.Exec(ctx, in.SessionID, lang, in.Code, timeout)
		if err != nil {
			// Info-level summary (fact of call + language + duration), mirroring
			// execute_code's split in server.go: the full-code Debug line above
			// is too verbose/sensitive for the journal at logging.level=info.
			logger.Info("execute_in_session: call",
				"session_id", in.SessionID,
				"language", lang,
				"duration_ms", time.Since(start).Milliseconds(),
				"error", err,
			)
			logger.Debug("execute_in_session: error",
				"session_id", in.SessionID,
				"error", err,
				"duration_ms", time.Since(start).Milliseconds(),
			)
			return nil, ExecuteInSessionOutput{}, err
		}

		out := ExecuteInSessionOutput{
			ExitCode:        res.ExitCode,
			TimedOut:        res.TimedOut,
			Stdout:          res.Stdout,
			Stderr:          res.Stderr,
			StdoutTruncated: res.StdoutTruncated,
			StderrTruncated: res.StderrTruncated,
		}
		logger.Info("execute_in_session: call",
			"session_id", in.SessionID,
			"language", lang,
			"duration_ms", time.Since(start).Milliseconds(),
			"exit_code", out.ExitCode,
			"timed_out", out.TimedOut,
		)
		logger.Debug("execute_in_session: response",
			"session_id", in.SessionID,
			"exit_code", out.ExitCode,
			"timed_out", out.TimedOut,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: formatSessionResult(out)}},
		}
		return result, out, nil
	}
}

// sandboxConfigFromManager retrieves the SandboxConfig stored in the Manager
// for timeout defaulting. We expose a minimal accessor rather than storing
// a separate copy in this package.
func sandboxConfigFromManager(mgr *sessions.Manager) config.SandboxConfig {
	return mgr.SandboxConfig()
}

// formatSessionResult renders execute_in_session output as readable text,
// using the same layout as formatResult for execute_code.
func formatSessionResult(out ExecuteInSessionOutput) string {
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

// ── destroy_session ───────────────────────────────────────────────────────────

// DestroySessionInput is destroy_session's input schema.
type DestroySessionInput struct {
	SessionID string `json:"session_id" jsonschema:"The session_id returned by create_session."`
}

// DestroySessionOutput confirms destruction.
type DestroySessionOutput struct {
	Destroyed bool   `json:"destroyed"`
	SessionID string `json:"session_id"`
}

func destroySessionHandler(mgr *sessions.Manager, logger *slog.Logger) mcp.ToolHandlerFor[DestroySessionInput, DestroySessionOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in DestroySessionInput) (*mcp.CallToolResult, DestroySessionOutput, error) {
		if strings.TrimSpace(in.SessionID) == "" {
			return nil, DestroySessionOutput{}, fmt.Errorf("destroy_session: session_id must not be empty")
		}
		start := time.Now()
		if err := mgr.Destroy(ctx, in.SessionID); err != nil {
			// Info-level: destroy_session is an operational event (a container
			// going away) that should be visible in the journal at the default
			// logging.level=info, same reasoning as execute_code's Info line.
			logger.Info("destroy_session: call",
				"session_id", in.SessionID,
				"duration_ms", time.Since(start).Milliseconds(),
				"error", err,
			)
			return nil, DestroySessionOutput{}, fmt.Errorf("destroy_session: %w", err)
		}
		out := DestroySessionOutput{Destroyed: true, SessionID: in.SessionID}
		logger.Info("destroy_session: call",
			"session_id", in.SessionID,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		result := &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(
				"destroyed: true\nsession_id: %s\n", in.SessionID,
			)}},
		}
		return result, out, nil
	}
}

// ── /files HTTP handler ───────────────────────────────────────────────────────

// NewFileDownloadHandler returns an http.Handler for GET /files/{id} that
// streams a file staged by the download_file MCP tool back to the caller.
// The id path parameter is the file_id download_file returned.
//
// The staged file is NOT deleted after a successful GET — see filestage's
// package doc: a caller that needs to retry the download (e.g. after a
// network blip) can re-fetch the same file_id until the TTL sweeper removes
// it.
//
// logger records a mid-stream io.Copy failure (e.g. a disk read error, or
// the client disconnecting) — by the time streaming starts, headers are
// already committed, so an error at this point can no longer be reported to
// the client via http.Error; without logging it, such a failure would leave
// no trace anywhere.
func NewFileDownloadHandler(stager *filestage.Stager, logger *slog.Logger) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		rec, err := stager.Get(id)
		if err != nil {
			http.Error(w, fmt.Sprintf("GET /files/%s: %v", id, err), http.StatusNotFound)
			return
		}

		f, err := os.Open(rec.Path)
		if err != nil {
			http.Error(w, fmt.Sprintf("GET /files/%s: open staged file: %v", id, err), http.StatusInternalServerError)
			return
		}
		defer f.Close()

		w.Header().Set("Content-Type", rec.MIMEType)
		w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", rec.Filename))
		w.Header().Set("Content-Length", fmt.Sprintf("%d", rec.Size))
		w.WriteHeader(http.StatusOK)
		if _, err := io.Copy(w, f); err != nil {
			logger.Warn("GET /files/{id}: failed streaming file to client",
				"file_id", id,
				"error", err,
			)
		}
	})
}
