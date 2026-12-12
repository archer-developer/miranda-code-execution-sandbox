// Package sessions manages long-lived Docker containers ("sessions") that act
// as persistent workspaces across multiple code executions. Unlike the
// ephemeral containers that [sandbox.Runner] spawns for each execute_code
// call (--rm'd immediately), session containers live until explicitly
// destroyed or until the idle sweeper kills them after IdleTimeout.
//
// Security posture vs. ephemeral containers (see CLAUDE.md):
//   - Network is ENABLED (no --network=none), same as ephemeral containers
//     now — both need it (sessions for pip install, ephemeral for scripts
//     like nas_download) and neither is network-isolated anymore; see
//     CLAUDE.md's "Network note" for the trade-off this represents.
//   - Filesystem is WRITABLE (/workspace) — the whole point is durable state.
//   - User (65532), cap-drop=ALL, no-new-privileges, memory/cpu/pids limits
//     all carry over from the ephemeral posture.
package sessions

import "time"

// Language selects the interpreter for a session execution, mirroring
// sandbox.Language without importing that package (to avoid a cross-package
// dependency between sibling packages).
type Language string

const (
	LanguagePython Language = "python"
	LanguageBash   Language = "bash"
)

// WorkspacePath is the fixed path inside every session container where files
// are uploaded and code executes. It is created in the Docker image (see
// docker/sandbox.Dockerfile) and owned by user 65532.
const WorkspacePath = "/workspace"

// Session is one long-lived Docker container acting as a persistent workspace.
// Fields are read-only after creation; LastActiveAt is the exception — it is
// updated on every Exec and Upload call.
type Session struct {
	// ID is the opaque session identifier returned to callers.
	ID string
	// ContainerName is the Docker container name ("miranda-sess-<ID>"),
	// used for docker exec, docker cp, docker kill, and docker rm.
	ContainerName string
	// WorkspacePath is the path inside the container where files land and
	// code runs; currently always /workspace.
	WorkspacePath string
	// CreatedAt records when the session was started.
	CreatedAt time.Time
	// LastActiveAt is updated on every Exec and Upload; the idle sweeper
	// destroys sessions whose LastActiveAt is older than IdleTimeout.
	LastActiveAt time.Time
}

// ExecResult is the outcome of one code execution inside a session container.
// It mirrors [sandbox.Result] so callers can format results the same way.
type ExecResult struct {
	ExitCode        int
	TimedOut        bool
	Stdout          string
	Stderr          string
	StdoutTruncated bool
	StderrTruncated bool
}
