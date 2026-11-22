// Package supervisorlog is the dogfood supervisor's handoff note (#3477): one
// dated line per thing the daemon did on its own, so a person or a later
// session can read what the loop did without a model writing a handoff.
//
// It is machine-local and append-only, at ~/.nightgauge/supervisor/
// supervisor.log. A nil *Log drops every line, so a process that configures
// none (a test, a one-shot CLI run) writes nothing.
package supervisorlog

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Kind names the duty that wrote a line.
type Kind string

// The four duties that write.
const (
	KindUpdate     Kind = "update"
	KindDependency Kind = "dependency"
	KindCard       Kind = "card"
	KindJudgment   Kind = "judgment"
)

// maxLineBytes bounds one line, so a long evidence string cannot turn the log
// into a dump and one write stays one line.
const maxLineBytes = 600

const (
	dirPerm  = 0o700
	filePerm = 0o600
)

// Log appends to the file at Path.
type Log struct {
	Path string
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

// New returns the log under home, or nil when there is no absolute home: the
// log never falls back into the working directory.
func New(home string) *Log {
	if !filepath.IsAbs(home) {
		return nil
	}
	return &Log{Path: filepath.Join(home, ".nightgauge", "supervisor", "supervisor.log")}
}

// Append writes one "<UTC time> <kind>: <text>" line. Control characters in
// text become spaces and a long text is cut, so one call is always one line.
func (l *Log) Append(kind Kind, text string) error {
	if l == nil {
		return nil
	}
	dir := filepath.Dir(l.Path)
	if err := os.MkdirAll(dir, dirPerm); err != nil {
		return fmt.Errorf("supervisor log: %w", err)
	}
	if fi, err := os.Lstat(l.Path); err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("supervisor log: %s is not a regular file", l.Path)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("supervisor log: %w", err)
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	line := bound(oneLine(fmt.Sprintf("%s %s: %s", now().UTC().Format(time.RFC3339), kind, text))) + "\n"
	f, err := os.OpenFile(l.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, filePerm)
	if err != nil {
		return fmt.Errorf("supervisor log: %w", err)
	}
	if _, err := f.WriteString(line); err != nil {
		f.Close()
		return fmt.Errorf("supervisor log: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("supervisor log: %w", err)
	}
	return nil
}

// oneLine replaces everything that could break or disguise a line: controls,
// the Unicode line separators and format runes such as bidi overrides.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return ' '
		}
		return r
	}, s)
}

// bound cuts s to maxLineBytes on a rune boundary.
func bound(s string) string {
	if len(s) <= maxLineBytes {
		return s
	}
	const mark = "..."
	cut := maxLineBytes - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}
