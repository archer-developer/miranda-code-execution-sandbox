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
MCP client --Streamable HTTP--> httpserver (bearer auth) --> mcpserver (execute_code tool)
                                                                    |
                                                                    v
                                                          sandbox.Runner.Execute
                                                                    |
                                                     docker run (hardened flags, see below)
                                                                    |
                                                                    v
                                                    fresh, --rm'd, network-isolated container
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
| `--network=none` | No network access at all — the single biggest constraint; blocks exfiltration and abuse regardless of what the code tries |
| `--read-only` + `--tmpfs /tmp:...,noexec,nosuid` | No writable filesystem except a small `noexec` tmpfs — code can't persist anything or write-then-execute a binary |
| `--cap-drop=ALL --security-opt no-new-privileges` | No Linux capabilities, no privilege escalation via setuid binaries |
| `--user 65532:65532` | Runs as a fixed non-root uid (matches the image's `sandbox` user) |
| `--memory/--memory-swap/--cpus/--pids-limit` | Hard resource caps per container (swap disabled entirely — `--memory-swap` set equal to `--memory`) |
| `--ulimit nofile/nproc` | Belt-and-suspenders process/fd limits inside the container |
| No `-v`/bind mounts, no `-e`/env passthrough | Zero host filesystem exposure and no secrets leak into the sandbox by construction — there is currently no file-in/file-out support at all; that's a deliberate v1 scope cut, not an oversight (see README) |

This is the same posture Anthropic's own code-execution tool uses: a fresh,
disposable, network-isolated sandbox per invocation with hard resource/time
limits and no ambient credentials, rather than a shared long-lived
interpreter process.

## Testing

Docker-backed tests (`internal/sandbox/runner_test.go`,
`test/integration/server_test.go`'s `TestServer_CallTool_RealDockerExecutor`)
skip automatically — not fail — when `docker` isn't on `PATH` or when the
`code-execution-sandbox-runtime:latest` image hasn't been built yet
(`docker image inspect` check). Run `make docker-build` (or
`docker compose build sandbox`) once before `make docker-test` to exercise
them for real; plain `make test`/`go test ./...` will silently skip them,
which is expected in an environment without Docker (e.g. some CI runners),
not a sign something's broken.

## Deploying

Host-native binary + remote `docker compose build sandbox`, deployed to the
same server as Miranda (`archer@192.168.1.50`) via `scripts/deploy.sh` — see
`.claude/skills/deploy/SKILL.md` for the full flow. `config.yaml` and `.env`
(holding `SANDBOX_MCP_TOKEN`) are managed on the server separately and never
touched by deploy.
