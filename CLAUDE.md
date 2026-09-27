# code-execution-sandbox — project notes for Claude Code

An MCP server exposing one tool, `execute_code`, that runs untrusted
bash/python inside an isolated Docker container. It's a standalone sibling
project to [Miranda](../miranda) (`../miranda/CLAUDE.md`), meant to be wired
into Miranda's `mcp.servers` as one more tool source — see that repo's
`internal/mcp` for the client side this talks to.

## Conventions

Same as Miranda: write explanatory comments (doc-comments on exported
symbols, comments on non-obvious logic) — this project intentionally
diverges from a terse/no-comments default, for the same reason Miranda
does (see its `CLAUDE.md`): a small home-infra codebase maintained
intermittently benefits more from comments carrying forward *why* a
decision was made than from following a general terseness default. Config
follows the same `Default()`-in-Go + YAML-overrides-only pattern as
Miranda's `internal/config` — see `internal/config/config.go`.

## Why this repo *does* use Docker (unlike Miranda)

Miranda's own `CLAUDE.md` says "No Docker, no cgo" — that's a rule about
*Miranda's own runtime*, not a project-wide policy. This service's entire
purpose is executing untrusted code, and Docker's container isolation is
the actual security mechanism, not an implementation detail that could be
swapped out. `CGO_ENABLED=0` still holds here (the Go binary itself is a
static, cgo-free build, deployed and run the same way Miranda's is) — it's
specifically "no Docker for the orchestrator process" that doesn't apply.

## Architecture: where isolation actually happens

```
MCP client --Streamable HTTP--> httpserver (bearer auth) --> mcpserver
                                                                    |
                              ┌─────────────────────────────────────┤
                              │                                     │
                              ▼                                     ▼
                   execute_code tool                  session tools (create/upload/exec/destroy)
                              │                                     │
                              ▼                                     ▼
                  sandbox.Runner.Execute              sessions.Manager (Exec/Upload)
                              │                                     │
                  docker run (hardened flags)         docker exec / docker cp
                              │                         (into long-lived container)
                              ▼                                     ▼
                  fresh, --rm'd, network-enabled      miranda-sess-<id> container
                  ephemeral container                 (network-enabled, writable /workspace)

File upload (out-of-band, caller hosts the bytes — this server pulls, it never accepts a push):
  Caller (e.g. Miranda) hosts the file at some http(s) URI and hands the LLM that URI
  LLM model --> upload_file tool (file_uri) --> mcpserver GETs file_uri itself --> sessions.Manager.Upload --> docker cp
```

**The orchestrator (this Go binary) runs host-native, not in Docker.**

`docker-compose.yml` only builds the *sandbox runtime image* — it is never
`docker compose up`'d. The alternative (containerize the orchestrator too,
mounting `docker.sock` into it so it can spawn sibling containers — "Docker
out of Docker") was considered and rejected: a container with the host's
Docker socket mounted has root-equivalent access to the host, since it can
launch arbitrarily-privileged sibling containers, bind-mount `/`, etc. That
would make the orchestrator itself the weak point in a service whose only
job is isolation. Don't reintroduce this pattern to make deployment
"fully containerized" — the host-native + `docker run` split is the point,
not an oversight. See `../miranda/.claude/skills/deploy` for the analogous
non-Docker deploy this mirrors.

### Every `execute_code` call, in order

1. `internal/httpserver.requireBearerToken` checks
   `Authorization: Bearer <token>` against `auth_token_env`'s value
   (`crypto/subtle.ConstantTimeCompare`; fails closed — an empty configured
   token rejects every request rather than accidentally matching an empty
   presented one, see `auth.go`'s doc comment).
2. `internal/mcpserver.toRequest` validates `language` (the one constraint
   the generated JSON schema can't express — `jsonschema-go` doesn't support
   enum tags) and defaults/clamps `timeout_seconds` against
   `config.SandboxConfig`.
3. `internal/sandbox.Runner.Execute` **re-validates independently**
   (`validateRequest`) before touching Docker at all — this is deliberate
   defense-in-depth, not redundant: `Executor` is a public interface, and
   `Runner` shouldn't trust that every caller did step 2 correctly. Don't
   collapse these into a single validation pass.
4. A concurrency slot is acquired (`Runner.sem`, sized by
   `sandbox.max_concurrent`) — bounds total host resource usage across
   simultaneous calls, on top of each container's own per-call limits.
5. `docker run` executes with the full hardening flag set from
   `internal/sandbox/argv.go` (see below), code piped over **stdin**
   (`python3 -I -B -` / `bash -s`) — never placed in argv or a shell string,
   so there is no argv-injection or shell-injection surface by construction.
6. A watcher goroutine holds a `docker kill <name>` ready to fire the moment
   the per-request timeout expires, because `--rm` alone only removes a
   container *after* it stops — killing just the local `docker run` CLI
   process (what `exec.CommandContext`'s own cancellation does) would leave
   the container running server-side, orphaned.
7. stdout/stderr are captured through `limitedBuffer` (a custom `io.Writer`
   cap — stdlib has `io.LimitReader` but no writer equivalent), truncating
   rather than growing unbounded on a runaway print loop.

### The `docker run` hardening flags (`internal/sandbox/argv.go`)

This is the actual security boundary; read it before changing it.

| Flag | Why |
|---|---|
| `--rm --pull=never` | No lingering containers; never silently pulls a different image than the one built locally |
| `--read-only` + `--tmpfs /tmp:...,noexec,nosuid` | No writable filesystem except a small `noexec` tmpfs — code can't persist anything or write-then-execute a binary |
| `--cap-drop=ALL --security-opt no-new-privileges` | No Linux capabilities, no privilege escalation via setuid binaries |
| `--user 65532:65532` | Runs as a fixed non-root uid (matches the image's `sandbox` user) |
| `--memory/--memory-swap/--cpus/--pids-limit` | Hard resource caps per container (swap disabled entirely — `--memory-swap` set equal to `--memory`) |
| `--ulimit nofile/nproc` | Belt-and-suspenders process/fd limits inside the container |
| No `-v`/bind mounts | Zero host filesystem exposure by construction — there is currently no file-in/file-out support at all; that's a deliberate v1 scope cut, not an oversight (see README) |
| `--env` (credential passthrough) | opt-in allowlist (`sandbox.passthrough_env`) — see "Credential passthrough" in the "Session-scoped containers" section below |

**No longer network-isolated**: this container type used to run with
`--network=none` — previously the single biggest constraint here, blocking
exfiltration and abuse regardless of what the code tried. It was dropped so
that baked-in scripts needing outbound access (e.g.
`docker/scripts/nas_download`, talking to a LAN NAS) don't require a session
just to reach the network — see "Network note" below for the full trade-off.
Every other hardening flag in this table still applies unchanged: this is a
network-access decision, not a general loosening of the container's posture.

This is the same general posture Anthropic's own code-execution tool uses —
a fresh, disposable sandbox per invocation with hard resource/time limits —
minus network isolation specifically, for the reason above.

## Session-scoped containers

In addition to ephemeral `execute_code` containers, the server supports
**session-scoped containers**: long-lived Docker workspaces identified by a
`session_id`. Sessions persist state across multiple `execute_in_session` calls
(pip-installed packages, created files, environment), accept file uploads via
`upload_file`, and return generated files via `download_file` (e.g. a video
converted with `ffmpeg`, an image converted with `Pillow`).

### Tools

| Tool | What it does |
|---|---|
| `create_session` | Starts a session container (`miranda-sess-<id>`, `sleep infinity`); returns `session_id` |
| `upload_file` | Fetches a caller-hosted `file_uri` over HTTP and copies the bytes into `/workspace/<filename>` inside the session |
| `download_file` | Copies a file out of the session (via `docker cp`) into staging, for retrieval via `GET /files/{file_id}` |
| `execute_in_session` | Runs code in the session via `docker exec`; state persists between calls |
| `destroy_session` | Kills and removes the container; idle sweeper does this automatically after `idle_timeout_minutes` |

Only the download direction uses a `filestage.Stager` (see
`internal/filestage`'s package doc) — its size limit is
`max_download_size_bytes`, its files live under `storage_dir`. Upload has no
Stager: `upload_file` fetches straight into a short-lived temp file that's
removed once the `docker cp` into the session completes, capped by
`max_file_size_bytes`.

### File upload flow

File content never travels through MCP tool calls (which would put
potentially megabytes into the LLM context, and previously led to an LLM
hallucinating file bytes it didn't actually have — see the design rationale
in `internal/filestage`'s package doc and Miranda's
`docs/file-staging-refactor.md`). Instead, the caller (typically Miranda)
hosts the file itself and hands the model a URI:

1. **Caller hosts the file** at some `http(s)` URI reachable from this
   server (e.g. Miranda's `GET /files/{id}`, unauthenticated by design — see
   that repo's docs) and includes the URI in what it sends the model.

2. **Model calls `upload_file`** with `{"session_id": "...", "file_uri":
   "..."}`. The server itself performs the `GET` against `file_uri` (bounded
   by a fixed internal timeout, independent of the tool call's own context
   deadline), streams the response body into a temp file capped at
   `sessions.staged_files.max_file_size_bytes` (default 50 MB), then copies
   that temp file into the container via `docker cp` and removes it. The
   filename comes from the response's `Content-Disposition` header if
   present, otherwise the URI's last path segment; the MIME type comes from
   `Content-Type`, falling back to sniffing the first 512 bytes.
   The tool response includes a `capability_note` for file types that require
   additional libraries or tooling (e.g. audio files point at
   `/opt/scripts/transcribe/main.py`, a baked-in `faster-whisper` wrapper — see
   "Pre-installed scripts" below — `Pillow` for images).

There is deliberately no tool anywhere in this server that accepts raw file
bytes as an argument — not even the old `file_id`/`POST /files` staging
handshake, which still left an `upload_file(data=...)`-shaped hole open for a
model to hallucinate into. Fetching bytes is now structurally the server's
job, never the model's.

### File download flow

1. **Model calls `download_file`** with `{"session_id": "...", "path": "..."}`
   (`path` is resolved relative to `/workspace` if it doesn't start with `/`).
   The server first `docker exec`'s a `stat` inside the *running* container to
   check the file's size and type — rejecting a directory or a file over
   `sessions.staged_files.max_download_size_bytes` (default 200 MB) **before**
   copying anything, so an oversized file doesn't cost a full `docker cp` just
   to be discarded. It then `docker cp`'s the file into a host temp path and
   moves it into the download `Stager`'s staging area, returning
   `{"file_id": "...", ...}`.

2. **Caller GETs `/files/{file_id}`** — deliberately *not* bearer-auth-
   protected (see `internal/httpserver`'s `newMux`): `file_id` is a 16-byte
   `crypto/rand` value, TTL-bound by the same staging area, the same "id
   randomness + TTL is the security boundary" model Miranda's own
   unauthenticated `GET /files/{id}` attachment store already relies on
   (`../miranda`'s `internal/attachments/CLAUDE.md`) — and that one is
   reachable over the whole LAN, unlike this server, which only ever binds
   to localhost. Gating this route on the `/mcp` token too meant only
   whoever already held that token (Miranda itself) could ever fetch a
   `download_file` result — so a model could never hand this file's `fileUri`
   to a *different* MCP tool (e.g. a document-upload tool on another
   server) and have that tool fetch it directly; every such handoff would
   401. The server streams the staged file back with
   `Content-Type`/`Content-Disposition` set from the detected MIME type and
   sanitized filename.

3. **Staged downloads expire** after `ttl_minutes` (default 60) — but a
   downloaded file is **not** deleted after its first successful GET. A
   failed or retried HTTP transfer (network blip, client crash mid-download)
   needs to be able to re-fetch the same `file_id`; deleting on first GET
   would make that retry impossible until the model re-ran `download_file`
   from scratch.

`download_file` only applies to sessions, not ephemeral `execute_code`
containers — those are `--rm`'d synchronously before the call returns, so
there's no window afterward to `docker cp` anything out. It also only
supports a single regular file per call, not a directory — a caller that
needs multiple files back should `tar`/`zip` them first via
`execute_in_session` and download the resulting archive.

### Security posture vs. ephemeral containers

The key trade-off: session containers must be able to install packages (`pip
install`) and write files, which requires relaxing some of the ephemeral
container's stricter constraints. Network access and credential passthrough
are no longer part of that trade-off — both container types now share the
same posture on those two axes (see "Network note" and "Credential
passthrough" below); what's left below is genuinely session-specific.

| Flag | Ephemeral (`execute_code`) | Session (`execute_in_session`) | Why |
|---|---|---|---|
| `--network=none` | — (full outbound) | — (full outbound) | Both now have network — see "Network note" below |
| `--read-only` | ✓ | — | `/workspace` must be writable |
| `--rm` | ✓ | — (`--detach` instead) | Container lives until Destroy |
| `--env` (credential passthrough) | opt-in allowlist (`sandbox.passthrough_env`) | opt-in allowlist (`sandbox.passthrough_env`) | Shared config — see "Credential passthrough" below |
| `--user 65532:65532` | ✓ | ✓ | Same non-root uid |
| `--cap-drop=ALL` | ✓ | ✓ | Same capability restrictions |
| `--security-opt no-new-privileges` | ✓ | ✓ | Same |
| `--pids-limit` | ✓ | ✓ | Same value, from `sandbox.pids_limit` |
| `--memory/--cpus` | `sandbox.memory_limit`/`cpu_limit` (1g/1 CPU) | `sessions.memory_limit`/`cpu_limit` (1500m/2 CPU) | **Deliberately different, not shared** — see note below |

**CPU/memory note**: sessions get their own, more generous resource budget
(`sessions.memory_limit`/`cpu_limit` in config, separate fields from
`sandbox.memory_limit`/`cpu_limit`) rather than reusing the ephemeral
container's. This was a real production bug, not a hypothetical: ephemeral
containers are tuned for short, arbitrary snippets (1 CPU is plenty), but
sessions run genuine compute workloads through `execute_in_session` — e.g.
faster-whisper transcription — and inheriting the 1-CPU ephemeral budget
throttled these badly (a `cpu_threads=4` transcription call oversubscribed a
1-core cgroup quota, making it slower than an unthrottled single thread would
have been, and a 109s audio file still didn't finish inside a 300s timeout).
Defaults (`cpu_limit: "2"`, `memory_limit: "1500m"`) are tuned for the
production host (Intel i5-3470, 4 physical cores, no Hyper-Threading, 7.2GB
RAM): 2 CPUs gives a session real speedup while leaving 2 cores for the
host/Docker daemon/Miranda itself. Note `sessions.max_concurrent` (default 5)
times `cpu_limit` can exceed the host's physical core count — that's fine,
`--cpus` is a cgroup CFS fair-share quota, not a reservation, so worst case is
throttling among simultaneously busy sessions, not a crash; concurrent
CPU-heavy sessions are an edge case for a single-user home-assistant
deployment, not the steady state. If you deploy this elsewhere, adjust both
values to match that host's actual core count.

### Pre-installed scripts (`/opt/scripts`)

`docker/scripts/` on the host is copied wholesale into `/opt/scripts/` in
the image (one `COPY docker/scripts/ /opt/scripts/` in `sandbox.Dockerfile`,
not a line per file). It exists for tasks worth solving once in a real
script rather than leaving every calling model to reinvent the right
library calls and parameters per request — which is exactly what went wrong
before this existed: a real transcription attempt tried `compute_type`
default (OOMs on CPU), then `cpu_threads=4` under a 1-CPU cgroup quota
(oversubscribed, throttled worse than 1 thread would have been), then
`"tiny"` (not pre-baked, blocked by `HF_HUB_OFFLINE`), and never finished a
109s file even at a 300s timeout.

**Directory convention**: each script gets its own subdirectory —
`docker/scripts/<name>/<entrypoint>` plus a required `<name>/meta.json`
(`{"name", "language", "entrypoint", "summary", "usage",
"requires_session"}` — see `docker/scripts/*/meta.json` for the two real
examples, and `internal/mcpserver/scripts.go`'s `scriptMeta` doc comment for
what each field means). Adding a script is "make a new subdirectory with an
entrypoint and a meta.json", no Go source edit required. Still baked into
the image at build time, not a runtime-writable/bind-mounted directory —
see `scriptMeta`'s doc comment for why that trade-off (rebuild-to-add vs.
keeping ephemeral containers' `--read-only`/network-isolated immutability
invariant intact) was made deliberately, not by default.

**How a calling model learns these scripts exist** — three mechanisms,
layered so a gap in one doesn't lose the model entirely:
- **`list_scripts`**, a dedicated MCP tool (`internal/mcpserver/scripts.go`)
  listing every script's `summary`, `usage`, and `requires_session`. This
  replaced two earlier, less scalable approaches in sequence: first a
  hand-maintained sentence naming each script directly in the
  `execute_code`/`execute_in_session` descriptions (which had already
  drifted once — `execute_code`'s description still only mentioned "audio
  transcription" after `medical_profile_pdf` was added, because only
  `execute_in_session`'s was updated by hand), then a `# catalog: <summary>`
  marker comment scanned out of each flat script file (fixed the drift, but
  every `execute_code`/`execute_in_session` call still paid the growing
  catalog's token cost even for trivial one-off code with no plausible use
  for any script). `list_scripts` is called on demand instead, keeping that
  per-call cost constant.
- The `execute_code`/`execute_in_session` tool descriptions
  (`internal/mcpserver/server.go`, `sessions.go`) still carry one short,
  constant-cost line (`scriptCatalogHint`) pointing at `list_scripts` — the
  generic, always-visible nudge that works even when no file was uploaded
  through `upload_file` at all. Deliberately *not* removed in favor of
  `list_scripts` alone: a tool the model must proactively call has the same
  discoverability risk that caused the original drift-to-prose problem in
  the first place (see git history around when `list_scripts` was added) —
  this line is the fallback that doesn't depend on the model choosing to
  act on it.
- `filestage.CapabilityNote` gives a specific, just-in-time pointer at the
  moment it's most relevant: uploading an audio file's `capability_note`
  names `/opt/scripts/transcribe/main.py` directly, rather than describing
  `WhisperModel(...)` usage generically. Update this whenever a script's
  purpose maps to a MIME type/file category, in addition to (not instead of)
  the two mechanisms above.

**`transcribe/main.py`** wraps faster-whisper with the parameters known to
actually work in this sandbox — `compute_type="int8"`, `cpu_threads`
matching `sessions.cpu_limit` above, `beam_size=1`, `vad_filter=True`. It
chunks in `DEFAULT_CHUNK_SECONDS` (120s) pieces *by default*, even if the
caller passes no `--start`/`--duration` at all — a lone
`python3 main.py <file>` on a long recording still only processes the first
120s and reports `next_start`/`remaining_seconds`,
rather than one process attempting the whole file. Each invocation appends
its chunk's text to a transcript file in `/workspace`, so a caller
transcribes a long file as a sequence of `execute_in_session` calls (one
per chunk, looping on `--start next_start` until `remaining_seconds` hits
0) instead of one call with a very long `timeout_seconds` — the latter is
also bounded by the *caller's own* transport-level deadline, which this
service doesn't control, so it can fail even when the sandbox-side timeout
would have been enough. Verified end-to-end on real (TTS-generated) speech
against the deployed production image: a 90.4s file split into 30s chunks
transcribed correctly across 4 sequential `docker exec` calls, with the
expected trade-off that hard cuts at chunk boundaries can clip a word or
two mid-sentence — an inherent cost of chunking, not a bug to fix.

Chunk length is a real trade-off, not just "bigger is safer": each
invocation is a **fresh process** (see the next paragraph for why), so
smaller chunks mean paying that fixed ~15-20s model-load cost more often
relative to actual transcription time. 60s was picked as a reasonable
middle ground, not derived from a formula — revisit if production usage
shows it's off in either direction.

**Why the model reloads on every call**: `execute_in_session` runs code via
`docker exec` (`internal/sessions/argv.go`'s `sessionExecArgv`) — each call
starts a brand-new `python3` process inside the (already-running) session
container. The *container* is long-lived, but nothing keeps a Python
interpreter or the loaded `WhisperModel` object resident between calls;
only the container's filesystem (`/workspace`) persists. So
`WhisperModel(...)` gets reconstructed from disk on every invocation,
whether that call transcribes 60s or 0.4s of audio. A persistent
in-container daemon (load the model once, accept transcription requests
over a local socket for subsequent calls) would avoid this, but isn't
implemented — it adds real complexity (a process to keep alive across the
idle sweeper, crash recovery, a request protocol) for a cost that's
currently just ~15-20s per chunk, which a 60s default chunk length already
amortizes reasonably. Don't add this without evidence the reload cost is
actually the bottleneck in practice.

**Network note**: both session containers *and* ephemeral `execute_code`
containers have unrestricted outbound internet access, not just access to
PyPI. This is an intentional trade-off for the home assistant use case: the
threat model is a trusted personal model misbehaving, not an adversarial
user injecting code. Sessions need it for per-call `pip install`; ephemeral
containers were made to match (dropping their earlier `--network=none`) so
that baked-in scripts needing outbound access — e.g.
`docker/scripts/nas_download`, talking to a LAN NAS — work from a single
`execute_code` call instead of requiring a session just to reach the
network.

**This removed the one tier of this system that was network-isolated.**
Before this change, "run it in ephemeral `execute_code`, not a session" was
the actual answer to "how do I run something less trusted" — that answer no
longer holds, because neither container type is network-isolated anymore.
If a future caller genuinely needs an isolated-execution tier again (e.g. to
run untrusted, externally-sourced code), it has to be a new, explicit
option (a config flag reintroducing `--network=none` for that call), not an
assumption that `execute_code` already provides it.

If you need egress control short of full isolation, the right fix is
filtering at the Docker network layer (a custom bridge network with an
outbound HTTP proxy whitelisting specific hosts — `pypi.org`/
`files.pythonhosted.org` for pip, or a NAS's LAN address for
`nas_download`), not restoring `--network=none` wholesale.

Session containers can `pip install` but **not** `apt-get install` — the
container runs as non-root user 65532 and has no `sudo` access. Python
packages installed via `pip install --user` land in `/workspace/.local/`
(because `HOME=/workspace` is set at container start).

The `/workspace` directory is the intended place for all session state: uploaded
files, pip user-site packages, code-created files. It is world-writable inside
the container (`chmod 777` applied at session creation for compatibility with
pre-existing images).

**Credential passthrough (`sandbox.passthrough_env`)**: containers otherwise
get no environment variables beyond session containers' `HOME=/workspace` —
there was no mechanism at all for a script to reach a credential from the
orchestrator's own `.env` until `docker/scripts/nas_download` needed one
(NAS username/password for Synology Download Station's API). Rather than
hardcoding that one script's three variable names into argv construction,
`sandbox.passthrough_env` in `config.yaml` is a generic, opt-in allowlist of
variable *names*, read once from `SandboxConfig` and applied identically by
both `internal/sandbox/argv.go`'s `runArgv` (ephemeral) and
`internal/sessions/argv.go`'s `sessionRunArgv` (session, which takes a
`SandboxConfig` alongside its own `SessionsConfig` for exactly this field).
Each forwards every listed name it finds via `os.LookupEnv` as
`docker run --env NAME=value`, skipping any name that isn't actually set (so
a script sees "missing" rather than an empty string).

This field used to be session-only, back when ephemeral containers ran with
`--network=none` and a forwarded credential there would have been unusable.
Once ephemeral gained network access (see "Network note" above), that
reasoning no longer held, so the field moved to apply to both — meaning
**any** `execute_code` snippet a model runs can now see and potentially
exfiltrate whatever is listed here, not just deliberately-authored scripts
like `nas_download`. Only list a variable here if you've accepted that
every one-off ephemeral snippet, not just trusted baked-in scripts, can read
it.

### Idle sweeper

A background goroutine (analogous to Miranda's `sweepIdleSessions`) calls
`sessions.Manager.sweepIdle` every minute. Sessions idle longer than
`idle_timeout_minutes` (default 30) are destroyed automatically. This prevents
container leak when model-tool conversations don't explicitly call
`destroy_session`.

## Testing

Docker-backed tests (`internal/sandbox/runner_test.go`,
`internal/sessions/manager_test.go`,
`test/integration/server_test.go`'s `TestServer_CallTool_RealDockerExecutor`)
skip automatically — not fail — when `docker` isn't on `PATH` or when the
`code-execution-sandbox-runtime:latest` image hasn't been built yet
(`docker image inspect` check). Run `make docker-build` (or
`docker compose build sandbox`) once before `make docker-test` to exercise
them for real; plain `make test`/`go test ./...` will silently skip them,
which is expected in an environment without Docker (e.g. some CI runners),
not a sign something's broken.

Session tests create real Docker containers named `miranda-sess-<id>`. Each
test registers a `t.Cleanup` that destroys the session, so containers don't
accumulate after a test run. If tests are killed mid-run (e.g. `^C`), leftover
containers can be cleaned up manually:
```
docker ps -a --filter label=managed-by=code-execution-sandbox-session -q | xargs docker rm -f
```

## Deploying

Host-native binary + remote `docker compose build sandbox`, deployed to the
same server as Miranda (`archer@192.168.1.50`) via `scripts/deploy.sh` — see
`.claude/skills/deploy/SKILL.md` for the full flow. `config.yaml` and `.env`
(holding `SANDBOX_MCP_TOKEN`) are managed on the server separately and never
touched by deploy.
