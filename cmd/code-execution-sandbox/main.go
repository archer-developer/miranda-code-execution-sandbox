// Command code-execution-sandbox is the service's entrypoint: it loads
// config.yaml, builds the Docker-backed sandbox runner, wires it into an MCP
// server exposed over Streamable HTTP behind a bearer token, and serves
// until interrupted. It runs host-native — no Docker for the process
// itself, see CLAUDE.md — and talks to the local Docker daemon to spawn
// ephemeral execution containers.
//
// When sessions.enabled (default: true), it also starts a session manager and
// registers five additional MCP tools (create_session, upload_file,
// download_file, execute_in_session, destroy_session) plus a GET /files/{id}
// HTTP endpoint for retrieving files staged after download out of a session
// container. upload_file has no matching upload HTTP endpoint — it fetches a
// caller-hosted file_uri directly instead of having files pushed here, see
// internal/filestage's package doc.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/envfile"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/filestage"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/httpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/mcpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sandbox"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sessions"
)

const (
	dotEnvPath        = ".env"
	defaultConfigPath = "config/config.yaml"
	shutdownTimeout   = 10 * time.Second
	// debugLogDir/debugLogFile hold the split-off debug-level log (see
	// buildLogger) — a relative path so it lands under the app's own
	// directory both in a local checkout and under systemd's
	// WorkingDirectory on the server (scripts/deploy.sh), the same
	// "app-folder-relative" convention config's default paths already use.
	debugLogDir  = "logs"
	debugLogFile = "debug.log"
)

func main() {
	// Bootstrap logger: no config.yaml is loaded yet, so this is the only
	// logger that exists for the handful of messages between here and a
	// successful config.Load.
	logger := slog.New(slog.NewTextHandler(os.Stdout, nil))

	if err := envfile.Load(dotEnvPath); err != nil {
		logger.Warn("failed to load .env, continuing with the process environment as-is", "error", err)
	}

	cfgPath := defaultConfigPath
	if v := os.Getenv("SANDBOX_CONFIG"); v != "" {
		cfgPath = v
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		logger.Error("fatal", "error", err)
		os.Exit(1)
	}

	realLogger, closeLogger, err := buildLogger(cfg.Logging)
	if err != nil {
		logger.Error("fatal", "error", err)
		os.Exit(1)
	}
	defer closeLogger()
	logger = realLogger

	if err := run(cfg, logger); err != nil {
		logger.Error("fatal", "error", err)
		os.Exit(1)
	}
}

// buildLogger replaces the bootstrap logger with one honoring
// cfg.Logging.Level, same split as Miranda's cmd/miranda/main.go
// setupLogging: a config-free bootstrap logger for the handful of messages
// before config.Load, then the real one once the configured level is known.
// slog.Level.UnmarshalText already accepts "debug"/"info"/"warn"/"error"
// case-insensitively, so there's no need for custom parsing here.
//
// Info-and-above always goes to stdout, which lands in the systemd journal
// (see .claude/skills/deploy) — that's the operational log an admin tails
// live. Debug records are routed to logs/debug.log instead of stdout: they
// include the full submitted code on every execute_code call (see
// mcpserver.newHandler), which would otherwise flood the journal and put
// sensitive/verbose payloads somewhere every `journalctl` reader sees them.
// The file is only opened when logging.level is actually "debug" — at
// info/warn/error, no debug records can ever be enabled, so there's nothing
// to route and creating an empty file every run would just be noise.
// The returned close func closes that file and is a no-op when it was never
// opened; callers should defer it.
func buildLogger(cfg config.LoggingConfig) (*slog.Logger, func(), error) {
	noop := func() {}

	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Level)); err != nil {
		return nil, noop, fmt.Errorf("main: invalid logging.level %q: %w", cfg.Level, err)
	}

	stdoutLevel := level
	if stdoutLevel < slog.LevelInfo {
		stdoutLevel = slog.LevelInfo
	}
	stdoutHandler := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: stdoutLevel})

	if level > slog.LevelDebug {
		return slog.New(stdoutHandler), noop, nil
	}

	if err := os.MkdirAll(debugLogDir, 0o755); err != nil {
		return nil, noop, fmt.Errorf("main: create debug log dir %s: %w", debugLogDir, err)
	}
	debugPath := filepath.Join(debugLogDir, debugLogFile)
	debugWriter, err := os.OpenFile(debugPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, noop, fmt.Errorf("main: open debug log %s: %w", debugPath, err)
	}
	debugHandler := slog.NewTextHandler(debugWriter, &slog.HandlerOptions{Level: slog.LevelDebug})

	handler := &levelSplitHandler{stdout: stdoutHandler, debugFile: debugHandler}
	return slog.New(handler), func() { _ = debugWriter.Close() }, nil
}

// levelSplitHandler sends each record to exactly one of two handlers based
// on its level: Debug records go to debugFile, everything else (Info and
// above) goes to stdout. See buildLogger for why the split exists.
type levelSplitHandler struct {
	stdout    slog.Handler
	debugFile slog.Handler
}

func (h *levelSplitHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.stdout.Enabled(ctx, level) || h.debugFile.Enabled(ctx, level)
}

func (h *levelSplitHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Level < slog.LevelInfo {
		return h.debugFile.Handle(ctx, r)
	}
	return h.stdout.Handle(ctx, r)
}

func (h *levelSplitHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &levelSplitHandler{stdout: h.stdout.WithAttrs(attrs), debugFile: h.debugFile.WithAttrs(attrs)}
}

func (h *levelSplitHandler) WithGroup(name string) slog.Handler {
	return &levelSplitHandler{stdout: h.stdout.WithGroup(name), debugFile: h.debugFile.WithGroup(name)}
}

// run wires the configured components together and serves until the process
// receives SIGINT/SIGTERM. It fails fast (before ever listening) if the
// configured auth token env var isn't set — a code-execution service with
// no working auth is worse than one that refuses to start, since
// httpserver.requireBearerToken already fails closed on an empty token, so
// starting anyway would just serve a permanently-401ing endpoint. It also
// fails fast if sessions are enabled with no public_base_url configured —
// same reasoning, different field: download_file would still "work" but
// every downloaded file would be unretrievable by any caller relying on
// file_uri (there is no bare-file_id fallback path anymore), which is a
// worse failure mode than refusing to start. This lives here rather than in
// config.validate() because it's a "must be genuinely set for this
// deployment" check, not a config-shape one — see PublicBaseURL's doc
// comment, mirroring how AuthTokenEnv's actual env-var value is checked
// here too, not in validate().
func run(cfg config.Config, logger *slog.Logger) error {
	token := os.Getenv(cfg.AuthTokenEnv)
	if token == "" {
		return fmt.Errorf("main: environment variable %s (named by auth_token_env) is not set — refusing to start with no auth token configured", cfg.AuthTokenEnv)
	}
	if cfg.Sessions.Enabled && cfg.PublicBaseURL == "" {
		return fmt.Errorf("main: public_base_url is not configured — refusing to start with sessions enabled and no way for download_file to report a usable file_uri")
	}

	runner := sandbox.NewRunner(cfg.Sandbox)
	server := mcpserver.New(runner, cfg.Sandbox, cfg.ScriptsDir, logger)

	// Session manager and the download file stager — wired up only when
	// sessions are enabled. A nil fileDownloadHandler means GET /files/{id}
	// is not registered (httpserver.New checks it independently). There is
	// no upload-side Stager: upload_file fetches a caller-hosted file_uri
	// directly instead of having files staged here — see
	// internal/filestage's package doc.
	var fileDownloadHandler http.Handler
	if cfg.Sessions.Enabled {
		sfCfg := cfg.Sessions.StagedFiles
		ttl := time.Duration(sfCfg.TTLMinutes) * time.Minute

		downloadStager, err := filestage.NewStager(
			filepath.Join(sfCfg.StorageDir, "downloads"), sfCfg.MaxDownloadSizeBytes, sfCfg.MaxStagedFiles, ttl, logger)
		if err != nil {
			return fmt.Errorf("main: init download file stager: %w", err)
		}

		mgr := sessions.NewManager(cfg.Sessions, cfg.Sandbox, logger)

		mcpserver.RegisterSessionTools(server, mgr, downloadStager, cfg.Sessions, cfg.PublicBaseURL, cfg.ScriptsDir, logger)
		fileDownloadHandler = mcpserver.NewFileDownloadHandler(downloadStager, logger)

		logger.Info("sessions enabled",
			"max_concurrent", cfg.Sessions.MaxConcurrent,
			"idle_timeout_minutes", cfg.Sessions.IdleTimeoutMinutes,
			"max_upload_size_mb", sfCfg.MaxFileSizeBytes/(1024*1024),
			"max_download_size_mb", sfCfg.MaxDownloadSizeBytes/(1024*1024),
		)

		// Clean up sessions and staged files on shutdown.
		defer func() {
			logger.Info("sessions: shutting down — destroying all active sessions")
			mgr.Close()
			downloadStager.Close()
		}()
	}

	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)
	handler := httpserver.New(mcpHandler, fileDownloadHandler, token)
	httpServer := &http.Server{Addr: cfg.HTTPAddr, Handler: handler}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	return serveUntilInterrupted(ctx, httpServer, logger)
}

func serveUntilInterrupted(ctx context.Context, httpServer *http.Server, logger *slog.Logger) error {
	errCh := make(chan error, 1)
	go func() {
		logger.Info("listening", "addr", httpServer.Addr)
		errCh <- httpServer.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
		logger.Info("shutting down")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		return httpServer.Shutdown(shutdownCtx)
	}
}
