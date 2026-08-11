package mcpserver

import "testing"

// TestFilesBaseURL covers download_file's file_uri derivation from
// config.Config.PublicBaseURL (see filesBaseURL's doc comment), including
// the "unset public_base_url" case where callers must fall back to the bare
// file_id.
func TestFilesBaseURL(t *testing.T) {
	cases := []struct {
		name      string
		publicURL string
		want      string
	}{
		{"empty", "", ""},
		{"plain base url", "http://192.168.1.50:8788", "http://192.168.1.50:8788/files"},
		{"trailing slash trimmed", "http://192.168.1.50:8788/", "http://192.168.1.50:8788/files"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := filesBaseURL(tc.publicURL); got != tc.want {
				t.Errorf("filesBaseURL(%q) = %q, want %q", tc.publicURL, got, tc.want)
			}
		})
	}
}
