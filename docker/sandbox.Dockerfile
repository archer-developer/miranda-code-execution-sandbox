# Minimal, hardened runtime image for code-execution-sandbox's containers.
# Used for both:
#   - Ephemeral execute_code containers (docker run --rm, network-isolated,
#     read-only filesystem): the container is gone after each call.
#   - Session containers (docker run --detach, network-enabled, writable
#     /workspace): the container stays alive until destroy_session or the
#     idle sweeper. See internal/sessions/manager.go for how they differ.
#
# Every `docker run`/`docker exec` invocation layers additional hardening on
# top of this at the container level (--network=none or network-enabled,
# --read-only or writable, --cap-drop=ALL, --user 65532:65532, resource/pids
# limits, no bind mounts) — this image only needs to provide the interpreters
# and run safely as that non-root user, without setuid tooling or extra
# packages that would widen the attack surface.
FROM python:3.12-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends bash coreutils \
    && rm -rf /var/lib/apt/lists/*

# uid/gid 65532 matches the --user flag every container invocation uses
# (internal/sandbox/argv.go, internal/sessions/argv.go) — distroless's
# conventional "nonroot" id, kept here for consistency even though this
# base image isn't distroless.
RUN groupadd --gid 65532 sandbox \
    && useradd --uid 65532 --gid 65532 --no-create-home --shell /usr/sbin/nologin sandbox

# /workspace is the persistent directory inside session containers: files
# uploaded via upload_file land here, code runs with this as the working
# directory, and pip install --user (with HOME=/workspace, set at container
# start by sessionRunArgv) writes packages under /workspace/.local/.
#
# Ephemeral execute_code containers ignore /workspace entirely — they run with
# WORKDIR /tmp and --read-only, so /workspace is inaccessible in that mode
# anyway. Having it in the image does no harm.
RUN mkdir -p /workspace \
    && chown 65532:65532 /workspace

USER 65532:65532
WORKDIR /tmp

# No ENTRYPOINT/CMD: internal/sandbox/argv.go always supplies the full
# command explicitly on every `docker run` (`python3 -I -B -` or `bash -s`),
# and internal/sessions/argv.go starts session containers with `sleep infinity`.