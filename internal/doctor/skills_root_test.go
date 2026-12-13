package doctor

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/skillrender"
)

func writeSkills(t *testing.T, root string, stages ...string) {
	t.Helper()
	for _, stage := range stages {
		dir := filepath.Join(root, skillrender.StageSkillDirs[stage])
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("# s\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func TestCheckSkillsRootPassesWhenEveryStageResolves(t *testing.T) {
	root := t.TempDir()
	var all []string
	for stage := range skillrender.StageSkillDirs {
		all = append(all, stage)
	}
	writeSkills(t, root, all...)

	fs, detail := skillsRootFindingsIn([]string{filepath.Join(t.TempDir(), "skills"), root}, nil, nil)
	if len(fs) != 0 {
		t.Fatalf("findings = %s; want OK", findingsText(fs))
	}
	if !strings.Contains(detail, root) {
		t.Errorf("detail %q does not report the resolving root %q", detail, root)
	}
}

// TestCheckSkillsRootWarnsWithRootsAndRemedy is #2220's doctor arm: a binary
// that cannot find issue-pickup is reported with every root searched and both
// fixes, instead of surfacing as a 2-second validation_error mid-run.
func TestCheckSkillsRootWarnsWithRootsAndRemedy(t *testing.T) {
	a := filepath.Join(t.TempDir(), "skills")
	b := t.TempDir()
	writeSkills(t, b, "feature-dev")

	fs, detail := skillsRootFindingsIn([]string{a, b}, nil, nil)
	if len(fs) == 0 {
		t.Fatalf("no finding (detail %q); want a warning", detail)
	}
	warning := findingsText(fs)
	for _, want := range []string{
		"issue-pickup", a, b, "<prefix>/skills/",
		// #3755: the remedy names commands a user can paste, not a layout.
		"claude plugin marketplace add https://github.com/nightgauge/nightgauge.git#stable",
		"claude plugin install nightgauge@nightgauge-plugins",
		"export " + skillrender.SkillsRootEnv + "=",
		"plugins/marketplaces/nightgauge-plugins/skills",
	} {
		if !strings.Contains(warning, want) {
			t.Errorf("warning %q lacks %q", warning, want)
		}
	}
	if strings.Contains(warning, "feature-dev,") || strings.HasPrefix(warning, "feature-dev") {
		t.Errorf("warning lists feature-dev, which resolved: %q", warning)
	}
}

func TestCheckSkillsRootReadsTheEnvOverride(t *testing.T) {
	override := t.TempDir()
	var all []string
	for stage := range skillrender.StageSkillDirs {
		all = append(all, stage)
	}
	writeSkills(t, override, all...)
	t.Setenv(skillrender.SkillsRootEnv, override)

	if fs, _ := skillsRootFindings(t.TempDir()); len(fs) != 0 {
		t.Fatalf("with %s set: %s", skillrender.SkillsRootEnv, findingsText(fs))
	}
}

// TestCheckSkillsRootFindsTheClaudeMarketplaceTree is #3755: a terminal install
// with only the Claude Code plugin, no NIGHTGAUGE_SKILLS_ROOT, no bundle and no
// skills/ in the repository, must not block on NGD002.
func TestCheckSkillsRootFindsTheClaudeMarketplaceTree(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv(skillrender.SkillsRootEnv, "")
	marketplace := filepath.Join(home, ".claude", "plugins", "marketplaces",
		skillrender.PluginMarketplaceName, "skills")

	if fs, _ := skillsRootFindings(t.TempDir()); len(fs) == 0 {
		t.Fatal("no finding before the plugin is installed; the test cannot go red")
	}

	var all []string
	for stage := range skillrender.StageSkillDirs {
		all = append(all, stage)
	}
	writeSkills(t, marketplace, all...)

	fs, detail := skillsRootFindings(t.TempDir())
	if len(fs) != 0 {
		t.Fatalf("with the marketplace tree installed: %s", findingsText(fs))
	}
	if !strings.Contains(detail, filepath.Join("marketplaces", skillrender.PluginMarketplaceName, "skills")) {
		t.Errorf("detail %q does not name the marketplace tree", detail)
	}
}

func TestRepoRootOfWalksToGit(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".git"), []byte("gitdir: x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if got := repoRootOf(sub); got != root {
		t.Errorf("repoRootOf = %q, want %q", got, root)
	}
}

// TestCheckSkillsRootNamesARefusedBundle is #3790: when stages are missing and
// the bundled tree was refused, NGD002 names the rule, the judged path and a
// fix for that rule.
func TestCheckSkillsRootNamesARefusedBundle(t *testing.T) {
	for _, tc := range []struct {
		kind   skillrender.BundleRefusalKind
		reason string
		fix    string
	}{
		{skillrender.BundleRefusedWritable, "is group-writable (mode drwxrwxr-x)", "chmod go-w"},
		{skillrender.BundleRefusedOwner, "is owned by neither the current user nor root", "chown $(id -un)"},
		{skillrender.BundleRefusedSymlink, "is owned by neither the current user nor root", "chown $(id -un)"},
		{skillrender.BundleRefusedSymlink, "has too many symlink hops", "Repair"},
		{skillrender.BundleRefusedContainer, "is other-writable (mode drwxr-xrwx)", "chmod go-w"},
		{skillrender.BundleRefusedAncestor, "is owned by neither the current user nor root", "chown $(id -un)"},
		{skillrender.BundleRefusedNested, "is group- and other-writable (mode -rw-rw-rw-)", "chmod go-w"},
	} {
		t.Run(string(tc.kind)+"/"+tc.fix, func(t *testing.T) {
			refusal := &skillrender.BundleRefusal{
				Candidate: "/opt/ng/skills", Path: "/opt/ng/judged",
				Kind: tc.kind, Reason: tc.reason,
			}
			fs, _ := skillsRootFindingsIn([]string{filepath.Join(t.TempDir(), "skills")}, refusal, nil)
			if len(fs) != 1 || fs[0].Code != "NGD002" || fs[0].Severity != SeverityBlocker {
				t.Fatalf("findings = %s; want one NGD002 blocker", findingsText(fs))
			}
			f := fs[0]
			if !strings.Contains(f.Cause, refusal.Reason) || !strings.Contains(f.Cause, refusal.Path) {
				t.Errorf("cause %q lacks the reason or path", f.Cause)
			}
			if f.Evidence["bundle_refused"] != refusal.Reason ||
				f.Evidence["bundle_refused_path"] != refusal.Path ||
				f.Evidence["bundle_refused_kind"] != string(tc.kind) {
				t.Errorf("evidence = %v; want the refusal keys", f.Evidence)
			}
			if len(f.Remedies) == 0 || len(f.Remedies[0].Steps) == 0 ||
				!strings.Contains(f.Remedies[0].Steps[0], tc.fix+" '"+refusal.Path+"'") {
				t.Errorf("first remedy step = %v; want %q", f.Remedies, tc.fix)
			}
		})
	}
}

// TestCheckSkillsRootPassNamesARefusedBundle: every stage resolved elsewhere,
// so there is no finding, but the detail still says the bundle was refused.
func TestCheckSkillsRootPassNamesARefusedBundle(t *testing.T) {
	root := t.TempDir()
	var all []string
	for stage := range skillrender.StageSkillDirs {
		all = append(all, stage)
	}
	writeSkills(t, root, all...)
	refusal := &skillrender.BundleRefusal{
		Candidate: "/opt/ng/skills", Path: "/opt/ng/skills", Kind: skillrender.BundleRefusedWritable,
		Reason: "is other-writable (mode drwxr-xrwx)",
	}
	fs, detail := skillsRootFindingsIn([]string{root}, refusal, nil)
	if len(fs) != 0 {
		t.Fatalf("findings = %s; want OK", findingsText(fs))
	}
	if !strings.Contains(detail, "bundled tree /opt/ng/skills refused") || !strings.Contains(detail, refusal.Reason) {
		t.Errorf("detail %q does not name the refusal", detail)
	}
}

// TestSkillsRootFindingsUsesTheBundleRefusal wires skillsRootFindings to the
// bundle lookup: a refusal it returns reaches the finding.
func TestSkillsRootFindingsUsesTheBundleRefusal(t *testing.T) {
	refusal := &skillrender.BundleRefusal{
		Candidate: "/opt/ng/skills", Path: "/opt/ng/skills", Kind: skillrender.BundleRefusedWritable,
		Reason: "is group-writable (mode drwxrwxr-x)",
	}
	orig := executableBundleRoot
	executableBundleRoot = func() (string, error) { return "", refusal }
	t.Cleanup(func() { executableBundleRoot = orig })
	t.Setenv(skillrender.SkillsRootEnv, "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", t.TempDir())

	fs, _ := skillsRootFindings(t.TempDir())
	if len(fs) != 1 || fs[0].Evidence["bundle_refused_path"] != refusal.Path {
		t.Fatalf("findings = %s; want NGD002 naming the refused bundle", findingsText(fs))
	}
}

// TestCheckSkillsRootNamesARefusedPluginTree is #4008: when stages are missing
// and the plugin marketplace tree was refused, NGD002 names it as not found
// with its rule, judged path and a fix.
func TestCheckSkillsRootNamesARefusedPluginTree(t *testing.T) {
	for _, tc := range []struct {
		kind   skillrender.BundleRefusalKind
		reason string
		fix    string
	}{
		{skillrender.BundleRefusedWritable, "is group-writable (mode drwxrwxr-x)", "chmod go-w"},
		{skillrender.BundleRefusedOwner, "is owned by neither the current user nor root", "chown $(id -un)"},
		{skillrender.BundleRefusedSymlink, "has too many symlink hops", "Repair"},
	} {
		t.Run(string(tc.kind)+"/"+tc.fix, func(t *testing.T) {
			refusal := &skillrender.BundleRefusal{
				Candidate: "/home/u/.claude/plugins/marketplaces/nightgauge-plugins/skills",
				Path:      "/home/u/judged", Kind: tc.kind, Reason: tc.reason,
			}
			fs, _ := skillsRootFindingsIn([]string{filepath.Join(t.TempDir(), "skills")}, nil, refusal)
			if len(fs) != 1 || fs[0].Code != "NGD002" || fs[0].Severity != SeverityBlocker {
				t.Fatalf("findings = %s; want one NGD002 blocker", findingsText(fs))
			}
			f := fs[0]
			if !strings.Contains(f.Cause, "plugin marketplace skills tree "+refusal.Candidate+" was refused: "+
				refusal.Path+" "+refusal.Reason) {
				t.Errorf("cause %q does not name the plugin refusal", f.Cause)
			}
			if f.Evidence["plugin_refused"] != refusal.Reason ||
				f.Evidence["plugin_refused_path"] != refusal.Path ||
				f.Evidence["plugin_refused_kind"] != string(tc.kind) {
				t.Errorf("evidence = %v; want the plugin refusal keys", f.Evidence)
			}
			if _, ok := f.Evidence["bundle_refused"]; ok {
				t.Errorf("evidence = %v; a plugin refusal must not read as a bundle refusal", f.Evidence)
			}
			if len(f.Remedies) == 0 || len(f.Remedies[0].Steps) == 0 ||
				!strings.Contains(f.Remedies[0].Steps[0], tc.fix+" '"+refusal.Path+"'") {
				t.Errorf("first remedy step = %v; want %q", f.Remedies, tc.fix)
			}
		})
	}
}

// TestCheckSkillsRootPassNamesARefusedPluginTree: every stage resolved
// elsewhere, but the detail still says the plugin tree was refused.
func TestCheckSkillsRootPassNamesARefusedPluginTree(t *testing.T) {
	root := t.TempDir()
	var all []string
	for stage := range skillrender.StageSkillDirs {
		all = append(all, stage)
	}
	writeSkills(t, root, all...)
	refusal := &skillrender.BundleRefusal{
		Candidate: pluginTree, Path: pluginTree,
		Kind: skillrender.BundleRefusedWritable, Reason: "is other-writable (mode drwxr-xrwx)",
	}
	fs, detail := skillsRootFindingsIn([]string{root}, nil, refusal)
	if len(fs) != 0 {
		t.Fatalf("findings = %s; want OK", findingsText(fs))
	}
	if !strings.Contains(detail, "plugin tree "+pluginTree+" refused") || !strings.Contains(detail, refusal.Reason) {
		t.Errorf("detail %q does not name the plugin refusal", detail)
	}
}

// TestSkillsRootFindingsUsesThePluginRefusal wires skillsRootFindings to the
// plugin lookup: a refusal it returns reaches the finding.
func TestSkillsRootFindingsUsesThePluginRefusal(t *testing.T) {
	refusal := &skillrender.BundleRefusal{
		Candidate: pluginTree, Path: pluginTree,
		Kind: skillrender.BundleRefusedWritable, Reason: "is group-writable (mode drwxrwxr-x)",
	}
	origBundle, origPlugin := executableBundleRoot, pluginSkillsRoot
	executableBundleRoot = func() (string, error) { return "", nil }
	pluginSkillsRoot = func() (string, error) { return "", refusal }
	t.Cleanup(func() { executableBundleRoot, pluginSkillsRoot = origBundle, origPlugin })
	t.Setenv(skillrender.SkillsRootEnv, "")

	fs, _ := skillsRootFindings(t.TempDir())
	if len(fs) != 1 || fs[0].Evidence["plugin_refused_path"] != refusal.Path {
		t.Fatalf("findings = %s; want NGD002 naming the refused plugin tree", findingsText(fs))
	}
}

// pluginTree is a plugin marketplace skills path for refusal fixtures.
const pluginTree = "/home/u/.claude/plugins/marketplaces/nightgauge-plugins/skills"

// TestCheckSkillsRootNamesBothRefusals: a refused bundle and a refused plugin
// tree each keep their own evidence keys and remedy step, bundle first.
func TestCheckSkillsRootNamesBothRefusals(t *testing.T) {
	bundle := &skillrender.BundleRefusal{
		Candidate: "/opt/ng/skills", Path: "/opt/ng/skills",
		Kind: skillrender.BundleRefusedWritable, Reason: "is group-writable (mode drwxrwxr-x)",
	}
	plugin := &skillrender.BundleRefusal{
		Candidate: pluginTree, Path: pluginTree,
		Kind: skillrender.BundleRefusedOwner, Reason: "is owned by neither the current user nor root",
	}
	fs, _ := skillsRootFindingsIn([]string{filepath.Join(t.TempDir(), "skills")}, bundle, plugin)
	if len(fs) != 1 {
		t.Fatalf("findings = %s; want one NGD002", findingsText(fs))
	}
	f := fs[0]
	if f.Evidence["bundle_refused_path"] != bundle.Path || f.Evidence["plugin_refused_path"] != plugin.Path {
		t.Errorf("evidence = %v; want both refusals", f.Evidence)
	}
	steps := f.Remedies[0].Steps
	if len(steps) < 2 || !strings.Contains(steps[0], "chmod go-w '"+bundle.Path+"'") ||
		!strings.Contains(steps[1], "chown $(id -un) '"+plugin.Path+"'") {
		t.Errorf("steps = %v; want the bundle fix then the plugin fix", steps)
	}
}
