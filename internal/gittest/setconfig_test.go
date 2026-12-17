package gittest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSetConfigRoundTripsThroughGit(t *testing.T) {
	pairs := []string{
		"user.name", "Fixture User",
		"user.email", "fixture@example.invalid",
		"commit.gpgsign", "false",
		"core.hooksPath", "/dev/null",
		"test.lead", "  leading and trailing  ",
		"test.comment", "a # b ; c",
		"test.quote", `say "hi" \ back`,
		"test.tab", "a\tb",
		"test.empty", "",
		"remote.my-origin.url", "file:///tmp/x y",
		`remote.we"ird.url`, "w",
	}
	for _, layout := range []string{"non-bare", "bare"} {
		t.Run(layout, func(t *testing.T) {
			dir := t.TempDir()
			if layout == "bare" {
				Run(t, dir, "init", "-q", "--bare")
			} else {
				Run(t, dir, "init", "-q")
			}
			SetConfig(t, dir, pairs...)
			for i := 0; i < len(pairs); i += 2 {
				out, err := Command(dir, "config", "--get", pairs[i]).Output()
				if err != nil {
					t.Fatalf("git config --get %s: %v", pairs[i], err)
				}
				if got := strings.TrimSuffix(string(out), "\n"); got != pairs[i+1] {
					t.Errorf("%s = %q, want %q", pairs[i], got, pairs[i+1])
				}
			}
		})
	}
}

func TestSetConfigSpawnsNoGitOnFastPath(t *testing.T) {
	dir := t.TempDir()
	Run(t, dir, "init", "-q")
	// Point the package's git at the counting wrapper so a fallback spawn
	// would be recorded.
	log := CountSpawns(t)
	saved := gitBinary
	gitBinary = "git"
	t.Cleanup(func() { gitBinary = saved })
	SetConfig(t, dir, "user.name", "A", "user.email", "a@example.invalid")
	bare := t.TempDir()
	Run(t, bare, "init", "-q", "--bare")
	SetConfig(t, bare, "receive.autogc", "false")
	if n := log.Count("config"); n != 0 {
		t.Fatalf("fast path spawned %d git config processes, want 0", n)
	}
	// A linked worktree (.git is a file) takes the git fallback.
	Run(t, dir, "commit", "-q", "--allow-empty", "-m", "init")
	wt := filepath.Join(t.TempDir(), "wt")
	Run(t, dir, "worktree", "add", "-q", wt)
	SetConfig(t, wt, "test.k", "v")
	if n := log.Count("config"); n != 1 {
		t.Fatalf("worktree fallback spawned %d git config processes, want 1", n)
	}
	if got := Run(t, wt, "config", "--get", "test.k"); got != "v" {
		t.Fatalf("worktree fallback test.k = %q", got)
	}
}

func TestSetConfigFallsBackForUnrenderableValue(t *testing.T) {
	dir := t.TempDir()
	Run(t, dir, "init", "-q")
	log := CountSpawns(t)
	saved := gitBinary
	gitBinary = "git"
	t.Cleanup(func() { gitBinary = saved })
	SetConfig(t, dir, "test.multi", "a\nb", "test.plain", "c")
	if n := log.Count("config"); n != 2 {
		t.Fatalf("unrenderable batch spawned %d git config processes, want 2", n)
	}
	out, err := Command(dir, "config", "--get", "test.multi").Output()
	if err != nil || strings.TrimSuffix(string(out), "\n") != "a\nb" {
		t.Fatalf("test.multi = %q, %v", out, err)
	}
}

func TestConfigFileRejectsMissingConfig(t *testing.T) {
	dir := t.TempDir()
	Run(t, dir, "init", "-q")
	if err := os.Remove(filepath.Join(dir, ".git", "config")); err != nil {
		t.Fatal(err)
	}
	if configFile(dir) != "" {
		t.Fatal("configFile resolved a repository with no config file")
	}
}
