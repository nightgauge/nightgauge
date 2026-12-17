package gittest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// SpawnLog records the git processes code under test starts (#4192).
type SpawnLog struct {
	t    testing.TB
	path string
}

// CountSpawns puts a logging `git` wrapper at the front of PATH for the rest
// of the test, so every git process production code starts through PATH is
// recorded before the real git runs. This package's fixtures exec the git
// resolved at init, not PATH's, so they are not counted. It uses t.Setenv, so
// the test must not be parallel. Skips on Windows (the wrapper is a shell
// script).
func CountSpawns(t *testing.T) *SpawnLog {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("spawn counting uses a shell wrapper")
	}
	dir := t.TempDir()
	log := filepath.Join(dir, "spawns.log")
	if err := os.WriteFile(log, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		"( IFS=\"$(printf '\\t')\"; printf '%s\\n' \"$*\" ) >>" + shellQuote(log) + "\n" +
		"exec " + shellQuote(gitBinary) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &SpawnLog{t: t, path: log}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Count reports how many recorded spawns' argv, with leading `-C <dir>` and
// `-c <k=v>` pairs dropped, starts with prefix.
func (l *SpawnLog) Count(prefix ...string) int {
	l.t.Helper()
	b, err := os.ReadFile(l.path)
	if err != nil {
		l.t.Fatalf("read spawn log: %v", err)
	}
	n := 0
	for _, line := range strings.Split(string(b), "\n") {
		if line == "" {
			continue
		}
		args := stripGlobalPairs(strings.Split(line, "\t"))
		if len(args) < len(prefix) {
			continue
		}
		match := true
		for i, p := range prefix {
			if args[i] != p {
				match = false
				break
			}
		}
		if match {
			n++
		}
	}
	return n
}

// stripGlobalPairs drops the `-C <dir>` and `-c <k=v>` pairs before the
// subcommand; after it, `-C` is a subcommand flag (diff's copy detection).
func stripGlobalPairs(args []string) []string {
	for len(args) >= 2 && (args[0] == "-C" || args[0] == "-c") {
		args = args[2:]
	}
	return args
}
