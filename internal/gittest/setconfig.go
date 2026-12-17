package gittest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// SetConfig sets repo-local git config in the repository at dir from
// key/value pairs, without spawning git when it can (#4196). Fixtures set
// identity, signing and hook keys on nearly every repository they build; one
// `git config` process per key was the largest config-spawn source in
// internal/orchestrator's tests.
//
// The fast path appends the pairs to the config file of a non-bare
// repository whose `.git` is a directory, or of a bare repository (`HEAD` and
// `config` at dir). Any other layout (a linked worktree's `.git` file, a
// missing config), or a pair it cannot render safely (a key outside git's
// section.name or section.sub.name shape, a value with a newline or NUL),
// runs `git config <k> <v>` per pair instead of guessing.
//
// Set only keys the repository does not already have, once. The fast path
// appends, so a repeated key becomes multi-valued: reads return the last
// value, but a later `git config <k> <v>` on that key fails with exit 5.
func SetConfig(t testing.TB, dir string, kv ...string) {
	t.Helper()
	if len(kv)%2 != 0 {
		t.Fatalf("gittest.SetConfig: odd key/value count %d", len(kv))
	}
	path := configFile(dir)
	var body string
	if path != "" {
		var ok bool
		body, ok = renderConfig(kv)
		if !ok {
			path = ""
		}
	}
	if path == "" {
		for i := 0; i < len(kv); i += 2 {
			Run(t, dir, "config", kv[i], kv[i+1])
		}
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatalf("gittest.SetConfig: open %s: %v", path, err)
	}
	if _, err := f.WriteString(body); err != nil {
		_ = f.Close()
		t.Fatalf("gittest.SetConfig: write %s: %v", path, err)
	}
	if err := f.Close(); err != nil {
		t.Fatalf("gittest.SetConfig: close %s: %v", path, err)
	}
}

// configFile returns the repo-local config path for dir's layout, or "" when
// the layout is not one SetConfig writes directly.
func configFile(dir string) string {
	isFile := func(p string) bool {
		info, err := os.Stat(p)
		return err == nil && info.Mode().IsRegular()
	}
	gitDir := filepath.Join(dir, ".git")
	if info, err := os.Lstat(gitDir); err == nil {
		if info.IsDir() && isFile(filepath.Join(gitDir, "config")) {
			return filepath.Join(gitDir, "config")
		}
		return ""
	}
	if isFile(filepath.Join(dir, "HEAD")) && isFile(filepath.Join(dir, "config")) {
		return filepath.Join(dir, "config")
	}
	return ""
}

// renderConfig renders pairs as config-file sections. It reports false for a
// key it cannot express safely, sending the caller to `git config`.
func renderConfig(kv []string) (string, bool) {
	var b strings.Builder
	b.WriteString("\n")
	for i := 0; i < len(kv); i += 2 {
		header, name, ok := splitKey(kv[i])
		if !ok || strings.ContainsAny(kv[i+1], "\n\x00") {
			return "", false
		}
		b.WriteString(header + "\n\t" + name + " = " + quoteValue(kv[i+1]) + "\n")
	}
	return b.String(), true
}

// splitKey turns "section.name" or "section.sub.name" into a section header
// and variable name.
func splitKey(key string) (string, string, bool) {
	first := strings.Index(key, ".")
	last := strings.LastIndex(key, ".")
	if first <= 0 || last == len(key)-1 {
		return "", "", false
	}
	section, name := key[:first], key[last+1:]
	if !configToken(section, ".-") || !configToken(name, "-") {
		return "", "", false
	}
	if first == last {
		return "[" + section + "]", name, true
	}
	sub := key[first+1 : last]
	if strings.ContainsAny(sub, "\n\x00") {
		return "", "", false
	}
	sub = strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(sub)
	return "[" + section + ` "` + sub + `"]`, name, true
}

func configToken(s, extra string) bool {
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune(extra, r)) {
			return false
		}
	}
	return s != ""
}

// quoteValue escapes a value the way git's config parser reads it back.
func quoteValue(v string) string {
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\t", `\t`).Replace(v)
	if v != strings.TrimSpace(v) || strings.ContainsAny(v, "#;") {
		return `"` + esc + `"`
	}
	return esc
}
