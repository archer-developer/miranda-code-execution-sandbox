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
	HTTPAddr     string `yaml:"http_addr"`
	AuthTokenEnv string `yaml:"auth_token_env"`
	// PublicBaseURL is this server's own externally-reachable base URL — no
	// path, just scheme+host+port, e.g. "http://192.168.1.50:8788". It has
	// nothing to do with the MCP endpoint specifically (don't append
	// "/mcp"): it's the prefix download_file appends "/files/<id>" to when
	// building its file_uri field, alongside the existing bare file_id.
	// Left empty in Default() since HTTPAddr is just a bind address (e.g.
	// ":8788"), not necessarily this server's externally-reachable address
	// (NAT, reverse proxy, Tailscale name, ...), so it can't be derived
	// automatically. Effectively required whenever sessions.enabled: a
	// caller's file-download proxy (e.g. Miranda's detectRemoteFileLinks)
	// has no other way to discover a downloaded file's address — there is
	// no bare-file_id fallback path anymore — so leaving this unset makes
	// every download_file call unretrievable. Enforced in
	// cmd/code-execution-sandbox/main.go's run(), not here: like
	// AuthTokenEnv's actual env-var value, this is a "must be genuinely set
	// for this deployment" requirement, not a config-shape one, so
	// Default().validate() still passes with zero operator configuration
	// (see this package's own doc comment).
	PublicBaseURL string `yaml:"public_base_url"`
	// ScriptsDir is where docker/scripts/ lives on this host (the same
	// directory sandbox.Dockerfile's `COPY docker/scripts/ /opt/scripts/`
	// bakes into the runtime image — see scripts/deploy.sh, which syncs
	// this directory to the server right before rebuilding that image, so
	// the two are always in lockstep post-deploy). Scanned at startup for
	// script-name/meta.json subdirectories to back the list_scripts MCP
	// tool (internal/mcpserver/scripts.go) — see that file's doc comment
	// for the full directory convention and why it replaced two earlier,
	// less scalable approaches.
	ScriptsDir string         `yaml:"scripts_dir"`
	Sandbox    SandboxConfig  `yaml:"sandbox"`
	Sessions   SessionsConfig `yaml:"sessions"`
	Logging    LoggingConfig  `yaml:"logging"`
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
	// MemoryLimit's default (see Default() below) accounts for the
	// faster-whisper "small" model baked into docker/sandbox.Dockerfile:
	// loading it (WhisperModel("small")) takes noticeably more than the
	// 256m this used to default to before audio transcription support.
	MemoryLimit string `yaml:"memory_limit"`
	CPULimit    string `yaml:"cpu_limit"`
	PidsLimit   int    `yaml:"pids_limit"`
	// PassthroughEnv names environment variables forwarded from the
	// orchestrator's own process environment into every container this
	// config applies to — both ephemeral execute_code containers
	// (internal/sandbox/argv.go's runArgv) and session containers
	// (internal/sessions/argv.go's sessionRunArgv, which takes a
	// SandboxConfig alongside its own SessionsConfig for exactly this
	// field). Forwarded as `--env NAME=value`; a name with no value in the
	// orchestrator's own environment (os.LookupEnv reports not-set) is
	// skipped rather than forwarded as an empty string, so a script can
	// tell "credential missing" apart from "credential is empty".
	//
	// Lives on SandboxConfig, not a per-container-type config, because both
	// container types now share the same trust model: both have full
	// outbound network access (see below) and are meant to run scripts
	// that authenticate to another LAN service (e.g.
	// docker/scripts/nas_download, which reads NAS_URL/NAS_USERNAME/
	// NAS_PASSWORD via os.environ) without the calling model ever seeing
	// or typing the credential itself. This was session-only in an earlier
	// version of this config, back when ephemeral containers ran with
	// --network=none and a forwarded credential there would have been
	// unusable — see the "Credential passthrough" and "Network note"
	// sections of CLAUDE.md's "Session-scoped containers" section for the
	// full history and the corresponding trade-off: every execute_code
	// snippet a model runs, not just deliberately-authored scripts, can
	// now see and exfiltrate any name listed here. Default: empty — no
	// variable is forwarded unless a deployment's config.yaml opts in by
	// name.
	PassthroughEnv []string `yaml:"passthrough_env"`
}

// SessionsConfig controls the optional session-scoped container feature:
// long-lived containers that preserve state between multiple code executions.
// Sessions differ from ephemeral execute_code containers in that they have
// network access (for pip install) and a writable /workspace directory. See
// CLAUDE.md's "Session-scoped containers" section for the full security
// trade-off rationale.
type SessionsConfig struct {
	// Enabled controls whether the session management MCP tools (create_session,
	// upload_file, execute_in_session, destroy_session) are registered and
	// whether the GET /files/{id} HTTP download endpoint is available.
	// Default: true.
	Enabled bool `yaml:"enabled"`
	// MaxConcurrent caps the number of simultaneously live session containers.
	// Unlike sandbox.max_concurrent (which limits concurrent docker run calls),
	// this limits the total number of containers that exist at once —
	// containers are long-lived, so "concurrent" here means "at the same time",
	// not "running simultaneously". Default: 5.
	MaxConcurrent int `yaml:"max_concurrent"`
	// IdleTimeoutMinutes: a session that has had no Exec or Upload activity
	// for this many minutes is automatically destroyed by the background
	// sweeper. Default: 30.
	IdleTimeoutMinutes int `yaml:"idle_timeout_minutes"`
	// MemoryLimit/CPULimit are passed to `docker run --memory/--cpus` for
	// session containers, deliberately separate from Sandbox.MemoryLimit/
	// CPULimit rather than reusing them. Ephemeral execute_code containers
	// run short, arbitrary snippets and are tuned conservatively (1 CPU);
	// sessions run real compute workloads (e.g. faster-whisper transcription
	// via execute_in_session) that benefit from more cores, and reusing the
	// ephemeral budget silently throttled them — see the incident notes in
	// CLAUDE.md's session security table. Defaults picked for the production
	// host (Intel i5-3470, 4 physical cores, no Hyper-Threading, 7.2GB RAM):
	// 2 CPUs lets one session's transcription run meaningfully faster than
	// on 1 core while leaving 2 cores free for the host, Docker daemon, and
	// Miranda; 1500m gives int8 "small" (~1g per docker/sandbox.Dockerfile's
	// comment) headroom without reserving a large fraction of total RAM.
	// sessions.max_concurrent (default 5) times this CPULimit can exceed the
	// host's physical core count — that's fine, --cpus is a cgroup CFS quota
	// (fair-share throttling under contention), not a reservation, and
	// multiple simultaneously CPU-heavy sessions is an edge case for a
	// single-user home-assistant deployment, not the steady state.
	MemoryLimit string `yaml:"memory_limit"`
	CPULimit    string `yaml:"cpu_limit"`
	// StagedFiles configures upload_file's fetch size limit and the
	// temporary on-disk staging area used for files downloaded out of
	// session containers.
	StagedFiles StagedFilesConfig `yaml:"staged_files"`
}

// StagedFilesConfig controls both the upload_file MCP tool's size limit and
// the temporary file staging area used by download_file. There is only one
// filestage.Stager involved (for downloads) — upload_file has no staging
// area of its own: it fetches the caller-supplied file_uri directly into a
// short-lived temp file that's removed as soon as the docker cp into the
// session container completes, rather than sitting in a Stager with a TTL.
// See internal/filestage's package doc for why the upload path works this
// way.
type StagedFilesConfig struct {
	// MaxFileSizeBytes is the maximum size of a single file upload_file will
	// fetch from a caller-supplied file_uri. Default: 50MB.
	MaxFileSizeBytes int64 `yaml:"max_file_size_bytes"`
	// MaxDownloadSizeBytes is the maximum size of a single file fetched via
	// download_file (files docker cp'd out of a session container). Kept
	// separate from MaxFileSizeBytes rather than reused for both directions:
	// generated media (a converted video or image) is routinely much larger
	// than what gets uploaded in. Default: 200MB.
	MaxDownloadSizeBytes int64 `yaml:"max_download_size_bytes"`
	// MaxStagedFiles caps the number of downloaded files that can be staged
	// at once (awaiting their GET /files/{id}), preventing disk exhaustion.
	// Default: 20.
	MaxStagedFiles int `yaml:"max_staged_files"`
	// TTLMinutes: a staged download that has not been fetched via GET
	// /files/{id} within this many minutes is removed by the sweeper.
	// Default: 60.
	TTLMinutes int `yaml:"ttl_minutes"`
	// StorageDir is where staged downloads are written, relative to the
	// process's working directory. Default: "data/staged-files".
	StorageDir string `yaml:"storage_dir"`
}

// Default returns the built-in configuration used when config.yaml is absent
// or only overrides a subset of fields.
func Default() Config {
	return Config{
		HTTPAddr:     ":8788",
		AuthTokenEnv: "SANDBOX_MCP_TOKEN",
		ScriptsDir:   "docker/scripts",
		Sandbox: SandboxConfig{
			Image:                 "code-execution-sandbox-runtime:latest",
			MaxConcurrent:         4,
			DefaultTimeoutSeconds: 10,
			MaxTimeoutSeconds:     60,
			MaxCodeBytes:          64 * 1024,
			MaxOutputBytes:        1024 * 1024,
			MemoryLimit:           "1g",
			CPULimit:              "1",
			PidsLimit:             128,
		},
		Sessions: SessionsConfig{
			Enabled:            true,
			MaxConcurrent:      5,
			IdleTimeoutMinutes: 30,
			MemoryLimit:        "1500m",
			CPULimit:           "2",
			StagedFiles: StagedFilesConfig{
				MaxFileSizeBytes:     50 * 1024 * 1024,  // 50 MB
				MaxDownloadSizeBytes: 200 * 1024 * 1024, // 200 MB
				MaxStagedFiles:       20,
				TTLMinutes:           60,
				StorageDir:           "data/staged-files",
			},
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
	if c.Sessions.Enabled {
		if err := c.validateSessions(); err != nil {
			return err
		}
	}
	return nil
}

// validateSessions checks that the SessionsConfig is coherent. Only called
// when sessions.enabled is true. Deliberately does NOT require PublicBaseURL
// here even though sessions.enabled defaults to true and download_file is
// effectively unusable without it (see PublicBaseURL's doc comment) — that
// check belongs in cmd/code-execution-sandbox/main.go's run() instead, the
// same way AuthTokenEnv's actual env-var value is checked there rather than
// here: validate() only checks internal shape/consistency of the YAML
// values themselves, so Default().validate() always passes with zero
// operator configuration (see this package's own doc comment); a
// deployment-specific real-world requirement like "this address must
// actually be reachable" is a startup-time concern, not a config-shape one.
func (c Config) validateSessions() error {
	ses := c.Sessions
	if ses.MaxConcurrent < 1 {
		return fmt.Errorf("config: sessions.max_concurrent must be at least 1")
	}
	if ses.IdleTimeoutMinutes < 1 {
		return fmt.Errorf("config: sessions.idle_timeout_minutes must be at least 1")
	}
	if ses.MemoryLimit == "" {
		return fmt.Errorf("config: sessions.memory_limit must not be empty")
	}
	if ses.CPULimit == "" {
		return fmt.Errorf("config: sessions.cpu_limit must not be empty")
	}
	sf := ses.StagedFiles
	if sf.MaxFileSizeBytes < 1 {
		return fmt.Errorf("config: sessions.staged_files.max_file_size_bytes must be at least 1")
	}
	if sf.MaxDownloadSizeBytes < 1 {
		return fmt.Errorf("config: sessions.staged_files.max_download_size_bytes must be at least 1")
	}
	if sf.MaxStagedFiles < 1 {
		return fmt.Errorf("config: sessions.staged_files.max_staged_files must be at least 1")
	}
	if sf.TTLMinutes < 1 {
		return fmt.Errorf("config: sessions.staged_files.ttl_minutes must be at least 1")
	}
	if sf.StorageDir == "" {
		return fmt.Errorf("config: sessions.staged_files.storage_dir must not be empty")
	}
	return nil
}
