#!/usr/bin/env python3
# catalog: Transcribes audio/video to text with faster-whisper, chunked for long files. Use instead of calling WhisperModel yourself.
"""Baked-in faster-whisper transcription helper (installed at /opt/scripts/transcribe.py).

Exists because leaving parameter choices to whatever code a calling model
writes on the fly was actively harmful in production: a real transcription
attempt tried compute_type default (OOMs on CPU), then cpu_threads=4 under a
1-CPU cgroup quota (oversubscribed, throttled worse than 1 thread would have
been), then "tiny" (not pre-baked, blocked by HF_HUB_OFFLINE), and never
completed a 109s file even at a 300s timeout. This script hardcodes the
settings that are known to work well in *this* sandbox instead of asking
every caller to rediscover them:
  - compute_type="int8": the only compute type that fits the session
    container's memory budget with the pre-baked "small" model (see
    docker/sandbox.Dockerfile's model-download step).
  - cpu_threads matching sessions.cpu_limit (internal/config/config.go) —
    keep these in sync if that config value ever changes.
  - beam_size=1 (vs. faster-whisper's default 5) and vad_filter=True: real
    speedups on CPU, at some accuracy cost that's an acceptable trade for a
    sandbox this compute-constrained.

Chunks by default (DEFAULT_CHUNK_SECONDS below), even if the caller doesn't
pass --start/--duration at all: a single very long docker exec is bounded
not just by the sandbox's own timeout but by the calling client's own
transport-level deadline too, which this service doesn't control, so one
call attempting an entire long file is unsafe by default rather than an
opt-in precaution. Each invocation appends its chunk's text to --out
(default: <audio>.txt) and reports how much of the file remains, so a
caller loops: read "remaining_seconds" from the output, issue the next call
with the printed --start, until remaining_seconds reaches 0.
"""
import argparse
import os
import subprocess
import sys
import tempfile

DEFAULT_MODEL = "small"
CPU_THREADS = 2  # keep in sync with sessions.cpu_limit in config.yaml.dist
# Default chunk length when --duration isn't given. Applies even on the
# first call with no --start/--duration at all, so a caller who forgets to
# chunk a long file still gets a bounded first chunk (plus a next_start to
# continue from) instead of one process attempting the whole file — 60s
# balances a handful of chunks per typical recording against per-call model
# load overhead (~15-20s fixed cost per invocation, since each
# execute_in_session call is a fresh process — see CLAUDE.md's "Pre-installed
# scripts" section for why nothing keeps the model resident between calls).
DEFAULT_CHUNK_SECONDS = 120.0


def probe_duration(path: str) -> float:
    out = subprocess.run(
        ["ffprobe", "-v", "error", "-show_entries", "format=duration",
         "-of", "default=noprint_wrappers=1:nokey=1", path],
        capture_output=True, text=True, check=True,
    )
    return float(out.stdout.strip())


def extract_chunk(src: str, start: float, duration: float, dst: str) -> None:
    # 16kHz mono is what faster-whisper/ctranslate2 expects internally anyway;
    # resampling here (rather than letting it happen implicitly per-chunk)
    # keeps ffmpeg's own decode cost out of the per-chunk timing budget below.
    subprocess.run(
        ["ffmpeg", "-y", "-loglevel", "error", "-i", src,
         "-ss", str(start), "-t", str(duration),
         "-ar", "16000", "-ac", "1", dst],
        check=True,
    )


def main() -> None:
    parser = argparse.ArgumentParser(
        description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("audio", help="Path to the audio/video file to transcribe")
    parser.add_argument("--model", default=DEFAULT_MODEL,
                         help=f"faster-whisper model size (default: {DEFAULT_MODEL}; "
                              f"only '{DEFAULT_MODEL}' is pre-baked for offline use — "
                              "other sizes need network access and will download on "
                              "first use, which HF_HUB_OFFLINE blocks unless unset)")
    parser.add_argument("--language", default=None,
                         help="Force a language code (e.g. 'ru'); default: auto-detect "
                              "from the first chunk")
    parser.add_argument("--start", type=float, default=0.0,
                         help="Start offset in seconds (default: 0)")
    parser.add_argument("--duration", type=float, default=None,
                         help=f"Seconds to transcribe from --start (default: "
                              f"{DEFAULT_CHUNK_SECONDS:g}s, or whatever is left in the "
                              "file if that's shorter). For files longer than the "
                              "default, call again with the --start this run reports "
                              "as 'next_start' until 'remaining_seconds' reaches 0")
    parser.add_argument("--out", default=None,
                         help="Transcript file to append this chunk's text to "
                              "(default: <audio>.txt next to the input file)")
    args = parser.parse_args()

    out_path = args.out or (args.audio + ".txt")
    total_duration = probe_duration(args.audio)
    duration = args.duration if args.duration is not None else DEFAULT_CHUNK_SECONDS
    duration = min(duration, max(0.0, total_duration - args.start))

    if duration <= 0:
        print(f"Nothing to do: --start {args.start:.1f}s is at or past the file's "
              f"end ({total_duration:.1f}s).")
        sys.exit(0)

    from faster_whisper import WhisperModel
    model = WhisperModel(args.model, device="cpu", compute_type="int8", cpu_threads=CPU_THREADS)

    with tempfile.NamedTemporaryFile(suffix=".wav", delete=False) as tmp:
        chunk_path = tmp.name
    try:
        extract_chunk(args.audio, args.start, duration, chunk_path)
        segments, _info = model.transcribe(
            chunk_path,
            language=args.language,
            beam_size=1,
            vad_filter=True,
            condition_on_previous_text=False,
        )
        lines = []
        for seg in segments:
            text = seg.text.strip()
            print(f"[{args.start + seg.start:.1f}-{args.start + seg.end:.1f}] {text}", flush=True)
            lines.append(text)
    finally:
        os.unlink(chunk_path)

    with open(out_path, "a") as f:
        for text in lines:
            f.write(text + "\n")

    next_start = args.start + duration
    remaining = max(0.0, total_duration - next_start)
    print(f"\n--- chunk done: {args.start:.1f}s-{next_start:.1f}s of {total_duration:.1f}s total ---")
    print(f"appended_to: {out_path}")
    print(f"remaining_seconds: {remaining:.1f}")
    if remaining > 0:
        print(f"next_start: {next_start:.1f}")


if __name__ == "__main__":
    main()
