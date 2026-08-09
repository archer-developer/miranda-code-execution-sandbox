// Package filestage provides temporary on-disk staging for files copied out
// of session containers (download_file), plus the MIME-detection and
// filename-sanitization helpers shared by the upload path. Files are stored
// on disk (not retained fully in memory) so large files don't exhaust the
// process heap. Each staged file is referenced by an opaque ID and cleaned
// up automatically by a background sweeper once its TTL expires.
//
// There is deliberately no upload-side counterpart to [Stager] anymore: an
// earlier design had callers POST file bytes to this server, which staged
// them here for upload_file to pick up. That push model made it possible
// for a model to instead hallucinate raw file bytes into some *other* tool's
// arguments — see ../../CLAUDE.md and Miranda's
// docs/file-staging-refactor.md for the incident that motivated dropping it.
// Now Miranda (or any MCP host) hosts the file itself and hands the model a
// URI; upload_file (internal/mcpserver/sessions.go) fetches that URI
// directly with an HTTP GET into a temp file and docker cp's it into the
// session — no local staging area, no opaque upload file_id, and no tool
// anywhere that accepts raw file bytes as an argument.
//
// The download flow is unchanged and still uses [Stager]:
//  1. The model calls the download_file MCP tool with session_id and a path
//     inside the container. The tool docker cp's the file to a host temp
//     path, then calls [Stager.AdoptFile] to move it into staging and
//     returns the resulting file_id.
//  2. The MCP host GETs /files/{file_id} to fetch the bytes. The staged file
//     is NOT deleted after a successful GET — a client that needs to retry
//     the download (e.g. after a network blip) can re-fetch the same
//     file_id until the TTL sweeper removes it.
package filestage

import (
	"strings"
	"time"
)

// FileRecord describes one staged file: where it lives on disk, its original
// name, detected MIME type, and when it was created (for TTL expiry).
type FileRecord struct {
	// ID is the unique opaque identifier callers pass to the upload_file tool.
	ID string
	// Filename is the sanitized original filename (filepath.Base of what the
	// client sent, so path separators can never escape into staging directory
	// paths).
	Filename string
	// Path is the absolute path to the file on disk inside the staging
	// directory, ready to be passed to docker cp.
	Path string
	// Size is the file's size in bytes.
	Size int64
	// MIMEType is the detected MIME type, from the Content-Type header or
	// net/http's DetectContentType probe of the first 512 bytes.
	MIMEType string
	// CreatedAt is when the file was staged; the sweeper removes records
	// older than the configured TTL.
	CreatedAt time.Time
}

// CapabilityNote returns a human-readable hint (possibly empty) about what
// tools or libraries are typically needed to process files of mimeType in a
// Python/bash code execution environment. Returned in the upload_file tool's
// response so the calling model knows what to install before attempting to use
// the file.
//
// A non-empty note is informational only — it never blocks the upload. Session
// containers have network access, so pip install works; apt install does not
// (container user 65532 has no root/sudo).
func CapabilityNote(mimeType string) string {
	mimeType = strings.ToLower(strings.TrimSpace(mimeType))
	mainType, _, _ := strings.Cut(mimeType, "/")
	switch mainType {
	case "audio":
		return "For transcription, run the pre-baked helper instead of calling " +
			"faster-whisper directly: `python3 /opt/scripts/transcribe.py <path>`. " +
			"It already uses the compute_type/cpu_threads/beam_size settings " +
			"that actually work within this sandbox's CPU and memory budget — " +
			"hand-rolled WhisperModel(...) calls have repeatedly hit OOMs " +
			"(default compute_type upcasts to float32 on CPU) or run far slower " +
			"than the container's timeout allows. Works in ephemeral " +
			"execute_code containers too, not just sessions, since the " +
			"\"small\" model's weights are pre-cached on disk. It already " +
			"chunks in 60s pieces by default and reports next_start/" +
			"remaining_seconds, so for longer audio just keep calling it again " +
			"with --start set to the reported next_start (via " +
			"execute_in_session, since state — the transcript file it appends " +
			"to — must persist between calls) instead of requesting one huge " +
			"timeout_seconds — a single very long call is also bounded by your " +
			"own transport-level deadline, which this service does not " +
			"control. Run with --help for all options. Only " +
			"the \"small\" model's weights are pre-cached for offline use; " +
			"other sizes need network access (sessions only) to download on " +
			"first use. ffmpeg (CLI) and pydub / soundfile / librosa are also " +
			"available for lower-level signal processing but need `pip " +
			"install` first (except ffmpeg, which is pre-installed)."
	case "video":
		return "ffmpeg (CLI) is pre-installed in the sandbox image for decoding " +
			"frames or extracting audio. OpenCV can be added with pip install " +
			"opencv-python-headless if frame-level processing in Python is needed."
	case "image":
		return "Image files can be processed with Pillow (pip install Pillow) " +
			"or OpenCV (pip install opencv-python-headless). Standard library " +
			"struct/bytes access works for raw pixel data."
	}
	switch {
	case strings.Contains(mimeType, "pdf"):
		return "PDF files can be parsed with pypdf (pip install pypdf) " +
			"or pdfplumber (pip install pdfplumber) for text/table extraction."
	case strings.Contains(mimeType, "msword"),
		strings.Contains(mimeType, "officedocument.wordprocessingml"):
		return "Word documents (.docx) can be processed with python-docx " +
			"(pip install python-docx)."
	case strings.Contains(mimeType, "officedocument.spreadsheetml"):
		return "Excel files (.xlsx) can be processed with openpyxl " +
			"(pip install openpyxl) or pandas (pip install pandas openpyxl)."
	}
	return ""
}
