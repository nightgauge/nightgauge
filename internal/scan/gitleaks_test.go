package scan

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestGitleaksDetectArgs(t *testing.T) {
	got := GitleaksDetectArgs("origin/main..HEAD")
	want := []string{"detect", "--source", ".",
		"--log-opts", "--no-color --text --no-textconv --no-ext-diff origin/main..HEAD", "--no-banner"}
	if !slices.Equal(got, want) {
		t.Errorf("GitleaksDetectArgs = %q, want %q", got, want)
	}
}

func fakeGitleaks(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gitleaks"), []byte("#!/bin/sh\n"+script+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunGitleaks(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		want         int
		wantErr      bool
	}{
		{"clean", "echo 'no leaks found'; exit 0", 0, false},
		{"listed findings", "echo 'RuleID: a'; echo 'RuleID: b'; echo 'leaks found: 2'; exit 1", 2, false},
		{"unlisted findings", "echo 'leaks found: 3'; exit 1", 1, false},
		{"failed run", "echo 'partial SECRET'; exit 2", 0, true},
		{"env reaches gitleaks", `[ "$SCAN_PROBE" = yes ] && exit 0; exit 2`, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", fakeGitleaks(t, tc.script))
			n, err := RunGitleaks(context.Background(), t.TempDir(), "a..b", []string{"SCAN_PROBE=yes"})
			if n != tc.want || (err != nil) != tc.wantErr {
				t.Errorf("n=%d err=%v, want n=%d error=%v", n, err, tc.want, tc.wantErr)
			}
			if err != nil && (errors.Is(err, ErrGitleaksUnavailable) || strings.Contains(err.Error(), "SECRET")) {
				t.Errorf("err = %v, want a run error without gitleaks output", err)
			}
		})
	}
}

// Callers may go on without a scan only when gitleaks is missing. One that is
// installed but found through a relative PATH entry is a scan that cannot run.
func TestRunGitleaks_MissingIsNotUnusable(t *testing.T) {
	dir := fakeGitleaks(t, "exit 0")
	t.Setenv("PATH", t.TempDir())
	if _, err := RunGitleaks(context.Background(), dir, "a..b", nil); !errors.Is(err, ErrGitleaksUnavailable) {
		t.Errorf("missing: err = %v, want ErrGitleaksUnavailable", err)
	}
	t.Chdir(dir)
	t.Setenv("PATH", ".")
	_, err := RunGitleaks(context.Background(), dir, "a..b", nil)
	if !errors.Is(err, exec.ErrDot) || errors.Is(err, ErrGitleaksUnavailable) {
		t.Errorf("relative PATH entry: err = %v, want exec.ErrDot", err)
	}
}
