package mcpserver

import (
	"bufio"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// catalogMarker is the comment a pre-installed script in scriptsDir may
// carry right after its shebang line, to appear in the
// execute_code/execute_in_session tool descriptions' script catalog:
//
//	#!/usr/bin/env python3
//	# catalog: <one-line summary shown to the calling model>
//
// A script without this marker is silently omitted from the catalog (still
// discoverable via `ls`/`--help`, just not called out by name in the tool
// description) rather than failing tool registration — see scriptCatalog's
// doc comment for why this exists at all.
const catalogMarker = "# catalog: "

// maxCatalogScanLines bounds how many leading lines readCatalogMarker reads
// before giving up — the marker is expected right after the shebang, so
// this only needs to be a handful of lines, not a whole (possibly
// long-docstringed) script.
const maxCatalogScanLines = 5

// scriptSummary is one entry in the catalog: a script's filename and its
// one-line, author-written summary.
type scriptSummary struct {
	filename string
	summary  string
}

// scriptCatalog scans scriptsDir for top-level *.py files carrying a
// `# catalog: ...` marker and renders them as a short, scannable bullet
// list for the execute_code/execute_in_session tool descriptions.
//
// This exists because that list used to be prose hand-maintained directly
// in this package's Go source — every new pre-installed script meant
// editing a sentence in two places (execute_code's and
// execute_in_session's descriptions), which doesn't scale as scripts grow
// and had already drifted once in practice: execute_code's description
// still only named "audio transcription" after medical_profile_pdf.py was
// added, because only execute_in_session's description was updated by
// hand at the time. Scanning scriptsDir instead means adding a script's
// `# catalog:` line is the only thing a script author has to do — both
// tool descriptions stay in sync automatically, every server start,
// without a Go source edit.
//
// Returns "" (not an error) if scriptsDir doesn't exist or has no
// catalog-marked scripts — this must never prevent the server from
// starting, e.g. in a dev/test environment run from an unexpected working
// directory.
func scriptCatalog(scriptsDir string, logger *slog.Logger) string {
	entries, err := os.ReadDir(scriptsDir)
	if err != nil {
		logger.Debug("scriptCatalog: scripts dir not readable, omitting catalog from tool descriptions",
			"dir", scriptsDir, "error", err)
		return ""
	}

	var summaries []scriptSummary
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".py") {
			continue
		}
		summary, ok := readCatalogMarker(filepath.Join(scriptsDir, e.Name()))
		if !ok {
			continue
		}
		summaries = append(summaries, scriptSummary{filename: e.Name(), summary: summary})
	}
	if len(summaries) == 0 {
		return ""
	}
	// Sorted for a deterministic, diff-stable tool description across
	// restarts — os.ReadDir already sorts by filename, but that's an
	// implementation detail this doesn't want to depend on.
	sort.Slice(summaries, func(i, j int) bool { return summaries[i].filename < summaries[j].filename })

	var b strings.Builder
	b.WriteString("Pre-installed scripts in /opt/scripts/ (run <script> --help for details):\n")
	for _, s := range summaries {
		b.WriteString("  - ")
		b.WriteString(s.filename)
		b.WriteString(": ")
		b.WriteString(s.summary)
		b.WriteString("\n")
	}
	return b.String()
}

// readCatalogMarker reads just the first few lines of path (see
// maxCatalogScanLines) looking for a `# catalog: ...` comment.
func readCatalogMarker(path string) (summary string, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer func() { _ = f.Close() }()

	scanner := bufio.NewScanner(f)
	for i := 0; i < maxCatalogScanLines && scanner.Scan(); i++ {
		line := scanner.Text()
		if strings.HasPrefix(line, catalogMarker) {
			return strings.TrimSpace(strings.TrimPrefix(line, catalogMarker)), true
		}
	}
	return "", false
}