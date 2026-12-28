package recall

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

func removeEntry(t *testing.T, root, id string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Dir(filepath.Join(root, ".nightgauge", "knowledge", filepath.FromSlash(id)))); err != nil {
		t.Fatal(err)
	}
}

// gitAt runs git in dir with the given commit date. The author date always differs
// from it.
func gitAt(t *testing.T, dir, date string, args ...string) {
	t.Helper()
	cmd := gittest.Command(dir, args...)
	cmd.Env = append(historyEnv(cmd.Env), "GIT_AUTHOR_DATE=2001-01-01T00:00:00Z", "GIT_COMMITTER_DATE="+date)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, out)
	}
}

func initRepo(t *testing.T, dir string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return gittest.InitRepo(t, dir, "-q", "-b", "main")
}

func commitAll(t *testing.T, dir, date string) {
	t.Helper()
	gitAt(t, dir, date, "add", "-A")
	gitAt(t, dir, date, "commit", "-q", "--allow-empty", "-m", "c")
}

func tempRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// An entry that was replaced is gone from a current query, and is still the answer
// for a time before its replacement was recorded.
func TestAsOf_SupersededEntryIsReturnedForAnEarlierTime(t *testing.T) {
	t.Parallel()
	root := initRepo(t, tempRoot(t))
	writeEntry(t, root, "features/1-old/PRD.md", entryText(""))
	commitAll(t, root, "2026-01-10T00:00:00Z")
	writeEntry(t, root, "features/1-old/PRD.md", entryText("status: deprecated\nng:\n  lifecycle: superseded\n"))
	writeEntry(t, root, "features/2-new/PRD.md", entryText("ng:\n  supersedes: [features/1-old/PRD.md]\n"))
	commitAll(t, root, "2026-03-10T00:00:00Z")

	assertIDs(t, "now", filteredIndex(t, root, nil, Filter{}), "features/2-new/PRD.md")
	for at, want := range map[string][]string{
		"2026-01-09T23:59:59Z": nil,
		"2026-02-01T00:00:00Z": {"features/1-old/PRD.md"},
		"2026-03-09T23:59:59Z": {"features/1-old/PRD.md"},
		"2026-03-10T00:00:00Z": {"features/2-new/PRD.md"},
	} {
		assertIDs(t, at, filteredIndex(t, root, nil, Filter{AsOf: asOf(t, at)}), want...)
	}
}

func TestAsOf_Rules(t *testing.T) {
	t.Parallel()
	const id, other = "features/1-a/PRD.md", "features/2-b/PRD.md"
	const at = "2026-03-01T12:00:00Z"
	generated := func(stamp string) string { return "generated:\n  by: human:t\n  at: \"" + stamp + "\"\n" }
	for _, tc := range []struct {
		name, frontmatter string
		committed         string // date of the commit that adds the entry; empty leaves it untracked
		superseder        string // frontmatter of an entry that names it
		supersededOn      string // commit date of that entry; empty leaves it untracked
		restricted        bool   // that entry is restricted
		kept              bool
	}{
		{name: "committed before", committed: "2026-03-01T11:59:59Z", kept: true},
		{name: "committed at that time", committed: at, kept: true},
		{name: "committed after", committed: "2026-03-01T12:00:01Z"},
		{name: "the commit outranks an earlier generated.at", frontmatter: generated("2026-01-01T00:00:00Z"), committed: "2026-04-01T00:00:00Z"},
		{name: "the commit outranks a later generated.at", frontmatter: generated("2026-05-01T00:00:00Z"), committed: "2026-02-01T00:00:00Z", kept: true},
		{name: "generated before", frontmatter: generated("2026-02-01T00:00:00Z"), kept: true},
		{name: "generated at that time", frontmatter: generated(at), kept: true},
		{name: "generated after", frontmatter: generated("2026-04-01T00:00:00Z")},
		{name: "neither time", kept: true},
		{name: "generated.at is not a time", frontmatter: generated("last week"), kept: true},

		{name: "valid_from at that time", frontmatter: "ng:\n  valid_from: " + at + "\n", kept: true},
		{name: "valid_from later", frontmatter: "ng:\n  valid_from: 2026-03-01T12:00:01Z\n"},
		{name: "valid_to at that time", frontmatter: "ng:\n  valid_to: " + at + "\n"},
		{name: "valid_to later but passed now", frontmatter: "ng:\n  valid_to: 2026-03-01T12:00:01Z\n", kept: true},

		{name: "stored superseded", frontmatter: "status: deprecated\nng:\n  lifecycle: superseded\n", kept: true},
		{name: "stored invalidated", frontmatter: "status: deprecated\nng:\n  lifecycle: invalidated\n", kept: true},
		{name: "stored tombstoned", frontmatter: "status: deprecated\nng:\n  lifecycle: tombstoned\n"},

		{name: "replaced by a commit before", superseder: "type: prd\n", supersededOn: "2026-02-01T00:00:00Z"},
		{name: "replaced by a commit after", superseder: "type: prd\n", supersededOn: "2026-04-01T00:00:00Z", kept: true},
		{name: "replaced by one generated before", superseder: generated("2026-02-01T00:00:00Z")},
		{name: "replaced by one generated after", superseder: generated("2026-04-01T00:00:00Z"), kept: true},
		{name: "replaced by one with neither time", superseder: "type: prd\n"},
		{name: "replaced by a restricted entry", superseder: "type: prd\n", supersededOn: "2026-02-01T00:00:00Z", restricted: true, kept: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := initRepo(t, tempRoot(t))
			commitAll(t, root, "2025-01-01T00:00:00Z")
			writeEntry(t, root, id, entryText(tc.frontmatter))
			if tc.committed != "" {
				commitAll(t, root, tc.committed)
			}
			if tc.superseder != "" {
				ng := "ng:\n  supersedes: [" + id + "]\n"
				if tc.restricted {
					ng += "  classification: restricted\n"
				}
				writeEntry(t, root, other, "---\n"+tc.superseder+ng+"---\n\nzebracorn\n")
				if tc.supersededOn != "" {
					gitAt(t, root, tc.supersededOn, "add", filepath.Join(".nightgauge", "knowledge", other))
					gitAt(t, root, tc.supersededOn, "commit", "-q", "-m", "c")
				}
			}
			got := false
			for _, d := range filteredIndex(t, root, nil, Filter{AsOf: asOf(t, at)}).Docs {
				got = got || entryID(d.Path) == id
			}
			if got != tc.kept {
				t.Errorf("kept = %t, want %t", got, tc.kept)
			}
		})
	}
}

// recordedDates asks commitTimes about every entry below root and returns the
// dates by id, "-" for an entry git does not track.
func recordedDates(t *testing.T, root string) map[string]string {
	t.Helper()
	refs, _ := enumerateDocs(root)
	docs := scanRefs(root, refs)
	times, err := commitTimes(root, docs)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, d := range docs {
		got[entryID(d.Path)] = "-"
		if at, ok := times[d]; ok {
			got[entryID(d.Path)] = at.UTC().Format(time.DateOnly)
		}
	}
	return got
}

func assertDates(t *testing.T, root string, want map[string]string) {
	t.Helper()
	got := recordedDates(t, root)
	for id, date := range want {
		if got[id] != date {
			t.Errorf("%s: recorded %q, want %q", id, got[id], date)
		}
	}
}

func TestCommitTimes_History(t *testing.T) {
	root := initRepo(t, tempRoot(t))
	entry := func(name string) string { return "features/" + name + "/PRD.md" }
	write := func(name string) { writeEntry(t, root, entry(name), name+"\n") }

	write("1-edited")
	write("2-untracked")
	write("3-readded")
	write("4-merge-deleted")
	write("9-before-rename")
	commitAll(t, root, "2026-01-01T00:00:00Z")
	writeEntry(t, root, entry("1-edited"), "new text\n")
	removeEntry(t, root, entry("2-untracked"))
	removeEntry(t, root, entry("3-readded"))
	commitAll(t, root, "2026-01-02T00:00:00Z")
	write("3-readded")
	gitAt(t, root, "", "mv", ".nightgauge/knowledge/features/9-before-rename", ".nightgauge/knowledge/features/9-renamed")
	commitAll(t, root, "2026-01-03T00:00:00Z")
	// A commit without a knowledge file, which the walk must not lose.
	writeFile(t, filepath.Join(root, "code.txt"), "x\n")
	commitAll(t, root, "2026-01-04T00:00:00Z")

	gitAt(t, root, "", "checkout", "-q", "-b", "side")
	write("5-side")
	write("5-side-edited")
	commitAll(t, root, "2026-01-05T00:00:00Z")
	gitAt(t, root, "", "checkout", "-q", "main")
	write("6-main")
	commitAll(t, root, "2026-01-06T00:00:00Z")
	gitAt(t, root, "2026-01-07T00:00:00Z", "merge", "-q", "--no-ff", "--no-commit", "side")
	write("7-merge")
	writeEntry(t, root, entry("5-side-edited"), "edited by the merge\n")
	removeEntry(t, root, entry("4-merge-deleted"))
	commitAll(t, root, "2026-01-07T00:00:00Z")

	write("2-untracked")
	write("4-merge-deleted")
	write("8-new")
	want := map[string]string{
		entry("1-edited"):        "2026-01-01",
		entry("2-untracked"):     "-",
		entry("3-readded"):       "2026-01-03",
		entry("4-merge-deleted"): "-",
		entry("5-side"):          "2026-01-05",
		entry("5-side-edited"):   "2026-01-05",
		entry("9-renamed"):       "2026-01-03",
		entry("6-main"):          "2026-01-06",
		entry("7-merge"):         "2026-01-07",
		entry("8-new"):           "-",
	}
	assertDates(t, root, want)

	// The same refs, packed, a detached HEAD, and settings that change git log.
	gitAt(t, root, "", "pack-refs", "--all")
	for key, value := range map[string]string{
		"log.showRoot": "false", "log.follow": "true"} {
		gitAt(t, root, "", "config", key, value)
	}
	t.Setenv("GIT_DIR", filepath.Join(t.TempDir(), "elsewhere"))
	assertDates(t, root, want)
	gitAt(t, root, "", "checkout", "-q", "--detach")
	assertDates(t, root, want)
}

// A merge can keep a file that one branch deleted, or delete one that a branch
// added again. Only the branches that have the file say when it was added.
func TestCommitTimes_MergeOfADeletion(t *testing.T) {
	root := initRepo(t, tempRoot(t))
	keep, drop, readd := "features/1-keep/PRD.md", "features/2-drop/PRD.md", "features/3-readd/PRD.md"
	for _, id := range []string{keep, drop, readd} {
		writeEntry(t, root, id, id+"\n")
	}
	commitAll(t, root, "2026-01-01T00:00:00Z")

	gitAt(t, root, "", "checkout", "-q", "-b", "side")
	for _, id := range []string{keep, drop, readd} {
		removeEntry(t, root, id)
	}
	commitAll(t, root, "2026-01-02T00:00:00Z")
	writeEntry(t, root, drop, "again\n")
	writeEntry(t, root, readd, readd+"\n")
	writeEntry(t, root, "features/4-side/PRD.md", "side\n")
	commitAll(t, root, "2026-01-03T00:00:00Z")

	gitAt(t, root, "", "checkout", "-q", "main")
	writeEntry(t, root, keep, "edited\n")
	removeEntry(t, root, drop)
	commitAll(t, root, "2026-01-04T00:00:00Z")
	// Taking main's files and adding side's own leaves both conflicts to main.
	gitAt(t, root, "2026-01-05T00:00:00Z", "merge", "-q", "--no-commit", "-s", "ours", "side")
	gitAt(t, root, "", "checkout", "side", "--", ".nightgauge/knowledge/features/4-side")
	commitAll(t, root, "2026-01-05T00:00:00Z")

	writeEntry(t, root, drop, "untracked\n")
	want := map[string]string{
		keep: "2026-01-01", drop: "-", readd: "2026-01-01", "features/4-side/PRD.md": "2026-01-03",
	}
	assertDates(t, root, want)
	gitAt(t, root, "", "config", "log.diffMerges", "first-parent")
	assertDates(t, root, want)
}

// workspaceFixture has a main repository and three siblings: an unrelated one with
// a path the main one also has, a clone of the main one that went its own way, and
// one that is not a repository.
func workspaceFixture(t *testing.T) string {
	t.Helper()
	workspace := tempRoot(t)
	root := initRepo(t, filepath.Join(workspace, "main"))
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n"+
		"  - name: b\n    path: ../b:2\n  - name: clone\n    path: ../clone\n  - name: plain\n    path: ../plain\n")
	writeEntry(t, root, "features/1-a/PRD.md", entryText(""))
	commitAll(t, root, "2026-01-01T00:00:00Z")
	gitAt(t, workspace, "", "clone", "-q", "main", "clone")
	writeEntry(t, root, "features/2-b/PRD.md", entryText(""))
	commitAll(t, root, "2026-01-02T00:00:00Z")

	b := initRepo(t, filepath.Join(workspace, "b:2"))
	writeEntry(t, b, "features/1-a/PRD.md", entryText(""))
	commitAll(t, b, "2026-02-01T00:00:00Z")
	writeEntry(t, filepath.Join(workspace, "clone"), "features/2-b/PRD.md", entryText(""))
	writeEntry(t, filepath.Join(workspace, "plain"), "features/1-a/PRD.md", entryText(""))
	return root
}

func TestCommitTimes_SeveralRepositories(t *testing.T) {
	t.Parallel()
	root := workspaceFixture(t)
	const kb = "/.nightgauge/knowledge/features/"
	assertDates(t, root, map[string]string{
		"features/1-a/PRD.md":          "2026-01-01",
		"features/2-b/PRD.md":          "2026-01-02",
		"../b:2" + kb + "1-a/PRD.md":   "2026-02-01",
		"../clone" + kb + "1-a/PRD.md": "2026-01-01",
		"../clone" + kb + "2-b/PRD.md": "-", // committed in main only
		"../plain" + kb + "1-a/PRD.md": "-",
	})
}

func TestCommitTimes_IncompleteHistoryFails(t *testing.T) {
	t.Parallel()
	workspace := tempRoot(t)
	origin := initRepo(t, filepath.Join(workspace, "origin"))
	writeEntry(t, origin, "features/1-a/PRD.md", entryText(""))
	commitAll(t, origin, "2026-01-01T00:00:00Z")
	commitAll(t, origin, "2026-01-02T00:00:00Z")
	gitAt(t, workspace, "", "clone", "-q", "--depth=1", "file://"+filepath.ToSlash(origin), "shallow")

	reftable := initRepo(t, filepath.Join(workspace, "reftable"))
	writeEntry(t, reftable, "features/1-a/PRD.md", entryText(""))
	if err := os.Mkdir(filepath.Join(reftable, ".git", "reftable"), 0o755); err != nil {
		t.Fatal(err)
	}
	damaged := initRepo(t, filepath.Join(workspace, "damaged"))
	writeEntry(t, damaged, "features/1-a/PRD.md", entryText(""))
	writeFile(t, filepath.Join(damaged, ".git", "refs", "heads", "main"), strings.Repeat("1", 40)+"\n")

	for _, name := range []string{"shallow", "reftable", "damaged"} {
		root := filepath.Join(workspace, name)
		_, err := buildFilteredIndex(root, nil, nil, Filter{AsOf: asOf(t, "2026-01-01T12:00:00Z")}, testNow)
		if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%q", name)) || strings.Contains(err.Error(), workspace) {
			t.Errorf("%s: err = %v, want one that names the repository without its path", name, err)
		}
		// A plain query needs no history.
		assertIDs(t, name, filteredIndex(t, root, nil, Filter{}), "features/1-a/PRD.md")
	}

	unborn := initRepo(t, filepath.Join(workspace, "unborn"))
	writeEntry(t, unborn, "features/1-a/PRD.md", entryText(""))
	assertDates(t, unborn, map[string]string{"features/1-a/PRD.md": "-"})
}

func TestFilter_GitProcesses(t *testing.T) {
	root := workspaceFixture(t)
	worktree := filepath.Join(filepath.Dir(root), "worktree")
	gitAt(t, root, "", "worktree", "add", "-q", "-b", "feature", worktree)
	writeEntry(t, worktree, "features/3-c/PRD.md", entryText(""))
	commitAll(t, worktree, "2026-04-01T00:00:00Z")
	outside := tempRoot(t)
	writeEntry(t, outside, "features/1-a/PRD.md", entryText(""))

	spawns := gittest.CountSpawns(t)
	count := func(root string, f Filter) int {
		before := spawns.Count()
		filteredIndex(t, root, nil, f)
		return spawns.Count() - before
	}
	at := asOf(t, "2026-03-01T00:00:00Z")

	if n := count(root, Filter{}); n != 0 {
		t.Errorf("a plain query started git %d times", n)
	}
	if n := count(root, Filter{AsOf: at}); n != 1 {
		t.Errorf("--as-of over three repositories started git %d times, want 1", n)
	}
	if n := count(root, Filter{AsOf: at, Namespace: "nowhere"}); n != 0 {
		t.Errorf("--as-of without a candidate started git %d times", n)
	}
	if n := count(outside, Filter{AsOf: at}); n != 0 {
		t.Errorf("--as-of outside a repository started git %d times", n)
	}
	base := count(worktree, Filter{})
	if n := count(worktree, Filter{AsOf: at}); n != base+1 {
		t.Errorf("from a worktree --as-of started git %d times, a plain query %d", n, base)
	}
}

// From a linked worktree the main checkout is indexed too. Its copy of an entry
// that the worktree replaced must not come back.
func TestFilter_WorktreeAndMainCheckoutAreOneKnowledgeBase(t *testing.T) {
	t.Parallel()
	workspace := tempRoot(t)
	root := initRepo(t, filepath.Join(workspace, "main"))
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n  - name: main\n    path: ../link\n")
	if err := os.Symlink(root, filepath.Join(workspace, "link")); err != nil {
		t.Fatal(err)
	}
	writeEntry(t, root, "features/1-old/PRD.md", entryText(""))
	commitAll(t, root, "2026-01-01T00:00:00Z")
	worktree := filepath.Join(workspace, "worktree")
	gitAt(t, root, "", "worktree", "add", "-q", "-b", "feature", worktree)
	writeEntry(t, worktree, "features/2-new/PRD.md", entryText("ng:\n  supersedes: [features/1-old/PRD.md]\n"))
	commitAll(t, worktree, "2026-04-01T00:00:00Z")

	mainCopy := "../link/.nightgauge/knowledge/features/1-old/PRD.md"
	assertIDs(t, "now", filteredIndex(t, worktree, nil, Filter{}), "features/2-new/PRD.md")
	assertIDs(t, "before", filteredIndex(t, worktree, nil, Filter{AsOf: asOf(t, "2026-02-01T00:00:00Z")}),
		"features/1-old/PRD.md", mainCopy)
	assertIDs(t, "after", filteredIndex(t, worktree, nil, Filter{AsOf: asOf(t, "2026-05-01T00:00:00Z")}), "features/2-new/PRD.md")
}

// The entry that replaces another decides by its own recorded time, also when the
// query leaves that entry out.
func TestAsOf_ReplacementOutsideTheQuery(t *testing.T) {
	t.Parallel()
	root := initRepo(t, tempRoot(t))
	writeEntry(t, root, "features/1-old/PRD.md", entryText("ng:\n  scope: a\n"))
	commitAll(t, root, "2026-01-01T00:00:00Z")
	writeEntry(t, root, "product/new.md", entryText("ng:\n  scope: b\n  supersedes: [features/1-old/PRD.md]\n"))
	commitAll(t, root, "2026-03-01T00:00:00Z")
	before, after := asOf(t, "2026-02-01T00:00:00Z"), asOf(t, "2026-04-01T00:00:00Z")
	local := []string{LocationLocal}

	assertIDs(t, "namespace, before", filteredIndex(t, root, nil, Filter{AsOf: before, Namespace: "a"}), "features/1-old/PRD.md")
	assertIDs(t, "location, before", filteredIndex(t, root, local, Filter{AsOf: before}), "features/1-old/PRD.md")
	assertIDs(t, "namespace, after", filteredIndex(t, root, nil, Filter{AsOf: after, Namespace: "a"}))
	assertIDs(t, "location, after", filteredIndex(t, root, local, Filter{AsOf: after}))
}

// Two clones share the commit that added an entry, and its date is later than its
// children's. In date order it would be read before all the clones are known to
// reach it.
func TestCommitTimes_SkewedClock(t *testing.T) {
	t.Parallel()
	workspace := tempRoot(t)
	root := initRepo(t, filepath.Join(workspace, "main"))
	writeFile(t, filepath.Join(root, ".vscode", "nightgauge-workspace.yaml"), "repositories:\n  - name: clone\n    path: ../clone\n")
	writeEntry(t, root, "features/1-a/PRD.md", entryText(""))
	commitAll(t, root, "2026-06-01T00:00:00Z")
	gitAt(t, workspace, "", "clone", "-q", "main", "clone")
	commitAll(t, root, "2026-01-02T00:00:00Z")
	commitAll(t, filepath.Join(workspace, "clone"), "2026-01-01T00:00:00Z")
	commitAll(t, filepath.Join(workspace, "clone"), "2026-01-03T00:00:00Z")
	assertDates(t, root, map[string]string{
		"features/1-a/PRD.md":                                "2026-06-01",
		"../clone/.nightgauge/knowledge/features/1-a/PRD.md": "2026-06-01",
	})
}

// A workspace below the root of its repository, in a directory whose name git
// would read as a pathspec.
func TestCommitTimes_WorkspaceInASubdirectory(t *testing.T) {
	t.Parallel()
	repo := initRepo(t, tempRoot(t))
	root := filepath.Join(repo, ":(x)y")
	writeEntry(t, root, "features/1-a/PRD.md", entryText(""))
	commitAll(t, repo, "2026-01-01T00:00:00Z")
	assertDates(t, root, map[string]string{"features/1-a/PRD.md": "2026-01-01"})
}

func TestHistoryEnv(t *testing.T) {
	got := historyEnv([]string{
		"PATH=/bin", "GIT_DIR=x", "GIT_WORK_TREE=x", "GIT_COMMON_DIR=x", "GIT_INDEX_FILE=x", "GIT_OBJECT_DIRECTORY=x",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES=x", "GIT_NAMESPACE=x", "GIT_SHALLOW_FILE=x", "GIT_GRAFT_FILE=x",
		"GIT_GLOB_PATHSPECS=1", "GIT_ICASE_PATHSPECS=1", "GIT_CONFIG_GLOBAL=/c",
	})
	if want := []string{"PATH=/bin", "GIT_CONFIG_GLOBAL=/c"}; !slices.Equal(got, want) {
		t.Errorf("historyEnv = %q, want %q", got, want)
	}
}

func TestCheckoutFinder_Layouts(t *testing.T) {
	t.Parallel()
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for _, tc := range []struct {
		name  string
		files map[string]string
		top   string // of the checkout that repo/sub is in
		tip   string
		fails bool
	}{
		{name: "branch", files: map[string]string{"repo/.git/HEAD": "ref: refs/heads/x/y\n", "repo/.git/refs/heads/x/y": a}, top: "repo", tip: a},
		{name: "packed branch", files: map[string]string{"repo/.git/HEAD": "ref: refs/heads/x\n",
			"repo/.git/packed-refs": "# pack-refs with: peeled\n" + b + " refs/heads/xx\n" + a + " refs/heads/x\n^" + b + "\n"}, top: "repo", tip: a},
		{name: "loose before packed", files: map[string]string{"repo/.git/HEAD": "ref: refs/heads/x\n",
			"repo/.git/refs/heads/x": a, "repo/.git/packed-refs": b + " refs/heads/x\n"}, top: "repo", tip: a},
		{name: "detached", files: map[string]string{"repo/.git/HEAD": a + "\n"}, top: "repo", tip: a},
		{name: "symbolic branch", files: map[string]string{"repo/.git/HEAD": "ref: refs/heads/x\n",
			"repo/.git/refs/heads/x": "ref: refs/heads/y\n", "repo/.git/refs/heads/y": a}, top: "repo", tip: a},
		{name: "no commit yet", files: map[string]string{"repo/.git/HEAD": "ref: refs/heads/x\n"}, top: "repo"},
		{name: "submodule", files: map[string]string{"repo/.git": "gitdir: ../mods/r\n", "mods/r/HEAD": a}, top: "repo", tip: a},
		{name: "worktree", files: map[string]string{"repo/.git": "gitdir: ../main/.git/worktrees/w\n",
			"main/.git/worktrees/w/HEAD": "ref: refs/heads/x\n", "main/.git/worktrees/w/commondir": "../..\n",
			"main/.git/refs/heads/x": a}, top: "repo", tip: a},
		{name: "ref of one worktree", files: map[string]string{"repo/.git": "gitdir: ../main/.git/worktrees/w\n",
			"main/.git/worktrees/w/HEAD": "ref: refs/bisect/x\n", "main/.git/worktrees/w/commondir": "../..\n",
			"main/.git/worktrees/w/refs/bisect/x": a, "main/.git/refs/bisect/x": b}, top: "repo", tip: a},
		{name: ".git that is no repository", files: map[string]string{"repo/.git/info": "", ".git/HEAD": a}, top: ".", tip: a},

		{name: ".git file without a directory", files: map[string]string{"repo/.git": "hello\n"}, fails: true},
		{name: "HEAD is an option", files: map[string]string{"repo/.git/HEAD": "--output=x\n"}, fails: true},
		{name: "ref outside refs", files: map[string]string{"repo/.git/HEAD": "ref: x\n", "repo/.git/x": a}, fails: true},
		{name: "ref that climbs", files: map[string]string{"repo/.git/HEAD": "ref: refs/../../x\n", "repo/x": a}, fails: true},
		{name: "ref loop", files: map[string]string{"repo/.git/HEAD": "ref: refs/heads/x\n", "repo/.git/refs/heads/x": "ref: refs/heads/x\n"}, fails: true},
	} {
		root := tempRoot(t)
		for path, content := range tc.files {
			writeFile(t, filepath.Join(root, filepath.FromSlash(path)), content)
		}
		got, err := checkoutFinder{}.find(filepath.Join(root, "repo", "sub"))
		if tc.fails {
			if err == nil || strings.Contains(err.Error(), root) {
				t.Errorf("%s: checkout %+v, err %v; want an error without the path", tc.name, got, err)
			}
			continue
		}
		if err != nil || got == nil || got.top != filepath.Join(root, tc.top) || got.tip != tc.tip {
			t.Errorf("%s: checkout %+v, err %v; want %s at %q", tc.name, got, err, tc.top, tc.tip)
		}
	}
}
