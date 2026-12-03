package reclaim

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

func strandedRepo(t *testing.T) (string, string) {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, dir, "init", "-b", "main")
	gittest.Run(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty", "-m", "init")
	return dir, strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
}

func TestListStrandedRefs(t *testing.T) {
	dir, sha := strandedRepo(t)
	refs, err := ListStrandedRefs(dir)
	if err != nil || refs == nil || len(refs) != 0 {
		t.Fatalf("empty repo: refs=%v err=%v, want empty slice", refs, err)
	}
	gittest.Run(t, dir, "update-ref", StrandedRefName(42), sha)
	gittest.Run(t, dir, "update-ref", StrandedRefNamespace+"bogus", sha)
	gittest.Run(t, dir, "update-ref", StrandedRefNamespace+"0042", sha)
	refs, err = ListStrandedRefs(dir)
	if err != nil || len(refs) != 3 {
		t.Fatalf("refs=%v err=%v", refs, err)
	}
	for _, r := range refs {
		want := 0
		if r.Ref == StrandedRefName(42) {
			want = 42
		}
		if r.Issue != want || r.Commit != sha {
			t.Errorf("%s: issue=%d commit=%s, want issue %d", r.Ref, r.Issue, r.Commit, want)
		}
		if r.CommittedAt.IsZero() {
			t.Errorf("%s: CommittedAt not read", r.Ref)
		}
	}
}

func TestListStrandedRefsCommitterDate(t *testing.T) {
	dir, _ := strandedRepo(t)
	gittest.Run(t, dir, "-c", "user.email=t@t", "-c", "user.name=t", "commit", "--allow-empty",
		"--date=2001-01-01T00:00:00Z", "-m", "dated")
	sha := strings.TrimSpace(gittest.Run(t, dir, "rev-parse", "HEAD"))
	ct := strings.TrimSpace(gittest.Run(t, dir, "log", "-1", "--format=%ct", sha))
	blob := strings.TrimSpace(gittest.Run(t, dir, "hash-object", "-w", "--stdin"))
	gittest.Run(t, dir, "update-ref", StrandedRefName(7), sha)
	gittest.Run(t, dir, "update-ref", StrandedRefName(8), blob)
	refs, err := ListStrandedRefs(dir)
	if err != nil || len(refs) != 2 {
		t.Fatalf("refs=%v err=%v, want 2 (a dateless ref is listed, not dropped)", refs, err)
	}
	if got := strconv.FormatInt(refs[0].CommittedAt.Unix(), 10); got != ct {
		t.Errorf("CommittedAt = %s, want committer date %s", got, ct)
	}
	if refs[1].Ref != StrandedRefName(8) || !refs[1].CommittedAt.IsZero() {
		t.Errorf("dateless ref = %+v, want listed with zero CommittedAt", refs[1])
	}
}

func TestStrandedRefAgeDays(t *testing.T) {
	base := time.Unix(1_700_000_000, 0)
	if d := (StrandedRef{}).AgeDays(base); d != 0 {
		t.Errorf("zero date: AgeDays = %d, want 0", d)
	}
	r := StrandedRef{CommittedAt: base}
	if d := r.AgeDays(base.Add(31 * 24 * time.Hour)); d != 31 {
		t.Errorf("31 days: AgeDays = %d, want 31", d)
	}
	if d := r.AgeDays(base.Add(-72 * time.Hour)); d != 0 {
		t.Errorf("future date: AgeDays = %d, want 0", d)
	}
}

func TestDeleteStrandedRef(t *testing.T) {
	dir, sha := strandedRepo(t)
	ref := StrandedRefName(7)
	if got, err := ResolveStrandedRef(dir, ref); err != nil || got != "" {
		t.Fatalf("absent ref: %q %v", got, err)
	}
	gittest.Run(t, dir, "update-ref", StrandedRefName(77), sha)
	if got, _ := ResolveStrandedRef(dir, ref); got != "" {
		t.Fatalf("resolving %s matched a sibling ref: %q", ref, got)
	}
	gittest.Run(t, dir, "update-ref", ref, sha)
	if err := DeleteStrandedRef(dir, ref, ""); err == nil {
		t.Fatal("delete with no expected SHA must be refused")
	}
	if err := DeleteStrandedRef("", ref, sha); err == nil {
		t.Fatal("delete with no repo root must be refused")
	}

	if err := DeleteStrandedRef(dir, ref, strings.Repeat("0", 39)+"1"); err == nil {
		t.Fatal("delete at a mismatched SHA must be refused")
	}
	if got, _ := ResolveStrandedRef(dir, ref); got != sha {
		t.Fatalf("ref moved after refused delete: %q", got)
	}
	if err := DeleteStrandedRef(dir, "refs/heads/main", sha); err == nil {
		t.Fatal("delete outside the namespace must be refused")
	}
	if err := DeleteStrandedRef(dir, ref, sha); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if got, err := ResolveStrandedRef(dir, ref); err != nil || got != "" {
		t.Fatalf("after delete: %q %v", got, err)
	}
}
