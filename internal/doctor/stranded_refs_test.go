package doctor

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/reclaim"
)

func fixedStates(m map[int]string, err error) issueStateFactory {
	return func(string) func(int) (string, error) {
		return func(n int) (string, error) {
			if err != nil {
				return "", err
			}
			return m[n], nil
		}
	}
}

func pinStranded(r *leakRepo, issue int) (string, string) {
	sha := strings.TrimSpace(r.git("rev-parse", "main"))
	ref := reclaim.StrandedRefName(issue)
	r.git("update-ref", ref, sha)
	return ref, sha
}

func TestStrandedRefsClosedIssueGetsAutoPrune(t *testing.T) {
	r := newLeakRepo(t)
	ref, sha := pinStranded(r, 41)
	fs, _ := strandedRefFindings(r.dir, time.Now(), fixedStates(map[int]string{41: "CLOSED"}, nil))
	if len(fs) != 1 {
		t.Fatalf("findings = %d, want 1", len(fs))
	}
	f := fs[0]
	if !strings.Contains(f.Title, ref) || !strings.Contains(f.Title, "#41") || f.Evidence["ref"] != ref || f.Evidence["commit"] != sha {
		t.Errorf("finding does not name ref and issue: %q %v", f.Title, f.Evidence)
	}
	if f.Remedies[0].Kind != RemedyAuto || f.Remedies[0].Verb != verbStrandedRefPrune {
		t.Errorf("first remedy = %+v, want auto prune", f.Remedies[0])
	}
}

func TestStrandedRefsOpenIssueIsKept(t *testing.T) {
	r := newLeakRepo(t)
	pinStranded(r, 42)
	fs, detail := strandedRefFindings(r.dir, time.Now(), fixedStates(map[int]string{42: "OPEN"}, nil))
	if len(fs) != 0 {
		t.Fatalf("open issue produced findings: %v", fs)
	}
	if !strings.Contains(detail, "1 kept: issue open") {
		t.Errorf("detail = %q", detail)
	}
}

// commitTime reads the committer date of sha, so age fixtures need no backdating.
func commitTime(t *testing.T, r *leakRepo, sha string) time.Time {
	t.Helper()
	secs, err := strconv.ParseInt(strings.TrimSpace(r.git("log", "-1", "--format=%ct", sha)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	return time.Unix(secs, 0)
}

func TestStrandedRefsOpenIssueOlderThanThreshold(t *testing.T) {
	r := newLeakRepo(t)
	ref, sha := pinStranded(r, 45)
	now := commitTime(t, r, sha).Add(time.Duration(strandedRefOpenStaleDays+1) * 24 * time.Hour)
	fs, detail := strandedRefFindings(r.dir, now, fixedStates(map[int]string{45: "OPEN"}, nil))
	if len(fs) != 1 {
		t.Fatalf("findings = %d, want 1", len(fs))
	}
	f := fs[0]
	want := strconv.Itoa(strandedRefOpenStaleDays + 1)
	if !strings.Contains(f.Title, ref) || !strings.Contains(f.Title, "#45") || !strings.Contains(f.Title, want+" days") {
		t.Errorf("title does not name ref, issue and age: %q", f.Title)
	}
	if f.Evidence["state"] != "open" || f.Evidence["age_days"] != want {
		t.Errorf("evidence = %v", f.Evidence)
	}
	if f.Evidence["threshold_days"] != "30" {
		t.Errorf("threshold_days = %q, want the documented 30", f.Evidence["threshold_days"])
	}
	if len(f.Remedies) != 2 || f.Remedies[0].ID != "inspect" || f.Remedies[1].ID != "review" {
		t.Fatalf("remedies = %+v, want manual inspect and review", f.Remedies)
	}
	for _, rem := range f.Remedies {
		if rem.Kind != RemedyManual || rem.Verb != "" {
			t.Errorf("remedy %+v is not manual-only", rem)
		}
	}
	if !strings.Contains(detail, "1 kept: issue open") {
		t.Errorf("detail = %q", detail)
	}
}

func TestStrandedRefsOpenIssueYoungerThanThreshold(t *testing.T) {
	r := newLeakRepo(t)
	_, sha := pinStranded(r, 46)
	now := commitTime(t, r, sha).Add(time.Duration(strandedRefOpenStaleDays-1) * 24 * time.Hour)
	fs, detail := strandedRefFindings(r.dir, now, fixedStates(map[int]string{46: "OPEN"}, nil))
	if len(fs) != 0 {
		t.Fatalf("young open ref produced findings: %v", fs)
	}
	if !strings.Contains(detail, "1 kept: issue open") {
		t.Errorf("detail = %q", detail)
	}
}

func TestStrandedRefsOpenIssueThresholdBoundary(t *testing.T) {
	r := newLeakRepo(t)
	_, sha := pinStranded(r, 47)
	at := commitTime(t, r, sha).Add(30 * 24 * time.Hour)
	states := fixedStates(map[int]string{47: "OPEN"}, nil)
	if fs, _ := strandedRefFindings(r.dir, at, states); len(fs) != 1 || fs[0].Evidence["age_days"] != "30" {
		t.Errorf("exactly 30 days: findings = %v, want one with age_days 30", fs)
	}
	if fs, _ := strandedRefFindings(r.dir, at.Add(-time.Second), states); len(fs) != 0 {
		t.Errorf("30 days minus a second: findings = %v, want none", fs)
	}
}

func TestStrandedRefsOpenIssueWithoutDateIsOnlyCounted(t *testing.T) {
	r := newLeakRepo(t)
	blob := strings.TrimSpace(r.git("hash-object", "-w", "--stdin"))
	r.git("update-ref", reclaim.StrandedRefName(48), blob)
	far := time.Now().AddDate(10, 0, 0)
	fs, detail := strandedRefFindings(r.dir, far, fixedStates(map[int]string{48: "OPEN"}, nil))
	if len(fs) != 0 || !strings.Contains(detail, "1 kept: issue open") {
		t.Errorf("dateless open ref: findings = %v detail = %q, want none and counted", fs, detail)
	}
}

func TestStrandedRefsUnverifiableIsManualOnly(t *testing.T) {
	cases := map[string]issueStateFactory{
		"lookup error":  fixedStates(nil, errors.New("api down")),
		"nil lookup":    func(string) func(int) (string, error) { return nil },
		"nil factory":   nil,
		"unknown state": fixedStates(map[int]string{43: "MERGED"}, nil),
	}
	for name, states := range cases {
		t.Run(name, func(t *testing.T) {
			r := newLeakRepo(t)
			ref, _ := pinStranded(r, 43)
			fs, _ := strandedRefFindings(r.dir, time.Now(), states)
			assertUnverifiable(t, fs, ref, "#43")
		})
	}
	t.Run("malformed suffix", func(t *testing.T) {
		r := newLeakRepo(t)
		sha := strings.TrimSpace(r.git("rev-parse", "main"))
		ref := reclaim.StrandedRefNamespace + "nope"
		r.git("update-ref", ref, sha)
		fs, _ := strandedRefFindings(r.dir, time.Now(), fixedStates(map[int]string{}, nil))
		assertUnverifiable(t, fs, ref, "unknown issue")
	})
}

func assertUnverifiable(t *testing.T, fs []Finding, ref, issue string) {
	t.Helper()
	if len(fs) != 1 {
		t.Fatalf("findings = %d, want 1", len(fs))
	}
	f := fs[0]
	if f.Evidence["state"] != "unverifiable" || !strings.Contains(f.Title, ref) || !strings.Contains(f.Title, issue) {
		t.Errorf("finding = %q %v", f.Title, f.Evidence)
	}
	for _, rem := range f.Remedies {
		if rem.Kind != RemedyManual {
			t.Errorf("unverifiable finding offers a %s remedy", rem.Kind)
		}
	}
}

func strandedVerbs(states issueStateFactory) *verbs {
	return &verbs{env: &Env{}, deps: verbDeps{issueStates: states}}
}

func TestStrandedRefPruneVerb(t *testing.T) {
	r := newLeakRepo(t)
	ref, _ := pinStranded(r, 44)
	fs, _ := strandedRefFindings(r.dir, time.Now(), fixedStates(map[int]string{44: "CLOSED"}, nil))
	f := fs[0]
	ctx := context.Background()

	if err := strandedVerbs(fixedStates(map[int]string{44: "OPEN"}, nil)).strandedRefPrecondition(ctx, f); err == nil || !strings.Contains(err.Error(), "not confirmed closed") {
		t.Errorf("precondition on a reopened issue = %v, want not-confirmed-closed refusal", err)
	}
	if err := strandedVerbs(fixedStates(nil, errors.New("x"))).strandedRefApply(ctx, f); !errors.Is(err, ErrRemedyBlocked) {
		t.Errorf("apply on state error = %v, want ErrRemedyBlocked", err)
	}
	moved := f
	moved.Evidence = map[string]string{}
	for k, v := range f.Evidence {
		moved.Evidence[k] = v
	}
	moved.Evidence["commit"] = strings.Repeat("0", 39) + "1"
	closed := strandedVerbs(fixedStates(map[int]string{44: "CLOSED"}, nil))
	if err := closed.strandedRefPrecondition(ctx, moved); err == nil || !strings.Contains(err.Error(), "now points at") {
		t.Errorf("precondition on a moved ref = %v, want now-points-at refusal", err)
	}
	if err := closed.strandedRefApply(ctx, f); err != nil {
		t.Fatalf("apply: %v", err)
	}
	if got, _ := reclaim.ResolveStrandedRef(r.dir, ref); got != "" {
		t.Errorf("ref still present at %s", got)
	}
	if err := closed.strandedRefApply(ctx, f); !errors.Is(err, ErrRemedyBlocked) || !strings.Contains(err.Error(), "no longer exists") {
		t.Errorf("second apply = %v, want blocked: no longer exists", err)
	}
}

func TestStrandedRefsNoneAndNoRoots(t *testing.T) {
	r := newLeakRepo(t)
	if fs, detail := strandedRefFindings(r.dir, time.Now(), nil); len(fs) != 0 || detail != "no stranded fork refs" {
		t.Errorf("clean repo: %v %q", fs, detail)
	}
	fs, _ := strandedRefFindings(t.TempDir(), time.Now(), nil)
	if len(fs) != 1 || !strings.Contains(fs[0].Title, "unverifiable") {
		t.Errorf("no roots: %v, want one unverifiable finding", fs)
	}
}
