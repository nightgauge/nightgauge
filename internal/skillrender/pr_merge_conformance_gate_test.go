package skillrender

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// pr-merge's conformance gate suggests `knowledge stamp` only for the entries a
// stamp repairs. On an ng_* violation it fixes nothing and replaces the entry's
// provenance, so the gate names the key to edit instead (#4500).
func TestPRMergeConformanceGate_HintsAStampOnlyWhereItHelps(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "skills", "nightgauge-pr-merge", "_includes", "merge.md"))
	if err != nil {
		t.Fatal(err)
	}
	block := nthFencedBashAfter(t, string(data), "**Knowledge conformance gate.**", 1)

	const ng = `{"path":"D.md","reason":"ng_unknown_value","key":"ng.lifecycle","detail":"ng.lifecycle is \"stale\""}`
	const bare = `{"path":"PRD.md","reason":"no_frontmatter"}`
	for _, tc := range []struct {
		name, violations string
		blocked, stamp   bool
		want             string
	}{
		{name: "ng only", violations: ng, blocked: true, want: `D.md: ng_unknown_value (ng.lifecycle is "stale")`},
		{name: "no block", violations: bare, blocked: true, stamp: true, want: "PRD.md: no_frontmatter\n"},
		{name: "both", violations: ng + "," + bare, blocked: true, stamp: true, want: `(ng.lifecycle is "stale")`},
		{name: "clean"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(dir, ".nightgauge", "knowledge"), 0o755); err != nil {
				t.Fatal(err)
			}
			stub := filepath.Join(dir, "nightgauge")
			if err := os.WriteFile(stub, []byte("#!/bin/sh\nprintf '%s\\n' \"$REPORT\"\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("bash", "-c", block)
			cmd.Dir = dir
			cmd.Env = []string{
				"PATH=" + sandboxPath(t),
				"HOME=" + dir,
				"NIGHTGAUGE_BIN=" + stub,
				"NIGHTGAUGE_ISSUE_NUMBER=42",
				`REPORT={"conformance":{"violations":[` + tc.violations + `]}}`,
			}
			out, err := cmd.CombinedOutput()
			if blocked := err != nil; blocked != tc.blocked {
				t.Fatalf("blocked = %v, want %v: %v\n%s", blocked, tc.blocked, err, out)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Errorf("output lacks %q:\n%s", tc.want, out)
			}
			if stamp := strings.Contains(string(out), "knowledge stamp <path>"); stamp != tc.stamp {
				t.Errorf("stamp hint = %v, want %v:\n%s", stamp, tc.stamp, out)
			}
		})
	}
}
