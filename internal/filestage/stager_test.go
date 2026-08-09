package filestage

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStager_DeleteRemovesFile(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 10*1024*1024, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	rec, err := s.AdoptFile("del.txt", writeTempFile(t, "bye"), "text/plain")
	require.NoError(t, err)
	path := rec.Path

	s.Delete(rec.ID)

	assert.NoFileExists(t, path)
	_, err = s.Get(rec.ID)
	assert.Error(t, err)
}

func TestStager_DeleteIsIdempotent(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 10*1024*1024, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	rec, err := s.AdoptFile("x.txt", writeTempFile(t, "x"), "text/plain")
	require.NoError(t, err)

	s.Delete(rec.ID)
	s.Delete(rec.ID) // should not panic
}

func TestStager_GetUnknownIDErrors(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 1*1024*1024, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	_, err = s.Get("nonexistent-id")
	assert.Error(t, err)
}

func TestSanitizeFilename(t *testing.T) {
	// Path traversal attempt: should be reduced to just "evil" by filepath.Base.
	assert.Equal(t, "evil", SanitizeFilename("../../etc/evil", "fallback"))
	assert.Equal(t, "name.txt", SanitizeFilename("name.txt", "fallback"))
	assert.Equal(t, "fallback", SanitizeFilename("", "fallback"))
	assert.Equal(t, "fallback", SanitizeFilename(".", "fallback"))
	assert.Equal(t, "fallback", SanitizeFilename("..", "fallback"))
}

func TestStager_AdoptFileSanitizesFilename(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 1*1024*1024, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	rec, err := s.AdoptFile("../../etc/evil", writeTempFile(t, "x"), "text/plain")
	require.NoError(t, err)
	assert.Equal(t, "evil", rec.Filename)
	// File must not escape the staging directory.
	assert.Equal(t, filepath.Join(dir, rec.ID, "evil"), rec.Path)
}

func TestStager_MIMEDetectionFallback(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 1*1024*1024, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	// When declaredMIME is empty, it should be sniffed.
	rec, err := s.AdoptFile("hello.txt", writeTempFile(t, "hello world this is plain text"), "")
	require.NoError(t, err)
	assert.Contains(t, rec.MIMEType, "text/")
}

func TestStager_TTLSweeperRemovesExpired(t *testing.T) {
	dir := t.TempDir()
	// Very short TTL so the sweeper removes the file almost immediately.
	// We can't easily test the sweeper's tick (it's every 60s), but we can
	// call sweepExpired directly.
	s, err := NewStager(dir, 1*1024*1024, 10, 1*time.Millisecond, nil)
	require.NoError(t, err)
	defer s.Close()

	rec, err := s.AdoptFile("expire.txt", writeTempFile(t, "bye"), "text/plain")
	require.NoError(t, err)
	path := rec.Path

	// Sleep just enough for the TTL to elapse.
	time.Sleep(5 * time.Millisecond)
	s.sweepExpired()

	assert.NoFileExists(t, path)
	_, err = s.Get(rec.ID)
	assert.Error(t, err)
}

func TestStager_AdoptFile(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 10, 2, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "converted.txt")
	require.NoError(t, os.WriteFile(srcPath, []byte("hi"), 0o644))

	rec, err := s.AdoptFile("converted.txt", srcPath, "")
	require.NoError(t, err)
	assert.NotEmpty(t, rec.ID)
	assert.Equal(t, "converted.txt", rec.Filename)
	assert.Equal(t, int64(2), rec.Size)
	assert.Contains(t, rec.MIMEType, "text/")
	assert.FileExists(t, rec.Path)

	// srcPath must have been moved, not copied.
	assert.NoFileExists(t, srcPath)

	content, err := os.ReadFile(rec.Path)
	require.NoError(t, err)
	assert.Equal(t, []byte("hi"), content)
}

func TestStager_AdoptFileTooLargeRejected(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 5, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "big.bin")
	require.NoError(t, os.WriteFile(srcPath, make([]byte, 6), 0o644))

	_, err = s.AdoptFile("big.bin", srcPath, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "exceeding the")
	// Rejected file must be left in place, not consumed.
	assert.FileExists(t, srcPath)
}

func TestStager_AdoptFileMaxFilesLimitRejected(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 1024, 1, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	_, err = s.AdoptFile("a.txt", writeTempFile(t, "a"), "text/plain")
	require.NoError(t, err)

	srcDir := t.TempDir()
	srcPath := filepath.Join(srcDir, "b.txt")
	require.NoError(t, os.WriteFile(srcPath, []byte("b"), 0o644))

	_, err = s.AdoptFile("b.txt", srcPath, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "maximum staged-file limit")
}

func TestStager_AdoptFileRejectsDirectory(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 1024, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	srcDir := t.TempDir()
	_, err = s.AdoptFile("srcDir", srcDir, "")
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "directory")
}

func TestStager_MaxSize(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStager(dir, 12345, 10, time.Hour, nil)
	require.NoError(t, err)
	defer s.Close()

	assert.Equal(t, int64(12345), s.MaxSize())
}

// writeTempFile writes content to a new file under a fresh t.TempDir() and
// returns its path — a source file for AdoptFile, which (unlike the old
// Stage) always takes ownership of an on-disk file rather than a []byte.
func writeTempFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "src")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func TestCapabilityNote(t *testing.T) {
	assert.NotEmpty(t, CapabilityNote("audio/mpeg"))
	assert.NotEmpty(t, CapabilityNote("video/mp4"))
	assert.NotEmpty(t, CapabilityNote("image/png"))
	assert.NotEmpty(t, CapabilityNote("application/pdf"))
	// Plain data files need no special note.
	assert.Empty(t, CapabilityNote("text/csv"))
	assert.Empty(t, CapabilityNote("application/json"))
	assert.Empty(t, CapabilityNote("application/zip"))
}
