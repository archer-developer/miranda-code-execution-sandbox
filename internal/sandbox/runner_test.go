package sandbox

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
)

// requireDockerSandbox skips the test unless the `docker` CLI is on PATH and
// the sandbox runtime image (built from docker/sandbox.Dockerfile, see
// docker-compose.yml) is available locally. These tests exercise real
// container isolation, so they're opt-in rather than part of the default
// fast unit-test loop.
func requireDockerSandbox(t *testing.T) config.SandboxConfig {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found on PATH, skipping sandbox runtime tests")
	}
	image := testImage()
	if err := exec.Command("docker", "image", "inspect", image).Run(); err != nil {
		t.Skipf("sandbox image %q not built locally (run `docker compose build sandbox`), skipping", image)
	}
	cfg := config.Default().Sandbox
	cfg.Image = image
	return cfg
}

func testImage() string {
	if img := os.Getenv("SANDBOX_TEST_IMAGE"); img != "" {
		return img
	}
	return config.Default().Sandbox.Image
}

func TestRunner_Execute_PythonHelloWorld(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	res, err := r.Execute(context.Background(), Request{
		Language:       LanguagePython,
		Code:           `print("hello from sandbox")`,
		TimeoutSeconds: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.False(t, res.TimedOut)
	assert.Equal(t, "hello from sandbox\n", res.Stdout)
	assert.Empty(t, res.Stderr)
}

func TestRunner_Execute_BashHelloWorld(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	res, err := r.Execute(context.Background(), Request{
		Language:       LanguageBash,
		Code:           `echo hi; exit 0`,
		TimeoutSeconds: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, "hi\n", res.Stdout)
}

func TestRunner_Execute_NonZeroExitCode(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	res, err := r.Execute(context.Background(), Request{
		Language:       LanguagePython,
		Code:           `import sys; sys.exit(7)`,
		TimeoutSeconds: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, 7, res.ExitCode)
}

func TestRunner_Execute_CapturesStderr(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	res, err := r.Execute(context.Background(), Request{
		Language:       LanguagePython,
		Code:           `import sys; print("oops", file=sys.stderr)`,
		TimeoutSeconds: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, "oops\n", res.Stderr)
}

func TestRunner_Execute_TimeoutKillsContainer(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	start := time.Now()
	res, err := r.Execute(context.Background(), Request{
		Language:       LanguagePython,
		Code:           `import time; time.sleep(30)`,
		TimeoutSeconds: 2,
	})
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.True(t, res.TimedOut)
	assert.Equal(t, -1, res.ExitCode)
	assert.Less(t, elapsed, 15*time.Second, "timeout should kill the container promptly, not wait for the 30s sleep")
}

// TestRunner_Execute_NetworkIsEnabled pins the (deliberate) presence of
// outbound network access in ephemeral containers — see CLAUDE.md's
// "Network note". This used to assert the opposite (--network=none); it was
// flipped, not deleted, so a future revert of that decision is a conscious
// edit here, not a silently-passing leftover assertion.
//
// Checks interface count via /proc/net/dev rather than actually reaching an
// external host (mirrors internal/sessions/manager_test.go's
// TestManager_Exec_NetworkEnabled): a network-disabled container only has
// lo; a network-enabled one has eth0 or similar too. This keeps the test
// from depending on real internet access being reachable from wherever
// `go test` runs.
func TestRunner_Execute_NetworkIsEnabled(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	res, err := r.Execute(context.Background(), Request{
		Language:       LanguageBash,
		Code:           `grep -c ':' /proc/net/dev`,
		TimeoutSeconds: 10,
	})
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode, "grep should find interface entries in /proc/net/dev")
	count := strings.TrimSpace(res.Stdout)
	assert.NotEqual(t, "1", count, "ephemeral container should have more than just loopback (network is enabled)")
}

func TestRunner_Execute_OutputTruncation(t *testing.T) {
	cfg := requireDockerSandbox(t)
	cfg.MaxOutputBytes = 100
	r := NewRunner(cfg)

	res, err := r.Execute(context.Background(), Request{
		Language:       LanguagePython,
		Code:           `print("x" * 10000)`,
		TimeoutSeconds: 10,
	})
	require.NoError(t, err)
	assert.True(t, res.StdoutTruncated)
	assert.LessOrEqual(t, len(res.Stdout), 100)
}

func TestRunner_Execute_NoBindMountsOrFilesystemPersistence(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	// The root filesystem is read-only, so writing anywhere outside the /tmp
	// tmpfs must fail.
	res, err := r.Execute(context.Background(), Request{
		Language:       LanguageBash,
		Code:           `echo data > /etc/canary 2>/tmp/err; cat /tmp/err`,
		TimeoutSeconds: 10,
	})
	require.NoError(t, err)
	assert.Contains(t, res.Stdout+res.Stderr, "Read-only file system")
}

func TestRunner_Execute_ValidatesBeforeTouchingDocker(t *testing.T) {
	cfg := requireDockerSandbox(t)
	r := NewRunner(cfg)

	_, err := r.Execute(context.Background(), Request{
		Language:       Language("ruby"),
		Code:           "puts 1",
		TimeoutSeconds: 5,
	})
	assert.Error(t, err)

	_, err = r.Execute(context.Background(), Request{
		Language:       LanguagePython,
		Code:           "",
		TimeoutSeconds: 5,
	})
	assert.Error(t, err)
}

func TestRunner_Execute_ConcurrencyLimitRespectsContext(t *testing.T) {
	cfg := requireDockerSandbox(t)
	cfg.MaxConcurrent = 1
	r := NewRunner(cfg)

	go func() {
		_, _ = r.Execute(context.Background(), Request{
			Language:       LanguagePython,
			Code:           `import time; time.sleep(3)`,
			TimeoutSeconds: 10,
		})
	}()
	// Give the first call a moment to acquire the single concurrency slot
	// (starting a container takes noticeably longer than this).
	time.Sleep(500 * time.Millisecond)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, err := r.Execute(ctx, Request{
		Language:       LanguagePython,
		Code:           `print("should not run")`,
		TimeoutSeconds: 10,
	})
	elapsed := time.Since(start)

	assert.Error(t, err)
	assert.Less(t, elapsed, 2*time.Second, "waiting for a busy slot must respect the caller's context deadline")
}
