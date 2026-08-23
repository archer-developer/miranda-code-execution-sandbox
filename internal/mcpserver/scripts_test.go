package mcpserver

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestScriptCatalog_ListsMarkedScriptsSortedByFilename(t *testing.T) {
	dir := t.TempDir()
	writeScript(t, dir, "z_script.py", "# catalog: does z things\n")
	writeScript(t, dir, "a_script.py", "# catalog: does a things\n")
	writeScript(t, dir, "unmarked.py", "# just a comment, no marker\n")
	writeScript(t, dir, "not_python.txt", "# catalog: should be ignored, not .py\n")

	got := scriptCatalog(dir, slog.Default())

	assert.Contains(t, got, "a_script.py: does a things")
	assert.Contains(t, got, "z_script.py: does z things")
	assert.NotContains(t, got, "unmarked")
	assert.NotContains(t, got, "not_python")
	// a_script.py must appear before z_script.py (sorted output).
	assert.Less(t, indexOf(t, got, "a_script.py"), indexOf(t, got, "z_script.py"))
}

func TestScriptCatalog_EmptyWhenDirMissing(t *testing.T) {
	got := scriptCatalog(filepath.Join(t.TempDir(), "does-not-exist"), slog.Default())
	assert.Equal(t, "", got)
}

func TestScriptCatalog_EmptyWhenNoScriptsAreMarked(t *testing.T) {
	dir := t.TempDir()
	writeScript(t, dir, "unmarked.py", "print('hi')\n")

	got := scriptCatalog(dir, slog.Default())
	assert.Equal(t, "", got)
}

func writeScript(t *testing.T, dir, name, content string) {
	t.Helper()
	err := os.WriteFile(filepath.Join(dir, name), []byte("#!/usr/bin/env python3\n"+content), 0o644)
	assert.NoError(t, err)
}

func indexOf(t *testing.T, haystack, needle string) int {
	t.Helper()
	i := -1
	for n := 0; n+len(needle) <= len(haystack); n++ {
		if haystack[n:n+len(needle)] == needle {
			i = n
			break
		}
	}
	assert.GreaterOrEqual(t, i, 0, "expected %q to contain %q", haystack, needle)
	return i
}