package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// doctorCommandRe matches a backtick-quoted `nightgauge <words>` reference.
var doctorCommandRe = regexp.MustCompile("`nightgauge ([a-z][a-z0-9-]*(?: [a-z][a-z0-9-]*)*)")

// TestDoctorFixTextNamesRegisteredCommands fails when doctor fix text names a
// command the CLI does not register (#3756: `nightgauge repo-init`).
func TestDoctorFixTextNamesRegisteredCommands(t *testing.T) {
	dir := filepath.Join("..", "..", "internal", "doctor")
	files, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	root := rootCmd()
	seen := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		src, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range doctorCommandRe.FindAllStringSubmatch(string(src), -1) {
			seen++
			if bad := unresolvedCommandWord(root, strings.Fields(m[1])); bad != "" {
				t.Errorf("%s: `nightgauge %s` is not a registered command (unknown %q)",
					filepath.Base(f), m[1], bad)
			}
		}
	}
	if seen < 10 {
		t.Fatalf("scanned only %d doctor command references; the scan is broken", seen)
	}
}

// unresolvedCommandWord walks words down the command tree and returns the first
// word that names no subcommand, or "" when the path resolves. Words after a
// leaf command are arguments and are not checked.
func unresolvedCommandWord(cmd *cobra.Command, words []string) string {
	for _, w := range words {
		if !cmd.HasSubCommands() {
			return ""
		}
		var next *cobra.Command
		for _, c := range cmd.Commands() {
			if c.Name() == w || c.HasAlias(w) {
				next = c
				break
			}
		}
		if next == nil {
			return w
		}
		cmd = next
	}
	return ""
}
