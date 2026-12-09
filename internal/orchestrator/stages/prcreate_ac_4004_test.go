package stages

import (
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/hooks"
)

// ac4004 is the #3968 criterion that PR #4002's body listed as unmet: its
// "no `execSync` call ... remains" clause was read as preservation, so any
// changed line containing `gh` broke it (#4004).
const ac4004 = "`RecommendationTracker.ts` runs `gh issue view` with `execFileSync` and an argv array; " +
	"no `execSync` call with an interpolated `gh` command string remains in that file."

func repo4004(t *testing.T) *ACDiff {
	t.Helper()
	dir := changelogRepo(t)
	writeFile(t, dir, ".semgrep/allowlist.yaml", "rules:\n  - gh-exec\n  - other\n")
	writeFile(t, dir, "src/RecommendationTracker.ts", "execSync(`gh issue view ${n}`)\n")
	gitOut(t, dir, "add", "-A")
	gitOut(t, dir, "commit", "-qm", "fixture")
	gitOut(t, dir, "branch", "-f", "main", "HEAD")
	writeFile(t, dir, ".semgrep/allowlist.yaml", "rules:\n  - other\n")
	writeFile(t, dir, "src/RecommendationTracker.ts", "// gh issue view via argv\nexecFileSync(\"gh\", [\"issue\", \"view\", n])\n")
	return collect(t, dir)
}

func prBody4004(verdicts []ACVerdict) string {
	var open []string
	for _, v := range OpenACs(verdicts) {
		open = append(open, v.Text)
	}
	body := "Refs #3968\n\n## Acceptance criteria\n\n"
	for _, v := range verdicts {
		if v.Status == ACMet {
			body += "- " + acStatusLabel(ACMet) + ": " + v.Text + "\n"
		}
	}
	if len(open) > 0 {
		body = AppendUnmetACs(body, 3968, open)
	}
	return body
}

func TestAC4004NegatedRemainsNotPreservation(t *testing.T) {
	d := repo4004(t)
	check := d.Checker(ACTestState{})
	if got, ok := check(ac4004, nil); ok && got.Status == ACUnmet {
		t.Errorf("diff checker judged the absence clause unmet: %+v", got)
	}
	issueBody := "## Acceptance Criteria\n\n- [ ] " + ac4004 + "\n"

	for _, c := range []struct {
		name     string
		validate string
		want     string
		listed   bool
	}{
		{"validate met survives", ACMet, ACMet, false},
		{"validate unmet still listed", ACUnmet, ACUnmet, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got := ResolveACVerdicts([]string{ac4004},
				[]ACVerdict{{Index: 0, Text: ac4004, Status: c.validate, Source: ACSourceValidate}}, nil, check)
			if len(got) != 1 || got[0].Status != c.want {
				t.Fatalf("resolved = %+v, want %s", got, c.want)
			}
			remaining, found := hooks.RemainingCriteria(issueBody, prBody4004(got))
			if !found {
				t.Fatal("acceptance criteria section not found in the issue body")
			}
			listed := false
			for _, r := range remaining {
				if strings.Contains(r, ac4004[strings.Index(ac4004, "; ")+2:]) {
					listed = true
				}
			}
			if listed != c.listed {
				t.Errorf("remainder = %q, listed=%v want %v", remaining, listed, c.listed)
			}
		})
	}
}

// TestAC4004PathBearingNegatedRemoval covers the usual wording that names the
// file as a path: removing every `execSync` must not read as unmet (#4004).
func TestAC4004PathBearingNegatedRemoval(t *testing.T) {
	d := repo4004(t)
	check := d.Checker(ACTestState{})
	for _, ac := range []string{
		"no `execSync` call remains in `src/RecommendationTracker.ts`",
		"no `execSync` remains in that file",
		"no `gh-exec` remains in `.semgrep/allowlist.yaml`",
		"No `execSync` or `exec` call remains in `src/RecommendationTracker.ts`",
		"Ensure no `execSync` remains in `src/RecommendationTracker.ts`",
		"Verify that no `execSync` call remains in `src/RecommendationTracker.ts`",
		"`gh` runs with argv so that no `execSync` remains in `src/RecommendationTracker.ts`",
		"no `execSync` call or wrapper remains in `src/RecommendationTracker.ts`",
	} {
		if got, ok := check(ac, nil); ok && got.Status == ACUnmet {
			t.Errorf("diff checker judged %q unmet: %+v", ac, got)
		}
	}
}

// TestAC4004MixedClauseKeepsPreservation: a negated clause must not clear the
// preservation another clause asks for (#4004 review).
func TestAC4004MixedClauseKeepsPreservation(t *testing.T) {
	d := repo4004(t)
	check := d.Checker(ACTestState{})
	ac := "`execSync` remains untouched and no `gh` call remains"
	got, ok := check(ac, nil)
	if !ok || got.Status != ACUnmet {
		t.Errorf("changed preserved span not caught: ok=%v %+v", ok, got)
	}
}

// TestAC4004MixedClauseMet: an untouched preserved span plus a removed negated
// span is met; a negated span still on the branch is never met (#4004 review).
func TestAC4004MixedClauseMet(t *testing.T) {
	d := repo4004(t)
	check := d.Checker(ACTestState{})
	if got, ok := check("`other` remains in `.semgrep/allowlist.yaml` and no `gh-exec` remains", nil); !ok || got.Status != ACMet {
		t.Errorf("mixed clause: ok=%v %+v, want met", ok, got)
	}
	if got, ok := check("no `execFileSync` remains in `src/RecommendationTracker.ts`", nil); ok && got.Status == ACMet {
		t.Errorf("span still present judged met: %+v", got)
	}
}
