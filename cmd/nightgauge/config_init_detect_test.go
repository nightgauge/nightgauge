package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/gittest"
)

func execConfigInit(t *testing.T, args ...string) (string, error) {
	t.Helper()
	cmd := rootCmd()
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"config", "init"}, args...))
	err := cmd.Execute()
	return stdout.String(), err
}

// stubOwnerType replaces the --detect account-type lookup for one test.
// It returns a pointer to the last login looked up.
func stubOwnerType(t *testing.T, typ gh.OwnerType, err error) *string {
	t.Helper()
	var login string
	prev := detectOwnerTypeFn
	detectOwnerTypeFn = func(_ context.Context, owner string) (gh.OwnerType, error) {
		login = owner
		return typ, err
	}
	t.Cleanup(func() { detectOwnerTypeFn = prev })
	return &login
}

func repoWithOrigin(t *testing.T, url string) string {
	t.Helper()
	root := gittest.InitRepo(t, t.TempDir(), "-q")
	if url != "" {
		out, err := gittest.Command(root, "remote", "add", "origin", url).CombinedOutput()
		if err != nil {
			t.Fatalf("git remote add: %v\n%s", err, out)
		}
	}
	t.Chdir(root)
	return root
}

// #2760: plain init writes `number: <PROJECT_NUMBER>`, which the loader refuses.
// Onboarding depends on --detect output loading through the real loader.
func TestConfigInitDetect_OutputLoads(t *testing.T) {
	root := repoWithOrigin(t, "git@github.com:acme-co/widget.git")
	stubOwnerType(t, gh.OwnerTypeOrg, nil)

	if _, err := execConfigInit(t, "--detect", "--json"); err != nil {
		t.Fatalf("config init --detect: %v", err)
	}

	cfg, err := config.Load(root)
	if err != nil {
		t.Fatalf("load generated config: %v", err)
	}
	if cfg.Owner != "acme-co" {
		t.Fatalf("owner = %q, want acme-co", cfg.Owner)
	}
	if cfg.ProjectNumber != 0 {
		t.Fatalf("project number = %d, want 0", cfg.ProjectNumber)
	}
	body, err := os.ReadFile(filepath.Join(root, ".nightgauge", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	if strings.Contains(text, "<") && strings.Contains(text, "_ID>") {
		t.Fatalf("placeholder token left in config:\n%s", text)
	}
	if !strings.Contains(text, "repo: widget\n") {
		t.Fatalf("repo not derived from the remote:\n%s", text)
	}
}

// A machine-wide owner is back-filled into --owner before RunE. It must neither
// trip the --owner/--detect refusal nor replace the remote's owner.
func TestConfigInitDetect_IgnoresConfiguredOwner(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	global := filepath.Join(home, ".nightgauge", "config.yaml")
	if err := os.WriteFile(global, []byte("owner: someone-else\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := repoWithOrigin(t, "https://github.com/acme-co/widget.git")
	stubOwnerType(t, gh.OwnerTypeOrg, nil)

	if _, err := execConfigInit(t, "--detect"); err != nil {
		t.Fatalf("config init --detect: %v", err)
	}
	body, err := os.ReadFile(filepath.Join(root, ".nightgauge", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(body), "owner: acme-co\n") {
		t.Fatalf("owner not taken from the remote:\n%s", body)
	}
}

func TestConfigInitDetect_RefusesConflictingFlags(t *testing.T) {
	repoWithOrigin(t, "https://github.com/acme-co/widget")
	for name, args := range map[string][]string{
		"owner":   {"--detect", "--owner", "x"},
		"repo":    {"--detect", "--repo", "x"},
		"project": {"--detect", "--project", "3"},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := execConfigInit(t, args...); err == nil {
				t.Fatal("want an error")
			}
			if _, err := os.Stat(".nightgauge/config.yaml"); !os.IsNotExist(err) {
				t.Fatalf("config written despite refusal: %v", err)
			}
		})
	}
}

func TestCheckInitIdentityFlags_RequiresOwnerOrDetect(t *testing.T) {
	if err := checkInitIdentityFlags("", "", 0, false); err == nil {
		t.Fatal("want an error with neither --owner nor --detect")
	}
	if err := checkInitIdentityFlags("acme", "", 0, false); err != nil {
		t.Fatalf("--owner alone: %v", err)
	}
	if err := checkInitIdentityFlags("", "", 0, true); err != nil {
		t.Fatalf("--detect alone: %v", err)
	}
}

func TestConfigInitDetect_UnusableRemoteWritesNothing(t *testing.T) {
	for name, url := range map[string]string{
		"no remote":      "",
		"not GitHub":     "https://gitlab.com/acme/widget.git",
		"yaml in a name": "https://github.com/acme/widget: true",
		"nested path":    "https://github.com/acme/widget/extra",
	} {
		t.Run(name, func(t *testing.T) {
			repoWithOrigin(t, url)
			_, err := execConfigInit(t, "--detect")
			if err == nil || !strings.Contains(err.Error(), "--detect needs") {
				t.Fatalf("err = %v, want one naming what --detect needs", err)
			}
			if _, statErr := os.Stat(".nightgauge/config.yaml"); !os.IsNotExist(statErr) {
				t.Fatalf("config written: %v", statErr)
			}
		})
	}
}

func readInitConfig(t *testing.T, root string) string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(root, ".nightgauge", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// #3757: a personal-account repository must get owner_type: user, not org.
func TestConfigInitDetect_UserOwnedRepo(t *testing.T) {
	root := repoWithOrigin(t, "git@github.com:some-person/widget.git")
	login := stubOwnerType(t, gh.OwnerTypeUser, nil)

	if _, err := execConfigInit(t, "--detect"); err != nil {
		t.Fatalf("config init --detect: %v", err)
	}
	if *login != "some-person" {
		t.Fatalf("looked up %q, want the origin owner some-person", *login)
	}
	text := readInitConfig(t, root)
	if strings.Contains(text, "owner_type: org") || !strings.Contains(text, "owner_type: user") {
		t.Fatalf("want owner_type: user only:\n%s", text)
	}
	cfg, err := config.Load(root)
	if err != nil {
		t.Fatalf("load generated config: %v", err)
	}
	if cfg.OwnerType != "user" {
		t.Fatalf("cfg.OwnerType = %q, want user", cfg.OwnerType)
	}
}

func TestConfigInitDetect_OrgOwnedRepo(t *testing.T) {
	root := repoWithOrigin(t, "git@github.com:acme-co/widget.git")
	stubOwnerType(t, gh.OwnerTypeOrg, nil)

	if _, err := execConfigInit(t, "--detect"); err != nil {
		t.Fatalf("config init --detect: %v", err)
	}
	text := readInitConfig(t, root)
	if strings.Contains(text, "owner_type: user") || !strings.Contains(text, "owner_type: org") {
		t.Fatalf("want owner_type: org only:\n%s", text)
	}
}

// An undetermined type fails, writes nothing, and names --owner-type.
func TestConfigInitDetect_UndeterminedOwnerTypeFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		typ  gh.OwnerType
		err  error
	}{
		{"lookup error", []string{"--detect"}, "", errors.New("no token")},
		// The stub would succeed: only the --no-fetch guard can fail this case.
		{"no-fetch", []string{"--detect", "--no-fetch"}, gh.OwnerTypeOrg, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := repoWithOrigin(t, "git@github.com:acme-co/widget.git")
			stubOwnerType(t, tc.typ, tc.err)

			_, err := execConfigInit(t, tc.args...)
			if err == nil || !strings.Contains(err.Error(), "--owner-type") {
				t.Fatalf("err = %v, want one naming --owner-type", err)
			}
			if _, statErr := os.Stat(filepath.Join(root, ".nightgauge", "config.yaml")); !os.IsNotExist(statErr) {
				t.Fatalf("config written despite failure: %v", statErr)
			}
		})
	}
}

func TestConfigInitDetect_ExplicitOwnerTypeSkipsLookup(t *testing.T) {
	root := repoWithOrigin(t, "git@github.com:some-person/widget.git")
	prev := detectOwnerTypeFn
	detectOwnerTypeFn = func(context.Context, string) (gh.OwnerType, error) {
		t.Fatal("lookup called despite --owner-type")
		return "", nil
	}
	t.Cleanup(func() { detectOwnerTypeFn = prev })

	if _, err := execConfigInit(t, "--detect", "--owner-type", "user"); err != nil {
		t.Fatalf("config init: %v", err)
	}
	if text := readInitConfig(t, root); !strings.Contains(text, "owner_type: user") {
		t.Fatalf("want owner_type: user:\n%s", text)
	}
}
