package sessions

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
)

// sessionRunArgv builds the docker run arguments that start a long-lived
// session container. Key differences from sandbox/argv.go's runArgv:
//
//   - --detach instead of --rm: the container lives until Destroy is called.
//   - No --read-only: /workspace must be writable for uploaded files and
//     pip install's --user layout under HOME=/workspace.
//   - --env HOME=/workspace: makes pip install --user land in /workspace/.local,
//     which is visible to subsequent python3 -B - invocations (no -I flag).
//   - --env NAME=value for each name in sandboxCfg.PassthroughEnv that is
//     actually set in the orchestrator's own environment — see
//     PassthroughEnv's doc comment in internal/config/config.go for why
//     this exists (scripts like nas_download authenticating to another LAN
//     service) and why it's shared with ephemeral execute_code containers
//     rather than session-only.
//   - sleep infinity as the entrypoint: keeps the container alive until
//     Destroy calls docker kill + docker rm.
//
// Security flags that are preserved:
//   - --user 65532:65532 (non-root, same uid as ephemeral containers)
//   - --cap-drop=ALL (no Linux capabilities)
//   - --security-opt no-new-privileges
//   - --memory / --memory-swap / --cpus / --pids-limit (resource caps)
//
// --cpus and --memory come from sessionsCfg, not sandboxCfg: sessions run
// real compute workloads (e.g. faster-whisper transcription) and get a
// separate, more generous budget than ephemeral execute_code containers —
// see SessionsConfig's doc comment in internal/config/config.go for why
// reusing the ephemeral budget was a bug, not a simplification. Image and
// PidsLimit are still shared with the ephemeral config since both container
// types run the same runtime image and want the same process-count safety net.
func sessionRunArgv(sessionsCfg config.SessionsConfig, sandboxCfg config.SandboxConfig, containerName string) []string {
	args := []string{
		"run",
		"--detach",
		"--name", containerName,
		"--pull=never",
		"--cpus", sessionsCfg.CPULimit,
		"--memory", sessionsCfg.MemoryLimit,
		"--memory-swap", sessionsCfg.MemoryLimit, // equal to --memory: disables swap
		"--pids-limit", strconv.Itoa(sandboxCfg.PidsLimit),
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--user", "65532:65532",
		// HOME=/workspace: pip install --user writes to /workspace/.local/…,
		// which is within the writable /workspace tree and on python3's default
		// user-site path (visible without -I isolation).
		"--env", "HOME=/workspace",
	}
	// Forward whichever env vars this deployment's config.yaml opted into via
	// sandbox.passthrough_env — see PassthroughEnv's doc comment. A name
	// with no value in the orchestrator's own environment is skipped rather
	// than forwarded as NAME= (empty), so a script can distinguish "not
	// configured on this host" from "configured as empty".
	for _, name := range sandboxCfg.PassthroughEnv {
		if value, ok := os.LookupEnv(name); ok {
			args = append(args, "--env", name+"="+value)
		}
	}
	return append(args,
		"--ulimit", "nofile=1024:1024", // higher than ephemeral (256) for pip
		"--ulimit", "nproc=128:128",
		"--label", "managed-by=code-execution-sandbox-session",
		sandboxCfg.Image,
		"sleep", "infinity",
	)
}

// sessionExecArgv builds the docker exec arguments for running one piece of
// code inside an already-running session container. The execution is wrapped
// in the container's `timeout` command (from coreutils) so that only the
// exec'd process is killed on deadline — not the session container itself.
// The outer exec.CommandContext deadline is set slightly longer as a safety
// net in case `timeout` itself misbehaves.
//
// Notable differences from sandbox/argv.go's runArgv:
//   - docker exec instead of docker run (reuses an existing container)
//   - --workdir /workspace: code runs in the writable workspace directory
//   - timeout <N>s <interpreter>: process-level timeout via coreutils timeout
//   - python3 -B without -I: -I would hide pip-installed user-site packages;
//     without it, packages under HOME=/workspace/.local are visible
func sessionExecArgv(containerName string, lang Language, timeoutSecs int) ([]string, error) {
	interp, err := interpreterArgv(lang)
	if err != nil {
		return nil, err
	}
	args := []string{
		"exec",
		"-i",
		"--workdir", WorkspacePath,
		containerName,
		// `timeout` is part of coreutils, installed in docker/sandbox.Dockerfile.
		// Exit code 124 means the timeout fired before the process completed.
		"timeout", fmt.Sprintf("%ds", timeoutSecs),
	}
	return append(args, interp...), nil
}

// interpreterArgv returns the in-container interpreter command for lang.
// Python runs without -I so user-installed packages (pip install --user)
// are visible; -B suppresses bytecode writes (harmless in a transient exec).
// Bash reads its script from stdin via -s.
func interpreterArgv(lang Language) ([]string, error) {
	switch lang {
	case LanguagePython:
		return []string{"python3", "-B", "-"}, nil
	case LanguageBash:
		return []string{"bash", "-s"}, nil
	default:
		return nil, fmt.Errorf("sessions: unsupported language %q (must be %q or %q)",
			lang, LanguagePython, LanguageBash)
	}
}

// newSessionID returns a random 8-byte hex string used as both the session ID
// and the unique suffix of the container name ("miranda-sess-<id>").
func newSessionID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// Extremely unlikely; timestamp fallback keeps things working rather than
		// failing the entire Create call over ID generation.
		return fmt.Sprintf("%x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
