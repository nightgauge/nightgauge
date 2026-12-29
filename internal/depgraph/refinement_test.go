package depgraph

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func declaredRefs(body string, aliases map[string]string) []string {
	var got []string
	for _, r := range ParseDependencyRefs(body, "acme/app", aliases) {
		got = append(got, r.Repo+"#"+strconv.Itoa(r.Number))
	}
	slices.Sort(got)
	return got
}

func TestReconcileRefinedBody(t *testing.T) {
	t.Parallel()

	aliases := WorkspaceRepoAliases([]string{"acme/app", "acme/platform"})
	const original = "\n\n<details>\n<summary>Original</summary>\n\n"

	tests := []struct {
		name          string
		old, refined  string
		want          []string // dependencies the result declares
		wantDiscarded []string // "ref|line"
		wantUnchanged bool
		wantContains  []string
	}{
		{
			name:          "example in the reproduction steps is discarded",
			old:           "It is broken.",
			refined:       "## Reproduction steps\n\n1. Write `Blocked by #12` in a body.\n\n## Summary\n\nText",
			wantDiscarded: []string{"acme/app#12|1. Write `Blocked by #12` in a body."},
			wantContains:  []string{"1. Write `Blocked by #12` in a body. (⏸️ not a dependency)\n"},
		},
		{
			name:          "related issues entry is kept",
			old:           "It is broken.",
			refined:       "## Related Issues\n\n- Depends on #12" + original + "It is broken.\n</details>",
			want:          []string{"acme/app#12"},
			wantUnchanged: true,
		},
		{
			name:          "same reference in an example and in related issues is kept",
			old:           "x",
			refined:       "## Steps\n\nBlocked by #12\n\n## Related Issues\n\n- Depends on #12",
			want:          []string{"acme/app#12"},
			wantUnchanged: true,
		},
		{
			name:          "dependency of the old body is kept",
			old:           "Depends on #7",
			refined:       "## Context\n\nThis depends on #7 for now.",
			want:          []string{"acme/app#7"},
			wantUnchanged: true,
		},
		{
			name:         "dropped old dependency is restored above the original",
			old:          "Depends on #7",
			refined:      "## Summary\n\nText" + original + "gone\n</details>",
			want:         []string{"acme/app#7"},
			wantContains: []string{"## Related Issues\n\n- Depends on acme/app#7\n\n<details>"},
		},
		{
			name:         "dropped old dependency joins an existing section",
			old:          "Depends on #7",
			refined:      "## Related Issues\n\n- Depends on #8\n\n## Notes\n\nText",
			want:         []string{"acme/app#7", "acme/app#8"},
			wantContains: []string{"- Depends on #8\n- Depends on acme/app#7\n\n## Notes"},
		},
		{
			name:          "line shared by a kept and a discarded reference",
			old:           "Depends on #7",
			refined:       "Depends on #7 and #8",
			want:          []string{"acme/app#7"},
			wantDiscarded: []string{"acme/app#8|Depends on #7 and #8"},
		},
		{
			name:          "two discarded references on one line are both recorded",
			refined:       "Blocked by #8 and #9",
			wantDiscarded: []string{"acme/app#8|Blocked by #8 and #9", "acme/app#9|Blocked by #8 and #9"},
		},
		{
			name:          "discarded reference declared on two lines",
			refined:       "Blocked by #8\n\nAlso depends on #8",
			wantDiscarded: []string{"acme/app#8|Blocked by #8", "acme/app#8|Also depends on #8"},
		},
		{
			name:          "identical lines are all marked",
			refined:       "Blocked by #8\n\nBlocked by #8",
			wantDiscarded: []string{"acme/app#8|Blocked by #8"},
		},
		{
			name:          "new dependencies section is discarded",
			refined:       "## Dependencies\n\n- #8\n- platform #9",
			wantDiscarded: []string{"acme/app#8|- #8", "acme/platform#9|- platform #9"},
		},
		{
			name:    "cross-repo, URL and unresolved references are discarded",
			refined: "Blocked by platform #9\nBlocked by https://github.com/acme/other/issues/3\nBlocked by core#4",
			wantDiscarded: []string{
				"acme/platform#9|Blocked by platform #9",
				"acme/other#3|Blocked by https://github.com/acme/other/issues/3",
				"core#4|Blocked by core#4",
			},
		},
		{
			name:    "cross-repo, URL and unresolved references are restored",
			old:     "Blocked by platform #9\nBlocked by https://github.com/acme/other/issues/3\nBlocked by core #4",
			refined: "Text",
			want:    []string{"acme/other#3", "acme/platform#9", "core#4"},
		},
		{
			name:          "repository case does not matter",
			old:           "Depends on Acme/Other#3",
			refined:       "Depends on acme/other#3",
			want:          []string{"acme/other#3"},
			wantUnchanged: true,
		},
		{
			name:          "fenced example is untouched",
			refined:       "```text\nBlocked by #8\n```\n",
			wantUnchanged: true,
		},
		{
			name:          "fenced copy of a discarded line is untouched",
			refined:       "```text\nBlocked by #8\n```\nBlocked by #8",
			wantDiscarded: []string{"acme/app#8|Blocked by #8"},
			wantContains:  []string{"```text\nBlocked by #8\n```\nBlocked by #8 (⏸️"},
		},
		{
			name:         "restore is not swallowed by a fence left open",
			old:          "Depends on #7",
			refined:      "Text\n\n```text\nlog",
			want:         []string{"acme/app#7"},
			wantContains: []string{"## Related Issues\n\n- Depends on acme/app#7\n\nText"},
		},
		{
			name:          "CRLF line endings are kept",
			old:           "Depends on #7\r\n",
			refined:       "## Steps\r\n\r\nBlocked by #8\r\n\r\n## Related Issues\r\n\r\nNone",
			want:          []string{"acme/app#7"},
			wantDiscarded: []string{"acme/app#8|Blocked by #8"},
			wantContains: []string{
				"Blocked by #8 (⏸️ not a dependency)\r\n",
				"None\r\n- Depends on acme/app#7\r",
			},
		},
		{
			name:          "text after the related issues section is not part of it",
			refined:       "## Related Issues\n\n- Depends on #7\n" + original + "Blocked by #8\n</details>",
			want:          []string{"acme/app#7"},
			wantDiscarded: []string{"acme/app#8|Blocked by #8"},
		},
		{
			name:         "restore into a section that runs into an open fence",
			old:          "Depends on #7",
			refined:      "## Related Issues\n\n- none\n\n```text\nlog",
			want:         []string{"acme/app#7"},
			wantContains: []string{"## Related Issues\n\n- Depends on acme/app#7\n\n## Related Issues\n\n- none"},
		},
		{
			name:          "fenced related issues example authorises nothing",
			refined:       "```md\n## Related Issues\n- Depends on #8\n```\nBlocked by #8",
			wantDiscarded: []string{"acme/app#8|Blocked by #8"},
		},
		{
			name:          "related issues inside the preserved original authorise nothing",
			refined:       "Text" + original + "## Related Issues\n\n- Depends on #8\n</details>",
			wantDiscarded: []string{"acme/app#8|- Depends on #8"},
		},
		{
			name:          "related issues below a closed details block are read",
			refined:       "<details>\nlog\n</details>\n\n## Related Issues\n\n- Depends on #8",
			want:          []string{"acme/app#8"},
			wantUnchanged: true,
		},
		{
			name:          "restoring one dependency does not lose another",
			old:           "Depends on #7\nDepends on #5",
			refined:       "## Dependencies\n\n- #9" + original + "- #7\n</details>",
			want:          []string{"acme/app#5", "acme/app#7"},
			wantDiscarded: []string{"acme/app#9|- #9"},
		},
		{
			name:          "a heading of the same level ends the related issues section",
			refined:       "### Related Issues\n\n- Depends on #7\n\n### Steps\n\nBlocked by #8",
			want:          []string{"acme/app#7"},
			wantDiscarded: []string{"acme/app#8|Blocked by #8"},
		},
		{
			name:          "a heading of a higher level ends the related issues section",
			refined:       "### Related Issues\n\n- Depends on #7\n\n## Steps\n\nBlocked by #8",
			want:          []string{"acme/app#7"},
			wantDiscarded: []string{"acme/app#8|Blocked by #8"},
		},
		{
			name:          "a subsection belongs to the related issues section",
			refined:       "## Related Issues\n\n### Blocked by\n\n- #12\n\n### Depends on\n\n- #13",
			want:          []string{"acme/app#12", "acme/app#13"},
			wantUnchanged: true,
		},
		{
			name:         "a restored dependency goes above the subsections",
			old:          "Depends on #7",
			refined:      "## Related Issues\n\n### Blocked by\n\n- #12\n\n## Notes\n\nText",
			want:         []string{"acme/app#12", "acme/app#7"},
			wantContains: []string{"## Related Issues\n- Depends on acme/app#7\n\n### Blocked by\n\n- #12\n\n## Notes"},
		},
		{
			name:          "a level 3 lower-case related issues section is read",
			refined:       "### related issues\n\n- Depends on #7",
			want:          []string{"acme/app#7"},
			wantUnchanged: true,
		},
		{
			name:          "a line shared with related issues is marked only outside it",
			refined:       "## Related Issues\n\n- Depends on #7\n- Blocks #8\n\n## Dependencies\n\n- Blocks #8",
			want:          []string{"acme/app#7"},
			wantDiscarded: []string{"acme/app#8|- Blocks #8"},
			wantContains:  []string{"- Blocks #8\n\n## Dependencies\n\n- Blocks #8 (⏸️"},
		},
		{
			name:         "restore goes above the last top-level details block",
			old:          "Depends on #7",
			refined:      "<details>\nlog\n</details>\n\nText\n\n<details>\n<details>\nx\n</details>\n</details>",
			want:         []string{"acme/app#7"},
			wantContains: []string{"Text\n\n## Related Issues\n\n- Depends on acme/app#7\n\n<details>\n<details>"},
		},
		{
			name:          "a heading after a dependencies section is not an entry of it",
			refined:       "## Dependencies\n\nNone\n\n## Notes on #8\n\nText",
			wantUnchanged: true,
		},
		{
			name:          "reference to the issue itself is ignored",
			refined:       "Blocked by #1",
			want:          []string{"acme/app#1"},
			wantUnchanged: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			result := ReconcileRefinedBody(tt.old, tt.refined, "acme/app", 1, aliases)
			body, discarded := result.Body, result.Discarded

			if got := declaredRefs(body, aliases); !slices.Equal(got, tt.want) {
				t.Errorf("declared = %q, want %q\nbody:\n%s", got, tt.want, body)
			}
			var got []string
			for _, r := range discarded {
				got = append(got, r.Repo+"#"+strconv.Itoa(r.Number)+"|"+r.SourceLine)
			}
			if !slices.Equal(got, tt.wantDiscarded) {
				t.Errorf("discarded = %q, want %q", got, tt.wantDiscarded)
			}
			if tt.wantUnchanged != (body == tt.refined) {
				t.Errorf("body unchanged = %v, want %v\nbody:\n%s", body == tt.refined, tt.wantUnchanged, body)
			}
			for _, want := range tt.wantContains {
				if !strings.Contains(body, want) {
					t.Errorf("body does not contain %q\nbody:\n%q", want, body)
				}
			}
			again := ReconcileRefinedBody(tt.old, body, "acme/app", 1, aliases)
			if again.Body != body || len(again.Discarded)+len(again.Restored) != 0 {
				t.Errorf("second run changed the body: %+v", again)
			}
		})
	}
}

// The body is model output: repeating one reference thousands of times must not
// take a full parse per line. Every line is distinct, so none can share work.
func TestReconcileRefinedBody_ManyLines(t *testing.T) {
	t.Parallel()

	var b strings.Builder
	const lines = 3000
	for i := range lines {
		b.WriteString("Blocked by #8 seen in run " + strconv.Itoa(i) + "\n")
	}
	start := time.Now()
	result := ReconcileRefinedBody("", b.String(), "acme/app", 1, nil)
	elapsed := time.Since(start)

	if got := declaredRefs(result.Body, nil); len(got) != 0 {
		t.Errorf("declared = %q, want none", got)
	}
	if got := len(result.Discarded); got != lines {
		t.Errorf("discarded %d lines, want %d", got, lines)
	}
	// Quadratic marking takes over a minute here, linear well under a second.
	if elapsed > 15*time.Second {
		t.Errorf("took %v", elapsed)
	}
}
