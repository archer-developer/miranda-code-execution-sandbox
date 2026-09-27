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

# Core command-line tools, ffmpeg, and PDF-generation runtime dependencies are
# baked into the image rather than apt-installed per call/session: session
# containers run as non-root uid 65532 with no sudo, and ephemeral execute_code
# containers are read-only and network-isolated. ffmpeg is needed by
# faster-whisper for audio decoding; the font/fontconfig and Cairo/Pango/GDK
# packages make common Python PDF stacks (for example HTML/CSS renderers and
# ReportLab-style generators) work offline with Cyrillic-capable fonts.
# tesseract-ocr (+ rus/eng trained data) is baked in for the same non-root
# reason: the calling model has native vision and should read images itself
# almost always, but for the rare fallback case (blurry/rotated/low-quality
# photo it genuinely can't read), OCR needs to already be on disk — a
# session's `apt-get install tesseract-ocr` would silently no-op under uid
# 65532 with no sudo, which is exactly what happened before this was added
# (see Miranda's CLAUDE.md agent-loop notes on the image-handling prompt).
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        bash \
        coreutils \
        curl \
        ffmpeg \
        fontconfig \
        fonts-dejavu \
        fonts-liberation \
        fonts-noto-core \
        fonts-noto-extra \
        libcairo2 \
        libffi8 \
        libgdk-pixbuf-2.0-0 \
        libpango-1.0-0 \
        libpangocairo-1.0-0 \
        shared-mime-info \
        tesseract-ocr \
        tesseract-ocr-rus \
        tesseract-ocr-eng \
    && fc-cache -f \
    && rm -rf /var/lib/apt/lists/*

# faster-whisper (CTranslate2-based Whisper reimplementation, notably lighter
# and faster than openai-whisper since it has no torch dependency) is
# installed here, as root, into the system site-packages — not left to
# per-call `pip install --user`, so it works from ephemeral --read-only
# execute_code containers too, not just writable session containers.
#
# PDF-generation libraries are installed for the same reason: ephemeral
# containers are network-isolated/read-only and session containers run as
# non-root. reportlab covers direct PDF generation, weasyprint covers HTML/CSS
# to PDF using the Cairo/Pango/fontconfig packages installed above, pypdf covers
# common PDF manipulation, and pillow covers image handling. jinja2 renders the
# HTML templates baked-in scripts (e.g. medical_profile_pdf.py) feed to
# weasyprint, for the same offline/non-root reasons as the rest of this list.
# pytesseract is the thin wrapper around the tesseract-ocr binary installed
# above — baking it in too means the OCR fallback path needs no per-session
# `pip install`, just `import pytesseract`.
RUN pip install --no-cache-dir \
    faster-whisper \
    reportlab \
    weasyprint \
    pypdf \
    pillow \
    pytesseract \
    python-docx \
    openpyxl \
    jinja2

# HF_HOME fixes the Hugging Face cache to a known, image-baked path rather
# than the default "~/.cache/huggingface" — which would resolve differently
# (or not exist at all) depending on $HOME, and ephemeral containers' uid
# 65532 has no home directory (--no-create-home below) and a fresh,
# --read-only tmpfs per call anyway, so a $HOME-relative cache could never
# survive between runs. This ENV persists into every container started from
# the image (neither argv.go passes an --env HF_HOME override), so both
# ephemeral and session containers resolve to this same pre-populated path.
ENV HF_HOME=/opt/hf-cache

# Pre-download the "small" faster-whisper model's weights at build time via
# download_model() — deliberately NOT `WhisperModel("small")`, which would
# also construct a ctranslate2.models.Whisper and load the weights into
# process memory; download_model() only fetches files to disk. That
# distinction is the point: weights must be on disk and ready for offline
# use (ephemeral containers run with --network=none and could never fetch
# them at request time), but must NOT be resident in memory until code
# running inside a container explicitly calls WhisperModel(...) — otherwise
# every container, even ones never touching audio, would pay the model's
# memory cost just from starting up. "small" (~484MB on disk) needs more
# than the 256MB-class defaults this image used to assume; see
# internal/config/config.go's SandboxConfig.MemoryLimit, raised accordingly.
# Note for callers: WhisperModel("small") MUST be loaded with
# compute_type="int8" — CPU inference otherwise upcasts the float16 weights
# to float32 (~2x the memory), which OOMs even at the raised 1g default
# (verified: int8 fits comfortably in 1g, default compute type does not).
RUN python3 -c "from faster_whisper.utils import download_model; download_model('small')" \
    && chmod -R a+rX /opt/hf-cache

# HF_HUB_OFFLINE=1 is set only *after* the download above (it would block
# that download entirely if set first). At runtime, huggingface_hub's
# default behavior — even with a complete local snapshot — is to still try
# an online freshness check before using the cache. In network-enabled
# session containers that "succeeds" in reaching the network, then tries to
# persist the re-resolved revision by writing to
# hub/models--Systran--faster-whisper-small/refs/main, which fails with
# EACCES: /opt/hf-cache is root-owned and only chmod'd a+rX (read-only for
# uid 65532) above, deliberately, since nothing should be writing into a
# baked-in model cache at runtime. huggingface_hub currently swallows that
# specific write failure and falls back to the local snapshot, but that
# still means every first model load in a session container pays for a
# real network round-trip (slow/flaky network -> looks like a hang) purely
# to reach a no-op. HF_HUB_OFFLINE=1 skips the online check altogether, so
# loading "small" is fast, deterministic, and warning-free in both
# ephemeral and session containers, matching the fact that its weights are
# fully pre-baked and never need a freshness check. Trade-off: any *other*
# model size a session tries to load via WhisperModel(...) can no longer
# download on demand — session code can opt back in with
# `del os.environ["HF_HUB_OFFLINE"]` if that's ever needed.
ENV HF_HUB_OFFLINE=1

# /opt/scripts holds baked-in helpers for tasks that would otherwise need a
# calling model to rediscover the right library calls/parameters from
# scratch every time (see transcribe.py's docstring for a concrete example
# of that going wrong in production). The whole docker/scripts/ directory is
# copied as a unit — deliberately not one COPY per script — so adding a new
# helper is just "drop a file in docker/scripts/", no Dockerfile edit needed.
# a+rX (read+traverse, not writable) matches /opt/hf-cache's permissions
# above: readable by uid 65532 in both ephemeral and session containers,
# never writable at runtime. See CLAUDE.md's session security table and the
# execute_code/execute_in_session tool descriptions (internal/mcpserver) for
# how callers are told this directory exists.
COPY docker/scripts/ /opt/scripts/
RUN chmod -R a+rX /opt/scripts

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