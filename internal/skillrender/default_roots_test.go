package skillrender

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// fakeBundle builds the extension's packaging layout — <bundle>/dist/bin/nightgauge
// beside <bundle>/dist/skills/ — and returns the executable path.
func fakeBundle(t *testing.T, withSkills bool) string {
	t.Helper()
	root := t.TempDir()
	binDir := filepath.Join(root, "dist", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(binDir, "nightgauge")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if withSkills {
		if err := os.MkdirAll(filepath.Join(root, "dist", "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return exe
}

// TestDefaultRootsListsTheBundleTree is the regression for #874.
//
// The Go-direct path (`queue run`, the autonomous scheduler) had exactly one
// root, `{workspaceRoot}/skills`, which exists in this repository and nowhere
// else. Every stage in every user's repo failed to render its SKILL.md while
// the file sat in the bundle one directory above the running binary.
func TestDefaultRootsListsTheBundleTree(t *testing.T) {
	exe := fakeBundle(t, true)
	bundleSkills := filepath.Join(filepath.Dir(filepath.Dir(exe)), "skills")

	roots := defaultRoots("/repo", exe, "", "")

	if len(roots) != 2 {
		t.Fatalf("roots = %v, want the bundle tree and the workspace tree", roots)
	}
	// EvalSymlinks: macOS /var/folders temp dirs resolve through /private.
	wantBundle, err := filepath.EvalSymlinks(bundleSkills)
	if err != nil {
		wantBundle = bundleSkills
	}
	if roots[0] != wantBundle {
		t.Errorf("roots[0] = %q, want the bundle tree %q", roots[0], wantBundle)
	}
	if roots[1] != filepath.Join("/repo", "skills") {
		t.Errorf("roots[1] = %q, want the workspace tree last", roots[1])
	}
}

// TestDefaultRootsOmitsAMissingBundleTree answers DefaultRoots's own objection:
// a root that cannot match must never be returned, so a plain `go build` binary
// with no bundle beside it keeps exactly one root.
func TestDefaultRootsOmitsAMissingBundleTree(t *testing.T) {
	exe := fakeBundle(t, false)

	roots := defaultRoots("/repo", exe, "", "")

	if len(roots) != 1 {
		t.Fatalf("roots = %v, want only the workspace tree when no bundle exists", roots)
	}
}

// TestDefaultRootsSurvivesAnUnknownExecutable pins the degenerate arm:
// os.Executable can fail, and a render must still search the workspace.
func TestDefaultRootsSurvivesAnUnknownExecutable(t *testing.T) {
	roots := defaultRoots("/repo", "", "", "")

	if len(roots) != 1 || roots[0] != filepath.Join("/repo", "skills") {
		t.Fatalf("roots = %v, want just the workspace tree", roots)
	}
}

// rootOrderVector is one case of skill-root-order.json, which the extension's
// host facts reach through `nightgauge skill roots`. Want lists the tokens
// override, bundle, workspace and plugin.
type rootOrderVector struct {
	Name        string   `json:"name"`
	Mode        string   `json:"mode"`
	Override    bool     `json:"override"`
	Bundle      bool     `json:"bundle"`
	Plugin      bool     `json:"plugin"`
	NoWorkspace bool     `json:"no_workspace"`
	Want        []string `json:"want"`
}

const rootOrderVectorFile = "skill-root-order.json"

func rootOrderVectors(t *testing.T) []rootOrderVector {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", rootOrderVectorFile))
	if err != nil {
		t.Fatal(err)
	}
	var vectors []rootOrderVector
	if err := json.Unmarshal(raw, &vectors); err != nil {
		t.Fatalf("parse %s: %v", rootOrderVectorFile, err)
	}
	return vectors
}

// TestResolveRootsMatchesTheVectors pins #2718's order for every host: override,
// bundle, workspace, with the bundle and workspace swapped for a development
// host, and the Claude Code plugin tree last in both (#3755).
func TestResolveRootsMatchesTheVectors(t *testing.T) {
	const override, bundle = "/operator/skills", "/ext/dist/skills"
	const plugin = "/home/u/.claude/plugins/marketplaces/nightgauge-plugins/skills"
	tokens := map[string]string{
		"override":  override,
		"bundle":    bundle,
		"workspace": filepath.Join("/repo", "skills"),
		"plugin":    plugin,
	}
	modes := map[string]int{}
	for _, v := range rootOrderVectors(t) {
		modes[v.Mode]++
		t.Run(v.Name, func(t *testing.T) {
			in := RootInputs{Workspace: "/repo", WorkspaceFirst: v.Mode == "development"}
			if v.NoWorkspace {
				in.Workspace = ""
			}
			if v.Override {
				in.Override = override
			}
			if v.Bundle {
				in.Bundle = bundle
			}
			if v.Plugin {
				in.Plugin = plugin
			}
			want := make([]string, 0, len(v.Want))
			for _, token := range v.Want {
				want = append(want, tokens[token])
			}
			if got := ResolveRoots(in); !slices.Equal(got, want) {
				t.Errorf("roots = %v, want %v", got, want)
			}
		})
	}
	for _, mode := range []string{"production", "development"} {
		if modes[mode] == 0 {
			t.Errorf("%s has no %s vectors", rootOrderVectorFile, mode)
		}
	}
}

// TestSkillRunnerLeavesRootOrderToTheBinary is what stops the second resolver
// coming back. #874 passed Go's root tests throughout its life because the two
// hosts resolved independently, so the extension may gather facts but not order
// them, and may not read the override the binary already reads.
func TestSkillRunnerLeavesRootOrderToTheBinary(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(
		"..", "..", "packages", "nightgauge", "src", "utils", "skillRunner.ts"))
	if err != nil {
		t.Fatalf("read skillRunner.ts: %v", err)
	}
	src := string(raw)
	if strings.Contains(src, "env."+SkillsRootEnv) {
		t.Errorf("skillRunner.ts reads %s; the binary owns the override", SkillsRootEnv)
	}
	_, rest, found := strings.Cut(src, "export function resolveSkillRoots(")
	if !found {
		t.Fatal("skillRunner.ts no longer defines resolveSkillRoots")
	}
	body, _, found := strings.Cut(rest, "\n}\n")
	if !found {
		t.Fatal("cannot find the end of resolveSkillRoots")
	}
	if strings.Contains(body, "roots.push") {
		t.Error("resolveSkillRoots orders roots itself; ResolveRoots owns the order")
	}
	if !strings.Contains(body, `"roots"`) {
		t.Error("resolveSkillRoots does not ask `nightgauge skill roots`")
	}
}

// TestLocateFallsBackToTheWorkspace: the order changed in #2718, the root list
// did not. A skill the bundle does not ship still resolves from the workspace,
// and one both hold resolves from the bundle.
func TestLocateFallsBackToTheWorkspace(t *testing.T) {
	exe := fakeBundle(t, true)
	bundle := filepath.Join(filepath.Dir(filepath.Dir(exe)), "skills")
	workspace := t.TempDir()
	write := func(root, stage string) string {
		dir := filepath.Join(root, StageSkillDirs[stage])
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		p := filepath.Join(dir, "SKILL.md")
		if err := os.WriteFile(p, []byte("# skill\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	onlyWorkspace := write(filepath.Join(workspace, "skills"), "issue-pickup")
	write(filepath.Join(workspace, "skills"), "feature-dev")
	bundled := write(bundle, "feature-dev")
	roots := defaultRoots(workspace, exe, "", "")

	got, err := Locate("issue-pickup", roots)
	if err != nil {
		t.Fatalf("Locate a workspace-only skill: %v", err)
	}
	if got != onlyWorkspace {
		t.Errorf("workspace-only skill = %q, want %q", got, onlyWorkspace)
	}
	got, err = Locate("feature-dev", roots)
	if err != nil {
		t.Fatalf("Locate a bundled skill: %v", err)
	}
	// EvalSymlinks: DefaultRoots resolves the bundle, and macOS temp dirs are links.
	want, err := filepath.EvalSymlinks(bundled)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("skill in both trees = %q, want the bundle's %q", got, want)
	}
}

// TestDefaultRootsKeepsAMissingOverride: an explicit override is listed even
// when it does not exist, so a typo shows in the not-found error.
func TestDefaultRootsKeepsAMissingOverride(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nope")
	roots := defaultRoots("/repo", "", "  "+missing+" ", "")
	if len(roots) != 2 || roots[0] != missing {
		t.Fatalf("roots = %v, want %q and the workspace tree", roots, missing)
	}
	if got := defaultRoots("/repo", "", "   ", ""); len(got) != 1 {
		t.Fatalf("blank override: roots = %v, want only the workspace tree", got)
	}
}

// TestDefaultRootsReadsTheEnvOverride proves the exported entry point reads
// NIGHTGAUGE_SKILLS_ROOT and that Locate resolves a stage through it — the
// exact failure #2220 reported from a repository without skills/.
func TestDefaultRootsReadsTheEnvOverride(t *testing.T) {
	override := t.TempDir()
	skillDir := filepath.Join(override, StageSkillDirs["issue-pickup"])
	if err := os.MkdirAll(skillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte("# pickup\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv(SkillsRootEnv, override)

	workspace := t.TempDir() // a repository with no skills/ tree
	roots := DefaultRoots(workspace)
	if len(roots) < 2 || roots[0] != override {
		t.Fatalf("DefaultRoots = %v, want %q first", roots, override)
	}
	path, err := Locate("issue-pickup", roots)
	if err != nil {
		t.Fatalf("Locate through %s: %v", SkillsRootEnv, err)
	}
	if !strings.HasPrefix(path, override) && !strings.Contains(path, filepath.Base(override)) {
		t.Errorf("path = %q, want it under the override %q", path, override)
	}
}

// writeMarketplaceTree lays out the Claude Code `#stable` marketplace clone
// under claudeDir — plugins/marketplaces/nightgauge-plugins/skills/
// nightgauge-<stage>/SKILL.md for every stage — and returns its skills dir.
func writeMarketplaceTree(t *testing.T, claudeDir string) string {
	t.Helper()
	skills := filepath.Join(claudeDir, "plugins", "marketplaces", PluginMarketplaceName, "skills")
	for _, dir := range StageSkillDirs {
		if err := os.MkdirAll(filepath.Join(skills, dir), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(skills, dir, "SKILL.md"), []byte("# s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return skills
}

// TestDefaultRootsFindsTheClaudeMarketplaceTree is #3755: a terminal install
// with only the Claude Code plugin — no bundle beside the binary, no override,
// no skills/ in the repository — must resolve every stage from the plugin's
// marketplace clone.
func TestDefaultRootsFindsTheClaudeMarketplaceTree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv(SkillsRootEnv, "")
	workspace := t.TempDir() // a repository with no skills/ tree

	for stage := range StageSkillDirs {
		if _, err := Locate(stage, DefaultRoots(workspace)); err == nil {
			t.Fatalf("stage %q resolved before the plugin was installed; the test cannot go red", stage)
		}
	}

	skills := writeMarketplaceTree(t, filepath.Join(home, ".claude"))
	want, err := filepath.EvalSymlinks(skills)
	if err != nil {
		t.Fatal(err)
	}
	roots := DefaultRoots(workspace)
	if roots[len(roots)-1] != want {
		t.Fatalf("DefaultRoots = %v, want the marketplace tree %q last", roots, want)
	}
	for stage, dir := range StageSkillDirs {
		got, err := Locate(stage, roots)
		if err != nil {
			t.Errorf("Locate(%q): %v", stage, err)
			continue
		}
		if got != filepath.Join(want, dir, "SKILL.md") {
			t.Errorf("Locate(%q) = %q, want it from the marketplace tree", stage, got)
		}
	}
}

// TestPluginSkillsRootFollowsClaudeConfigDir: Claude Code puts its plugins
// under $CLAUDE_CONFIG_DIR when set, so ~/.claude is not consulted then, and a
// missing tree is never listed.
func TestPluginSkillsRootFollowsClaudeConfigDir(t *testing.T) {
	home, configDir := t.TempDir(), t.TempDir()
	homeWant, err := filepath.EvalSymlinks(writeMarketplaceTree(t, filepath.Join(home, ".claude")))
	if err != nil {
		t.Fatal(err)
	}
	fromConfig := writeMarketplaceTree(t, configDir)
	want, err := filepath.EvalSymlinks(fromConfig)
	if err != nil {
		t.Fatal(err)
	}
	if got := pluginRootOnly(t, configDir, home); got != want {
		t.Errorf("pluginSkillsRoot with CLAUDE_CONFIG_DIR = %q, want %q", got, want)
	}
	if got := pluginRootOnly(t, "", t.TempDir()); got != "" {
		t.Errorf("pluginSkillsRoot with no marketplace tree = %q, want \"\"", got)
	}
	if got := pluginRootOnly(t, t.TempDir(), home); got != "" {
		t.Errorf("CLAUDE_CONFIG_DIR without a tree fell back to ~/.claude: %q", got)
	}
	if got := pluginRootOnly(t, "  ", home); got != homeWant {
		t.Errorf("whitespace CLAUDE_CONFIG_DIR = %q, want the ~/.claude tree %q", got, homeWant)
	}
	fileHome := t.TempDir()
	notDir := filepath.Join(append([]string{fileHome, ".claude"}, pluginSkillsSubpath...)...)
	if err := os.MkdirAll(filepath.Dir(notDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(notDir, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := pluginRootOnly(t, "", fileHome); got != "" {
		t.Errorf("a regular file at the skills path = %q, want \"\"", got)
	}
	if got := pluginRootOnly(t, "", ""); got != "" {
		t.Errorf("pluginSkillsRoot with no home = %q, want \"\"", got)
	}
}

// pluginRootOnly is pluginSkillsRoot's root; it fails the test on a refusal.
func pluginRootOnly(t *testing.T, claudeConfigDir, home string) string {
	t.Helper()
	root, err := pluginSkillsRoot(claudeConfigDir, home)
	if err != nil {
		t.Fatalf("pluginSkillsRoot(%q, %q) refused: %v", claudeConfigDir, home, err)
	}
	return root
}

// wantPluginRefusal asserts pluginSkillsRoot(claudeDir, "") refused with kind
// and judged path.
func wantPluginRefusal(t *testing.T, claudeDir string, kind BundleRefusalKind, path string) *BundleRefusal {
	t.Helper()
	root, err := pluginSkillsRoot(claudeDir, "")
	if root != "" {
		t.Fatalf("pluginSkillsRoot = %q, want a refusal", root)
	}
	var refusal *BundleRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("pluginSkillsRoot error = %v, want *BundleRefusal", err)
	}
	if refusal.Kind != kind {
		t.Fatalf("refusal kind = %q (%v), want %q", refusal.Kind, refusal, kind)
	}
	if path != "" && refusal.Path != path {
		t.Fatalf("refusal path = %q, want %q", refusal.Path, path)
	}
	if refusal.Reason == "" || !strings.Contains(refusal.Error(), refusal.Path) {
		t.Fatalf("refusal %v lacks a reason or path", refusal)
	}
	return refusal
}

// marketplaceSkillsPath is the marketplace skills path under claudeDir.
func marketplaceSkillsPath(claudeDir string) string {
	return filepath.Join(append([]string{claudeDir}, pluginSkillsSubpath...)...)
}

// TestPluginSkillsRootRefusesAnUntrustedTree is #4008: the plugin marketplace
// tree renders into prompts, so it passes the bundle trust rule and a refusal
// names the rule and the path it judged. #4089: that includes the ancestor
// rule, so the marketplace tree is trust-judged, not exempt.
func TestPluginSkillsRootRefusesAnUntrustedTree(t *testing.T) {
	for _, mode := range []os.FileMode{0o775, 0o757, 0o777} {
		t.Run("writable tree "+mode.String(), func(t *testing.T) {
			claudeDir := privateDir(t)
			tree := writeMarketplaceTree(t, claudeDir)
			chmodRestore(t, tree, mode)
			wantPluginRefusal(t, claudeDir, BundleRefusedWritable, realPath(t, tree))
		})
	}
	t.Run("untrusted owner", func(t *testing.T) {
		claudeDir := privateDir(t)
		tree := realPath(t, writeMarketplaceTree(t, claudeDir))
		orig := bundleOwnerTrustedFn
		bundleOwnerTrustedFn = func(info fs.FileInfo) bool { return info.Name() != filepath.Base(tree) || !info.IsDir() }
		t.Cleanup(func() { bundleOwnerTrustedFn = orig })
		wantPluginRefusal(t, claudeDir, BundleRefusedOwner, tree)
	})
	for _, tc := range []struct {
		mode os.FileMode
		want bool
	}{{0o755, true}, {0o777, false}} {
		t.Run("symlinked tree target "+tc.mode.String(), func(t *testing.T) {
			claudeDir := privateDir(t)
			target := writeMarketplaceTree(t, privateDir(t))
			chmodRestore(t, target, tc.mode)
			link := marketplaceSkillsPath(claudeDir)
			if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			if tc.want {
				if got := pluginRootOnly(t, claudeDir, ""); got != realPath(t, target) {
					t.Fatalf("pluginSkillsRoot = %q, want the resolved target %q", got, realPath(t, target))
				}
				return
			}
			wantPluginRefusal(t, claudeDir, BundleRefusedWritable, realPath(t, target))
		})
	}
	t.Run("link with an untrusted owner", func(t *testing.T) {
		claudeDir := privateDir(t)
		target := writeMarketplaceTree(t, privateDir(t))
		link := marketplaceSkillsPath(claudeDir)
		if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		orig := bundleOwnerTrustedFn
		bundleOwnerTrustedFn = func(info fs.FileInfo) bool { return info.Mode()&fs.ModeSymlink == 0 }
		t.Cleanup(func() { bundleOwnerTrustedFn = orig })
		wantPluginRefusal(t, claudeDir, BundleRefusedSymlink,
			filepath.Join(realPath(t, filepath.Dir(link)), skillsDirName))
	})
	t.Run("writable container", func(t *testing.T) {
		claudeDir := privateDir(t)
		tree := writeMarketplaceTree(t, claudeDir)
		chmodRestore(t, filepath.Dir(tree), 0o777)
		wantPluginRefusal(t, claudeDir, BundleRefusedContainer, realPath(t, filepath.Dir(tree)))
	})
	t.Run("writable ancestor", func(t *testing.T) {
		claudeDir := privateDir(t)
		writeMarketplaceTree(t, claudeDir)
		chmodRestore(t, claudeDir, 0o777)
		wantPluginRefusal(t, claudeDir, BundleRefusedAncestor, realPath(t, claudeDir))
	})
	t.Run("sticky ancestor accepted", func(t *testing.T) {
		claudeDir := privateDir(t)
		tree := writeMarketplaceTree(t, claudeDir)
		chmodRestore(t, claudeDir, 0o777|os.ModeSticky)
		if got := pluginRootOnly(t, claudeDir, ""); got != realPath(t, tree) {
			t.Fatalf("pluginSkillsRoot = %q, want %q under a sticky ancestor", got, realPath(t, tree))
		}
	})
	t.Run("group-writable nested SKILL.md", func(t *testing.T) {
		claudeDir := privateDir(t)
		tree := writeMarketplaceTree(t, claudeDir)
		skill := filepath.Join(tree, StageSkillDirs["issue-pickup"], "SKILL.md")
		if err := os.Chmod(skill, 0o664); err != nil {
			t.Fatal(err)
		}
		wantPluginRefusal(t, claudeDir, BundleRefusedNested, realPath(t, skill))
	})
}

// TestDefaultRootsOmitsARefusedPluginTree is #4008: a refused marketplace tree
// is not searched, so a stage nothing else holds does not resolve from it.
func TestDefaultRootsOmitsARefusedPluginTree(t *testing.T) {
	home := privateDir(t)
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv(SkillsRootEnv, "")
	tree := writeMarketplaceTree(t, filepath.Join(home, ".claude"))
	chmodRestore(t, tree, 0o777)

	roots := DefaultRoots(t.TempDir())
	for _, root := range roots {
		if root == tree || root == realPath(t, tree) {
			t.Fatalf("roots = %v, want the refused marketplace tree omitted", roots)
		}
	}
	if _, err := Locate("issue-pickup", roots); err == nil {
		t.Fatalf("Locate resolved issue-pickup from %v; want not found", roots)
	}
}

// TestLocateErrorNamesRootsAndFixes pins the not-found text: every searched
// root, and the runnable remedies (plugin install commands, an export of
// NIGHTGAUGE_SKILLS_ROOT, the bundle layout) — #3755.
func TestLocateErrorNamesRootsAndFixes(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	_, err := Locate("issue-pickup", []string{a, b})
	if err == nil {
		t.Fatal("Locate succeeded over empty roots")
	}
	msg := err.Error()
	for _, want := range []string{
		`SKILL.md not found for stage "issue-pickup"`,
		"searched roots " + a + ", " + b,
		"<prefix>/bin/nightgauge beside <prefix>/skills/",
		"export " + SkillsRootEnv + "=<dir>",
		"nightgauge-issue-pickup/SKILL.md",
		"claude plugin marketplace add https://github.com/nightgauge/nightgauge.git#stable",
		"claude plugin install nightgauge@nightgauge-plugins",
		"plugins/marketplaces/nightgauge-plugins/skills",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
}

// fakeFlatBundle builds the release-archive layout — <dir>/nightgauge beside
// <dir>/skills/ — and returns the executable path (#3774).
func fakeFlatBundle(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "nightgauge")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

func realPath(t *testing.T, p string) string {
	t.Helper()
	// EvalSymlinks: macOS /var/folders temp dirs resolve through /private.
	r, err := filepath.EvalSymlinks(p)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

// TestBundleSkillsRootFindsTheFlatArchiveTree is the regression for #3774: a
// flat hand install puts skills/ beside the binary, not one directory above
// it. Release archives no longer ship skills/ (#3798).
func TestBundleSkillsRootFindsTheFlatArchiveTree(t *testing.T) {
	exe := fakeFlatBundle(t)
	want := realPath(t, filepath.Join(filepath.Dir(exe), "skills"))

	roots := defaultRoots("/repo", exe, "", "")

	if len(roots) != 2 || roots[0] != want {
		t.Fatalf("roots = %v, want the archive's sibling tree %q first", roots, want)
	}
}

// TestBundleSkillsRootPrefersTheSiblingTree pins the order when both layouts
// exist: the tree beside the binary is the one it shipped with.
func TestBundleSkillsRootPrefersTheSiblingTree(t *testing.T) {
	exe := fakeBundle(t, true)
	sibling := filepath.Join(filepath.Dir(exe), "skills")
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}

	if got, want := bundleRootOnly(exe), realPath(t, sibling); got != want {
		t.Fatalf("bundleSkillsRoot = %q, want the sibling tree %q", got, want)
	}
}

// TestBundleSkillsRootFollowsASymlinkToTheArchive covers a PATH symlink in
// another directory pointing at a flat install's binary.
func TestBundleSkillsRootFollowsASymlinkToTheArchive(t *testing.T) {
	exe := fakeFlatBundle(t)
	link := filepath.Join(t.TempDir(), "nightgauge")
	if err := os.Symlink(exe, link); err != nil {
		t.Fatal(err)
	}

	want := realPath(t, filepath.Join(filepath.Dir(exe), "skills"))
	if got := bundleRootOnly(link); got != want {
		t.Fatalf("bundleSkillsRoot(link) = %q, want the archive tree %q", got, want)
	}
}

// TestBundleSkillsRootSkipsASiblingFile: a regular file named skills beside
// the binary is not a tree, so the prefixed layout still resolves.
func TestBundleSkillsRootSkipsASiblingFile(t *testing.T) {
	exe := fakeBundle(t, true)
	if err := os.WriteFile(filepath.Join(filepath.Dir(exe), "skills"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	want := realPath(t, filepath.Join(filepath.Dir(filepath.Dir(exe)), "skills"))
	if got := bundleRootOnly(exe); got != want {
		t.Fatalf("bundleSkillsRoot = %q, want the prefixed tree %q", got, want)
	}
}

// TestBundleSkillsRootRefusesAWritableTree is the #3774 trust check: a tree
// beside the binary that group or other users can write is not used, and the
// refusal does not fall through to the prefixed layout.
func TestBundleSkillsRootRefusesAWritableTree(t *testing.T) {
	for _, mode := range []os.FileMode{0o777, 0o775, 0o757} {
		t.Run(mode.String(), func(t *testing.T) {
			exe := fakeBundle(t, true) // prefixed <prefix>/skills exists, 0o755
			sibling := filepath.Join(filepath.Dir(exe), "skills")
			if err := os.MkdirAll(sibling, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(sibling, mode); err != nil {
				t.Fatal(err)
			}

			if got := bundleRootOnly(exe); got != "" {
				t.Fatalf("bundleSkillsRoot = %q, want \"\" for a %v tree", got, mode)
			}
			if roots := defaultRoots("/repo", exe, "", ""); len(roots) != 1 || roots[0] != "/repo/skills" {
				t.Fatalf("roots = %v, want only the workspace once the bundle is refused", roots)
			}
		})
	}
}

// TestBundleSkillsRootAcceptsAPrivateTree: 0o755 and 0o700 trees owned by the
// current user are the release-archive shape and stay accepted.
func TestBundleSkillsRootAcceptsAPrivateTree(t *testing.T) {
	for _, mode := range []os.FileMode{0o755, 0o700} {
		t.Run(mode.String(), func(t *testing.T) {
			exe := fakeFlatBundle(t)
			tree := filepath.Join(filepath.Dir(exe), "skills")
			if err := os.Chmod(tree, mode); err != nil {
				t.Fatal(err)
			}
			if got, want := bundleRootOnly(exe), realPath(t, tree); got != want {
				t.Fatalf("bundleSkillsRoot = %q, want %q", got, want)
			}
		})
	}
}

// TestBundleSkillsRootJudgesASymlinkedTreeByItsTarget: a skills symlink is
// trusted or refused on the mode of the directory it points at.
func TestBundleSkillsRootJudgesASymlinkedTreeByItsTarget(t *testing.T) {
	for _, tc := range []struct {
		mode os.FileMode
		want bool
	}{{0o755, true}, {0o777, false}} {
		t.Run(tc.mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, "nightgauge")
			if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "real-skills")
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, tc.mode); err != nil {
				t.Fatal(err)
			}
			link := filepath.Join(dir, "skills")
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}

			got := bundleRootOnly(exe)
			if tc.want && got != realPath(t, target) {
				t.Fatalf("bundleSkillsRoot = %q, want the judged target %q", got, realPath(t, target))
			}
			if !tc.want && got != "" {
				t.Fatalf("bundleSkillsRoot = %q, want \"\" for a %v target", got, tc.mode)
			}
		})
	}
}

// TestBundleSkillsRootRefusesASymlinkInAWritableDir is the #3793 regression:
// a skills link in a directory other users can write could be retargeted
// after it is judged, so it is refused even when its target is private.
func TestBundleSkillsRootRefusesASymlinkInAWritableDir(t *testing.T) {
	for _, mode := range []os.FileMode{0o777, 0o775, 0o757} {
		t.Run(mode.String(), func(t *testing.T) {
			dir := t.TempDir()
			exe := filepath.Join(dir, "nightgauge")
			if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(t.TempDir(), "real-skills")
			if err := os.Mkdir(target, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, filepath.Join(dir, "skills")); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dir, mode); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })

			if got := bundleRootOnly(exe); got != "" {
				t.Fatalf("bundleSkillsRoot = %q, want \"\" for a link in a %v dir", got, mode)
			}
			if roots := defaultRoots("/repo", exe, "", ""); len(roots) != 1 || roots[0] != "/repo/skills" {
				t.Fatalf("roots = %v, want only the workspace once the link is refused", roots)
			}
		})
	}
}

// TestBundleSkillsRootAcceptsASymlinkInAPrivateDir pins the install shape: a
// skills link in a 0o755 directory resolves to its private target (#3793).
func TestBundleSkillsRootAcceptsASymlinkInAPrivateDir(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "nightgauge")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "real-skills")
	if err := os.Mkdir(target, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(dir, "skills")); err != nil {
		t.Fatal(err)
	}

	if got, want := bundleRootOnly(exe), realPath(t, target); got != want {
		t.Fatalf("bundleSkillsRoot = %q, want %q", got, want)
	}
}

// bundleRootOnly is bundleSkillsRoot's root, for tests that assert only it.
func bundleRootOnly(exe string) string {
	root, _ := bundleSkillsRoot(exe)
	return root
}

// wantRefusal asserts bundleSkillsRoot(exe) refused with kind and judged path.
func wantRefusal(t *testing.T, exe string, kind BundleRefusalKind, path string) *BundleRefusal {
	t.Helper()
	root, err := bundleSkillsRoot(exe)
	if root != "" {
		t.Fatalf("bundleSkillsRoot = %q, want a refusal", root)
	}
	var refusal *BundleRefusal
	if !errors.As(err, &refusal) {
		t.Fatalf("bundleSkillsRoot error = %v, want *BundleRefusal", err)
	}
	if refusal.Kind != kind {
		t.Fatalf("refusal kind = %q (%v), want %q", refusal.Kind, refusal, kind)
	}
	if path != "" && refusal.Path != path {
		t.Fatalf("refusal path = %q, want %q", refusal.Path, path)
	}
	if refusal.Reason == "" || !strings.Contains(refusal.Error(), refusal.Path) {
		t.Fatalf("refusal %v lacks a reason or path", refusal)
	}
	return refusal
}

// privateDir is a 0o755 temp directory.
func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// writeExe writes a fake binary into dir and returns its path.
func writeExe(t *testing.T, dir string) string {
	t.Helper()
	exe := filepath.Join(dir, "nightgauge")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return exe
}

// chmodRestore sets mode on path and restores 0o755 at cleanup.
func chmodRestore(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

// TestBundleSkillsRootNamesTheRefusal is #3790: each trust rule returns a
// *BundleRefusal naming the rule and the path it judged.
func TestBundleSkillsRootNamesTheRefusal(t *testing.T) {
	t.Run("no bundle", func(t *testing.T) {
		root, err := bundleSkillsRoot(writeExe(t, privateDir(t)))
		if root != "" || err != nil {
			t.Fatalf("bundleSkillsRoot = %q, %v; want \"\", nil", root, err)
		}
	})
	t.Run("writable tree", func(t *testing.T) {
		exe := fakeFlatBundle(t)
		tree := filepath.Join(filepath.Dir(exe), "skills")
		chmodRestore(t, tree, 0o775)
		r := wantRefusal(t, exe, BundleRefusedWritable, realPath(t, tree))
		if !strings.Contains(r.Reason, "group-writable") {
			t.Fatalf("reason = %q, want group-writable", r.Reason)
		}
	})
	t.Run("untrusted owner", func(t *testing.T) {
		exe := fakeFlatBundle(t)
		tree := realPath(t, filepath.Join(filepath.Dir(exe), "skills"))
		orig := bundleOwnerTrustedFn
		bundleOwnerTrustedFn = func(info fs.FileInfo) bool { return info.Name() != filepath.Base(tree) || !info.IsDir() }
		t.Cleanup(func() { bundleOwnerTrustedFn = orig })
		wantRefusal(t, exe, BundleRefusedOwner, tree)
	})
	t.Run("plain tree in a writable dir", func(t *testing.T) {
		dir := privateDir(t)
		exe := writeExe(t, dir)
		if err := os.Mkdir(filepath.Join(dir, "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		chmodRestore(t, dir, 0o777)
		wantRefusal(t, exe, BundleRefusedContainer, realPath(t, dir))
	})
	t.Run("link with an untrusted owner", func(t *testing.T) {
		dir := privateDir(t)
		exe := writeExe(t, dir)
		target := filepath.Join(privateDir(t), "real-skills")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "skills")); err != nil {
			t.Fatal(err)
		}
		orig := bundleOwnerTrustedFn
		bundleOwnerTrustedFn = func(info fs.FileInfo) bool { return info.Mode()&fs.ModeSymlink == 0 }
		t.Cleanup(func() { bundleOwnerTrustedFn = orig })
		wantRefusal(t, exe, BundleRefusedSymlink, filepath.Join(realPath(t, dir), "skills"))
	})
	t.Run("intermediate hop in a writable dir", func(t *testing.T) {
		dir := privateDir(t)
		exe := writeExe(t, dir)
		a, b := privateDir(t), privateDir(t)
		target := filepath.Join(b, "real")
		if err := os.Mkdir(target, 0o755); err != nil {
			t.Fatal(err)
		}
		hop := filepath.Join(a, "hop")
		if err := os.Symlink(target, hop); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(hop, filepath.Join(dir, "skills")); err != nil {
			t.Fatal(err)
		}
		chmodRestore(t, a, 0o777)
		wantRefusal(t, exe, BundleRefusedContainer, realPath(t, a))
	})
	t.Run("writable ancestor", func(t *testing.T) {
		anc := privateDir(t)
		dir := filepath.Join(anc, "prefix")
		if err := os.MkdirAll(filepath.Join(dir, "skills"), 0o755); err != nil {
			t.Fatal(err)
		}
		exe := writeExe(t, dir)
		chmodRestore(t, anc, 0o777)
		wantRefusal(t, exe, BundleRefusedAncestor, realPath(t, anc))
	})
	t.Run("sticky ancestor accepted", func(t *testing.T) {
		anc := privateDir(t)
		dir := filepath.Join(anc, "prefix")
		tree := filepath.Join(dir, "skills")
		if err := os.MkdirAll(tree, 0o755); err != nil {
			t.Fatal(err)
		}
		exe := writeExe(t, dir)
		chmodRestore(t, anc, 0o777|os.ModeSticky)
		root, err := bundleSkillsRoot(exe)
		if err != nil || root != realPath(t, tree) {
			t.Fatalf("bundleSkillsRoot = %q, %v; want %q under a sticky ancestor", root, err, realPath(t, tree))
		}
	})
	t.Run("nested writable dir", func(t *testing.T) {
		exe := fakeFlatBundle(t)
		inc := filepath.Join(filepath.Dir(exe), "skills", "nightgauge-x", "_includes")
		if err := os.MkdirAll(inc, 0o755); err != nil {
			t.Fatal(err)
		}
		chmodRestore(t, inc, 0o777)
		wantRefusal(t, exe, BundleRefusedNested, realPath(t, inc))
	})
	t.Run("nested writable file", func(t *testing.T) {
		exe := fakeFlatBundle(t)
		file := filepath.Join(filepath.Dir(exe), "skills", "SKILL.md")
		if err := os.WriteFile(file, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(file, 0o666); err != nil {
			t.Fatal(err)
		}
		wantRefusal(t, exe, BundleRefusedNested, realPath(t, file))
	})
}
