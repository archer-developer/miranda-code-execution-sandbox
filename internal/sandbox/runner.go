package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
)

// Runner is the Docker-backed Executor: every call runs `docker run` against
// a fresh, hardened, network-isolated container built from
// docker/sandbox.Dockerfile (see runArgv), piping Request.Code over stdin
// and never through argv or environment variables. It talks to whichever
// Docker daemon is reachable via the ambient `docker` CLI/socket — see
// CLAUDE.md for why this process itself is not containerized (no
// Docker-out-of-Docker).
type Runner struct {
	cfg config.SandboxConfig
	sem chan struct{}
}

// NewRunner builds a Runner bounded to at most cfg.MaxConcurrent simultaneous
// containers, so the host stays protected from resource exhaustion even
// though each individual container is itself resource-capped.
func NewRunner(cfg config.SandboxConfig) *Runner {
	return &Runner{
		cfg: cfg,
		sem: make(chan struct{}, cfg.MaxConcurrent),
	}
}

var _ Executor = (*Runner)(nil)

// Execute validates req against r.cfg, waits for a free concurrency slot
// (respecting ctx), then runs the code in a fresh ephemeral container and
// waits for it to finish or hit its deadline.
func (r *Runner) Execute(ctx context.Context, req Request) (Result, error) {
	if err := validateRequest(req, r.cfg); err != nil {
		return Result{}, err
	}

	select {
	case r.sem <- struct{}{}:
	case <-ctx.Done():
		return Result{}, ctx.Err()
	}
	defer func() { <-r.sem }()

	name := newContainerName()
	args, err := runArgv(r.cfg, name, req.Language)
	if err != nil {
		return Result{}, err
	}

	runCtx, cancel := context.WithTimeout(ctx, time.Duration(req.TimeoutSeconds)*time.Second)
	defer cancel()

	cmd := exec.CommandContext(runCtx, "docker", args...)
	cmd.Stdin = strings.NewReader(req.Code)

	stdout := &limitedBuffer{limit: r.cfg.MaxOutputBytes}
	stderr := &limitedBuffer{limit: r.cfg.MaxOutputBytes}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	// The watcher makes sure the *container* actually stops on timeout, not
	// just the local `docker run` client process: exec.CommandContext only
	// kills the client, which alone would leave an orphaned container
	// running server-side since it was started with --rm (removed on exit,
	// not on client disconnect).
	done := make(chan struct{})
	go func() {
		select {
		case <-runCtx.Done():
			killContainer(name)
		case <-done:
		}
	}()

	runErr := cmd.Run()
	close(done)

	result := Result{
		Stdout:          stdout.String(),
		Stderr:          stderr.String(),
		StdoutTruncated: stdout.truncated,
		StderrTruncated: stderr.truncated,
	}

	if runCtx.Err() != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		result.TimedOut = true
		result.ExitCode = -1
		return result, nil
	}
	if ctx.Err() != nil {
		// Caller's own context was canceled (e.g. server shutting down),
		// not our per-request timeout — surface as an error rather than a
		// completed-but-timed-out result.
		return Result{}, ctx.Err()
	}

	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		result.ExitCode = exitErr.ExitCode()
		return result, nil
	}
	if runErr != nil {
		return Result{}, fmt.Errorf("sandbox: docker run: %w", runErr)
	}

	result.ExitCode = 0
	return result, nil
}

// killContainerRetryInterval is how often killContainer retries `docker
// kill` while it keeps failing.
const killContainerRetryInterval = 200 * time.Millisecond

// killContainer force-stops the named container, retrying within a 5s
// budget rather than issuing a single attempt: `docker run` creates and
// starts a container asynchronously, so if the timeout fires in the brief
// window before the container is actually in the "running" state,
// `docker kill` fails with "is not running" — a single-shot attempt would
// silently leave that container to run past its configured deadline
// instead of being bounded by it, which defeats the point of the timeout.
func killContainer(name string) {
	killCtx, killCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer killCancel()

	for {
		if err := exec.CommandContext(killCtx, "docker", killArgv(name)...).Run(); err == nil {
			return
		}
		select {
		case <-killCtx.Done():
			return
		case <-time.After(killContainerRetryInterval):
		}
	}
}

// validateRequest is Runner's own defense-in-depth check: internal/mcpserver
// already defaults/clamps TimeoutSeconds and enforces MaxCodeBytes before
// building a Request, but Executor is a public interface and Runner
// shouldn't trust an arbitrary caller to have done that correctly.
func validateRequest(req Request, cfg config.SandboxConfig) error {
	switch req.Language {
	case LanguagePython, LanguageBash:
	default:
		return fmt.Errorf("sandbox: unsupported language %q (must be %q or %q)", req.Language, LanguagePython, LanguageBash)
	}
	if req.Code == "" {
		return errors.New("sandbox: code must not be empty")
	}
	if len(req.Code) > cfg.MaxCodeBytes {
		return fmt.Errorf("sandbox: code exceeds max_code_bytes (%d > %d)", len(req.Code), cfg.MaxCodeBytes)
	}
	if req.TimeoutSeconds < 1 || req.TimeoutSeconds > cfg.MaxTimeoutSeconds {
		return fmt.Errorf("sandbox: timeout_seconds must be between 1 and %d, got %d", cfg.MaxTimeoutSeconds, req.TimeoutSeconds)
	}
	return nil
}
