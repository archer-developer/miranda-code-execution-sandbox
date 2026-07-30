package config

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoad_MissingFileReturnsDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	require.NoError(t, err)
	assert.Equal(t, Default(), cfg)
}

func TestLoad_PartialOverrideMergesOverDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
http_addr: ":9999"
sandbox:
  max_concurrent: 2
`), 0o644))

	cfg, err := Load(path)
	require.NoError(t, err)

	assert.Equal(t, ":9999", cfg.HTTPAddr)
	assert.Equal(t, 2, cfg.Sandbox.MaxConcurrent)
	// Untouched fields keep their defaults.
	assert.Equal(t, Default().AuthTokenEnv, cfg.AuthTokenEnv)
	assert.Equal(t, Default().Sandbox.Image, cfg.Sandbox.Image)
	assert.Equal(t, Default().Sandbox.MaxTimeoutSeconds, cfg.Sandbox.MaxTimeoutSeconds)
}

func TestLoad_InvalidYAMLReturnsError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("not: [valid: yaml"), 0o644))

	_, err := Load(path)
	assert.Error(t, err)
}

func TestDefault_IsValid(t *testing.T) {
	require.NoError(t, Default().validate())
}

func TestValidate_RejectsBadValues(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{"empty http_addr", func(c *Config) { c.HTTPAddr = "" }},
		{"empty auth_token_env", func(c *Config) { c.AuthTokenEnv = "" }},
		{"empty image", func(c *Config) { c.Sandbox.Image = "" }},
		{"empty memory_limit", func(c *Config) { c.Sandbox.MemoryLimit = "" }},
		{"empty cpu_limit", func(c *Config) { c.Sandbox.CPULimit = "" }},
		{"zero max_concurrent", func(c *Config) { c.Sandbox.MaxConcurrent = 0 }},
		{"zero default_timeout_seconds", func(c *Config) { c.Sandbox.DefaultTimeoutSeconds = 0 }},
		{"max_timeout less than default", func(c *Config) {
			c.Sandbox.DefaultTimeoutSeconds = 30
			c.Sandbox.MaxTimeoutSeconds = 10
		}},
		{"zero max_code_bytes", func(c *Config) { c.Sandbox.MaxCodeBytes = 0 }},
		{"zero max_output_bytes", func(c *Config) { c.Sandbox.MaxOutputBytes = 0 }},
		{"zero pids_limit", func(c *Config) { c.Sandbox.PidsLimit = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := Default()
			tc.mutate(&cfg)
			assert.Error(t, cfg.validate())
		})
	}
}

func TestLoad_InvalidValuesReturnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
sandbox:
  max_concurrent: 0
`), 0o644))

	_, err := Load(path)
	assert.Error(t, err)
}
