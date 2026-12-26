package orchestrator

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/skillrender"
	"github.com/nightgauge/nightgauge/internal/state"
)

func TestRunSkillSnapshotCopiesOnceAndReuses(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	skill := filepath.Join(live, "skills", "nightgauge-x", "SKILL.md")
	writeTestFile(t, skill, "v1")

	dst, err := runSkillSnapshot(root, live, 7, "run-a")
	if err != nil || dst == "" {
		t.Fatalf("snapshot = %q, %v", dst, err)
	}
	writeTestFile(t, skill, "v2")
	again, err := runSkillSnapshot(root, live, 7, "run-a")
	if err != nil || again != dst {
		t.Fatalf("second snapshot = %q, %v; want reuse of %q", again, err, dst)
	}
	if data, _ := os.ReadFile(filepath.Join(dst, "skills", "nightgauge-x", "SKILL.md")); string(data) != "v1" {
		t.Errorf("snapshot content = %q, want v1", data)
	}
	if info, err := os.Stat(filepath.Join(dst, "skills", "nightgauge-x", "SKILL.md")); err != nil || info.Mode().Perm() != 0o444 {
		t.Errorf("snapshot file mode = %v, %v; want 0444", info.Mode().Perm(), err)
	}
}

func TestRunSkillSnapshotSkipsSymlinks(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	writeTestFile(t, filepath.Join(live, "skills", "a", "SKILL.md"), "a")
	if err := os.Symlink(filepath.Join(live, "skills", "a", "SKILL.md"), filepath.Join(live, "skills", "link.md")); err != nil {
		t.Fatal(err)
	}
	dst, err := runSkillSnapshot(root, live, 7, "run-s")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "skills", "link.md")); !os.IsNotExist(err) {
		t.Errorf("symlink copied into snapshot (err=%v)", err)
	}
}

func TestRunSkillSnapshotPrunesOtherRuns(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	writeTestFile(t, filepath.Join(live, "skills", "a", "SKILL.md"), "a")
	old, err := runSkillSnapshot(root, live, 7, "run-old")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runSkillSnapshot(root, live, 7, "run-new"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("old run's snapshot survived (err=%v)", err)
	}
}

func TestRunSkillSnapshotNoSkillsAndBadRunID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	dst, err := runSkillSnapshot(root, live, 7, "run-x")
	if err != nil || dst == "" {
		t.Fatalf("no skills dir: %q, %v; want an empty frozen snapshot", dst, err)
	}
	if entries, err := os.ReadDir(filepath.Join(dst, "skills")); err != nil || len(entries) != 0 {
		t.Fatalf("snapshot skills = %v, %v; want an empty directory", entries, err)
	}
	// An earlier stage creates skills/ mid-run: the run keeps its empty copy.
	if err := os.MkdirAll(filepath.Join(live, "skills", "injected"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "skills", "injected", "SKILL.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	again, err := runSkillSnapshot(root, live, 7, "run-x")
	if err != nil || again != dst {
		t.Fatalf("second call = %q, %v; want the run-start snapshot %q", again, err, dst)
	}
	if _, err := os.Stat(filepath.Join(again, "skills", "injected")); !os.IsNotExist(err) {
		t.Errorf("a skill created mid-run reached the snapshot: %v", err)
	}
	if _, err := runSkillSnapshot(root, t.TempDir(), 7, ""); err == nil {
		t.Error("empty run id accepted")
	}
	if dst, err := runSkillSnapshot(root, t.TempDir(), 7, "../x"); err != nil ||
		!strings.HasPrefix(filepath.Base(dst), snapshotKey("../x")) {
		t.Errorf("path-like run id: %q, %v; want the hashed key", dst, err)
	}
}

// A run of one issue never prunes a concurrent run of another issue: the
// checkout is shared, the snapshot directories are not (#2813 review).
func TestRunSkillSnapshotKeepsOtherIssuesSnapshots(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	writeTestFile(t, filepath.Join(live, "skills", "a", "SKILL.md"), "a")
	other, err := runSkillSnapshot(root, live, 8, "run-8")
	if err != nil || other == "" {
		t.Fatalf("snapshot for #8 = %q, %v", other, err)
	}
	if _, err := runSkillSnapshot(root, live, 7, "run-7"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(other, "skills", "a", "SKILL.md")); err != nil {
		t.Errorf("issue #8's snapshot was pruned by issue #7's run: %v", err)
	}
	if _, err := runSkillSnapshot(root, live, 0, "run-0"); err == nil {
		t.Error("issue 0 accepted, want an error")
	}
}

// A run that inherits a finished run's ID starts from the current skills; a
// resume of the same run keeps its frozen copy (#2813 review).
func TestResetSkillSnapshotForRunDropsInheritedCopies(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	skill := filepath.Join(live, "skills", "a", "SKILL.md")
	writeTestFile(t, skill, "old")
	read := func() string {
		t.Helper()
		dst, err := runSkillSnapshot(root, live, 7, "run-7")
		if err != nil {
			t.Fatal(err)
		}
		data, _ := os.ReadFile(filepath.Join(dst, "skills", "a", "SKILL.md"))
		return string(data)
	}
	read()
	writeTestFile(t, skill, "new")

	resetSkillSnapshotForRun(root, 7, "run-7", true)
	if got := read(); got != "old" {
		t.Errorf("resumed run read %q, want the frozen %q", got, "old")
	}

	resetSkillSnapshotForRun(root, 7, "run-7", false)
	if got := read(); got != "new" {
		t.Errorf("inherited run id read %q, want the current %q", got, "new")
	}
}

// Issue A resumes run R while the checkout's run-state record names
// concurrently running issue B: A's snapshot for R is kept, because the resume
// decision is A's own lifecycle's (beginRunLifecycle), not the shared record
// (#2813).
func TestResetSkillSnapshotKeepsResumeWhileAnotherIssueOwnsRunState(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	skill := filepath.Join(live, "skills", "a", "SKILL.md")
	writeTestFile(t, skill, "original")
	dst, err := runSkillSnapshot(root, live, 7, "run-R")
	if err != nil || dst == "" {
		t.Fatalf("snapshot = %q, %v", dst, err)
	}
	writeTestFile(t, skill, "edited")
	saveSkillRunState(t, root, live, 8, "run-B") // issue B owns the record

	resetSkillSnapshotForRun(root, 7, "run-R", true)

	again, err := runSkillSnapshot(root, live, 7, "run-R")
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(again, "skills", "a", "SKILL.md")); string(data) != "original" {
		t.Errorf("resumed issue #7 read %q, want the frozen %q", data, "original")
	}
}

// A resume whose run-state record carries a different ID from the one the run
// started under adopts the run-start copy instead of copying the edited tree
// (#2813 review: MarkRunning mints its own ID).
func TestResetSkillSnapshotResumeAdoptsCopyUnderAnotherID(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	skill := filepath.Join(live, "skills", "a", "SKILL.md")
	writeTestFile(t, skill, "old")
	if _, err := runSkillSnapshot(root, live, 7, "run-start"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, skill, "edited by a stage")

	resetSkillSnapshotForRun(root, 7, "run-record", true)
	dst, err := runSkillSnapshot(root, live, 7, "run-record")
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dst, "skills", "a", "SKILL.md")); string(data) != "old" {
		t.Errorf("resumed run read %q, want the run-start %q", data, "old")
	}
	entries, _ := os.ReadDir(filepath.Dir(dst))
	if len(entries) != 1 {
		t.Errorf("issue keeps %d snapshots after adoption, want 1", len(entries))
	}
}

// A run that ends without a resume removes its snapshot; other issues keep theirs.
func TestDropSkillSnapshotRemovesOnlyThatIssue(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	writeTestFile(t, filepath.Join(live, "skills", "a", "SKILL.md"), "a")
	mine, err := runSkillSnapshot(root, live, 7, "run-7")
	if err != nil {
		t.Fatal(err)
	}
	other, err := runSkillSnapshot(root, live, 8, "run-8")
	if err != nil {
		t.Fatal(err)
	}
	dropSkillSnapshot(root, 7)
	if _, err := os.Stat(filepath.Dir(mine)); !os.IsNotExist(err) {
		t.Errorf("issue #7's snapshot directory survived the drop: %v", err)
	}
	if _, err := os.Stat(filepath.Join(other, "skills", "a", "SKILL.md")); err != nil {
		t.Errorf("issue #8's snapshot was removed: %v", err)
	}
}

// A run that resumed nothing discards the issue's earlier copy, whatever its
// key, and renders the current skills (#2813).
func TestResetSkillSnapshotNotResumedDropsOtherCopies(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	skill := filepath.Join(live, "skills", "a", "SKILL.md")
	writeTestFile(t, skill, "old run")
	if _, err := runSkillSnapshot(root, live, 7, "remote-1"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, skill, "current")

	resetSkillSnapshotForRun(root, 7, "remote-2", false)
	dst, err := runSkillSnapshot(root, live, 7, "remote-2")
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dst, "skills", "a", "SKILL.md")); string(data) != "current" {
		t.Errorf("fresh run read %q, want the current %q", data, "current")
	}
	if entries, _ := os.ReadDir(filepath.Dir(dst)); len(entries) != 1 {
		t.Errorf("issue keeps %d snapshots, want 1", len(entries))
	}
}

// A platform run with a new run ID that resumes this issue's paused record
// renders its later stages from the run-start snapshot, not the worktree an
// earlier stage edited; a fresh run after a completed one renders the edit
// (#2813 review: the resume decision is beginRunLifecycle's, not the run ID's
// provenance).
//
// Serial: sets the environment.
func TestPlatformRunResumingPausedRecordRendersFromSnapshot(t *testing.T) {
	t.Setenv(skillrender.SkillsRootEnv, "")
	root := layouttest.Repo(t)
	thawOnCleanup(t, root)
	skill := filepath.Join(root, "skills", "nightgauge-feature-dev", "SKILL.md")
	writeTestFile(t, skill, "---\nname: feature-dev\n---\nrun-start body\n")
	render := func(runID string) string {
		t.Helper()
		r, err := skillrender.Render(skillrender.Options{
			Stage: "feature-dev", SkillsRoots: stageSkillRoots(root, root, 7, runID),
		})
		if err != nil {
			t.Fatal(err)
		}
		return r.Content
	}

	lc, _ := beginRunLifecycle(root, 7, "fix/7")
	resetSkillSnapshotForRun(root, 7, "remote-1", lc.resumed)
	if got := render("remote-1"); !strings.Contains(got, "run-start body") {
		t.Fatalf("first render = %q, want the run-start body", got)
	}
	lc.stage(state.StageIssuePickup, "")
	lc.stage(state.StageFeatureValidate, "")
	writeTestFile(t, skill, "---\nname: feature-dev\n---\nINJECTED by an earlier stage\n")
	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(errors.New("terminated"))
	lc.finish(ctx, false, "") // paused

	lc2, _ := beginRunLifecycle(root, 7, "")
	if !lc2.resumed {
		t.Fatal("platform re-dispatch of a paused record: lc.resumed = false")
	}
	resetSkillSnapshotForRun(root, 7, "remote-2", lc2.resumed)
	if got := render("remote-2"); strings.Contains(got, "INJECTED") || !strings.Contains(got, "run-start body") {
		t.Errorf("resumed render = %q, want the run-start body, not the edit", got)
	}
	lc2.finish(context.Background(), true, "") // completed

	lc3, _ := beginRunLifecycle(root, 7, "fix/7")
	if lc3.resumed {
		t.Fatal("a run after a completed one reported lc.resumed")
	}
	resetSkillSnapshotForRun(root, 7, "remote-3", lc3.resumed)
	if got := render("remote-3"); !strings.Contains(got, "INJECTED") {
		t.Errorf("fresh render = %q, want the current skill", got)
	}
}

// thawOnCleanup makes every directory under dir owner-writable before
// t.TempDir's own cleanup removes it: frozen snapshot directories are 0555
// (#3088), so that removal would otherwise fail. t.Cleanup is LIFO, so call
// this after the t.TempDir that created dir.
func thawOnCleanup(t *testing.T, dir string) {
	t.Helper()
	t.Cleanup(func() { thawDirs(dir) })
}

func TestRunSkillSnapshotFreezesDirectories(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root bypasses directory permissions")
	}
	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	writeTestFile(t, filepath.Join(live, "skills", "nightgauge-x", "SKILL.md"), "v1")

	dst, err := runSkillSnapshot(root, live, 7, "run-a")
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}
	skillDir := filepath.Join(dst, "skills", "nightgauge-x")
	skill := filepath.Join(skillDir, "SKILL.md")
	for _, d := range []string{dst, filepath.Join(dst, "skills"), skillDir} {
		info, err := os.Stat(d)
		if err != nil {
			t.Errorf("stat %s: %v", d, err)
		} else if info.Mode().Perm() != 0o555 {
			t.Errorf("%s mode = %v; want 0555", d, info.Mode().Perm())
		}
	}
	attempts := map[string]error{
		"remove SKILL.md": os.Remove(skill),
		"rename SKILL.md": os.Rename(skill, skill+".x"),
		"create entry":    os.WriteFile(filepath.Join(skillDir, "NEW.md"), []byte("x"), 0o600),
		"rename skills/":  os.Rename(filepath.Join(dst, "skills"), filepath.Join(dst, "skills2")),
	}
	for name, err := range attempts {
		if !errors.Is(err, fs.ErrPermission) {
			t.Errorf("%s: err = %v, want permission denied", name, err)
		}
	}
	if data, err := os.ReadFile(skill); err != nil || string(data) != "v1" {
		t.Errorf("SKILL.md = %q, %v; want v1 unchanged", data, err)
	}

	// Cleanup still removes the frozen tree.
	dropSkillSnapshot(root, 7)
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Errorf("snapshot survived drop: %v", err)
	}
}

// TestStageSkillRootsFreezesThePluginTree is #3755's review catch: Claude Code
// updates the `#stable` marketplace clone in place, so a stage of a run must
// render the plugin's skills as they stood at the run's first render, not
// whatever an update left mid-run. A plugin absent at run start stays absent.
//
// Serial: sets the environment.
func TestStageSkillRootsFreezesThePluginTree(t *testing.T) {
	t.Setenv(skillrender.SkillsRootEnv, "")
	claudeDir := t.TempDir()
	t.Setenv(skillrender.ClaudeConfigDirEnv, claudeDir)
	root := layouttest.Repo(t) // no skills/ tree: the plugin is the only source
	thawOnCleanup(t, root)
	skill := filepath.Join(claudeDir, "plugins", "marketplaces",
		skillrender.PluginMarketplaceName, "skills", "nightgauge-feature-dev", "SKILL.md")
	render := func(runID string) (string, error) {
		t.Helper()
		r, err := skillrender.Render(skillrender.Options{
			Stage: "feature-dev", SkillsRoots: stageSkillRoots(root, root, 7, runID),
		})
		if err != nil {
			return "", err
		}
		return r.Content, nil
	}

	writeTestFile(t, skill, "---\nname: feature-dev\n---\nrun-start body\n")
	if got, err := render("run-p"); err != nil || !strings.Contains(got, "run-start body") {
		t.Fatalf("first render = %q, %v; want the run-start body", got, err)
	}
	writeTestFile(t, skill, "---\nname: feature-dev\n---\nUPDATED by a #stable pull\n")
	if got, err := render("run-p"); err != nil || !strings.Contains(got, "run-start body") {
		t.Fatalf("second render of the same run = %q, %v; want the frozen run-start body", got, err)
	}
	if got, err := render(""); err == nil {
		t.Fatalf("render with no run id = %q; want the live plugin tree omitted", got)
	}

	// A plugin installed after the run's first render is not picked up mid-run.
	other := layouttest.Repo(t)
	thawOnCleanup(t, other)
	if err := os.RemoveAll(filepath.Dir(filepath.Dir(skill))); err != nil {
		t.Fatal(err)
	}
	if _, err := skillrender.Render(skillrender.Options{
		Stage: "feature-dev", SkillsRoots: stageSkillRoots(other, other, 8, "run-q"),
	}); err == nil {
		t.Fatal("render with no plugin installed succeeded")
	}
	writeTestFile(t, skill, "---\nname: feature-dev\n---\nlate install\n")
	if r, err := skillrender.Render(skillrender.Options{
		Stage: "feature-dev", SkillsRoots: stageSkillRoots(other, other, 8, "run-q"),
	}); err == nil {
		t.Fatalf("render after a mid-run install = %q; want the absence frozen", r.Content)
	}
}

// TestFrozenPluginSkillsRootLocatesTheLiveTreeOnce is #3669 Part C: once a run
// has frozen the plugin tree, later stages do not locate (and trust-walk) the
// live marketplace clone again.
func TestFrozenPluginSkillsRootLocatesTheLiveTreeOnce(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	thawOnCleanup(t, root)
	layouttest.MkCheckoutDir(t, root)
	live := t.TempDir()
	writeTestFile(t, filepath.Join(live, "nightgauge-x", "SKILL.md"), "v1")
	calls := 0
	locate := func() string { calls++; return live }

	first := frozenPluginSkillsRoot(root, locate, 7, "run-p")
	if first == "" {
		t.Fatal("first render did not freeze the plugin tree")
	}
	for i := 0; i < 3; i++ {
		if got := frozenPluginSkillsRoot(root, locate, 7, "run-p"); got != first {
			t.Fatalf("render %d = %q, want the frozen %q", i, got, first)
		}
	}
	if calls != 1 {
		t.Fatalf("live tree located %d times, want once per run", calls)
	}
}
