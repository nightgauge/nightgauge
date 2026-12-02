package main

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/shippedfiles"
)

// bundleVSIX runs the real VS Code bundle script into a temp dist and returns
// it. Parsing the script could not see what it copies; running it can.
func bundleVSIX(t *testing.T) string {
	t.Helper()
	dist := t.TempDir()
	script := filepath.Join(repoRoot, "packages", "nightgauge", "scripts", "bundle-marketplace.sh")
	cmd := exec.Command("bash", script)
	cmd.Env = append(os.Environ(), "NIGHTGAUGE_BUNDLE_DIST="+dist)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("HARNESS ERROR: run %s: %v\n%s", script, err, out)
	}
	return dist
}

// vsixPayloadProblems checks the two script payloads the binary reads from
// <dist>/: the OpenCode plugin tree must hash to the pin the binary refuses
// anything else against, and the pre-push hook must be the pinned source,
// installed executable. It does not use shippedfiles.Locate, whose fallbacks
// could satisfy a missing bundle entry from another path.
func vsixPayloadProblems(dist string) []string {
	var problems []string
	plugin := filepath.Join(dist, shippedfiles.OpenCodePlugin)
	got, err := shippedfiles.Digest(plugin)
	switch {
	case err != nil:
		problems = append(problems, fmt.Sprintf("%s: %v", shippedfiles.OpenCodePlugin, err))
	case got != opencodeplugin.TreeSHA256:
		problems = append(problems, fmt.Sprintf(
			"%s: digest %s, binary pins %s: the bundle diverges from %s",
			shippedfiles.OpenCodePlugin, got, opencodeplugin.TreeSHA256,
			shippedfiles.OpenCodePluginSource))
	}

	hook := filepath.Join(dist, filepath.FromSlash(shippedfiles.PrePushHook))
	fi, err := os.Stat(hook)
	if err != nil {
		return append(problems, fmt.Sprintf("%s: %v", shippedfiles.PrePushHook, err))
	}
	if !fi.Mode().IsRegular() {
		problems = append(problems, fmt.Sprintf("%s: not a regular file (%s)",
			shippedfiles.PrePushHook, fi.Mode()))
	} else if fi.Mode().Perm() != 0o755 {
		problems = append(problems, fmt.Sprintf("%s: mode %04o, want 0755",
			shippedfiles.PrePushHook, fi.Mode().Perm()))
	}
	shipped, err := os.ReadFile(hook)
	if err != nil {
		return append(problems, fmt.Sprintf("%s: %v", shippedfiles.PrePushHook, err))
	}
	want, err := os.ReadFile(filepath.Join(repoRoot, filepath.FromSlash(shippedfiles.PrePushHookSource)))
	if err != nil {
		return append(problems, fmt.Sprintf("%s: %v", shippedfiles.PrePushHookSource, err))
	}
	if !bytes.Equal(shipped, want) {
		problems = append(problems, fmt.Sprintf("%s: content differs from %s",
			shippedfiles.PrePushHook, shippedfiles.PrePushHookSource))
	}
	return problems
}

func TestVSIXBundleShipsTheScriptPayloads(t *testing.T) {
	for _, p := range vsixPayloadProblems(bundleVSIX(t)) {
		t.Error(p)
	}
}

// copyTree copies src to dst, preserving file modes.
func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if d.IsDir() {
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		if err := os.WriteFile(target, data, info.Mode().Perm()); err != nil {
			return err
		}
		return os.Chmod(target, info.Mode().Perm())
	})
	if err != nil {
		t.Fatalf("HARNESS ERROR: copy %s: %v", src, err)
	}
}

func TestVSIXPayloadCheckRejectsADriftedBundle(t *testing.T) {
	bundled := bundleVSIX(t)
	fresh := func(t *testing.T) string {
		dist := t.TempDir()
		for _, d := range []string{shippedfiles.OpenCodePlugin, filepath.Dir(shippedfiles.PrePushHook)} {
			copyTree(t, filepath.Join(bundled, d), filepath.Join(dist, d))
		}
		return dist
	}
	must := func(t *testing.T, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("HARNESS ERROR: %v", err)
		}
	}
	plugin := func(dist, name string) string {
		return filepath.Join(dist, shippedfiles.OpenCodePlugin, name)
	}
	hook := func(dist string) string {
		return filepath.Join(dist, filepath.FromSlash(shippedfiles.PrePushHook))
	}

	t.Run("unmutated copy passes", func(t *testing.T) {
		if p := vsixPayloadProblems(fresh(t)); len(p) != 0 {
			t.Fatalf("the copy helper alters the payloads: %v", p)
		}
	})

	cases := []struct {
		name   string
		mutate func(t *testing.T, dist string)
		want   string
	}{
		{"altered plugin file", func(t *testing.T, dist string) {
			f, err := os.OpenFile(plugin(dist, "index.js"), os.O_APPEND|os.O_WRONLY, 0)
			must(t, err)
			_, err = f.WriteString("x")
			must(t, err)
			must(t, f.Close())
		}, shippedfiles.OpenCodePlugin + ": digest"},
		{"extra plugin file", func(t *testing.T, dist string) {
			must(t, os.WriteFile(plugin(dist, "extra.js"), []byte("x"), 0o644))
		}, shippedfiles.OpenCodePlugin + ": digest"},
		{"missing plugin file", func(t *testing.T, dist string) {
			must(t, os.Remove(plugin(dist, "package.json")))
		}, shippedfiles.OpenCodePlugin + ": digest"},
		{"non-executable hook", func(t *testing.T, dist string) {
			must(t, os.Chmod(hook(dist), 0o644))
		}, shippedfiles.PrePushHook + ": mode 0644"},
		{"altered hook", func(t *testing.T, dist string) {
			must(t, os.WriteFile(hook(dist), []byte("#!/bin/sh\n"), 0o755))
		}, shippedfiles.PrePushHook + ": content differs"},
		{"missing hook", func(t *testing.T, dist string) {
			must(t, os.Remove(hook(dist)))
		}, shippedfiles.PrePushHook + ":"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dist := fresh(t)
			c.mutate(t, dist)
			problems := vsixPayloadProblems(dist)
			if !strings.Contains(strings.Join(problems, "\n"), c.want) {
				t.Fatalf("problems %q do not name %q", problems, c.want)
			}
		})
	}
}
