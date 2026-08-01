---
name: deploy
description: Build code-execution-sandbox for linux/amd64, ship it plus the sandbox Dockerfile/compose file to the production server (archer@192.168.1.50) over SSH, rebuild the sandbox runtime image there, and restart the systemd --user service. Use when the user asks to deploy, release, ship, push to the server, or restart the remote code-execution-sandbox process.
---

# Deploying code-execution-sandbox

This service is a host-native Go binary (`CGO_ENABLED=0`, no cgo) that
talks to the *local* Docker daemon to spawn ephemeral sandbox containers —
see `CLAUDE.md` for why the orchestrator itself is not containerized.
Deploying means: cross-compile the binary, ship it plus the Docker build
context for the sandbox runtime image, rebuild that image on the server,
and restart the process.

## What this does

Run `scripts/deploy.sh` from the repo root. It:

1. Builds `dist/code-execution-sandbox-linux-amd64` with
   `GOOS=linux GOARCH=amd64 CGO_ENABLED=0`.
2. Uploads the binary to
   `archer@192.168.1.50:~/code-execution-sandbox/code-execution-sandbox.new`,
   then `mv`s it into place (atomic rename, safe while the old binary is
   still running).
3. Uploads `docker-compose.yml` and `docker/sandbox.Dockerfile`, then runs
   `docker compose build sandbox` on the server to (re)build the
   `code-execution-sandbox-runtime` image the orchestrator spawns
   containers from — this is already a full local build, so the image
   itself is never "cold" (no lazy layer pulls on `docker run`).
4. Runs a throwaway `docker run` that loads the baked-in faster-whisper
   "small" model once, warming the host's OS page cache for its ~500MB of
   weight files so the first real transcription request after deploy isn't
   the one paying that disk-read cost. Also doubles as a smoke test for the
   offline model-load path on the actual server, since a Dockerfile build
   step succeeding locally doesn't guarantee the same on the target host
   (e.g. a permissions issue on `/opt/hf-cache`).
5. Generates and uploads a `systemd --user` unit
   (`~/.config/systemd/user/code-execution-sandbox.service`) from a
   template in the script, so the unit is always in sync with the script
   rather than hand-maintained on the server.
6. Runs `systemctl --user daemon-reload` and `restart code-execution-sandbox`,
   then prints `systemctl --user status` and polls
   `http://localhost:8788/healthz` on the server to confirm the new
   process actually came up *and* can reach the local Docker daemon
   (`/healthz` checks `docker version`, not just process liveness).

It never touches `config.yaml` or `.env` on the server — those hold
server-specific secrets (`SANDBOX_MCP_TOKEN`) and are managed separately,
outside this skill.

```bash
./scripts/deploy.sh
```

## Before running

- This talks to a real production server over SSH, rebuilds a Docker image,
  and restarts a live process — run it when the user has actually asked to
  deploy, not speculatively. If invoked outside an explicit
  "deploy"/"release" request, confirm with the user first.
- Make sure the working tree is in the state the user wants shipped (check
  `git status`; ask before deploying uncommitted or unpushed changes if
  that seems unintentional).
- SSH auth to `archer@192.168.1.50` must already work key-based
  (`ssh archer@192.168.1.50` with no password prompt) — this skill doesn't
  set that up.
- The deploy user must be able to run `docker`/`docker compose` without
  `sudo` (i.e. already in the `docker` group on the server) — the script
  checks this and warns if not, but can't fix it remotely without a
  password prompt.

## One-time server setup (not part of every deploy)

`systemd --user` services stop when the user's last login session ends
unless lingering is enabled. The deploy script detects and warns about this
but can't fix it remotely without a password prompt. If the warning
appears, run once:

```bash
ssh archer@192.168.1.50 loginctl enable-linger archer
```

Docker group membership (if the deploy script warns about it), also
one-time and also needs a password prompt so it isn't automated:

```bash
ssh archer@192.168.1.50 sudo usermod -aG docker archer
# then archer needs to log out/in (or the linger session restarted) for
# the new group membership to take effect
```

`SANDBOX_MCP_TOKEN` (the bearer token Miranda's `mcp.servers[].token_env`
authenticates with) must already be set in the server's environment or
`~/code-execution-sandbox/.env` before the service will accept authenticated
requests — this skill never generates or uploads secrets.

## If something goes wrong

- Build fails locally: fix it like any other Go build failure — the deploy
  script doesn't touch anything remote until the binary compiles.
- `docker compose build sandbox` fails on the server: SSH in and run it by
  hand (`cd ~/code-execution-sandbox && docker compose build sandbox`) to see
  the full Docker build output; the deploy script only shows a summary.
- `healthz` check fails after restart: SSH in and check the unit's own
  logs, since stdout/stderr under systemd go to the journal:
  ```bash
  ssh archer@192.168.1.50 journalctl --user -u code-execution-sandbox -n 100 --no-pager
  ```
  A `healthz` failure specifically about Docker (not process liveness)
  usually means the sandbox runtime image didn't build, or the deploy
  user isn't in the `docker` group — see above.
- To roll back, re-run this skill after `git checkout` to the last-good
  commit — there's no separate rollback path; redeploying an old commit is
  the rollback. Note this also rebuilds the sandbox image from that
  commit's `docker/sandbox.Dockerfile`.
