// Package filestage provides temporary on-disk staging for files uploaded to
// the sandbox server before they are copied into session containers. Files are
// stored on disk (not retained fully in memory) so large files don't exhaust
// the process heap. Each file is referenced by an opaque ID that the MCP
// client passes to the upload_file tool, and files are cleaned up automatically
// by a background sweeper once their TTL expires.
//
// The typical flow is:
//  1. An MCP host (e.g. Miranda) POSTs the file to /files — the HTTP handler
//     calls [Stager.Stage] and returns the file_id.
//  2. The model calls the upload_file MCP tool with file_id and session_id.
//  3. The tool calls [Stager.Get] to find the file, then copies it into the
//     session container via docker cp, then calls [Stager.Delete].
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
		return "ffmpeg (CLI) and faster-whisper (Python, for transcription) are " +
			"pre-installed in the sandbox image, with the \"small\" model's " +
			"weights already downloaded at build time — WhisperModel(\"small\") " +
			"loads from local disk and needs no network, so it works in " +
			"ephemeral execute_code containers too, not just sessions. IMPORTANT: " +
			"pass compute_type=\"int8\" — on CPU the default compute type " +
			"upcasts to float32 (~2x the memory) and will hit the container's " +
			"memory limit. Example: `from faster_whisper import WhisperModel; " +
			"WhisperModel(\"small\", compute_type=\"int8\").transcribe(\"<path>\")`. " +
			"Other model sizes are not pre-cached and require network access " +
			"(session containers only) to download on first use. " +
			"pydub / soundfile / librosa are also available for lower-level " +
			"signal processing but need `pip install` first."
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
