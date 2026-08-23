package mcpserver

import (
	"os"
	"path/filepath"
	"testing"

	"log/slog"

	"github.com/stretchr/testify/assert"
)

func TestLoadScripts_ReadsMetaJSONSortedByName(t *testing.T) {
	dir := t.TempDir()
	writeScriptDir(t, dir, "z_script", `{"name":"z_script","language":"python","entrypoint":"main.py","summary":"does z things","usage":"python3 main.py","requires_session":false}`)
	writeScriptDir(t, dir, "a_script", `{"name":"a_script","language":"bash","entrypoint":"main.sh","summary":"does a things","usage":"bash main.sh","requires_session":true}`)

	got := loadScripts(dir, slog.Default())

	if assert.Len(t, got, 2) {
		assert.Equal(t, "a_script", got[0].Name)
		assert.Equal(t, "does a things", got[0].Summary)
		assert.True(t, got[0].RequiresSession)
		assert.Equal(t, "z_script", got[1].Name)
		assert.False(t, got[1].RequiresSession)
	}
}

func TestLoadScripts_SkipsDirectoriesWithoutValidMeta(t *testing.T) {
	dir := t.TempDir()
	writeScriptDir(t, dir, "good", `{"name":"good","entrypoint":"main.py","summary":"fine"}`)
	writeScriptDir(t, dir, "no_meta", "")
	writeScriptDir(t, dir, "bad_json", "not json")
	writeScriptDir(t, dir, "missing_required_fields", `{"summary":"no name or entrypoint"}`)

	got := loadScripts(dir, slog.Default())

	if assert.Len(t, got, 1) {
		assert.Equal(t, "good", got[0].Name)
	}
}

func TestLoadScripts_EmptyWhenDirMissing(t *testing.T) {
	got := loadScripts(filepath.Join(t.TempDir(), "does-not-exist"), slog.Default())
	assert.Empty(t, got)
}

func TestScriptCatalogHint_EmptyWhenNoScripts(t *testing.T) {
	assert.Equal(t, "", scriptCatalogHint(nil))
}

func TestScriptCatalogHint_MentionsListScriptsWhenScriptsExist(t *testing.T) {
	hint := scriptCatalogHint([]scriptMeta{{Name: "transcribe"}})
	assert.Contains(t, hint, "list_scripts")
}

// writeScriptDir creates <dir>/<name>/ and, if metaJSON is non-empty,
// writes it as that script's meta.json.
func writeScriptDir(t *testing.T, dir, name, metaJSON string) {
	t.Helper()
	scriptDir := filepath.Join(dir, name)
	assert.NoError(t, os.MkdirAll(scriptDir, 0o755))
	if metaJSON != "" {
		assert.NoError(t, os.WriteFile(filepath.Join(scriptDir, scriptMetaFile), []byte(metaJSON), 0o644))
	}
}
