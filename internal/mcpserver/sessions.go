package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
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
//   - upload_file: copies a previously-staged file (by file_id) into a session
//   - download_file: copies a file out of a session into staging, for GET /files/{id}
//   - execute_in_session: runs code in a session container, preserving state
//   - destroy_session: stops and removes a session container
//
// mgr, uploadStager, and downloadStager must be non-nil (caller should only
// call this when sessions are enabled). uploadStager and downloadStager are
// deliberately separate [filestage.Stager] instances — see filestage's
// package doc — so uploads and downloads get independent size limits
// (config.StagedFilesConfig.MaxFileSizeBytes vs MaxDownloadSizeBytes).
// logger follows the same nil-falls-back-to-slog.Default() convention as New.
func RegisterSessionTools(
	server *mcp.Server,
	mgr *sessions.Manager,
	uploadStager *filestage.Stager,
	downloadStager *filestage.Stager,
	cfg config.SessionsConfig,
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
		Description: "Copy a previously-staged file (identified by file_id returned " +
			"from POST /files) into a session container's /workspace directory. " +
			"The file_id approach avoids putting large file contents into the LLM " +
			"context: the caller uploads the file to POST /files out-of-band and " +
			"only passes the small opaque file_id here. " +
			"Returns the path inside the container and any capability notes about " +
			"what tools may be needed to process the file type.",
	}, uploadFileHandler(mgr, uploadStager, cfg.StagedFiles, logger))

	mcp.AddTool(server, &mcp.Tool{
		Name: "download_file",
		Description: "Copy a file out of a session container (e.g. a video or image " +
			"you just converted with ffmpeg/Pillow) so the caller can retrieve it. " +
			"Give the path inside the container (e.g. \"output.mp4\", resolved " +
			"relative to /workspace, or an absolute path). Only a single regular " +
			"file is supported, not a directory — tar/zip a directory first via " +
			"execute_in_session if you need to return multiple files. " +
			"Returns a file_id; the caller must then make an authenticated HTTP " +
			"GET request to /files/<file_id> on this MCP server to fetch the actual " +
			"bytes — file content never travels through this tool call itself, " +
			"the same way upload_file avoids putting file content in the LLM context.",
	}, downloadFileHandler(mgr, downloadStager, logger))

	mcp.AddTool(server, &mcp.Tool{
		Name: "execute_in_session",
		Description: "Run bash or Python code inside an existing session container. " +
			"State is preserved between calls: installed packages, created files, " +
			"and environment persist. Working directory is /workspace, where " +
			"uploaded files land. Use pip install (bash) to install packages before " +
			"using them. Returns stdout, stderr, exit code, and timed_out. " +
			"Check /opt/scripts/ (ls /opt/scripts/, then <script> --help) " +
			"before hand-writing code for a common repeated task like audio " +
			"transcription: a pre-installed script there has usually " +
			"already been tuned to this sandbox's resource limits, and for " +
			"long-running tasks may support chunking across multiple calls.",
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

// UploadFileInput is upload_file's input schema. file_id comes from a prior
// POST /files HTTP call; the file's bytes never travel through the MCP tool
// call itself.
type UploadFileInput struct {
	// SessionID identifies the target session container.
	SessionID string `json:"session_id" jsonschema:"The session_id returned by create_session."`
	// FileID is the opaque identifier returned by POST /files. The server
	// looks up the file on disk by this ID and copies it into the container —
	// the file content never passes through the MCP tool call.
	FileID string `json:"file_id" jsonschema:"The file_id returned by POST /files (the HTTP upload endpoint)."`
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
	stager *filestage.Stager,
	sfCfg config.StagedFilesConfig,
	logger *slog.Logger,
) mcp.ToolHandlerFor[UploadFileInput, UploadFileOutput] {
	return func(ctx context.Context, _ *mcp.CallToolRequest, in UploadFileInput) (*mcp.CallToolResult, UploadFileOutput, error) {
		if strings.TrimSpace(in.SessionID) == "" {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: session_id must not be empty")
		}
		if strings.TrimSpace(in.FileID) == "" {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: file_id must not be empty")
		}

		// Verify session exists before touching the file.
		if _, ok := mgr.Get(in.SessionID); !ok {
			return nil, UploadFileOutput{}, fmt.Errorf(
				"upload_file: session %q not found — it may have expired or been destroyed", in.SessionID)
		}

		// Look up staged file.
		rec, err := stager.Get(in.FileID)
		if err != nil {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: %w", err)
		}

		// Defense-in-depth: re-validate size even though the HTTP handler
		// already enforced it — the config limit could have changed between
		// when the file was staged and now (unlikely but possible on reload).
		if rec.Size > sfCfg.MaxFileSizeBytes {
			stager.Delete(in.FileID)
			return nil, UploadFileOutput{}, fmt.Errorf(
				"upload_file: file %q is %d bytes, exceeding the %d-byte limit",
				rec.Filename, rec.Size, sfCfg.MaxFileSizeBytes)
		}

		start := time.Now()
		containerPath, err := mgr.Upload(ctx, in.SessionID, rec.Filename, rec.Path)
		if err != nil {
			return nil, UploadFileOutput{}, fmt.Errorf("upload_file: %w", err)
		}

		// File successfully copied — remove the staged copy so it doesn't
		// accumulate on disk. TTL sweeper would clean it up eventually, but
		// deleting now is cheaper and avoids confusion if the same file_id is
		// accidentally reused.
		stager.Delete(in.FileID)

		note := filestage.CapabilityNote(rec.MIMEType)
		out := UploadFileOutput{
			Path:           containerPath,
			Filename:       rec.Filename,
			SizeBytes:      rec.Size,
			MIMEType:       rec.MIMEType,
			CapabilityNote: note,
		}
		logger.Debug("upload_file: copied to container",
			"session_id", in.SessionID,
			"file_id", in.FileID,
			"container_path", containerPath,
			"size_bytes", rec.Size,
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
// authenticated GET /files/{file_id} HTTP request, mirroring how POST /files
// keeps upload_file's file content out of the LLM context.
type DownloadFileOutput struct {
	// FileID identifies the staged file for the follow-up GET /files/{file_id}.
	FileID string `json:"file_id"`
	// Filename is the sanitized base name of the downloaded file.
	Filename string `json:"filename"`
	// SizeBytes is the file's size.
	SizeBytes int64 `json:"size_bytes"`
	// MIMEType is the detected MIME type.
	MIMEType string `json:"mime_type"`
}

func downloadFileHandler(
	mgr *sessions.Manager,
	downloadStager *filestage.Stager,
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

		out := DownloadFileOutput{
			FileID:    rec.ID,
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

		text := fmt.Sprintf(
			"file_id: %s\nfilename: %s\nsize_bytes: %d\nmime_type: %s\n"+
				"To retrieve the file content, make an authenticated HTTP GET request "+
				"to /files/%s (Authorization: Bearer <token>) on this MCP server's host.",
			out.FileID, out.Filename, out.SizeBytes, out.MIMEType, out.FileID,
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

// fileUploadResponse is the JSON body returned by POST /files.
type fileUploadResponse struct {
	FileID    string `json:"file_id"`
	Filename  string `json:"filename"`
	SizeBytes int64  `json:"size_bytes"`
	MIMEType  string `json:"mime_type"`
}

// multipartMemoryThreshold is the maxMemory passed to ParseMultipartForm —
// deliberately small and independent of maxFileSizeBytes, so any file near
// the size limit gets spooled to a temp file on disk by the multipart parser
// itself rather than fully buffered in memory. Reading it back out via
// io.ReadAll below then holds only that one in-memory copy, not a second
// full copy on top of what ParseMultipartForm already buffered.
const multipartMemoryThreshold = 1 << 20 // 1MB

// NewFileUploadHandler returns an http.Handler for POST /files that accepts
// a multipart/form-data upload (field name "file") and stages the file via
// stager. The response is JSON with file_id, filename, size_bytes, and
// mime_type. The file_id is what callers pass to the upload_file MCP tool.
//
// maxBodyBytes is enforced as an http.MaxBytesReader limit on the request
// body; it should be set to maxFileSizeBytes + a small overhead for the
// multipart framing.
func NewFileUploadHandler(stager *filestage.Stager, maxFileSizeBytes int64) http.Handler {
	// Add headroom over the per-file limit for multipart framing overhead
	// (boundary, headers, etc.) — 64KB is generous for that.
	maxBodyBytes := maxFileSizeBytes + 64*1024

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Cap the request body so an oversized upload is rejected before the
		// entire body is read into memory.
		r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

		if err := r.ParseMultipartForm(multipartMemoryThreshold); err != nil {
			http.Error(w, fmt.Sprintf("POST /files: parse multipart form: %v", err), http.StatusBadRequest)
			return
		}

		file, header, err := r.FormFile("file")
		if err != nil {
			http.Error(w, "POST /files: missing \"file\" field in multipart form", http.StatusBadRequest)
			return
		}
		defer file.Close()

		// io.ReadAll correctly surfaces any read error (e.g. a spooled temp
		// file hiccup) as a failed request. The previous hand-rolled loop
		// broke out on ANY non-nil error from Read, not just io.EOF, which
		// silently staged truncated content as though the upload had
		// succeeded.
		data, err := io.ReadAll(file)
		if err != nil {
			http.Error(w, fmt.Sprintf("POST /files: read uploaded file: %v", err), http.StatusBadRequest)
			return
		}

		// Stage the file. Stage enforces the per-file size limit independently,
		// so if the multipart body contained multiple files the limit still
		// applies per-file, not just to the aggregate body.
		rec, err := stager.Stage(header.Filename, data, header.Header.Get("Content-Type"))
		if err != nil {
			http.Error(w, fmt.Sprintf("POST /files: %v", err), http.StatusRequestEntityTooLarge)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(fileUploadResponse{
			FileID:    rec.ID,
			Filename:  rec.Filename,
			SizeBytes: rec.Size,
			MIMEType:  rec.MIMEType,
		})
	})
}

// NewFileDownloadHandler returns an http.Handler for GET /files/{id} that
// streams a file staged by the download_file MCP tool back to the caller.
// The id path parameter is the file_id download_file returned.
//
// Unlike POST /files' upload_file counterpart, the staged file is NOT
// deleted after a successful GET — see filestage's package doc: a caller
// that needs to retry the download (e.g. after a network blip) can re-fetch
// the same file_id until the TTL sweeper removes it.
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
