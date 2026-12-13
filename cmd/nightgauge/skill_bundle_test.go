package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/skillrender"
	"github.com/spf13/cobra"
)

func skillTreeCopy(t *testing.T) string {
	t.Helper()
	dst := filepath.Join(t.TempDir(), "skills")
	if err := os.CopyFS(dst, os.DirFS("../../skills")); err != nil {
		t.Fatal(err)
	}
	return dst
}

// runExit runs cmd as main would: the exit code, and everything a caller reads.
func runExit(t *testing.T, cmd *cobra.Command, args ...string) (int, string) {
	t.Helper()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	var stderr bytes.Buffer
	code := exitCodeFor(&stderr, cmd, err)
	if err != nil {
		out.WriteString(err.Error())
	}
	return code, out.String() + stderr.String()
}

func TestRenderExitsNonZeroWhenSharedIsRemoved(t *testing.T) {
	tree := skillTreeCopy(t)
	if code, _ := runExit(t, skillRenderCmd(), "--stage", "feature-dev", "--skills-root", tree); code != 0 {
		t.Fatalf("a complete tree exited %d", code)
	}
	if err := os.RemoveAll(filepath.Join(tree, "_shared")); err != nil {
		t.Fatal(err)
	}
	code, out := runExit(t, skillRenderCmd(), "--stage", "feature-dev", "--skills-root", tree)
	if code == 0 {
		t.Fatal("render of a tree without _shared exited 0")
	}
	if !strings.Contains(out, "../_shared/PIPELINE_CONTEXT.md") {
		t.Errorf("output does not name the missing file:\n%s", out)
	}
}

func TestPreflightSkillBundleExitCodes(t *testing.T) {
	tree := skillTreeCopy(t)
	if code, out := runExit(t, preflightSkillBundleCmd(), "--skills-root", tree); code != 0 {
		t.Fatalf("a complete tree exited %d:\n%s", code, out)
	}
	if err := os.RemoveAll(filepath.Join(tree, "_shared")); err != nil {
		t.Fatal(err)
	}
	code, out := runExit(t, preflightSkillBundleCmd(), "--skills-root", tree)
	if code != 1 {
		t.Fatalf("exit = %d, want 1", code)
	}
	if !strings.Contains(out, "../_shared/PIPELINE_CONTEXT.md") {
		t.Errorf("output does not name the missing file:\n%s", out)
	}
	if code, _ := runExit(t, preflightSkillBundleCmd(), "--skills-root", filepath.Join(tree, "absent")); code != exitCouldNotRun {
		t.Fatalf("absent tree exit = %d, want %d", code, exitCouldNotRun)
	}
	if code, _ := runExit(t, preflightSkillBundleCmd()); code != exitCouldNotRun {
		t.Fatalf("no --skills-root exit = %d, want %d", code, exitCouldNotRun)
	}
}

// TestRenderWithoutSkillsRootUsesTheBundle is the skills/-beside-the-binary
// case: no --skills-root and no workspace skills/, so the stage resolves from
// the tree beside the binary, the first inferred root `skill roots` prints.
func TestRenderWithoutSkillsRootUsesTheBundle(t *testing.T) {
	tree := skillTreeCopy(t)
	orig := executableBundleRoot
	executableBundleRoot = func() (string, error) { return tree, nil }
	t.Cleanup(func() { executableBundleRoot = orig })
	t.Setenv(skillrender.SkillsRootEnv, "")
	t.Chdir(t.TempDir())

	code, out := runExit(t, skillRenderCmd(), "--stage", "feature-dev", "--json")
	if code != 0 {
		t.Fatalf("render with no --skills-root exited %d:\n%s", code, out)
	}
	want := filepath.Join(tree, "nightgauge-feature-dev", "SKILL.md")
	if !strings.Contains(out, want) {
		t.Fatalf("render did not resolve from the bundle %q:\n%.600s", want, out)
	}
}

// TestRenderWithoutSkillsRootFallsBackToTheCheckout: with no bundle, render
// with no --skills-root resolves <git toplevel>/skills of the cwd checkout.
func TestRenderWithoutSkillsRootFallsBackToTheCheckout(t *testing.T) {
	repo := t.TempDir()
	if err := os.CopyFS(filepath.Join(repo, "skills"), os.DirFS("../../skills")); err != nil {
		t.Fatal(err)
	}
	gittest.InitRepo(t, repo, "-q")
	orig := executableBundleRoot
	executableBundleRoot = func() (string, error) { return "", nil }
	t.Cleanup(func() { executableBundleRoot = orig })
	t.Setenv(skillrender.SkillsRootEnv, "")
	t.Chdir(filepath.Join(repo, "skills"))

	code, out := runExit(t, skillRenderCmd(), "--stage", "feature-dev", "--json")
	if code != 0 {
		t.Fatalf("render with no --skills-root exited %d:\n%s", code, out)
	}
	if !strings.Contains(out, filepath.Join("skills", "nightgauge-feature-dev", "SKILL.md")) ||
		!strings.Contains(out, filepath.Base(repo)) {
		t.Fatalf("render did not resolve from the checkout %q:\n%.600s", repo, out)
	}
}

// TestSkillRootsNamesARefusedBundle is #3790: a refused tree beside the binary
// is omitted from stdout and named on stderr; a trusted one prints nothing there.
func TestSkillRootsNamesARefusedBundle(t *testing.T) {
	t.Setenv(skillrender.SkillsRootEnv, "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv(skillrender.ClaudeConfigDirEnv, "")
	refusal := &skillrender.BundleRefusal{
		Candidate: "/opt/ng/skills", Path: "/opt/ng/skills",
		Kind: skillrender.BundleRefusedWritable, Reason: "is group-writable (mode drwxrwxr-x)",
	}
	for _, tc := range []struct {
		name   string
		root   string
		err    error
		stderr string
	}{
		{"refused", "", refusal, "bundle refused: " + refusal.Error()},
		{"trusted", "/opt/ng/trusted", nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := executableBundleRoot
			executableBundleRoot = func() (string, error) { return tc.root, tc.err }
			t.Cleanup(func() { executableBundleRoot = orig })

			cmd := skillRootsCmd()
			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs([]string{"--workspace", "/w"})
			if err := cmd.Execute(); err != nil {
				t.Fatal(err)
			}
			if got := strings.TrimSpace(stderr.String()); got != tc.stderr {
				t.Fatalf("stderr = %q, want %q", got, tc.stderr)
			}
			if strings.Contains(stdout.String(), "/opt/ng/skills") {
				t.Fatalf("stdout lists the refused tree:\n%s", stdout.String())
			}
			if tc.root != "" && !strings.Contains(stdout.String(), tc.root) {
				t.Fatalf("stdout lacks the trusted tree %q:\n%s", tc.root, stdout.String())
			}
		})
	}
}

// TestSkillRootsNamesARefusedPluginTree is #4008: a shared-writable plugin
// marketplace tree is omitted from stdout and named on stderr.
func TestSkillRootsNamesARefusedPluginTree(t *testing.T) {
	t.Setenv(skillrender.SkillsRootEnv, "")
	claudeDir := t.TempDir()
	if err := os.Chmod(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(skillrender.ClaudeConfigDirEnv, claudeDir)
	tree := filepath.Join(claudeDir, "plugins", "marketplaces", skillrender.PluginMarketplaceName, "skills")
	if err := os.MkdirAll(tree, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(tree, 0o777); err != nil {
		t.Fatal(err)
	}
	orig := executableBundleRoot
	executableBundleRoot = func() (string, error) { return "", nil }
	t.Cleanup(func() { executableBundleRoot = orig })

	cmd := skillRootsCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"--workspace", "/w"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(stderr.String(), "plugin refused: skills tree "+tree+" refused: ") {
		t.Fatalf("stderr = %q, want a plugin refusal naming %s", stderr.String(), tree)
	}
	if strings.Contains(stdout.String(), "nightgauge-plugins") {
		t.Fatalf("stdout lists the refused plugin tree:\n%s", stdout.String())
	}
}
