package supervisorlog

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestAppendWritesOneDatedLinePerCall(t *testing.T) {
	home := t.TempDir()
	l := New(home)
	want := filepath.Join(home, ".nightgauge", "supervisor", "supervisor.log")
	if l.Path != want {
		t.Fatalf("path = %s, want %s", l.Path, want)
	}
	zone := time.FixedZone("west", -7*60*60)
	l.Now = func() time.Time { return time.Date(2026, 1, 2, 20, 4, 5, 0, zone) }

	if err := l.Append(KindUpdate, "installed v1.2.3; restarting"); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(KindCard, "two\nlines\r\x1b[31m  and ‮ more"); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(KindJudgment, strings.Repeat("é", maxLineBytes)); err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(want)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 3 {
		t.Fatalf("lines = %q, want three", lines)
	}
	if lines[0] != "2026-01-03T03:04:05Z update: installed v1.2.3; restarting" {
		t.Errorf("first line = %q, want it dated in UTC", lines[0])
	}
	if strings.ContainsAny(lines[1], "\r\x1b ‮") {
		t.Errorf("second line kept a control rune: %q", lines[1])
	}
	if len(lines[2]) > maxLineBytes || !utf8.ValidString(lines[2]) {
		t.Errorf("third line is %d bytes, valid=%v", len(lines[2]), utf8.ValidString(lines[2]))
	}

	for path, perm := range map[string]os.FileMode{filepath.Dir(want): 0o700, want: 0o600} {
		fi, err := os.Stat(path)
		if err != nil || fi.Mode().Perm() != perm {
			t.Errorf("%s: mode %v (%v), want %v", path, fi.Mode().Perm(), err, perm)
		}
	}
}

func TestNoLogWithoutAHome(t *testing.T) {
	for _, home := range []string{"", "relative/home"} {
		l := New(home)
		if l != nil {
			t.Errorf("New(%q) = %+v, want nil", home, l)
		}
		if err := l.Append(KindUpdate, "dropped"); err != nil {
			t.Errorf("a nil log must drop the line: %v", err)
		}
	}
}

func TestAppendRefusesASymlinkedLog(t *testing.T) {
	home := t.TempDir()
	l := New(home)
	victim := filepath.Join(home, "victim")
	if err := os.WriteFile(victim, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(victim, l.Path); err != nil {
		t.Fatal(err)
	}
	if err := l.Append(KindUpdate, "x"); err == nil {
		t.Error("appended through a symlink")
	}
}
