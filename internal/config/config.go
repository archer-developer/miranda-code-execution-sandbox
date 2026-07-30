// Package config loads code-execution-sandbox's YAML configuration file and
// merges it over built-in defaults, so the service runs with sane, safe
// behavior even with an empty or partial config.yaml.
package config

import (
	"fmt"
	"os"

	"gopkg.in/yaml.v3"
)

// Config is the root of the service's configuration tree. Every field must
// have a value set in Default() so a missing or partial config.yaml still
// yields a fully runnable, safely-bounded configuration.
type Config struct {
	HTTPAddr     string        `yaml:"http_addr"`
	AuthTokenEnv string        `yaml:"auth_token_env"`
	Sandbox      SandboxConfig `yaml:"sandbox"`
	Logging      LoggingConfig `yaml:"logging"`
}

// LoggingConfig controls the service's slog output, same as Miranda's
// internal/config.LoggingConfig. Level is the minimum log level to emit
// ("debug"|"info"|"warn"|"error"). Set to "debug" to log every incoming
// execute_code request — language, timeout, and the full submitted code —
// so you can see exactly what a client ran; that's too verbose (and too
// sensitive) to emit at "info" on every call, which is why it's gated
// behind this flag. Unlike Info/Warn/Error, which always go to stdout
// (and from there into the systemd journal), Debug records are routed to
// logs/debug.log instead — see cmd/code-execution-sandbox/main.go's
// buildLogger — so turning this on doesn't flood the journal with full
// code payloads.
type LoggingConfig struct {
	Level string `yaml:"level"`
}

// SandboxConfig controls how untrusted code is executed: the runtime image
// spawned for each call, resource/time limits applied to every container,
// and the caps on request/response sizes. These are the knobs that keep
// execute_code isolated and bounded — see CLAUDE.md's security model
// section before loosening any of them.
type SandboxConfig struct {
	// Image is the Docker image tag used for every ephemeral execution
	// container (built from docker/sandbox.Dockerfile via docker-compose.yml).
	Image string `yaml:"image"`
	// MaxConcurrent bounds how many sandbox containers can run at once,
	// protecting the host from resource exhaustion even though every
	// individual container is itself resource-capped.
	MaxConcurrent int `yaml:"max_concurrent"`
	// DefaultTimeoutSeconds is used when a call doesn't specify
	// timeout_seconds; MaxTimeoutSeconds is the hard ceiling every request
	// is clamped to, regardless of what it asks for.
	DefaultTimeoutSeconds int `yaml:"default_timeout_seconds"`
	MaxTimeoutSeconds     int `yaml:"max_timeout_seconds"`
	// MaxCodeBytes/MaxOutputBytes bound the size of submitted code and of
	// each of stdout/stderr captured back from a container.
	MaxCodeBytes   int `yaml:"max_code_bytes"`
	MaxOutputBytes int `yaml:"max_output_bytes"`
	// MemoryLimit/CPULimit/PidsLimit are passed straight through to
	// `docker run --memory/--cpus/--pids-limit` for every container.
	MemoryLimit string `yaml:"memory_limit"`
	CPULimit    string `yaml:"cpu_limit"`
	PidsLimit   int    `yaml:"pids_limit"`
}

// Default returns the built-in configuration used when config.yaml is absent
// or only overrides a subset of fields.
func Default() Config {
	return Config{
		HTTPAddr:     ":8788",
		AuthTokenEnv: "SANDBOX_MCP_TOKEN",
		Sandbox: SandboxConfig{
			Image:                 "code-execution-sandbox-runtime:latest",
			MaxConcurrent:         4,
			DefaultTimeoutSeconds: 10,
			MaxTimeoutSeconds:     60,
			MaxCodeBytes:          64 * 1024,
			MaxOutputBytes:        1024 * 1024,
			MemoryLimit:           "256m",
			CPULimit:              "1",
			PidsLimit:             128,
		},
		Logging: LoggingConfig{
			Level: "info",
		},
	}
}

// Load reads the YAML file at path and merges it over Default(). A missing
// file is not an error: it just means the defaults are used as-is, so the
// service has a working, safe config out of the box.
//
// yaml.Unmarshal only overwrites fields present in the document, so starting
// from a fully-populated default struct gives us a cheap partial merge
// without a separate deep-merge step.
func Load(path string) (Config, error) {
	cfg := Default()

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, fmt.Errorf("config: read %s: %w", path, err)
	}

	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("config: parse %s: %w", path, err)
	}

	if err := cfg.validate(); err != nil {
		return cfg, err
	}

	return cfg, nil
}

// validate rejects nonsensical values that Default() would never produce but
// a hand-edited config.yaml could — failing fast at startup instead of
// letting them silently defang the sandbox (e.g. a max_timeout_seconds of 0
// would make every execute_code call fail with an unusable deadline, and a
// max_concurrent of 0 would block forever).
func (c Config) validate() error {
	if c.HTTPAddr == "" {
		return fmt.Errorf("config: http_addr must not be empty")
	}
	if c.AuthTokenEnv == "" {
		return fmt.Errorf("config: auth_token_env must not be empty")
	}
	s := c.Sandbox
	if s.Image == "" {
		return fmt.Errorf("config: sandbox.image must not be empty")
	}
	if s.MemoryLimit == "" {
		return fmt.Errorf("config: sandbox.memory_limit must not be empty")
	}
	if s.CPULimit == "" {
		return fmt.Errorf("config: sandbox.cpu_limit must not be empty")
	}
	if s.MaxConcurrent < 1 {
		return fmt.Errorf("config: sandbox.max_concurrent must be at least 1")
	}
	if s.DefaultTimeoutSeconds < 1 {
		return fmt.Errorf("config: sandbox.default_timeout_seconds must be at least 1")
	}
	if s.MaxTimeoutSeconds < s.DefaultTimeoutSeconds {
		return fmt.Errorf("config: sandbox.max_timeout_seconds must be >= default_timeout_seconds")
	}
	if s.MaxCodeBytes < 1 {
		return fmt.Errorf("config: sandbox.max_code_bytes must be at least 1")
	}
	if s.MaxOutputBytes < 1 {
		return fmt.Errorf("config: sandbox.max_output_bytes must be at least 1")
	}
	if s.PidsLimit < 1 {
		return fmt.Errorf("config: sandbox.pids_limit must be at least 1")
	}
	return nil
}
