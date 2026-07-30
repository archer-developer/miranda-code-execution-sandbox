// Command code-execution-sandbox is the service's entrypoint: it loads
// config.yaml, builds the Docker-backed sandbox runner, wires it into an MCP
// server exposed over Streamable HTTP behind a bearer token, and serves
// until interrupted. It runs host-native — no Docker for the process
// itself, see CLAUDE.md — and talks to the local Docker daemon to spawn
// ephemeral execution containers.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/envfile"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/httpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/mcpserver"
	"github.com/archer-developer/miranda-code-execution-sandbox/internal/sandbox"
)

const (
	dotEnvPath        = ".env"
	defaultConfigPath = "config/config.yaml"
	shutdownTimeout   = 10 * time.Second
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

	realLogger, err := buildLogger(cfg.Logging)
	if err != nil {
		logger.Error("fatal", "error", err)
		os.Exit(1)
	}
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
func buildLogger(cfg config.LoggingConfig) (*slog.Logger, error) {
	var level slog.Level
	if err := level.UnmarshalText([]byte(cfg.Level)); err != nil {
		return nil, fmt.Errorf("main: invalid logging.level %q: %w", cfg.Level, err)
	}
	return slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level})), nil
}

// run wires the configured components together and serves until the process
// receives SIGINT/SIGTERM. It fails fast (before ever listening) if the
// configured auth token env var isn't set — a code-execution service with
// no working auth is worse than one that refuses to start, since
// httpserver.requireBearerToken already fails closed on an empty token, so
// starting anyway would just serve a permanently-401ing endpoint.
func run(cfg config.Config, logger *slog.Logger) error {
	token := os.Getenv(cfg.AuthTokenEnv)
	if token == "" {
		return fmt.Errorf("main: environment variable %s (named by auth_token_env) is not set — refusing to start with no auth token configured", cfg.AuthTokenEnv)
	}

	runner := sandbox.NewRunner(cfg.Sandbox)
	server := mcpserver.New(runner, cfg.Sandbox, logger)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, nil)

	handler := httpserver.New(mcpHandler, token)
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
