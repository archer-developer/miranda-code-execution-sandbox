package sandbox

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
)

// runArgv builds the `docker run` argument list (everything after "docker"
// itself) for one execution. Code is never embedded here — the caller pipes
// it over stdin — so every element is either a fixed hardening flag or a
// value drawn from validated config, never from request.Code: there is no
// argv-injection surface by construction.
//
// Deliberately does NOT pass --network=none: this container type used to be
// fully network-isolated (previously the single biggest constraint this
// sandbox had), but that made even baked-in scripts that need outbound
// access (e.g. docker/scripts/nas_download, talking to a LAN NAS) unusable
// without first creating a session. See CLAUDE.md's "Network note" for the
// trade-off this reintroduces: any execute_code snippet can now reach the
// network, including whatever cfg.PassthroughEnv forwards below — not just
// deliberately-authored scripts.
func runArgv(cfg config.SandboxConfig, containerName string, lang Language) ([]string, error) {
	entrypoint, err := interpreterArgv(lang)
	if err != nil {
		return nil, err
	}

	args := []string{
		"run", "--rm",
		"--name", containerName,
		"-i",
		"--pull=never",
		"--cpus", cfg.CPULimit,
		"--memory", cfg.MemoryLimit,
		"--memory-swap", cfg.MemoryLimit, // equal to --memory: disables swap entirely
		"--pids-limit", strconv.Itoa(cfg.PidsLimit),
		"--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,size=64m",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--user", "65532:65532",
		"--ulimit", "nofile=256:256",
		"--ulimit", "nproc=128:128",
		"--label", "managed-by=code-execution-sandbox",
	}
	// Forward whichever env vars this deployment's config.yaml opted into
	// via sandbox.passthrough_env — see PassthroughEnv's doc comment in
	// internal/config/config.go. A name with no value in the orchestrator's
	// own environment is skipped rather than forwarded as NAME= (empty).
	for _, name := range cfg.PassthroughEnv {
		if value, ok := os.LookupEnv(name); ok {
			args = append(args, "--env", name+"="+value)
		}
	}
	args = append(args, cfg.Image)
	return append(args, entrypoint...), nil
}

// interpreterArgv returns the in-container command for lang. Python runs
// isolated (-I: ignore PYTHONPATH/user site/env vars) and without writing
// bytecode (-B: moot anyway since / is read-only), reading the program from
// stdin (-). Bash reads its script from stdin (-s) as a non-interactive
// shell.
func interpreterArgv(lang Language) ([]string, error) {
	switch lang {
	case LanguagePython:
		return []string{"python3", "-I", "-B", "-"}, nil
	case LanguageBash:
		return []string{"bash", "-s"}, nil
	default:
		return nil, fmt.Errorf("sandbox: unsupported language %q", lang)
	}
}

// killArgv builds the `docker kill` argument list used to force-stop a
// container whose execution deadline has passed.
func killArgv(containerName string) []string {
	return []string{"kill", containerName}
}

// newContainerName returns a short, unique name for one execution's
// container, used both to run it and to target it with `docker kill` on
// timeout.
func newContainerName() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand.Read failing is practically unreachable, but falling
		// back to a lower-entropy id here still keeps names distinct rather
		// than failing the whole request over a naming concern.
		binary.BigEndian.PutUint64(b, uint64(time.Now().UnixNano()))
	}
	return "cesbx-" + hex.EncodeToString(b)
}
