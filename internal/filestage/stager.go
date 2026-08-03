package filestage

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Stager manages staged files on disk. Each staged file is stored in its own
// sub-directory under the configured storage root, named by the file's opaque
// ID, so that parallel uploads never collide and deletion is a single
// os.RemoveAll call.
//
// Concurrency: all methods are safe for concurrent use. The in-memory index
// (records map) is protected by mu; on-disk operations are inherently isolated
// by the per-ID sub-directory layout.
type Stager struct {
	// dir is the absolute path to the root staging directory (all per-file
	// sub-directories live here).
	dir string
	// maxSize is the maximum size in bytes of a single staged file.
	maxSize int64
	// maxFiles is the upper bound on the number of simultaneously staged files.
	maxFiles int
	// ttl is how long a staged file lives before the sweeper removes it.
	ttl time.Duration

	mu      sync.RWMutex
	records map[string]*FileRecord

	logger  *slog.Logger
	stopCh  chan struct{}
	stopped chan struct{}
}

// NewStager creates a Stager that stores files under dir, enforcing maxSize
// and maxFiles limits. Files older than ttl are removed by a background
// sweeper that ticks every minute.
//
// Returns an error if dir cannot be created. Call [Stager.Close] when the
// server shuts down to stop the sweeper and remove all remaining staged files.
func NewStager(dir string, maxSizeBytes int64, maxFiles int, ttl time.Duration, logger *slog.Logger) (*Stager, error) {
	if logger == nil {
		logger = slog.Default()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("filestage: create storage dir %s: %w", dir, err)
	}

	s := &Stager{
		dir:      dir,
		maxSize:  maxSizeBytes,
		maxFiles: maxFiles,
		ttl:      ttl,
		records:  make(map[string]*FileRecord),
		logger:   logger,
		stopCh:   make(chan struct{}),
		stopped:  make(chan struct{}),
	}
	go s.sweep()
	return s, nil
}

// MaxSize returns the maximum size in bytes this Stager will accept for a
// single file, as configured at construction. Exposed so callers that must
// reject an oversized file BEFORE handing it to Stage/AdoptFile (e.g.
// sessions.Manager.Download, which checks a file's size inside its source
// container before copying it out at all) can do so against the same limit
// this Stager will itself enforce.
func (s *Stager) MaxSize() int64 {
	return s.maxSize
}

// Stage stores data as filename in the staging directory and returns a
// FileRecord describing the stored file. The MIME type is either taken from
// declaredMIME (when it is a specific type, not "application/octet-stream") or
// detected by sniffing the first 512 bytes.
//
// Returns an error if:
//   - len(data) > maxSize (file too large)
//   - the number of staged files is already at maxFiles (capacity limit)
//   - the staging directory cannot be written
func (s *Stager) Stage(filename string, data []byte, declaredMIME string) (FileRecord, error) {
	// Sanitize filename: strip any directory components so a client-supplied
	// name like "../../etc/cron.d/evil" can't escape the staging dir. Base of
	// a cleaned path is always a single path element with no separators, but
	// that element can still be ".." (e.g. filename == ".." itself), which
	// would make the Join below resolve to fileDir's parent — reject that
	// alongside the "" and "." cases already handled.
	filename = filepath.Base(filepath.Clean(filename))
	if filename == "" || filename == "." || filename == ".." {
		filename = "upload"
	}

	if int64(len(data)) > s.maxSize {
		return FileRecord{}, fmt.Errorf(
			"filestage: file %q is %d bytes, exceeding the %d-byte limit",
			filename, len(data), s.maxSize)
	}

	id := newStageID()

	// Check the capacity limit and reserve this id's slot in the same
	// critical section: checking, unlocking, and only inserting after the
	// (slow) disk I/O below would let concurrent Stage calls all observe
	// len(s.records) < s.maxFiles and all proceed, overshooting maxFiles.
	// Reserving a placeholder now makes the count accurate for any
	// concurrent caller immediately; it's replaced with the real record (or
	// removed on error) once the write completes.
	s.mu.Lock()
	if len(s.records) >= s.maxFiles {
		s.mu.Unlock()
		return FileRecord{}, fmt.Errorf(
			"filestage: at maximum staged-file limit (%d); destroy unused sessions or wait for TTL expiry",
			s.maxFiles)
	}
	s.records[id] = &FileRecord{ID: id}
	s.mu.Unlock()

	fileDir := filepath.Join(s.dir, id)
	if err := os.MkdirAll(fileDir, 0o755); err != nil {
		s.mu.Lock()
		delete(s.records, id)
		s.mu.Unlock()
		return FileRecord{}, fmt.Errorf("filestage: create dir for %s: %w", id, err)
	}

	path := filepath.Join(fileDir, filename)
	// 0o644: world-readable so that docker cp'd files can be read by user 65532
	// inside the container even though they're owned by the host deployer UID.
	if err := os.WriteFile(path, data, 0o644); err != nil {
		_ = os.RemoveAll(fileDir)
		s.mu.Lock()
		delete(s.records, id)
		s.mu.Unlock()
		return FileRecord{}, fmt.Errorf("filestage: write staged file: %w", err)
	}

	// Detect MIME type: prefer the caller-declared type when it's specific
	// (not the generic "application/octet-stream" fallback). If it's generic
	// or absent, sniff the first 512 bytes — http.DetectContentType never
	// returns an error and always returns something usable.
	mimeType := declaredMIME
	if mimeType == "" || mimeType == "application/octet-stream" {
		probe := data
		if len(probe) > 512 {
			probe = probe[:512]
		}
		mimeType = http.DetectContentType(probe)
	}

	rec := &FileRecord{
		ID:        id,
		Filename:  filename,
		Path:      path,
		Size:      int64(len(data)),
		MIMEType:  mimeType,
		CreatedAt: time.Now(),
	}

	s.mu.Lock()
	s.records[id] = rec
	s.mu.Unlock()

	s.logger.Debug("filestage: staged file",
		"id", id,
		"filename", filename,
		"size_bytes", rec.Size,
		"mime_type", mimeType,
	)
	return *rec, nil
}

// AdoptFile moves an already-on-disk file at srcPath into the staging
// directory under a new opaque ID, without reading its content fully into
// memory — used by download_file, where the file was just `docker cp`'d out
// of a session container and may be large (e.g. a converted video). Unlike
// Stage, which accepts raw bytes, srcPath must already exist on disk;
// AdoptFile takes ownership of it, moving (not copying) it into the staging
// layout.
//
// declaredMIME behaves like in Stage: used verbatim unless empty or the
// generic "application/octet-stream", in which case the MIME type is sniffed
// from the file's first 512 bytes read back off disk.
//
// Returns an error if srcPath doesn't exist or is a directory, the file
// exceeds this Stager's configured maxSize, or the staging area is already at
// maxFiles capacity. On error, srcPath is left in place — the caller decides
// whether to clean it up.
func (s *Stager) AdoptFile(filename, srcPath, declaredMIME string) (FileRecord, error) {
	// Sanitize filename the same way Stage does.
	filename = filepath.Base(filepath.Clean(filename))
	if filename == "" || filename == "." || filename == ".." {
		filename = "download"
	}

	info, err := os.Stat(srcPath)
	if err != nil {
		return FileRecord{}, fmt.Errorf("filestage: stat %s: %w", srcPath, err)
	}
	if info.IsDir() {
		return FileRecord{}, fmt.Errorf("filestage: %s is a directory, not a file", srcPath)
	}
	if info.Size() > s.maxSize {
		return FileRecord{}, fmt.Errorf(
			"filestage: file %q is %d bytes, exceeding the %d-byte limit",
			filename, info.Size(), s.maxSize)
	}

	id := newStageID()

	// Same reserve-then-fill pattern as Stage, for the same reason: makes the
	// capacity check race-free against concurrent AdoptFile/Stage calls.
	s.mu.Lock()
	if len(s.records) >= s.maxFiles {
		s.mu.Unlock()
		return FileRecord{}, fmt.Errorf(
			"filestage: at maximum staged-file limit (%d); destroy unused sessions or wait for TTL expiry",
			s.maxFiles)
	}
	s.records[id] = &FileRecord{ID: id}
	s.mu.Unlock()

	fileDir := filepath.Join(s.dir, id)
	if err := os.MkdirAll(fileDir, 0o755); err != nil {
		s.mu.Lock()
		delete(s.records, id)
		s.mu.Unlock()
		return FileRecord{}, fmt.Errorf("filestage: create dir for %s: %w", id, err)
	}

	path := filepath.Join(fileDir, filename)
	if err := moveFile(srcPath, path); err != nil {
		_ = os.RemoveAll(fileDir)
		s.mu.Lock()
		delete(s.records, id)
		s.mu.Unlock()
		return FileRecord{}, fmt.Errorf("filestage: move staged file: %w", err)
	}

	mimeType := declaredMIME
	if mimeType == "" || mimeType == "application/octet-stream" {
		mimeType = sniffMIME(path)
	}

	rec := &FileRecord{
		ID:        id,
		Filename:  filename,
		Path:      path,
		Size:      info.Size(),
		MIMEType:  mimeType,
		CreatedAt: time.Now(),
	}

	s.mu.Lock()
	s.records[id] = rec
	s.mu.Unlock()

	s.logger.Debug("filestage: adopted file",
		"id", id,
		"filename", filename,
		"size_bytes", rec.Size,
		"mime_type", mimeType,
	)
	return *rec, nil
}

// moveFile moves src to dst. It tries os.Rename first (an atomic, no-copy
// move when both paths are on the same filesystem) and falls back to a
// copy-then-remove if that fails — e.g. when src (typically a docker-cp
// temp file under the OS temp dir) and dst (the staging directory) live on
// different filesystems, where Rename fails with EXDEV.
func moveFile(src, dst string) error {
	if err := os.Rename(src, dst); err == nil {
		return nil
	}

	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Remove(src)
}

// sniffMIME detects the MIME type of the file at path by reading its first
// 512 bytes, mirroring the http.DetectContentType probe Stage uses on an
// in-memory buffer. Falls back to the generic octet-stream type if the file
// can't be opened (shouldn't happen — the caller just stat'd it).
func sniffMIME(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return "application/octet-stream"
	}
	defer f.Close()

	probe := make([]byte, 512)
	n, _ := f.Read(probe)
	return http.DetectContentType(probe[:n])
}

// Get retrieves a staged FileRecord by ID. Returns an error if the ID is not
// found (either never existed, expired and swept, or already deleted after use).
func (s *Stager) Get(id string) (FileRecord, error) {
	s.mu.RLock()
	rec, ok := s.records[id]
	s.mu.RUnlock()
	if !ok {
		return FileRecord{}, fmt.Errorf(
			"filestage: file_id %q not found — the file may have expired (TTL), been used already, or the id is incorrect",
			id)
	}
	return *rec, nil
}

// Delete removes a staged file from the on-disk staging directory and from the
// in-memory index. It is a no-op if id is not found (already deleted or
// expired). Callers should call Delete after a successful upload_file so that
// staged files don't accumulate on disk.
func (s *Stager) Delete(id string) {
	s.mu.Lock()
	rec, ok := s.records[id]
	if ok {
		delete(s.records, id)
	}
	s.mu.Unlock()

	if !ok {
		return
	}
	// Remove the entire per-ID directory (contains only the one staged file).
	fileDir := filepath.Dir(rec.Path)
	if err := os.RemoveAll(fileDir); err != nil {
		s.logger.Warn("filestage: failed to remove staged file dir",
			"id", id,
			"dir", fileDir,
			"error", err,
		)
	}
}

// Close stops the TTL sweeper and removes all remaining staged files from
// disk. Should be called during server shutdown.
func (s *Stager) Close() {
	close(s.stopCh)
	<-s.stopped

	// Collect all remaining IDs under the lock, then delete each one outside
	// it — Delete acquires its own lock, so holding mu here would deadlock.
	s.mu.RLock()
	ids := make([]string, 0, len(s.records))
	for id := range s.records {
		ids = append(ids, id)
	}
	s.mu.RUnlock()

	for _, id := range ids {
		s.Delete(id)
	}
}

// sweep runs as a background goroutine, removing staged files that have
// exceeded their TTL. Ticks every minute.
func (s *Stager) sweep() {
	defer close(s.stopped)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
			s.sweepExpired()
		}
	}
}

// sweepExpired finds and removes all staged files older than s.ttl.
func (s *Stager) sweepExpired() {
	now := time.Now()

	s.mu.RLock()
	var expired []string
	for id, rec := range s.records {
		if now.Sub(rec.CreatedAt) > s.ttl {
			expired = append(expired, id)
		}
	}
	s.mu.RUnlock()

	for _, id := range expired {
		s.logger.Debug("filestage: sweeping expired staged file", "id", id)
		s.Delete(id)
	}
}

// newStageID generates a random, opaque 16-byte hex file ID.
func newStageID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand.Read failing is unreachable in practice on any supported
		// platform; fall back to a nanosecond timestamp so staging still works
		// rather than hard-failing over ID generation.
		return fmt.Sprintf("f%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}
