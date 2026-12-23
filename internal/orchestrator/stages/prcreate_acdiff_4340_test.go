package stages

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

// #4340: a dotted key in a `key: value` span names nested YAML mapping keys.
func TestVerifyACAgainstDiff_Issue4340DottedYAMLPath(t *testing.T) {
	const path = ".nightgauge/config.yaml"
	const timeout = "pr.ci_check_timeout: 3600"
	const base = "pr:\n  draft: false\nmerge:\n  queue: true\n"
	for _, tc := range []struct {
		name, base, after, span, status string
		line                            int // line of the value node; 0 = no match
	}{
		{"added under pr", base,
			"pr:\n  draft: false\n  ci_check_timeout: 3600\nmerge:\n  queue: true\n", timeout, ACMet, 3},
		{"changed from 600", "pr:\n  ci_check_timeout: 600\n",
			"pr:\n  ci_check_timeout: 3600\n", timeout, ACMet, 2},
		{"first key below the root", "repo:\n  pr:\n    draft: false\n",
			"repo:\n  pr:\n    draft: false\n    ci_check_timeout: 3600\n", timeout, ACMet, 4},
		{"wrong value", base,
			"pr:\n  draft: false\n  ci_check_timeout: 900\nmerge:\n  queue: true\n", timeout, ACUnmet, 0},
		{"different parent", base,
			"pr:\n  draft: false\nmerge:\n  queue: true\n  ci_check_timeout: 3600\n", timeout, ACUnmet, 0},
		{"top level", base, base + "ci_check_timeout: 3600\n", timeout, ACUnmet, 0},
		{"not a direct child", base,
			"pr:\n  draft: false\n  checks:\n    ci_check_timeout: 3600\nmerge:\n  queue: true\n", timeout, ACUnmet, 0},
		{"sequence under pr", base,
			"pr:\n  - ci_check_timeout\n  - 3600\nmerge:\n  queue: true\n", timeout, ACUnmet, 0},
		{"key is only a prefix of a segment", "a:\n  x: 1\n",
			"a:\n  x: 1\n  c:\n    d: v\n", "abc.d: v", ACUnmet, 0},
		{"empty key", "a:\n  x: 1\n",
			"a:\n  x: 1\n  \"\":\n    b: v\n", "a..b: v", ACUnmet, 0},
		{"parent key case", "PR:\n  draft: false\n",
			"PR:\n  draft: false\n  ci_check_timeout: 3600\n", timeout, ACMet, 3},
		// Present but not added by the diff: undecided, never unmet.
		{"already set, unchanged", "pr:\n  draft: false\n  ci_check_timeout: 3600\n",
			"pr:\n  draft: true\n  ci_check_timeout: 3600\n", timeout, "", 3},
		{"three keys", "a:\n  b:\n    d: 1\n",
			"a:\n  b:\n    d: 1\n    c: v\n", "a.b.c: v", ACMet, 4},
		{"literal dotted key", "x: 1\n", "x: 1\n\"a.b\": v\n", "a.b: v", ACMet, 2},
		{"dotted key inside a path", "a:\n  x: 1\n",
			"a:\n  x: 1\n  b.c: v\n", "a.b.c: v", ACMet, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := repo3042(t, map[string]string{path: tc.base})
			writeFile(t, dir, path, tc.after)
			d := collect(t, dir)
			got, ok := VerifyACAgainstDiff(fmt.Sprintf("`%s` sets `%s`.", path, tc.span), nil, d, ACTestState{})
			wantStatus(t, tc.name, got, ok, tc.status)
			var want []int
			if tc.line > 0 {
				want = []int{tc.line}
				if loc := fmt.Sprintf("%s:%d", path, tc.line); tc.status == ACMet && !strings.Contains(got.Evidence, loc) {
					t.Errorf("evidence %q does not cite %s", got.Evidence, loc)
				}
			}
			// The line matcher alone can meet a literal key, so check the
			// key-path rule itself too.
			if lines, ok := d.yamlKeyPath(tc.span, path); !ok || !slices.Equal(lines, want) {
				t.Errorf("yamlKeyPath = %v ok=%v, want %v", lines, ok, want)
			}
		})
	}
}
