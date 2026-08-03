package sessions

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
)

// ErrNotFound is returned by Get and operation methods when the session ID
// does not exist (or has already been destroyed).
var ErrNotFound = errors.New("sessions: session not found")

// sessionEntry is the internal record kept for each live session. Session (the
// exported type) is embedded so Get/List can return it cheaply, while
// LastActiveAt must be mutable and is tracked under the Manager's mutex.
type sessionEntry struct {
	Session
}

// Manager creates, tracks, and destroys long-lived session containers. It
// enforces a maximum number of concurrent sessions and an idle timeout,
// running a background sweeper to reap idle sessions automatically.
//
// All exported methods are safe for concurrent use.
type Manager struct {
	cfg        config.SessionsConfig
	sandboxCfg config.SandboxConfig
	maxOutput  int // max bytes per exec stdout/stderr, from sandbox config

	mu       sync.RWMutex
	sessions map[string]*sessionEntry

	logger  *slog.Logger
	stopCh  chan struct{}
	stopped chan struct{}
}

// SandboxConfig returns the sandbox configuration the Manager was created with.
// Used by mcpserver to apply the same timeout defaults and clamps for
// execute_in_session as are applied for execute_code.
func (m *Manager) SandboxConfig() config.SandboxConfig {
	return m.sandboxCfg
}

// NewManager creates a Manager and starts the background idle sweeper.
// Call [Manager.Close] on server shutdown to stop the sweeper and destroy all
// live sessions.
func NewManager(cfg config.SessionsConfig, sandboxCfg config.SandboxConfig, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.Default()
	}
	m := &Manager{
		cfg:        cfg,
		sandboxCfg: sandboxCfg,
		maxOutput:  sandboxCfg.MaxOutputBytes,
		sessions:   make(map[string]*sessionEntry),
		logger:     logger,
		stopCh:     make(chan struct{}),
		stopped:    make(chan struct{}),
	}
	go m.sweep()
	return m
}

// Create starts a new session container and registers it. The container runs
// as user 65532 with cap-drop=ALL, no-new-privileges, and the sandbox's
// memory/cpu/pids limits, but with network enabled (for pip install) and a
// writable /workspace directory (see sessionRunArgv for the full flag set).
//
// Returns an error if the number of live sessions is already at
// cfg.MaxConcurrent, or if docker run fails.
func (m *Manager) Create(ctx context.Context) (Session, error) {
	id := newSessionID()
	containerName := "miranda-sess-" + id

	// Check the concurrency limit and reserve this session's slot in the same
	// critical section: checking, unlocking, and only inserting after the
	// (slow) docker run + workspace setup below would let concurrent Create
	// calls all observe len(m.sessions) < MaxConcurrent and all proceed,
	// overshooting the cap. Reserving a placeholder now makes the count
	// accurate for any concurrent caller immediately; it's replaced with the
	// full entry (or removed on error) once the container is actually up.
	m.mu.Lock()
	if len(m.sessions) >= m.cfg.MaxConcurrent {
		m.mu.Unlock()
		return Session{}, fmt.Errorf(
			"sessions: at maximum concurrent session limit (%d); destroy a session first",
			m.cfg.MaxConcurrent)
	}
	m.sessions[id] = &sessionEntry{Session: Session{ID: id, ContainerName: containerName}}
	m.mu.Unlock()

	args := sessionRunArgv(m.cfg, m.sandboxCfg, containerName)
	cmd := exec.CommandContext(ctx, "docker", args...)
	out, err := cmd.Output()
	if err != nil {
		m.mu.Lock()
		delete(m.sessions, id)
		m.mu.Unlock()
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			return Session{}, fmt.Errorf("sessions: docker run failed: %w: %s", err, strings.TrimSpace(string(exitErr.Stderr)))
		}
		return Session{}, fmt.Errorf("sessions: docker run: %w", err)
	}

	// docker run --detach prints the full container ID on stdout.
	_ = out // we address the container by name, not ID

	// Ensure /workspace exists and is accessible by user 65532.
	//
	// Images built from docker/sandbox.Dockerfile after the /workspace
	// addition already have this directory owned by 65532, so the mkdir is a
	// no-op. For pre-existing images (e.g. in CI or on a server that hasn't
	// rebuilt yet), we create it here as a belt-and-suspenders measure.
	//
	// We exec as root (-u 0) because user 65532 can't create a top-level
	// directory — / is owned by root. We use chmod 777 rather than chown
	// because chown to an arbitrary UID requires CAP_CHOWN which
	// --cap-drop=ALL removes even from root; chmod by the file owner (root
	// here, having just created the dir) does NOT require CAP_FOWNER.
	// 777 means user 65532 (and any other user) can read, write, and execute
	// inside /workspace. For a session container (network-accessible personal
	// workspace), this is acceptable.
	setupCmd := exec.CommandContext(ctx, "docker", "exec", "-u", "0",
		containerName, "sh", "-c", "mkdir -p /workspace && chmod 777 /workspace")
	if setupOut, setupErr := setupCmd.CombinedOutput(); setupErr != nil {
		// Log but don't fail — if the image already has /workspace (from
		// Dockerfile) the exec may still work. If it doesn't, the first Exec
		// call will produce a clear "chdir: no such file or directory" error.
		m.logger.Warn("sessions: workspace setup exec failed (continuing; image may already have /workspace)",
			"container", containerName,
			"error", setupErr,
			"output", strings.TrimSpace(string(setupOut)),
		)
	}

	now := time.Now()
	entry := &sessionEntry{
		Session: Session{
			ID:            id,
			ContainerName: containerName,
			WorkspacePath: WorkspacePath,
			CreatedAt:     now,
			LastActiveAt:  now,
		},
	}

	m.mu.Lock()
	m.sessions[id] = entry
	m.mu.Unlock()

	m.logger.Info("sessions: created session",
		"session_id", id,
		"container", containerName,
	)
	return entry.Session, nil
}

// Get returns the Session for the given ID. Returns ErrNotFound if the session
// does not exist or has been destroyed. Does not update LastActiveAt — use
// Exec or Upload for activity-tracked operations.
func (m *Manager) Get(id string) (Session, bool) {
	m.mu.RLock()
	entry, ok := m.sessions[id]
	m.mu.RUnlock()
	if !ok {
		return Session{}, false
	}
	return entry.Session, true
}

// List returns a snapshot of all live sessions, in no particular order.
func (m *Manager) List() []Session {
	m.mu.RLock()
	out := make([]Session, 0, len(m.sessions))
	for _, e := range m.sessions {
		out = append(out, e.Session)
	}
	m.mu.RUnlock()
	return out
}

// Upload copies a host file at srcPath into the session container's /workspace
// directory as filename. Returns the path inside the container
// (/workspace/<filename>) on success.
//
// The file must already exist on the host (typically written there by the
// filestage package). LastActiveAt is updated on success.
func (m *Manager) Upload(ctx context.Context, sessionID, filename, srcPath string) (string, error) {
	m.mu.RLock()
	entry, ok := m.sessions[sessionID]
	m.mu.RUnlock()
	if !ok {
		return "", ErrNotFound
	}

	containerPath := WorkspacePath + "/" + filename
	dst := entry.ContainerName + ":" + containerPath

	cmd := exec.CommandContext(ctx, "docker", "cp", srcPath, dst)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("sessions: docker cp to %s: %w: %s", dst, err, strings.TrimSpace(string(out)))
	}

	m.mu.Lock()
	if e, still := m.sessions[sessionID]; still {
		e.LastActiveAt = time.Now()
	}
	m.mu.Unlock()

	m.logger.Debug("sessions: uploaded file",
		"session_id", sessionID,
		"container_path", containerPath,
	)
	return containerPath, nil
}

// Download copies containerPath (a path inside the session's container) out
// to a new temporary file on the host and returns that host path. The
// caller takes ownership of the returned file — the intended next step is
// [filestage.Stager.AdoptFile] — and is responsible for removing it (and its
// containing temp directory) on any error path, since Download itself has
// no way to know whether the caller succeeds in adopting the file.
//
// If containerPath doesn't start with "/", it is resolved relative to
// WorkspacePath, mirroring how Upload always targets /workspace/<filename> —
// so "output.mp4" and "/workspace/output.mp4" are equivalent.
//
// maxSizeBytes is checked via `docker exec ... stat` BEFORE any bytes are
// copied out — a size limit that only rejected the file after a `docker cp`
// had already completed would still pay for the full copy's disk I/O and
// time on an oversized file, defeating the point of having a limit at all.
// The same in-container stat also rejects directories up front. A second,
// cheaper os.Stat of the copied host file remains afterward as
// defense-in-depth against a TOCTOU race (the container-side file changing
// between the stat and the copy) — mirroring this codebase's existing
// double-validation convention (see CLAUDE.md on sandbox.Runner).
//
// Returns an error if the session doesn't exist, containerPath doesn't exist
// in the container, containerPath resolves to a directory, or the file
// exceeds maxSizeBytes — v1 only supports downloading a single regular file;
// a caller that needs a whole directory should tar/zip it first via
// execute_in_session and download the resulting archive. LastActiveAt is
// updated on success.
func (m *Manager) Download(ctx context.Context, sessionID, containerPath string, maxSizeBytes int64) (string, error) {
	m.mu.RLock()
	entry, ok := m.sessions[sessionID]
	m.mu.RUnlock()
	if !ok {
		return "", ErrNotFound
	}

	if !strings.HasPrefix(containerPath, "/") {
		containerPath = path.Join(WorkspacePath, containerPath)
	}

	if err := checkDownloadable(ctx, entry.ContainerName, containerPath, maxSizeBytes); err != nil {
		return "", err
	}

	tempDir, err := os.MkdirTemp("", "sandbox-download-*")
	if err != nil {
		return "", fmt.Errorf("sessions: create temp dir for download: %w", err)
	}

	// Name the destination explicitly (docker cp's destination-is-a-file
	// form) rather than pointing docker cp at tempDir itself, so the result
	// path is known up front instead of re-derived from docker cp's own
	// naming behavior.
	destPath := filepath.Join(tempDir, path.Base(containerPath))
	src := entry.ContainerName + ":" + containerPath

	cmd := exec.CommandContext(ctx, "docker", "cp", src, destPath)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.RemoveAll(tempDir)
		return "", fmt.Errorf("sessions: docker cp from %s: %w: %s", src, err, strings.TrimSpace(string(out)))
	}

	info, err := os.Stat(destPath)
	if err != nil {
		_ = os.RemoveAll(tempDir)
		return "", fmt.Errorf("sessions: stat downloaded file: %w", err)
	}
	if info.IsDir() {
		_ = os.RemoveAll(tempDir)
		return "", fmt.Errorf(
			"sessions: %q is a directory — download_file only supports single files; tar/zip it first via execute_in_session",
			containerPath)
	}
	if info.Size() > maxSizeBytes {
		_ = os.RemoveAll(tempDir)
		return "", fmt.Errorf(
			"sessions: %q is %d bytes, exceeding the %d-byte download limit",
			containerPath, info.Size(), maxSizeBytes)
	}

	m.mu.Lock()
	if e, still := m.sessions[sessionID]; still {
		e.LastActiveAt = time.Now()
	}
	m.mu.Unlock()

	m.logger.Debug("sessions: downloaded file",
		"session_id", sessionID,
		"container_path", containerPath,
		"host_path", destPath,
	)
	return destPath, nil
}

// checkDownloadable stats containerPath inside the still-running container
// (via `docker exec ... stat`, coreutils' stat is present in the runtime
// image the same way `timeout` is) and rejects it before Download copies a
// single byte out: a directory, or a file over maxSizeBytes, is refused here
// rather than after paying for a full docker cp. "%s %F" prints the size in
// bytes and a long-form file type ("regular file", "directory", ...);
// checking for "directory" as a substring also catches "regular empty file"
// and similar variants without needing an exact-match table of stat's
// possible %F strings.
func checkDownloadable(ctx context.Context, containerName, containerPath string, maxSizeBytes int64) error {
	cmd := exec.CommandContext(ctx, "docker", "exec", containerName,
		"stat", "-c", "%s %F", containerPath)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("sessions: %q not found in container: %w: %s",
			containerPath, err, strings.TrimSpace(string(out)))
	}

	fields := strings.SplitN(strings.TrimSpace(string(out)), " ", 2)
	if len(fields) != 2 {
		return fmt.Errorf("sessions: unexpected stat output for %q: %q", containerPath, strings.TrimSpace(string(out)))
	}
	size, err := strconv.ParseInt(fields[0], 10, 64)
	if err != nil {
		return fmt.Errorf("sessions: parse size from stat output for %q: %w", containerPath, err)
	}
	if strings.Contains(fields[1], "directory") {
		return fmt.Errorf(
			"sessions: %q is a directory — download_file only supports single files; tar/zip it first via execute_in_session",
			containerPath)
	}
	if size > maxSizeBytes {
		return fmt.Errorf(
			"sessions: %q is %d bytes, exceeding the %d-byte download limit",
			containerPath, size, maxSizeBytes)
	}
	return nil
}

// validateExec is Manager's own defense-in-depth check, mirroring
// sandbox.Runner.validateRequest: internal/mcpserver/sessions.go already
// enforces code size and timeout bounds before calling Exec, but Manager is
// a public type any caller could invoke directly, so it shouldn't trust that
// every caller did that validation correctly (see CLAUDE.md's "don't
// collapse these into a single validation pass").
func validateExec(code string, timeoutSecs int, cfg config.SandboxConfig) error {
	if code == "" {
		return errors.New("sessions: code must not be empty")
	}
	if len(code) > cfg.MaxCodeBytes {
		return fmt.Errorf("sessions: code exceeds max_code_bytes (%d > %d)", len(code), cfg.MaxCodeBytes)
	}
	if timeoutSecs < 1 || timeoutSecs > cfg.MaxTimeoutSeconds {
		return fmt.Errorf("sessions: timeout_seconds must be between 1 and %d, got %d", cfg.MaxTimeoutSeconds, timeoutSecs)
	}
	return nil
}

// Exec runs code inside the session container using docker exec. The container
// must already be running (i.e. Create was called). Code is piped to the
// interpreter via stdin, never via argv.
//
// Timeout is enforced by the coreutils `timeout` command running inside the
// container (exit code 124 = timeout). An outer context deadline set to
// timeout+5s acts as a safety net in case `timeout` itself fails.
//
// LastActiveAt is updated both when the call starts and when it finishes, so
// a long-running Exec keeps the session "active" for the idle sweeper's
// purposes throughout — updating only on completion would let the sweeper
// destroy the container out from under a call that started just before the
// idle deadline but hasn't returned yet.
func (m *Manager) Exec(ctx context.Context, sessionID string, lang Language, code string, timeoutSecs int) (ExecResult, error) {
	if err := validateExec(code, timeoutSecs, m.sandboxCfg); err != nil {
		return ExecResult{}, err
	}

	m.mu.Lock()
	entry, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return ExecResult{}, ErrNotFound
	}
	entry.LastActiveAt = time.Now()
	m.mu.Unlock()

	args, err := sessionExecArgv(entry.ContainerName, lang, timeoutSecs)
	if err != nil {
		return ExecResult{}, err
	}

	// Outer deadline: slightly longer than the in-container `timeout` so the
	// process-level kill is always the outer-most safety net, not the default
	// path — in-container timeout is the normal path.
	execCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSecs)*time.Second+5*time.Second)
	defer cancel()

	cmd := exec.CommandContext(execCtx, "docker", args...)
	cmd.Stdin = strings.NewReader(code)

	stdout := &limitedBuffer{Limit: m.maxOutput}
	stderr := &limitedBuffer{Limit: m.maxOutput}
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	runErr := cmd.Run()

	// Always update LastActiveAt, even on error — the session was used.
	m.mu.Lock()
	if e, still := m.sessions[sessionID]; still {
		e.LastActiveAt = time.Now()
	}
	m.mu.Unlock()

	res := ExecResult{
		Stdout:          stdout.String(),
		Stderr:          stderr.String(),
		StdoutTruncated: stdout.Truncated,
		StderrTruncated: stderr.Truncated,
	}

	if execCtx.Err() != nil && ctx.Err() == nil {
		// Inner deadline fired (safety net) before the coreutils timeout fired.
		// Treat the same as a timed-out result.
		res.TimedOut = true
		res.ExitCode = -1
		return res, nil
	}
	if ctx.Err() != nil {
		// Caller's context was canceled (e.g. server shutting down).
		return ExecResult{}, ctx.Err()
	}

	var exitErr *exec.ExitError
	if errors.As(runErr, &exitErr) {
		res.ExitCode = exitErr.ExitCode()
		// Exit code 124 is coreutils timeout's signal that the deadline fired.
		if res.ExitCode == 124 {
			res.TimedOut = true
			res.ExitCode = -1
		}
		return res, nil
	}
	if runErr != nil {
		return ExecResult{}, fmt.Errorf("sessions: docker exec: %w", runErr)
	}

	res.ExitCode = 0
	return res, nil
}

// Destroy kills and removes the session container, then removes the session
// from the in-memory index. Returns ErrNotFound if the session does not exist.
// Always attempts docker rm even if docker kill fails (e.g. the container
// already stopped).
func (m *Manager) Destroy(ctx context.Context, sessionID string) error {
	m.mu.Lock()
	entry, ok := m.sessions[sessionID]
	if ok {
		delete(m.sessions, sessionID)
	}
	m.mu.Unlock()

	if !ok {
		return ErrNotFound
	}

	name := entry.ContainerName
	return destroyContainer(ctx, name, m.logger)
}

// closeTimeout bounds how long Close waits for all sessions' docker
// kill/rm calls to finish. Without it, an unresponsive Docker daemon during
// shutdown would block Close (and therefore process exit) indefinitely,
// unlike httpServer.Shutdown's own explicit deadline in main.go — a hung
// daemon should still let the process exit within a bounded time.
const closeTimeout = 10 * time.Second

// Close stops the idle sweeper and destroys all live sessions. Should be
// called during server shutdown to avoid leaving orphaned containers.
func (m *Manager) Close() {
	close(m.stopCh)
	<-m.stopped

	// Drain the map under the lock, then destroy each container outside the
	// lock — destroyContainer does its own blocking I/O.
	m.mu.Lock()
	ids := make([]string, 0, len(m.sessions))
	for id := range m.sessions {
		ids = append(ids, id)
	}
	m.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), closeTimeout)
	defer cancel()

	for _, id := range ids {
		if err := m.Destroy(ctx, id); err != nil && !errors.Is(err, ErrNotFound) {
			m.logger.Warn("sessions: error destroying session on close", "session_id", id, "error", err)
		}
	}
}

// sweep runs as a background goroutine, destroying sessions that have been
// idle longer than the configured IdleTimeout. Ticks every minute.
func (m *Manager) sweep() {
	defer close(m.stopped)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case <-ticker.C:
			m.sweepIdle()
		}
	}
}

// sweepIdle finds sessions whose LastActiveAt is older than IdleTimeout and
// destroys each of them.
func (m *Manager) sweepIdle() {
	idleTimeout := time.Duration(m.cfg.IdleTimeoutMinutes) * time.Minute
	now := time.Now()

	m.mu.RLock()
	var idle []string
	for id, e := range m.sessions {
		if now.Sub(e.LastActiveAt) > idleTimeout {
			idle = append(idle, id)
		}
	}
	m.mu.RUnlock()

	for _, id := range idle {
		m.logger.Info("sessions: destroying idle session", "session_id", id)
		if err := m.Destroy(context.Background(), id); err != nil && !errors.Is(err, ErrNotFound) {
			m.logger.Warn("sessions: error destroying idle session", "session_id", id, "error", err)
		}
	}
}

// destroyContainer kills and removes a container by name. docker kill is
// attempted first; docker rm always runs regardless of kill's result (the
// container may already be stopped, but we still need to remove it).
func destroyContainer(ctx context.Context, containerName string, logger *slog.Logger) error {
	// docker kill: sends SIGKILL to the container's main process.
	// This may fail if the container has already stopped (e.g. sleep infinity
	// was killed externally) — that's fine, we still remove the container.
	killCmd := exec.CommandContext(ctx, "docker", "kill", containerName)
	if out, err := killCmd.CombinedOutput(); err != nil {
		logger.Debug("sessions: docker kill (may already be stopped)",
			"container", containerName,
			"error", err,
			"output", strings.TrimSpace(string(out)),
		)
	}

	// docker rm: always attempt, even if kill failed.
	rmCmd := exec.CommandContext(ctx, "docker", "rm", containerName)
	if out, err := rmCmd.CombinedOutput(); err != nil {
		return fmt.Errorf("sessions: docker rm %s: %w: %s",
			containerName, err, strings.TrimSpace(string(out)))
	}
	return nil
}
