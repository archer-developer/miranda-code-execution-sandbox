#!/usr/bin/env bash
# Builds code-execution-sandbox for linux/amd64, ships it plus the sandbox
# Dockerfile/compose file to the server over SSH, rebuilds the sandbox
# runtime image there, and restarts the systemd --user service. Only the
# binary and the Docker build context are touched on the server —
# config.yaml and .env are never uploaded or overwritten, since they hold
# server-specific state (the auth token, resource limits tuned for that
# host).
set -euo pipefail
cd "$(dirname "$0")/.."

remote_host="archer@192.168.1.50"
remote_dir="code-execution-sandbox"  # relative to the SSH user's $HOME
service_name="code-execution-sandbox"
build_out="dist/code-execution-sandbox-linux-amd64"
unit_file="$(mktemp)"
trap 'rm -f "$unit_file"' EXIT

echo "==> Building $build_out (GOOS=linux GOARCH=amd64, CGO_ENABLED=0)"
mkdir -p dist
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o "$build_out" ./cmd/code-execution-sandbox

# %h expands to the systemd --user service's own $HOME on the target host,
# so this unit never has to hardcode a path that might differ per server.
cat >"$unit_file" <<EOF
[Unit]
Description=code-execution-sandbox MCP server
After=network-online.target docker.service
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=%h/${remote_dir}
ExecStart=%h/${remote_dir}/${service_name}
Restart=on-failure
RestartSec=2

[Install]
WantedBy=default.target
EOF

echo "==> Uploading binary, Docker build context, and systemd unit to ${remote_host}:~/${remote_dir}"
ssh "$remote_host" "mkdir -p ~/${remote_dir}/docker ~/.config/systemd/user"
scp -q "$build_out" "${remote_host}:~/${remote_dir}/${service_name}.new"
scp -q docker-compose.yml "${remote_host}:~/${remote_dir}/docker-compose.yml"
scp -q docker/sandbox.Dockerfile "${remote_host}:~/${remote_dir}/docker/sandbox.Dockerfile"
# docker/scripts/ is a build-context dependency of sandbox.Dockerfile (COPY
# docker/scripts/ /opt/scripts/), not just the Dockerfile itself, so it has
# to be synced too — the remote copy is removed first so a script deleted
# locally doesn't linger on the server after `scp -r`.
ssh "$remote_host" "rm -rf ~/${remote_dir}/docker/scripts"
scp -qr docker/scripts "${remote_host}:~/${remote_dir}/docker/scripts"
scp -q "$unit_file" "${remote_host}:~/.config/systemd/user/${service_name}.service"

echo "==> Rebuilding sandbox runtime image, installing and restarting on ${remote_host}"
ssh "$remote_host" bash -s -- "$remote_dir" "$service_name" <<'REMOTE'
set -euo pipefail
remote_dir="$1"
service_name="$2"

cd ~/"$remote_dir"

if ! docker version >/dev/null 2>&1; then
  echo "ERROR: 'docker version' failed for this user — is $(whoami) in the docker group?" >&2
  echo "  One-time fix: sudo usermod -aG docker $(whoami), then re-login." >&2
  exit 1
fi

echo "--- docker compose build sandbox ---"
docker compose build sandbox

# The image itself is already fully unpacked into Docker's local store by
# the build above (`docker run` doesn't lazily fetch layers), so there's no
# image-level cold start left. What *is* still cold right after a build is
# the OS page cache for the ~500MB faster-whisper "small" model baked into
# the image (docker/sandbox.Dockerfile) — nothing has read those files yet
# on this host. Loading the model once here, in a throwaway container run
# the same way a real request would, pages the weight files into the host's
# disk cache so the first real transcription request after this deploy
# isn't the one paying that cost. It also doubles as a smoke test: if the
# offline model load is ever broken (e.g. a permissions issue on
# /opt/hf-cache that only shows up on this host), deploy fails here instead
# of on a real user's first audio request.
echo "--- warming faster-whisper model cache ---"
docker run --rm --user 65532:65532 --network=none code-execution-sandbox-runtime:latest \
  python3 -c "from faster_whisper import WhisperModel; WhisperModel('small', compute_type='int8'); print('faster-whisper warm-up OK')"

chmod +x ~/"$remote_dir"/"$service_name".new
mv ~/"$remote_dir"/"$service_name".new ~/"$remote_dir"/"$service_name"

systemctl --user daemon-reload
systemctl --user enable --now "$service_name" >/dev/null
systemctl --user restart "$service_name"

if [ "$(loginctl show-user "$(whoami)" --property=Linger --value 2>/dev/null)" != "yes" ]; then
  echo "WARNING: lingering is not enabled for this user — the service will" >&2
  echo "  stop when the SSH session ends. Run once: loginctl enable-linger $(whoami)" >&2
fi

echo "--- systemctl --user status $service_name ---"
systemctl --user --no-pager -l status "$service_name" || true

echo "--- health check ---"
for i in 1 2 3 4 5; do
  if curl -fsS -m 2 http://localhost:8788/healthz; then
    echo
    exit 0
  fi
  sleep 1
done
echo "healthz check failed after restart" >&2
exit 1
REMOTE

echo "==> Deploy complete"
