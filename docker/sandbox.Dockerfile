# Minimal, hardened runtime image for code-execution-sandbox's ephemeral
# execution containers. Every `docker run` invocation
# (internal/sandbox/argv.go) layers additional hardening on top of this at
# the container level (--network=none, --read-only, --cap-drop=ALL,
# --user 65532:65532, resource/pids limits, no bind mounts) — this image
# only needs to provide the interpreters and run safely as that non-root
# user, without setuid tooling or extra packages (curl, wget, compilers,
# package managers) that would widen the attack surface for no benefit,
# since the container has no network access to use them with anyway.
FROM python:3.12-slim

RUN apt-get update \
    && apt-get install -y --no-install-recommends bash coreutils \
    && rm -rf /var/lib/apt/lists/*

# uid/gid 65532 matches the --user flag every `docker run` invocation uses
# (internal/sandbox/argv.go) — distroless's conventional "nonroot" id, kept
# here for consistency even though this base image isn't distroless.
RUN groupadd --gid 65532 sandbox \
    && useradd --uid 65532 --gid 65532 --no-create-home --shell /usr/sbin/nologin sandbox

USER 65532:65532
WORKDIR /tmp

# No ENTRYPOINT/CMD: internal/sandbox/argv.go always supplies the full
# command explicitly on every `docker run` (`python3 -I -B -` or `bash -s`),
# so there's nothing for a default entrypoint to do.
