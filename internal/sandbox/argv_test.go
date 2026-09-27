package sandbox

import (
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/archer-developer/miranda-code-execution-sandbox/internal/config"
)

func testSandboxConfig() config.SandboxConfig {
	return config.Default().Sandbox
}

func TestRunArgv_IncludesHardeningFlags(t *testing.T) {
	cfg := testSandboxConfig()
	args, err := runArgv(cfg, "cesbx-test", LanguagePython)
	require.NoError(t, err)

	joined := strings.Join(args, " ")
	for _, want := range []string{
		"--rm",
		"--name cesbx-test",
		"--pull=never",
		"--cpus " + cfg.CPULimit,
		"--memory " + cfg.MemoryLimit,
		"--memory-swap " + cfg.MemoryLimit,
		"--pids-limit",
		"--read-only",
		"--tmpfs /tmp:rw,noexec,nosuid,size=64m",
		"--cap-drop ALL",
		"--security-opt no-new-privileges",
		"--user 65532:65532",
		"--ulimit nofile=256:256",
		"--ulimit nproc=128:128",
		cfg.Image,
	} {
		assert.Contains(t, joined, want, "missing hardening flag %q", want)
	}
}

// TestRunArgv_NoNetworkIsolation pins the (deliberate) absence of
// --network=none: ephemeral containers gained outbound network access so
// baked-in scripts needing it (e.g. nas_download) don't require a session —
// see CLAUDE.md's "Network note". This test exists so a future revert of
// that decision is a conscious edit here, not a silent regression.
func TestRunArgv_NoNetworkIsolation(t *testing.T) {
	args, err := runArgv(testSandboxConfig(), "cesbx-test", LanguagePython)
	require.NoError(t, err)
	assert.NotContains(t, strings.Join(args, " "), "--network=none")
}

func TestRunArgv_ForwardsConfiguredPassthroughEnv(t *testing.T) {
	t.Setenv("CESBX_TEST_FORWARDED", "secret-value")
	// CESBX_TEST_UNSET_ON_HOST is deliberately never set — asserts a
	// configured-but-absent name is skipped, not forwarded as NAME= (empty).
	_, isSet := os.LookupEnv("CESBX_TEST_UNSET_ON_HOST")
	require.False(t, isSet, "test precondition: this name must not already be set")

	cfg := testSandboxConfig()
	cfg.PassthroughEnv = []string{"CESBX_TEST_FORWARDED", "CESBX_TEST_UNSET_ON_HOST"}
	args, err := runArgv(cfg, "cesbx-test", LanguagePython)
	require.NoError(t, err)

	assert.Contains(t, args, "CESBX_TEST_FORWARDED=secret-value")
	joined := strings.Join(args, " ")
	assert.NotContains(t, joined, "CESBX_TEST_UNSET_ON_HOST",
		"a name with no value on the host must be skipped, not forwarded empty")
}

func TestRunArgv_PythonAndBashEntrypoints(t *testing.T) {
	cfg := testSandboxConfig()

	pyArgs, err := runArgv(cfg, "n", LanguagePython)
	require.NoError(t, err)
	assert.Equal(t, []string{"python3", "-I", "-B", "-"}, pyArgs[len(pyArgs)-4:])

	shArgs, err := runArgv(cfg, "n", LanguageBash)
	require.NoError(t, err)
	assert.Equal(t, []string{"bash", "-s"}, shArgs[len(shArgs)-2:])
}

func TestRunArgv_UnsupportedLanguage(t *testing.T) {
	_, err := runArgv(testSandboxConfig(), "n", Language("ruby"))
	assert.Error(t, err)
}

func TestRunArgv_NeverEmbedsCode(t *testing.T) {
	// Code is piped over stdin by the caller, never placed in argv — this is
	// what makes shell/argv injection structurally impossible. runArgv takes
	// no code parameter at all, so this test just documents/pins that
	// invariant against future signature changes.
	cfg := testSandboxConfig()
	args, err := runArgv(cfg, "n", LanguageBash)
	require.NoError(t, err)
	for _, a := range args {
		assert.NotContains(t, a, "rm -rf", "argv must never contain interpolated code")
	}
}

func TestKillArgv(t *testing.T) {
	assert.Equal(t, []string{"kill", "cesbx-abc"}, killArgv("cesbx-abc"))
}

func TestNewContainerName_UniqueAndPrefixed(t *testing.T) {
	a := newContainerName()
	b := newContainerName()
	assert.NotEqual(t, a, b)
	assert.True(t, strings.HasPrefix(a, "cesbx-"))
	assert.True(t, strings.HasPrefix(b, "cesbx-"))
}
