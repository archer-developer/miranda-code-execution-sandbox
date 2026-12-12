package sessions

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
)

// requireDockerSession skips the test unless the docker CLI is on PATH and
// the sandbox runtime image is available locally (built with
// `docker compose build sandbox`). Session containers use the same image as
// ephemeral execute_code containers.
func requireDockerSession(t *testing.T) (config.SessionsConfig, config.SandboxConfig) {
	t.Helper()
	if _, err := exec.LookPath("docker"); err != nil {
		t.Skip("docker CLI not found on PATH, skipping session runtime tests")
	}
	sandboxCfg := config.Default().Sandbox
	if img := os.Getenv("SANDBOX_TEST_IMAGE"); img != "" {
		sandboxCfg.Image = img
	}
	if err := exec.Command("docker", "image", "inspect", sandboxCfg.Image).Run(); err != nil {
		t.Skipf("sandbox image %q not built locally (run `docker compose build sandbox`), skipping", sandboxCfg.Image)
	}
	sesCfg := config.Default().Sessions
	return sesCfg, sandboxCfg
}

// createAndCleanupSession creates a session and registers a t.Cleanup that
// destroys it, so tests don't need to remember to call Destroy on success or
// failure paths.
func createAndCleanupSession(t *testing.T, m *Manager) Session {
	t.Helper()
	sess, err := m.Create(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() {
		// Best-effort cleanup: the test may have already called Destroy.
		_ = m.Destroy(context.Background(), sess.ID)
	})
	return sess
}

func TestManager_CreateAndGet(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)
	assert.NotEmpty(t, sess.ID)
	assert.Equal(t, "miranda-sess-"+sess.ID, sess.ContainerName)
	assert.Equal(t, WorkspacePath, sess.WorkspacePath)

	got, ok := m.Get(sess.ID)
	require.True(t, ok)
	assert.Equal(t, sess.ID, got.ID)
}

func TestManager_Exec_Python(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	res, err := m.Exec(context.Background(), sess.ID, LanguagePython, `print("hello session")`, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.False(t, res.TimedOut)
	assert.Equal(t, "hello session\n", res.Stdout)
	assert.Empty(t, res.Stderr)
}

func TestManager_Exec_Bash(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	res, err := m.Exec(context.Background(), sess.ID, LanguageBash, `echo "bash in session"`, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, "bash in session\n", res.Stdout)
}

func TestManager_Exec_StatePersistsBetweenCalls(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	// Write a file in the first exec.
	res, err := m.Exec(context.Background(), sess.ID, LanguageBash,
		`echo "persistent" > /workspace/state.txt`, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode, "first exec should succeed")

	// Read the same file in the second exec — proves state is preserved.
	res, err = m.Exec(context.Background(), sess.ID, LanguageBash,
		`cat /workspace/state.txt`, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode, "second exec should succeed")
	assert.Equal(t, "persistent\n", res.Stdout)
}

func TestManager_Exec_Timeout(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	start := time.Now()
	res, err := m.Exec(context.Background(), sess.ID, LanguagePython,
		`import time; time.sleep(30)`, 2)
	elapsed := time.Since(start)

	require.NoError(t, err)
	assert.True(t, res.TimedOut, "exec should be reported as timed out")
	assert.Equal(t, -1, res.ExitCode)
	assert.Less(t, elapsed, 15*time.Second, "timeout should fire promptly, not wait for the 30s sleep")
}

func TestManager_Exec_NonZeroExitCode(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	res, err := m.Exec(context.Background(), sess.ID, LanguagePython,
		`import sys; sys.exit(7)`, 10)
	require.NoError(t, err)
	assert.Equal(t, 7, res.ExitCode)
	assert.False(t, res.TimedOut)
}

func TestManager_Upload_FileAppearsInWorkspace(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	// Write a temp file on the host to simulate a staged file.
	tmp := t.TempDir()
	srcPath := filepath.Join(tmp, "hello.txt")
	require.NoError(t, os.WriteFile(srcPath, []byte("uploaded content\n"), 0o644))

	containerPath, err := m.Upload(context.Background(), sess.ID, "hello.txt", srcPath)
	require.NoError(t, err)
	assert.Equal(t, "/workspace/hello.txt", containerPath)

	// Verify the file is readable inside the container.
	res, err := m.Exec(context.Background(), sess.ID, LanguageBash, `cat /workspace/hello.txt`, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode)
	assert.Equal(t, "uploaded content\n", res.Stdout)
}

func TestManager_Download_RoundTrip(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	res, err := m.Exec(context.Background(), sess.ID, LanguageBash,
		`echo "generated content" > /workspace/output.txt`, 10)
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)

	// Relative path, resolved against /workspace.
	hostPath, err := m.Download(context.Background(), sess.ID, "output.txt", 1024*1024)
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(filepath.Dir(hostPath)) }()

	content, err := os.ReadFile(hostPath)
	require.NoError(t, err)
	assert.Equal(t, "generated content\n", string(content))
}

func TestManager_Download_AbsolutePath(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	res, err := m.Exec(context.Background(), sess.ID, LanguageBash,
		`echo "abs" > /workspace/abs.txt`, 10)
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)

	hostPath, err := m.Download(context.Background(), sess.ID, "/workspace/abs.txt", 1024*1024)
	require.NoError(t, err)
	defer func() { _ = os.RemoveAll(filepath.Dir(hostPath)) }()

	content, err := os.ReadFile(hostPath)
	require.NoError(t, err)
	assert.Equal(t, "abs\n", string(content))
}

func TestManager_Download_RejectsDirectory(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	_, err := m.Download(context.Background(), sess.ID, "/workspace", 1024*1024)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "directory")
}

func TestManager_Download_RejectsOversizedFileBeforeCopying(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	res, err := m.Exec(context.Background(), sess.ID, LanguageBash,
		`head -c 2048 /dev/zero > /workspace/big.bin`, 10)
	require.NoError(t, err)
	require.Equal(t, 0, res.ExitCode)

	_, err = m.Download(context.Background(), sess.ID, "big.bin", 1024)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "exceeding the")
}

func TestManager_Download_MissingPathErrors(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	_, err := m.Download(context.Background(), sess.ID, "does-not-exist.txt", 1024*1024)
	assert.Error(t, err)
}

func TestManager_Destroy_RemovesSession(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess, err := m.Create(context.Background())
	require.NoError(t, err)

	err = m.Destroy(context.Background(), sess.ID)
	require.NoError(t, err)

	_, ok := m.Get(sess.ID)
	assert.False(t, ok, "session should no longer be found after Destroy")

	// Container should be gone (docker inspect fails).
	err = exec.Command("docker", "inspect", sess.ContainerName).Run()
	assert.Error(t, err, "container should have been removed")
}

func TestManager_Destroy_UnknownIDReturnsErrNotFound(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	err := m.Destroy(context.Background(), "nonexistent-session-id")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestManager_MaxConcurrentLimit(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	sesCfg.MaxConcurrent = 1
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	_, err := m.Create(context.Background())
	assert.Error(t, err, "should reject a second session when MaxConcurrent=1")
	assert.Contains(t, err.Error(), "maximum concurrent session limit")

	// After destroying the first session, a new one should be creatable.
	require.NoError(t, m.Destroy(context.Background(), sess.ID))
	second := createAndCleanupSession(t, m)
	assert.NotEmpty(t, second.ID)
}

func TestManager_IdleSweeper(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	// Set a very short idle timeout to exercise the sweeper without waiting.
	// sweepIdle is called directly (bypassing the ticker) to keep the test fast.
	sesCfg.IdleTimeoutMinutes = 0 // 0 minutes = immediate expiry for testing
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)
	containerName := sess.ContainerName

	// Force-expire by backdating LastActiveAt well past IdleTimeoutMinutes=0.
	m.mu.Lock()
	if e, ok := m.sessions[sess.ID]; ok {
		e.LastActiveAt = time.Now().Add(-2 * time.Minute)
	}
	m.mu.Unlock()

	m.sweepIdle()

	_, ok := m.Get(sess.ID)
	assert.False(t, ok, "idle session should have been swept")

	// Docker container should be gone.
	err := exec.Command("docker", "inspect", containerName).Run()
	assert.Error(t, err, "container should have been removed by the sweeper")
}

func TestManager_Exec_NetworkEnabled(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	sess := createAndCleanupSession(t, m)

	// /proc/net/dev lists all network interfaces without requiring iproute2.
	// A network-disabled container (--network=none) only has lo; a
	// network-enabled one has eth0 or similar in addition to lo. We count
	// lines containing ":" (interface entries) and expect more than one.
	res, err := m.Exec(context.Background(), sess.ID, LanguageBash,
		`grep -c ':' /proc/net/dev`, 10)
	require.NoError(t, err)
	assert.Equal(t, 0, res.ExitCode, "grep should find interface entries in /proc/net/dev")
	count := strings.TrimSpace(res.Stdout)
	assert.NotEqual(t, "1", count, "session container should have more than just loopback (network is enabled)")
}

func TestManager_List(t *testing.T) {
	sesCfg, sandboxCfg := requireDockerSession(t)
	m := NewManager(sesCfg, sandboxCfg, nil)
	defer m.Close()

	assert.Empty(t, m.List())

	createAndCleanupSession(t, m)
	createAndCleanupSession(t, m)

	assert.Len(t, m.List(), 2)
}
