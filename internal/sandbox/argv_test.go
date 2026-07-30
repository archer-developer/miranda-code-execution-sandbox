package sandbox

import (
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
		"--network=none",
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
