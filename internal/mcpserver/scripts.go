package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// scriptMetaFile is the required filename inside each pre-installed
// script's own subdirectory of scriptsDir — see loadScripts's doc comment
// for the full directory convention.
const scriptMetaFile = "meta.json"

// scriptMeta is one pre-installed script's self-declared metadata, read
// from <scriptsDir>/<script-name>/meta.json. Field names/types mirror the
// JSON file exactly (see docker/scripts/*/meta.json for real examples).
type scriptMeta struct {
	// Name identifies the script, independent of its directory name (kept
	// separate rather than derived, so a directory rename can't silently
	// change a script's identity).
	Name string `json:"name"`
	// Language is "python" or "bash" — informational for the calling
	// model (which interpreter to invoke Entrypoint with); not enforced
	// here.
	Language string `json:"language"`
	// Entrypoint is the file to run, relative to the script's own
	// directory (e.g. "main.py") — lets a script be bash (main.sh)
	// without any Go-side assumption about the filename.
	Entrypoint string `json:"entrypoint"`
	// Summary is the one-line, human-written description surfaced by
	// list_scripts and (in short, aggregate form) by the
	// execute_code/execute_in_session tool descriptions.
	Summary string `json:"summary"`
	// Usage is an example invocation, shown as-is in list_scripts's
	// output — deliberately not a structured argument schema: the
	// script's own --help (argparse) is the source of truth for exact
	// flags, and duplicating that here in a second, stricter format would
	// just be one more thing to keep in sync.
	Usage string `json:"usage"`
	// RequiresSession is true when this script's output can only be
	// retrieved via download_file (e.g. it writes a binary file, like
	// medical_profile_pdf), which only exists for session containers —
	// ephemeral execute_code containers are --rm'd before any file could
	// be copied out. false means the script's result is fully available
	// via stdout, so a single execute_code call is enough (though a
	// multi-call workflow — e.g. transcribing a long file in chunks —
	// may still benefit from a session purely to keep an accumulating
	// output file on disk between calls).
	RequiresSession bool `json:"requires_session"`
}

// loadScripts scans scriptsDir for immediate subdirectories containing a
// meta.json (see scriptMeta) and returns them sorted by Name.
//
// This directory-per-script + meta.json convention replaced two earlier,
// less scalable approaches in sequence: first a hand-maintained sentence
// naming each script directly in the execute_code/execute_in_session tool
// descriptions (which had already drifted once — execute_code's
// description still only mentioned "audio transcription" after
// medical_profile_pdf.py was added, because only execute_in_session's was
// updated by hand), then a `# catalog: <summary>` marker comment scanned
// out of each flat script file (better, but summary was the only thing a
// script could declare about itself, and it lived awkwardly inside the
// script's own source rather than as data). meta.json fixes both: a
// script's metadata (summary, usage, whether it needs a session) lives in
// one small file alongside its code, and adding a new script is "make a
// new subdirectory with an entrypoint + meta.json", no Go source edit
// required — see docker/scripts/*/meta.json for the two existing examples.
//
// Deliberately still baked into the image at build time
// (sandbox.Dockerfile's `COPY docker/scripts/ /opt/scripts/`), not a
// runtime-writable/bind-mounted directory: ephemeral execute_code
// containers are --read-only and network-isolated, and session containers
// run non-root — a mutable scripts directory would be a real change to
// that immutability invariant (see CLAUDE.md's security posture table),
// not just a file-layout change, for a "drop in a script without a
// deploy" convenience that isn't needed yet.
//
// Returns an empty slice (never an error) if scriptsDir doesn't exist or
// has no valid meta.json files — this must never prevent the server from
// starting, e.g. in a dev/test environment run from an unexpected working
// directory or with scriptsDir left empty.
func loadScripts(scriptsDir string, logger *slog.Logger) []scriptMeta {
	entries, err := os.ReadDir(scriptsDir)
	if err != nil {
		logger.Debug("loadScripts: scripts dir not readable, no scripts will be catalogued",
			"dir", scriptsDir, "error", err)
		return nil
	}

	var scripts []scriptMeta
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		metaPath := filepath.Join(scriptsDir, e.Name(), scriptMetaFile)
		meta, err := readScriptMeta(metaPath)
		if err != nil {
			logger.Debug("loadScripts: skipping script directory with no valid meta.json",
				"dir", e.Name(), "error", err)
			continue
		}
		scripts = append(scripts, meta)
	}

	sort.Slice(scripts, func(i, j int) bool { return scripts[i].Name < scripts[j].Name })
	return scripts
}

func readScriptMeta(path string) (scriptMeta, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return scriptMeta{}, err
	}
	var meta scriptMeta
	if err := json.Unmarshal(data, &meta); err != nil {
		return scriptMeta{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if meta.Name == "" || meta.Entrypoint == "" {
		return scriptMeta{}, fmt.Errorf("%s: name and entrypoint are required", path)
	}
	return meta, nil
}

// scriptCatalogHint returns a short, constant-cost sentence for the
// execute_code/execute_in_session tool descriptions pointing at
// list_scripts — deliberately NOT the full per-script catalog (that used
// to be embedded directly in these descriptions, which meant every single
// execute_code/execute_in_session call paid the growing cost of that list
// in tokens even for a one-off calculation with no plausible use for any
// pre-installed script). The full catalog lives in list_scripts's own
// result instead, fetched only on the (much rarer) turns where the model
// is actually about to write nontrivial code.
//
// Returns "" when there are no scripts to point at, so the sentence
// doesn't appear at all in a deployment/test with an empty scriptsDir.
func scriptCatalogHint(scripts []scriptMeta) string {
	if len(scripts) == 0 {
		return ""
	}
	return "Call list_scripts first to check whether a pre-installed script " +
		"already covers it — one is usually already tuned to this sandbox's " +
		"resource limits, which hand-written code often isn't on the first try. "
}

// ── list_scripts ──────────────────────────────────────────────────────────

// ListScriptsInput is list_scripts's input — no parameters.
type ListScriptsInput struct{}

// ScriptSummaryOutput is one script's entry in list_scripts's structured
// output, mirroring scriptMeta's fields under their public JSON names.
type ScriptSummaryOutput struct {
	Name            string `json:"name"`
	Language        string `json:"language"`
	Entrypoint      string `json:"entrypoint"`
	Summary         string `json:"summary"`
	Usage           string `json:"usage"`
	RequiresSession bool   `json:"requires_session"`
}

// ListScriptsOutput is what list_scripts returns.
type ListScriptsOutput struct {
	Scripts []ScriptSummaryOutput `json:"scripts"`
}

// registerListScriptsTool adds list_scripts, backed by the scripts already
// loaded from scriptsDir at server startup (loadScripts is not re-run per
// call — the image is immutable at runtime, see loadScripts's doc comment,
// so there is nothing to pick up by rescanning mid-process).
func registerListScriptsTool(server *mcp.Server, scripts []scriptMeta) {
	mcp.AddTool(server, &mcp.Tool{
		Name: "list_scripts",
		Description: "List the pre-installed helper scripts available in " +
			"/opt/scripts/ inside the sandbox, with a one-line summary and " +
			"example invocation for each. Call this before hand-writing code " +
			"in execute_code/execute_in_session for a task that might already " +
			"be covered (audio transcription, PDF generation, etc.) — a " +
			"listed script has usually already been tuned to this sandbox's " +
			"resource limits. requires_session=true means the script's " +
			"output can only be retrieved via download_file, which needs " +
			"create_session first; requires_session=false means it also " +
			"works from a plain execute_code call, with its result read " +
			"straight from stdout.",
	}, func(_ context.Context, _ *mcp.CallToolRequest, _ ListScriptsInput) (*mcp.CallToolResult, ListScriptsOutput, error) {
		out := ListScriptsOutput{Scripts: make([]ScriptSummaryOutput, len(scripts))}
		var b strings.Builder
		for i, s := range scripts {
			out.Scripts[i] = ScriptSummaryOutput(s)
			fmt.Fprintf(&b, "%s (requires_session: %t)\n  summary: %s\n  usage: %s\n",
				s.Name, s.RequiresSession, s.Summary, s.Usage)
		}
		text := b.String()
		if text == "" {
			text = "No pre-installed scripts are available.\n"
		}
		result := &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: text}}}
		return result, out, nil
	})
}
