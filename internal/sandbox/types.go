// Package sandbox executes untrusted bash/python code inside ephemeral,
// hardened Docker containers — see CLAUDE.md for the full security model.
// Every call gets a fresh container with no network, no host filesystem
// access, and hard CPU/memory/process/time limits; nothing persists between
// calls.
package sandbox

import "context"

// Language selects the interpreter a Request is run with.
type Language string

const (
	LanguagePython Language = "python"
	LanguageBash   Language = "bash"
)

// Request is one code-execution call. Callers (internal/mcpserver) are
// responsible for defaulting/clamping TimeoutSeconds before constructing a
// Request — Runner.Execute still validates it against its own config as a
// defense-in-depth boundary, since Executor is Runner's public API and
// shouldn't trust its caller blindly.
type Request struct {
	Language       Language
	Code           string
	TimeoutSeconds int
}

// Result is what happened when Request's code ran to completion or timeout.
// ExitCode is meaningless (-1) when TimedOut is true, since the process was
// killed rather than exiting on its own.
type Result struct {
	ExitCode        int
	TimedOut        bool
	Stdout          string
	Stderr          string
	StdoutTruncated bool
	StderrTruncated bool
}

// Executor runs one piece of untrusted code to completion (or timeout) and
// reports what happened. internal/mcpserver depends only on this interface,
// not on Docker specifics, so its tests can use a fake instead of shelling
// out to a real container.
type Executor interface {
	Execute(ctx context.Context, req Request) (Result, error)
}
