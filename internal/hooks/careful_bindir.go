package hooks

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
)

// BinDirWriteVerbs are the commands that write, replace or remove a file named
// as an argument (dd through of=, curl -o, wget -O). The OpenCode permission
// globs (adapters/opencode_guard.go) and the careful gate's runtime resolver
// share this one list (#3622).
var BinDirWriteVerbs = []string{
	"cp", "mv", "ln", "install", "tee", "rsync",
	"dd", "curl", "wget", "rm", "unlink", "truncate", "chmod",
}

var binDirWriteVerbSet = func() map[string]bool {
	m := make(map[string]bool, len(BinDirWriteVerbs))
	for _, v := range BinDirWriteVerbs {
		m[v] = true
	}
	return m
}()

// BinDirFlagWriter is a command that writes a file inside a directory only
// under a flag (`sed -i`, `tar -C`). Globs are the fragments the OpenCode
// permission builder puts between the verb and a binDir form, as
// `*<verb><glob><form>*` (#3613).
type BinDirFlagWriter struct {
	Verb  string
	Globs []string
}

// BinDirFlagWriters are the flag-gated writers. They stay out of
// BinDirWriteVerbs: a plain write verb is denied whatever its flags, so
// `sed -n p` and `tar -tf` on a binDir file would be refused. The table drives
// the OpenCode globs (adapters/opencode_guard.go); binDirEval.dispatch parses
// each verb's flags itself, and TestBinDirFlagWritersDispatched requires a
// dispatch case for every row (#3613). The interpreters (interpreterVerbRE)
// are fail closed at runtime: any interpreter command naming binDir is denied
// (#3879, #3887). Python has a glob row here, anchored by a space before
// binDir; the other interpreter families are denied through
// BinDirInterpreterGlobs (#3890). The config is capped
// below Linux's 128 KiB environment-string limit (#3628), so perl's rename,
// link, system and backticks are left to the runtime gate.
//
// The globs see command text only: a `tar -P` / `unzip -:` command is denied
// when its text names binDir, and the runtime gate inspects the archive
// members, failing closed on an archive it cannot read (stdin, xz/zstd, a
// link member, past the caps). Accepted over-denies: a -P listing of a binDir
// archive, a perl one-liner using open that names binDir (#3877); a
// read-only `go -C DIR vet` (#3879).
//
// An `i` past the fourth letter of a perl/sed cluster (`-0777pi`) is pinned
// to a following space: an unpinned fragment would match a word such as
// `-ne 'print' DIR/x` (#3878). The pin spans words, so a sed/perl script
// with a word ending in i (`/api /p`) before binDir is denied too, accepted
// as fail-safe. A long cluster with a glued suffix (`-0777pi.bak`) is left
// to the runtime gate, as is an old-style tar P past the fourth letter
// (`tar xvzfP`).
//
// #3883: the runtime gate composes chained tar -C values, models
// TAR_OPTIONS, UNZIP and UNZIPOPT as leading options (denying a value it
// cannot model), checks zip members with `\` read as `/`, and reads perl's
// program from PERL5OPT/PERL5DB, a script file, or stdin. Any interpreter
// (perl, python, ruby, node, …) reading its program from stdin is denied when
// the command names binDir or NIGHTGAUGE_BIN. A `tar -P`/`unzip -:` extract
// in a script that runs another command, or a command substitution, is
// denied: that command may rewrite the archive after the
// inspection (TOCTOU). A rewrite by a process started by an earlier tool call
// is outside what one command's check can see, an accepted limit. None of
// these has a glob row; they are left to the runtime gate (#3628).
var BinDirFlagWriters = []BinDirFlagWriter{
	// sed's w command and s///w flag write the rest of the line (`w DIR/gh`,
	// `'wDIR/gh'`); a perl -e program can open() a binDir file (#3877). A form
	// is a path suffix, so a glob cannot pin w right before the path: any
	// `w ` before binDir in a sed command is denied (fail-safe), and a glued
	// w counts only after a quote, since `w/` occurs inside ordinary paths.
	// ?*-i* also takes --in-place and its abbreviations (--i). -*i takes i
	// at any cluster position before a space; a glued suffix past the third
	// letter (`-nrEi.bak`) is left to the runtime gate, which keeps the deny
	// list under the OpenCode config budget.
	// sed's e command and s///e flag run a command (#4164): `?*e *` takes
	// `'e cmd'`, `'1e cmd'` and an unquoted `s/a/b/e ` (and over-denies
	// `sed -e …` or any word ending in e before binDir, fail-safe like
	// `?*w *`); `e'`, `e"`, `e;` take a quoted script ending in e and
	// `s/a/b/e;p`; `'e`, `"e` take an e command opening the script. The quote
	// globs also deny any quoted argument starting or ending in e before binDir,
	// fail-safe as well. A flag
	// glued after e (`'s/a/b/ep'`) is left to the runtime gate (sedExecs).
	{Verb: "sed", Globs: []string{"?*-i*", "?*-?i*", "?*-??i*", "?*-*i *",
		"?*w *", "?*W *", "?*'w/*", "?*'W/*", "?*'w.*", "?*\"w/*", "?*\"w.*",
		"?*e *", "?*e'*", "?*e\"*", "?*e;*", "?*'e*", "?*\"e*"}},
	{Verb: "perl", Globs: []string{"?*-i*", "?*-?i*", "?*-??i*", "?*-*i *",
		"?*open*"}},
	// A cluster puts C or d up to four letters after the dash (`-xC`, `-xvC`,
	// `-od`); old-style tar puts C in its first word (`tar xC`).
	{Verb: "tar", Globs: []string{"?*-C*", "?*-?C*", "?*-??C*", "?*-???C*", "?*-????C*", "?*--di*", " ?C*", " ??C*", " ???C*", " ????C*",
		// -P/--absolute-names: members keep absolute and .. names (#3877).
		"?*-P*", "?*-?P*", "?*-??P*", "?*-???P*", "?*-????P*", "?*--ab*", " ?P*", " ??P*", " ???P*"}},
	// -: keeps ../ member components (#3877).
	{Verb: "unzip", Globs: []string{"?*-d*", "?*-?d*", "?*-??d*", "?*-???d*", "?*-:*", "?*-?:*", "?*-??:*", "?*-???:*"}},
	// go -C DIR moves every relative output into DIR (#3879).
	{Verb: "go", Globs: []string{"?*-o*", "?*-C*"}},
	// "* *" puts a space between python and binDir, so a bin dir under a
	// path such as /home/pythondev still runs (#3613, as #3890 for the rest).
	// A spelling with no literal space (`python3${IFS}-c…`, a tab) is left
	// to the runtime gate, which denies any interpreter naming binDir.
	{Verb: "python", Globs: []string{"* *"}},
}

// BinDirEnvWriters are environment variables that name a directory a later
// command writes into (`GOBIN=DIR go install`, `go env -w GOBIN=DIR`), or a
// file go writes and later reads its defaults from (GOENV) and default flags
// carrying -o (GOFLAGS). The OpenCode builder denies `*<glob>=*<form>*` for
// each entry, which are globs: `GO*` takes GOBIN, GOENV and GOFLAGS in one
// pattern per form, shorter than the GOBIN one it replaced, keeping the
// config under its size budget (#3627). It also refuses any other GO
// variable assigned in a command that names binDir after it, accepted as
// fail-safe (#3879, #3887).
var BinDirEnvWriters = []string{"GO*"}

// interpreterVerbRE matches the fail-closed interpreters: versioned python,
// ruby, node, nodejs and php (python3.12, node22, nodejs20), bun, deno, lua
// and luajit, awk and its gawk/mawk/nawk builds, osascript (#3879, #3887),
// and the Tcl interpreters tclsh, tclkit, jimsh and wish (versioned:
// tclsh8.6) and expect, whose `open FILE w` writes any file (#3885, #4164),
// and PowerShell (pwsh, pwsh7, pwsh-preview; #4164). It is anchored, so
// node_modules and expectations do not match.
var interpreterVerbRE = regexp.MustCompile(
	`^(python[0-9.]*|ruby[0-9.]*|node(js)?[0-9.]*|php[0-9.]*|bun|deno|lua(jit|[0-9.]*)|[gmn]?awk|osascript|tcl(sh|kit)[0-9.]*|jimsh[0-9.]*|wish[0-9.]*|expect|pwsh(-preview)?[0-9.]*)$`)

// BinDirInterpreterGlobs drive the OpenCode interpreter denies: each is an
// unanchored substring denied when a space and then a binDir form follow it,
// so one glob covers the versioned and variant names
// interpreterVerbRE matches (`node` takes nodejs and node22, `lua` takes
// luajit, `awk` takes gawk, mawk and nawk, `tcl` takes tclsh, tclsh8.6 and
// tclkit, `pwsh` takes pwsh-preview). Python is absent: its writer row
// already denies it. Being unanchored, `expect`, `wish` and `tcl` also deny a
// word containing them, such as TestExpect, wishlist or tcllib, before a
// binDir form, accepted as fail-safe like node_modules (#3885, #4164).
// TestBinDirInterpreterGlobsCoverVerbs ties the two (#3890).
var BinDirInterpreterGlobs = []string{
	"ruby", "node", "php", "bun", "deno", "lua", "awk", "osascript", "tcl", "jimsh", "wish", "expect", "pwsh",
}

// binDirEnvVar is the variable that names the stage's nightgauge binary.
const binDirEnvVar = "NIGHTGAUGE_BIN"

// binDirGuardActive reports whether the OpenCode bin-dir rule applies: only in
// an OpenCode stage with an absolute NIGHTGAUGE_BIN. It is independent of the
// careful lock (#3622).
func binDirGuardActive() (string, bool) {
	if os.Getenv("NIGHTGAUGE_ADAPTER") != "opencode" {
		return "", false
	}
	bin := os.Getenv(binDirEnvVar)
	if bin == "" || !filepath.IsAbs(bin) {
		return "", false
	}
	return bin, true
}

// shVal is one expanded shell value: ok is false when it could not be resolved
// statically, tainted when it derives from NIGHTGAUGE_BIN.
type shVal struct {
	val     string
	ok      bool
	tainted bool
}

// shStmt is one simple command: its raw words and its output redirection
// targets (raw).
type shStmt struct {
	words  []string
	redirs []string
}

type binDirEval struct {
	// execInputTool names the tool ("sed" or "perl") whose input line this
	// evaluator runs, or is empty (#4021, #4019).
	execInputTool string
	vars          map[string]shVal
	cwd           string
	cwdOK         bool
	cwdTaint      bool
	forms         []string
	mentions      bool
	depth         int
	// xargsFed makes the next statement gain the stdin item xargs appends
	// (set on an `xargs env -S` sub-run, consumed by its first statement).
	xargsFed bool
	denyVerb string
	denyWhat string
	// ledger records the GOENV files go consults and the paths the script
	// writes, and is the TOCTOU ledger for script files (#3893); shared by
	// clones, so a subshell or pipeline write counts (#3887).
	ledger *writeLedger
	// arch records `tar -P`/`unzip -:` extracts and the commands the script
	// runs; shared by clones, so a compound command that may rewrite an
	// inspected archive is seen (#3883).
	arch *archiveTrack
	// namesBin is set when the command text names a binDir form.
	namesBin bool
	// inRedirect is set when the command text has an input redirect (`< f`),
	// which lexShell drops, so a program read from it is never seen (#3883).
	inRedirect bool
	// command is the full command text.
	command string
}

// archiveTrack pairs archive inspections with the script's command count: an
// archive inspected when the hook runs can be rewritten by another command of
// the same script before the extract reads it (TOCTOU, #3883).
type archiveTrack struct {
	extracts []string // "verb archive"
	// progs are perl programs read from a file the script itself names
	// elsewhere, or from a pipe, so another command may supply them (#3883).
	progs []string
	// written are perl and sed script files that lie inside a write or
	// extract destination of an earlier command of the script, or follow a
	// write the guard could not resolve: the file read now is not the one
	// the program runs (TOCTOU, #3893).
	written []string
	cmds    int
}

// archiveNoop are builtins that run no program and so cannot rewrite an
// archive; they do not count as commands for the TOCTOU check.
var archiveNoop = map[string]bool{
	"cd": true, "pushd": true, "popd": true, "export": true, "local": true,
	"readonly": true, "declare": true, "typeset": true,
}

// goEnvModelled are the GOENV file variables the guard reads for a later go
// command (#3887).
var goEnvModelled = map[string]bool{"GOBIN": true, "GOPATH": true, "GOFLAGS": true, "GOENV": true}

// goEnvChanged records that a `go env -w`/`-u` of a modelled variable writes
// the effective GOENV file: a later go command in the script reads a file the
// guard has not seen, so it fails closed (#3887).
func (e *binDirEval) goEnvChanged() {
	if f, ok := e.goEnvFile(); !ok {
		return
	} else if f.ok && filepath.IsAbs(f.val) {
		e.ledger.writes = append(e.ledger.writes, f.val)
	} else {
		e.ledger.unresolved = true
	}
}

// writeLedger pairs the GOENV files a go command reads with every write the
// script makes, in any order: a loop, a background job or a later pipeline
// stage can write the file before go reads it (#3887). Its writes are
// append-only in evaluation order, so it is also the ledger a perl or sed
// script file read is checked against: the writes recorded so far are the
// ones an earlier command made (#3893).
type writeLedger struct {
	reads, writes []string
	// unresolved is set by a write whose target the guard cannot resolve
	// (`f=$(go env GOENV); echo … >> "$f"`).
	unresolved bool
}

// conflict returns a consulted GOENV file the script may write, or "".
// A write to the file or to any ancestor directory of it counts.
func (g *writeLedger) conflict() string {
	for _, r := range g.reads {
		if g.unresolved {
			return r
		}
		for _, w := range g.writes {
			if covers(r, w) {
				return r
			}
		}
	}
	return ""
}

// writtenBefore reports whether a write recorded so far may have replaced p:
// one to p or to an ancestor directory of it, or one the guard could not
// resolve (#3893).
func (g *writeLedger) writtenBefore(p string) bool {
	if g.unresolved {
		return true
	}
	if len(g.writes) == 0 {
		return false
	}
	reads := []string{filepath.Clean(p), resolveExisting(p)}
	for _, w := range g.writes {
		if coversForms(reads, w) {
			return true
		}
	}
	return false
}

// covers reports whether a write to w writes read: the same path, or an
// ancestor directory of it, over the cleaned and symlink-resolved forms.
func covers(read, w string) bool {
	return coversForms([]string{filepath.Clean(read), resolveExisting(read)}, w)
}

// coversForms is covers over the already computed forms of the read path.
func coversForms(reads []string, w string) bool {
	for _, rf := range reads {
		for _, wf := range []string{filepath.Clean(w), resolveExisting(w)} {
			if rf == wf || strings.HasPrefix(rf, strings.TrimSuffix(wf, string(filepath.Separator))+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// binDirWriteReason returns a deny reason when command writes inside the
// directory of binPath, or "" to allow. It is a conservative static evaluator:
// variables, quote concatenation, `cd`, static dirname/basename/pwd/realpath
// substitutions, redirections, `sh -c`, and heredoc bodies a shell reads as
// its script (`bash <<EOF`, `cat <<EOF | bash`) are resolved; bodies fed to
// other commands are ignored. Whatever it cannot
// resolve is denied only when it derives from NIGHTGAUGE_BIN (fail closed for
// that variable, open otherwise).
func binDirWriteReason(command, cwd, binPath string) string {
	dir := filepath.Clean(filepath.Dir(binPath))
	forms := []string{dir}
	if r, err := filepath.EvalSymlinks(dir); err == nil && r != dir {
		forms = append(forms, r)
	}
	e := &binDirEval{
		vars:     map[string]shVal{binDirEnvVar: {val: binPath, ok: true, tainted: true}},
		cwd:      cwd,
		cwdOK:    cwd != "" && filepath.IsAbs(cwd),
		forms:    forms,
		mentions: strings.Contains(command, binDirEnvVar),

		ledger: &writeLedger{},
		arch:   &archiveTrack{},
	}
	for _, f := range forms {
		e.namesBin = e.namesBin || strings.Contains(command, f)
	}
	e.command = command
	e.inRedirect = inputRedirectRe.MatchString(command)
	if e.cwdOK {
		e.vars["PWD"] = shVal{val: cwd, ok: true}
	}
	if e.run(command) {
		return e.denyVerb + " writes " + e.denyWhat + " inside " + binDirEnvVar + "'s directory " + dir
	}
	// A GOENV file go read and the script writes, in whatever order the
	// statements ran: go may read the written file (#3887).
	if f := e.ledger.conflict(); f != "" {
		return "go reads the GOENV file " + f + ", which the script writes, so its GOBIN, GOPATH and GOFLAGS cannot be modelled inside " + binDirEnvVar + "'s directory " + dir
	}
	// An archive inspected now may be rewritten by another command of the
	// same script before the extract reads it (#3883).
	// Command and process substitutions run too, but are never dispatched.
	subst := strings.Contains(command, "$(") || strings.ContainsAny(command, "`") ||
		strings.Contains(command, "<(") || strings.Contains(command, ">(")
	// A script file read after an earlier write that covers it, or after a
	// write or with a path the guard cannot resolve: an earlier command ran,
	// so no compound-command test applies (#3893).
	if len(e.arch.written) > 0 {
		return e.arch.written[0] + scriptTOCTOUReason + binDirEnvVar + " is " + dir
	}
	if len(e.arch.progs) > 0 && (e.arch.cmds > 1 || subst) {
		return e.arch.progs[0] + scriptTOCTOUReason + binDirEnvVar + " is " + dir
	}
	if len(e.arch.extracts) > 0 && (e.arch.cmds > 1 || subst) {
		return e.arch.extracts[0] + " extracts an archive inspected before a compound command that may rewrite it (TOCTOU) inside " + binDirEnvVar + "'s directory " + dir
	}
	return ""
}

// scriptTOCTOUReason follows the program ("perl x.pl") in a script-file
// TOCTOU denial.
const scriptTOCTOUReason = " runs a program another command of the same script may write (TOCTOU), where "

// run evaluates a script; true means deny (denyVerb/denyWhat set).
//
// The script's command text (heredoc bodies removed) is lexed and evaluated as
// one unit, so a statement spanning a heredoc opened inside `$( … )` stays
// whole. Then every heredoc body opened by a chunk that runs a shell reading
// its script from stdin (readsStdinScript) is evaluated as a script, with the
// state reached at that chunk. Unquoted delimiters: the outer shell expands the
// body with that state, so this is exact. Quoted ones: the inner shell expands
// it; it inherits NIGHTGAUGE_BIN, and using outer non-exported variables only
// over-approximates (fails closed). Every body of such a chunk is evaluated,
// even one feeding another command on the same line.
func (e *binDirEval) run(script string) bool {
	if e.depth > 4 {
		if e.mentions {
			return e.deny("a deeply nested script", "a command that names "+binDirEnvVar)
		}
		return false
	}
	chunks := splitHeredocs(script)
	texts := make([]string, len(chunks))
	for i, c := range chunks {
		texts[i] = c.text
	}
	for _, st := range lexShell(strings.Join(texts, "\n")) {
		if e.stmt(st) {
			return true
		}
	}
	for k, ch := range chunks {
		if len(ch.bodies) == 0 {
			continue
		}
		// State at this chunk: replay the text through it on a throwaway
		// clone (its decisions are already covered by the pass above).
		// The replay counts nothing: its statements ran in the pass above.
		pre := e.clone()
		pre.arch = &archiveTrack{}
		for _, st := range lexShell(strings.Join(texts[:k+1], "\n")) {
			pre.stmt(st)
		}
		stdinShell := false
		var chdirs []shVal
		for _, st := range lexShell(ch.text) {
			if stdinShell, chdirs = pre.readsStdinScript(st); stdinShell {
				break
			}
		}
		if !stdinShell {
			continue
		}
		e.arch.cmds-- // the shell itself; its body's commands count instead
		for _, body := range ch.bodies {
			sub := pre.clone()
			sub.arch = e.arch
			for _, c := range chdirs {
				sub.chdirLiteral(c)
			}
			sub.depth++
			if sub.run(body) {
				e.denyVerb, e.denyWhat = sub.denyVerb, sub.denyWhat
				return true
			}
		}
	}
	return false
}

// stdinScriptPaths are operands naming the shell's own standard input.
var stdinScriptPaths = map[string]bool{
	"-": true, "/dev/stdin": true, "/dev/fd/0": true, "/proc/self/fd/0": true,
}

// readsStdinScript reports whether st runs a shell (or source) that reads its
// script from standard input, so a heredoc on the line is executed, and the
// directories its wrappers move that shell to (`env -C DIR bash <<EOF`).
func (e *binDirEval) readsStdinScript(st shStmt) (bool, []shVal) {
	words := st.words
	i := 0
	for i < len(words) && assignRE.MatchString(words[i]) {
		i++
	}
	words = words[i:]
	argv := make([]shVal, len(words))
	for j, w := range words {
		argv[j] = e.expand(w)
	}
	argv, _, info := e.stripWrappers(argv, words)
	if s := info.split; s != nil {
		if !s.ok || strings.Contains(s.val, `\`) {
			return s.tainted || e.mentions, info.chdirs
		}
		for _, inner := range lexShell("env " + s.val + " " + strings.Join(info.splitRest, " ")) {
			if reads, cds := e.readsStdinScript(inner); reads {
				return true, append(slices.Clone(info.chdirs), cds...)
			}
		}
		return false, nil
	}
	if info.xargs && !info.hasReplace && len(argv) > 0 {
		argv = append(argv, shVal{}) // the stdin item xargs appends
	}
	return e.stdinScript(argv), info.chdirs
}

// stdinScript reports whether the stripped argv runs a shell (or source) that
// reads its script from standard input.
func (e *binDirEval) stdinScript(argv []shVal) bool {
	if len(argv) == 0 || !argv[0].ok {
		return false
	}
	verb := filepath.Base(argv[0].val)
	args := argv[1:]
	// An operand that cannot be resolved may be /dev/stdin: fail closed when
	// it derives from NIGHTGAUGE_BIN, open otherwise (ADR-002).
	unresolvedIsStdin := func(a shVal) bool { return a.tainted || e.mentions }
	if verb == "source" || verb == "." {
		if len(args) == 0 {
			return false
		}
		if !args[0].ok {
			return unresolvedIsStdin(args[0])
		}
		return stdinScriptPaths[args[0].val]
	}
	if !shellWrappers[verb] {
		return false
	}
	for j := 0; j < len(args); j++ {
		a := args[j]
		if !a.ok {
			return unresolvedIsStdin(a)
		}
		v := a.val
		switch {
		case v == "--":
			if j+1 >= len(args) {
				return true
			}
			if !args[j+1].ok {
				return unresolvedIsStdin(args[j+1])
			}
			return stdinScriptPaths[args[j+1].val]
		case v == "-":
			return true
		case v == "--rcfile" || v == "--init-file":
			j++ // takes a file value
		case strings.HasPrefix(v, "--"):
			continue // long option (--norc, --login, ...)
		case strings.HasPrefix(v, "-") || strings.HasPrefix(v, "+"):
			flags := v[1:]
			if strings.ContainsRune(flags, shellCommandLetter) {
				return false // -c script: stdin is data
			}
			if strings.ContainsRune(flags, shellStdinLetter) {
				return true
			}
			if strings.ContainsAny(flags, shellValueLetters) && j+1 < len(args) {
				j++ // -o option takes a value
			}
		default:
			return stdinScriptPaths[v]
		}
	}
	return true // no script operand: the shell reads its script from stdin
}

const (
	shellCommandLetter = 'c'  // -c SCRIPT: stdin is data, not the script
	shellStdinLetter   = 's'  // -s: read the script from stdin
	shellValueLetters  = "oO" // -o/-O OPTION take a value
)

func (e *binDirEval) deny(verb, what string) bool {
	e.denyVerb, e.denyWhat = verb, what
	return true
}

var assignRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=`)

func (e *binDirEval) stmt(st shStmt) bool {
	fed := e.xargsFed
	e.xargsFed = false
	for _, r := range st.redirs {
		if e.checkTarget("a redirection", e.expand(r)) {
			return true
		}
	}
	words := st.words
	// Leading assignments: a bare assignment sets the variable; one that
	// prefixes a command only reaches that command's environment.
	i := 0
	for i < len(words) && assignRE.MatchString(words[i]) {
		i++
	}
	if i == len(words) {
		for _, w := range words {
			e.assign(w)
		}
		return false
	}
	prefix := words[:i]
	words = words[i:]

	argv := make([]shVal, len(words))
	for j, w := range words {
		argv[j] = e.expand(w)
	}
	argv, rawArgs, info := e.stripWrappers(argv, words)
	if len(prefix) == 0 {
		return e.wrapped(argv, rawArgs, info, fed)
	}
	// The command sees its prefix assignments (`GOBIN=DIR go install`);
	// later statements do not (#3879).
	c := e.clone()
	for _, w := range prefix {
		c.assign(w)
	}
	if c.wrapped(argv, rawArgs, info, fed) {
		e.denyVerb, e.denyWhat = c.denyVerb, c.denyWhat
		return true
	}
	return false
}

// wrapped applies what the stripped wrappers do to the inner command — their
// chdirs, NAME=value assignments, output files, `env -S` string and the xargs
// stdin item — then evaluates it. Chdirs and assignments apply to a clone, so
// they never leak to later statements.
func (e *binDirEval) wrapped(argv []shVal, rawArgs []string, info wrapInfo, fed bool) bool {
	ev := e
	if len(info.chdirs) > 0 || len(info.assigns) > 0 {
		ev = e.clone()
		for _, a := range info.assigns {
			name, val, _ := strings.Cut(a.val, "=")
			ev.vars[name] = shVal{val: val, ok: true, tainted: a.tainted}
		}
	}
	denied := func() bool {
		if ev != e {
			e.denyVerb, e.denyWhat = ev.denyVerb, ev.denyWhat
		}
		return true
	}
	applied := 0
	for _, o := range info.outputs {
		for ; applied < o.after; applied++ {
			ev.chdirLiteral(info.chdirs[applied])
		}
		if ev.checkTarget(o.verb, o.val) {
			return denied()
		}
	}
	for ; applied < len(info.chdirs); applied++ {
		ev.chdirLiteral(info.chdirs[applied])
	}
	xargsFed := fed || info.xargs && !info.hasReplace
	if info.split != nil {
		s := *info.split
		// env -S has its own escapes (`\_` separates words); a string using
		// them is not re-lexed as shell, so it is unresolved.
		if !s.ok || strings.Contains(s.val, `\`) {
			if s.tainted || e.mentions {
				return e.deny("env -S", "an unresolved split string")
			}
			return false
		}
		// env re-parses the split words as its own argv, then the rest.
		sub := ev.clone()
		sub.depth++
		sub.xargsFed = xargsFed
		if sub.run("env " + s.val + " " + strings.Join(info.splitRest, " ")) {
			e.denyVerb, e.denyWhat = sub.denyVerb, sub.denyWhat
			return true
		}
		return false
	}
	if len(argv) == 0 {
		return false
	}
	if xargsFed {
		// xargs appends its stdin items: one more operand nobody can resolve.
		argv = append(argv, shVal{})
		rawArgs = append(rawArgs, "")
	}
	if ev.dispatch(argv, rawArgs) {
		return denied()
	}
	return false
}

// dispatch evaluates one stripped simple command.
func (e *binDirEval) dispatch(argv []shVal, rawArgs []string) bool {
	if !argv[0].ok {
		e.arch.cmds++
		// An unresolved verb could be any write verb: deny when the command
		// derives from NIGHTGAUGE_BIN, allow otherwise.
		for _, a := range argv {
			if a.tainted {
				return e.deny("an unresolved command", "an argument derived from "+binDirEnvVar)
			}
		}
		if e.mentions {
			return e.deny("an unresolved command", "a command that names "+binDirEnvVar)
		}
		return false
	}
	verb := filepath.Base(argv[0].val)
	args := argv[1:]
	if !archiveNoop[verb] {
		e.arch.cmds++
	}
	switch verb {
	case "export", "local", "readonly", "declare", "typeset":
		for _, w := range rawArgs[1:] {
			if assignRE.MatchString(w) {
				e.assign(w)
			}
		}
		return false
	case "cd", "pushd":
		e.cd(args)
		return false
	case "popd":
		e.cwdOK = false
		return false
	case "sed", "perl":
		if inPlace(verb, args) {
			for _, a := range args {
				if a.ok && strings.HasPrefix(a.val, "-") {
					continue
				}
				if e.checkTarget(verb+" -i", a) {
					return true
				}
			}
		}
		if verb == "sed" {
			targets, files, scripts, inputs, order, nullData := sedArgs(args)
			for _, f := range files {
				if e.sedScriptFile(f) {
					return true
				}
			}
			// sed joins its -e scripts and -f files, in argument order and
			// with newlines, into one script, so they are checked joined
			// (#4034), -f files alone or several included (#4047); an
			// unresolved script alone.
			execs := false
			joined := shVal{ok: true}
			var parts []string
			for _, sc := range scripts {
				if !sc.ok {
					if e.sedInlineExec(sc) {
						return true
					}
					execs = true
				}
			}
			for _, pt := range order {
				if !pt.v.ok {
					continue
				}
				if !pt.file {
					parts = append(parts, pt.v.val)
					joined.tainted = joined.tainted || pt.v.tainted
					continue
				}
				if stdinScriptPaths[pt.v.val] {
					continue
				}
				b, read, deny := e.readScriptFile(sedVerb, pt.v)
				if deny {
					return true
				}
				if read {
					parts = append(parts, string(b))
				}
			}
			// The joined script also feeds sedInputs, so a -f script
			// that executes has its inputs read too (#4037).
			if len(parts) > 0 {
				joined.val = strings.Join(parts, "\n")
				if e.sedInlineExec(joined) {
					return true
				}
				execs = execs || sedExecs(joined.val)
			}
			if execs && e.sedInputs(joined, inputs, nullData) {
				return true
			}
			for _, t := range targets {
				if e.checkTarget("sed w", t) {
					return true
				}
			}
			return false
		}
		return e.perlProgram(args)
	case "tar", "unzip", "go":
		if verb != "go" {
			var deny bool
			if args, deny = e.envOptions(verb, args); deny {
				return true
			}
		}
		for _, t := range e.flagWriterTargets(verb, args) {
			if e.checkTarget(verb, t) {
				return true
			}
		}
		switch verb {
		case "tar":
			if o := parseTar(args); o.extract && o.absolute {
				for _, a := range o.archive {
					e.arch.extracts = append(e.arch.extracts, "tar -P "+a.val)
				}
				if len(o.archive) == 0 {
					e.arch.extracts = append(e.arch.extracts, "tar -P -")
				}
				return e.tarAbsolute(o)
			}
		case "unzip":
			if o := parseUnzip(args); o.dotdot && !o.readOnly {
				e.arch.extracts = append(e.arch.extracts, "unzip -: "+o.archive.val)
				return e.unzipDotDot(o)
			}
		}
		return false
	}
	if interpreterVerbRE.MatchString(verb) {
		return e.interpreter(verb, args)
	}
	if shellWrappers[verb] {
		for j := 0; j < len(args); j++ {
			a := args[j].val
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a, 'c') && j+1 < len(args) {
				s := args[j+1]
				if !s.ok {
					if s.tainted || e.mentions {
						return e.deny(verb+" -c", "an unresolved script")
					}
					return false
				}
				e.arch.cmds-- // the inner script's commands count instead
				sub := e.clone()
				sub.depth++
				if sub.run(s.val) {
					e.denyVerb, e.denyWhat = sub.denyVerb, sub.denyWhat
					return true
				}
				return false
			}
		}
		return false
	}
	switch verb {
	case "eval", "source", ".":
		for _, a := range args {
			if a.tainted || !a.ok && e.mentions {
				return e.deny(verb, "a script derived from "+binDirEnvVar)
			}
		}
		if verb == "eval" {
			var parts []string
			for _, a := range args {
				if !a.ok {
					return false
				}
				parts = append(parts, a.val)
			}
			sub := e.clone()
			sub.depth++
			if sub.run(strings.Join(parts, " ")) {
				e.denyVerb, e.denyWhat = sub.denyVerb, sub.denyWhat
				return true
			}
		}
		return false
	}
	if !binDirWriteVerbSet[verb] {
		return false
	}
	for _, t := range writeTargets(verb, args) {
		if e.checkTarget(verb, t) {
			return true
		}
	}
	return false
}

func (e *binDirEval) clone() *binDirEval {
	c := *e
	c.vars = make(map[string]shVal, len(e.vars))
	for k, v := range e.vars {
		c.vars[k] = v
	}
	return &c
}

func (e *binDirEval) assign(w string) {
	eq := strings.IndexByte(w, '=')
	e.vars[w[:eq]] = e.expand(w[eq+1:])
}

func (e *binDirEval) cd(args []shVal) {
	var ops []shVal
	for _, a := range args {
		if a.ok && strings.HasPrefix(a.val, "-") && a.val != "-" {
			continue
		}
		ops = append(ops, a)
	}
	if len(ops) == 0 {
		if _, home := e.lookup("HOME"); home.ok {
			e.cwd, e.cwdOK, e.cwdTaint = home.val, true, home.tainted
		} else {
			e.cwdOK = false
		}
		return
	}
	if t := ops[0]; t.ok && t.val == "-" {
		e.cwdOK = false
		return
	}
	e.chdirLiteral(ops[0])
}

// chdirLiteral moves the cwd to t taken as a literal path (no `cd` option
// parsing, no `-`): what `env -C DIR` and `sudo -D DIR` do.
func (e *binDirEval) chdirLiteral(t shVal) {
	if !t.ok {
		e.cwdOK = false
		e.cwdTaint = e.cwdTaint || t.tainted
		return
	}
	p := t.val
	if !filepath.IsAbs(p) {
		if !e.cwdOK {
			e.cwdTaint = e.cwdTaint || t.tainted
			return
		}
		p = filepath.Join(e.cwd, p)
	}
	e.cwd, e.cwdOK, e.cwdTaint = filepath.Clean(p), true, e.cwdTaint || t.tainted
}

// inPlace reports whether sed's or perl's arguments edit files in place: a
// short cluster holding `i` (`-i`, `-pi`, `-i.bak`), or sed's `--in-place`
// or an abbreviation of it (`--in`, #3879).
func inPlace(verb string, args []shVal) bool {
	for _, a := range args {
		if !a.ok {
			continue
		}
		if _, _, ok := longPrefix(a.val, "--in-place", 3); verb == "sed" && ok {
			return true
		}
		if strings.HasPrefix(a.val, "-") && !strings.HasPrefix(a.val, "--") && strings.ContainsRune(a.val, 'i') {
			return true
		}
	}
	return false
}

// sedValueLetters are sed's short options that take a value.
const sedValueLetters = "efl"

// sedSubstFlagLetters are the s command's flags, which may precede its w flag.
const sedSubstFlagLetters = "gpiImMe"

// sedPart is one -e script or -f file in argument order: sed joins them all,
// with newlines, into one script (#4034).
type sedPart struct {
	v    shVal
	file bool
}

// sedArgs returns the files sed's script writes with its w/W command or the
// s command's w flag (#3877), the script files sed reads with -f/--file
// (#3893), and the inline scripts themselves, whose e command and s///e flag
// run a shell (sedInlineExec, #3885). The inline script is every
// -e/--expression value, else the first operand when no -f is given. Target
// extraction is broad: a target only matters when it resolves inside binDir.
// Script files are read and checked wherever they are (sedScriptFile).
// inputs are the operands sed reads its pattern space from (#4021): every
// operand, less the first when it is taken as the script; `-` and those
// after `--` included. order is every -e script and -f file in argument
// order. nullData is -z/--null-data/--zero-terminated: sed then reads its
// input as NUL-separated records, not lines (#4047).
func sedArgs(args []shVal) (targets, files, scripts, inputs []shVal, order []sedPart, nullData bool) {
	haveFile, opts := false, true
	var operands []shVal
	for j := 0; j < len(args); j++ {
		a := args[j]
		if opts && a.ok && a.val == "--" {
			opts = false
			continue
		}
		if !opts || !a.ok || !strings.HasPrefix(a.val, "-") || a.val == "-" {
			operands = append(operands, a)
			continue
		}
		v := a.val
		if strings.HasPrefix(v, "--") {
			_, _, null := longPrefix(v, "--null-data", 3)
			_, _, zero := longPrefix(v, "--zero-terminated", 3)
			nullData = nullData || null || zero
			if val, has, ok := longPrefix(v, "--expression", 3); ok {
				if has {
					scripts = append(scripts, shVal{val: val, ok: true, tainted: a.tainted})
				} else if j+1 < len(args) {
					j++
					scripts = append(scripts, args[j])
				}
				if len(scripts) > 0 {
					order = append(order, sedPart{v: scripts[len(scripts)-1]})
				}
			} else if val, has, ok := longPrefix(v, "--file", 3); ok {
				haveFile = true
				if has {
					files = append(files, shVal{val: val, ok: true, tainted: a.tainted})
				} else if j+1 < len(args) {
					j++
					files = append(files, args[j])
				}
				if len(files) > 0 {
					order = append(order, sedPart{v: files[len(files)-1], file: true})
				}
			}
			continue
		}
		letter, val, needNext, flags := scanShortCluster(v, sedValueLetters)
		nullData = nullData || strings.IndexByte(flags, 'z') >= 0
		if letter == 0 {
			continue
		}
		var t shVal
		if needNext {
			if j+1 >= len(args) {
				continue
			}
			j++
			t = args[j]
		} else {
			t = shVal{val: val, ok: true, tainted: a.tainted}
		}
		switch letter {
		case 'e':
			scripts = append(scripts, t)
			order = append(order, sedPart{v: t})
		case 'f':
			haveFile = true
			files = append(files, t)
			order = append(order, sedPart{v: t, file: true})
		}
	}
	inputs = operands
	if len(scripts) == 0 && !haveFile && len(operands) > 0 {
		scripts = append(scripts, operands[0])
		order = append(order, sedPart{v: operands[0]})
		inputs = operands[1:]
	}
	for _, s := range scripts {
		if !s.ok {
			targets = append(targets, s)
			continue
		}
		for _, f := range sedWriteFiles(s.val) {
			targets = append(targets, shVal{val: f, ok: true, tainted: s.tainted})
		}
	}
	return targets, files, scripts, inputs, order, nullData
}

// sedExecVerb labels denials from an inline sed script that runs a shell.
const sedExecVerb = "sed e"

// sedInlineExec fails closed on an inline sed script whose e command or s///e
// flag runs a shell (#3885). The shell command comes from the script or, for a
// bare e and the s///e flag, from the pattern space, which sed reads from its
// input; so, as interpreter does for a program read from stdin, an executing
// script is denied whenever the command names binDir or NIGHTGAUGE_BIN, and
// when it runs from a cwd inside binDir (perlProgram's rule). A script the
// guard cannot resolve is denied in a command naming either, and from a cwd
// inside binDir, since it may execute there (#4021). A script that
// does not execute is left to the w/W target checks, so reading or matching
// the bin dir stays allowed. An executing script is then checked by
// sedExecShell. sed's -e scripts and -f files reach it joined, so a -f
// script is judged as the same inline script is (#4047); sedScriptFile
// keeps its own naming and w-target checks on each file.
func (e *binDirEval) sedInlineExec(sc shVal) bool {
	if sc.ok && !sedExecs(sc.val) {
		return false
	}
	what := "a script"
	if !sc.ok {
		what = "an unresolved script"
	}
	if e.mentions || e.namesBin || sc.tainted {
		return e.deny(sedExecVerb, what+" in a command naming binDir or "+binDirEnvVar)
	}
	if sc.ok && e.sedExecShell(sedExecVerb, "a script", sc.val) {
		return true
	}
	if e.cwdOK && e.inside(e.cwd) || !e.cwdOK && e.cwdTaint {
		return e.deny(sedExecVerb, what+" run from the cwd "+e.cwd)
	}
	return false
}

// sedInputLineMax bounds the records the guard evaluates from one input of an
// executing sed script or perl -n/-p loop (execInputs); an input with more is
// denied rather than walked.
const sedInputLineMax = 4096

// sedInputs inspects the input of an executing or unresolved inline sed
// script (#4021): a bare e and the s///e flag run the pattern space, which
// sed reads from its input operands or stdin. stdin is handled as perl's
// program from stdin. Each input file is read, never run: one that cannot be
// read is denied, as is one naming binDir or NIGHTGAUGE_BIN, or one a line of
// which the guard's shell evaluation denies. An input another command of the
// script names may be written first, so it is tracked as perl's script is.
// Input lines are evaluated only at the top level: a line evaluated from an
// input that itself reads an input file is denied, so a self-referencing
// input cannot multiply the work per nesting level.
//
// A script that starts a command an input line completes (s/^/cp x $HO/e
// over a line ME/bin/gh) is judged on the completed text (#4037): when the
// joined script resolves and parses, sedModel runs from each input line, and
// every text it emits is evaluated like the line itself. When that model is
// not evaluated, or the script does not parse, the command is denied
// (#4047). One sedModelBudget bounds the whole command; past it the command
// is denied. Under nullData each input is split into NUL-separated records,
// not lines, as sed -z reads it (#4047).
func (e *binDirEval) sedInputs(script shVal, inputs []shVal, nullData bool) bool {
	var parsed *sedParsed
	if script.ok {
		sp, ok := sedParse(script.val)
		if !ok {
			sp = sedParsed{unparsed: true}
		}
		parsed = &sp
	}
	sep := "\n"
	if nullData {
		sep = "\x00"
	}
	budget := sedModelBudget
	stdin := len(inputs) == 0
	for _, in := range inputs {
		if in.ok && stdinScriptPaths[in.val] {
			stdin = true
		}
	}
	if stdin {
		if e.mentions || e.namesBin {
			return e.deny(sedExecVerb, stdinProgramReason)
		}
		if e.inRedirect {
			return e.deny(sedExecVerb, inputRedirectReason)
		}
		e.arch.progs = append(e.arch.progs, sedExecVerb+" -")
	}
	var each func(p, line string) bool
	if parsed != nil {
		each = func(p, line string) bool { return e.sedInputCompleted(p, line, parsed, &budget) }
	}
	return e.execInputs(sedExecVerb, sedTool, inputs, sep, each)
}

// execInputs reads the input-file operands of a program that runs its input
// (sed's executing script, #4021; perl's executing -n/-p loop, #4019), never
// running them. stdin operands are skipped: the caller judges stdin. An input
// is denied when it cannot be resolved or read, names binDir or
// NIGHTGAUGE_BIN, has sedInputLineMax records or more, or has a record the
// guard's shell evaluation denies; records are split on any byte of seps.
// each, when set, is called after a record's own evaluation passes. An input
// another command of the script names may be written first, so it is tracked
// as perl's script is. Records are evaluated only at the top level: a record
// evaluated from an input of sed or perl that itself reads an input file is
// denied, so a self-referencing input cannot multiply the work per level.
func (e *binDirEval) execInputs(verb, tool string, inputs []shVal, seps string, each func(p, line string) bool) bool {
	isSep := func(r rune) bool { return strings.ContainsRune(seps, r) }
	for _, in := range inputs {
		if in.ok && stdinScriptPaths[in.val] {
			continue
		}
		if e.depth > 0 && e.execInputTool != "" {
			return e.deny(verb, "an input read from another "+e.execInputTool+" input")
		}
		if in.ok && strings.Count(e.command, filepath.Base(in.val)) > 1 {
			e.arch.progs = append(e.arch.progs, verb+" "+in.val)
		}
		e.scriptWritten(verb, in)
		b, read, deny := e.readScriptFile(verb, in)
		if deny {
			return true
		}
		p := e.archivePath(in)
		if p == "" {
			return e.deny(verb, "an unresolved input")
		}
		if !read {
			return e.deny(verb, "an input "+p+" that cannot be read")
		}
		if bytes.Contains(b, []byte(binDirEnvVar)) {
			return e.deny(verb, "an input "+p+" naming "+binDirEnvVar)
		}
		for _, form := range e.forms {
			if bytes.Contains(b, []byte(form)) {
				return e.deny(verb, "an input "+p+" naming "+form)
			}
		}
		n := 0
		for _, r := range seps {
			n += bytes.Count(b, []byte(string(r)))
		}
		if n >= sedInputLineMax {
			return e.deny(verb, "an input "+p+" with too many lines to inspect")
		}
		for _, line := range strings.FieldsFunc(string(b), isSep) {
			if strings.TrimSpace(line) == "" {
				continue
			}
			sub := e.clone()
			sub.depth++
			sub.execInputTool = tool
			if sub.run(line) {
				e.denyVerb, e.denyWhat = sub.denyVerb, sub.denyWhat
				return true
			}
			if each != nil && each(p, line) {
				return true
			}
		}
	}
	return false
}

// sedTool names sed in execInputs' nested-input denial; perl uses perlVerb.
const sedTool = "sed"

// sedInputRunCost is charged to sedInputs' budget for each text it
// evaluates, on top of the text's length, so the bound covers evaluation.
const sedInputRunCost = 256

// sedInputCompleted evaluates what the parsed script runs when its pattern
// space starts as the input line (#4037), and denies as sedExecVerb a text
// naming binDir or NIGHTGAUGE_BIN, or one the guard's shell evaluation denies,
// naming the input p and the completed command's own deny reason. When the
// model is not evaluated, or the script was not parsed, the command is denied
// (#4047): a command the model leaves pending (h, G, x, N and the like) may
// assemble what runs from text no check sees whole. Every text is charged to
// budget; past it the command is denied.
func (e *binDirEval) sedInputCompleted(p, line string, parsed *sedParsed, budget *int) bool {
	tooLarge := func() bool {
		return e.deny(sedExecVerb, "an input "+p+" too large to model")
	}
	if parsed.unparsed {
		return e.deny(sedExecVerb, "an input "+p+sedUnevaluatedReason)
	}
	texts, evaluated := sedModel(line, parsed.cmds, budget)
	if *budget < 0 {
		return tooLarge()
	}
	for _, text := range texts {
		if strings.TrimSpace(text) == "" || text == line {
			continue
		}
		if *budget -= len(text) + sedInputRunCost; *budget < 0 {
			return tooLarge()
		}
		if e.sedInputText(p, text) {
			return true
		}
	}
	if !evaluated {
		return e.deny(sedExecVerb, "an input "+p+sedUnevaluatedReason)
	}
	return false
}

// sedInputText denies a text an input p completes when it names binDir or
// NIGHTGAUGE_BIN, or the guard's shell evaluation denies it.
func (e *binDirEval) sedInputText(p, text string) bool {
	what := "an input " + p + " completing a command"
	if strings.Contains(text, binDirEnvVar) {
		return e.deny(sedExecVerb, what+" naming "+binDirEnvVar)
	}
	for _, form := range e.forms {
		if strings.Contains(text, form) {
			return e.deny(sedExecVerb, what+" naming "+form)
		}
	}
	sub := e.clone()
	sub.depth++
	sub.execInputTool = sedTool
	if sub.run(text) {
		return e.deny(sedExecVerb, what+": "+sub.denyVerb+" "+sub.denyWhat)
	}
	return false
}

// sedExecShell denies an executing sed script (#3885) whose shell text,
// once sed's escapes are decoded, names binDir or NIGHTGAUGE_BIN, or whose
// e command text or s///e replacement the guard's shell evaluation denies,
// as it does sh -c's script: $HOME, ~, quote splicing and command
// substitution resolve there. A bare e or an s///e whose replacement only
// completes a command read from sed's input is judged here on the script,
// and by sedInputs on the text each input line completes (#4037).
// The texts include what sedModel finds a bare e or s///e runs from the
// modelled pattern space (#4034). When a command the model cannot evaluate
// precedes one (h H g G x n N D b t T, an s it cannot model, a passed cap), or
// the script does not parse, the script is denied whatever it names (#4047):
// the hold space and the like can assemble the bin dir from fragments.
func (e *binDirEval) sedExecShell(verb, what, script string) bool {
	if !sedExecs(script) {
		return false
	}
	plain := sedUnescape(script)
	if strings.Contains(plain, binDirEnvVar) {
		return e.deny(verb, what+" naming "+binDirEnvVar)
	}
	for _, form := range e.forms {
		if strings.Contains(plain, form) {
			return e.deny(verb, what+" naming "+form)
		}
	}
	texts, evaluated := sedShellTexts(script)
	for _, text := range texts {
		sub := e.clone()
		sub.depth++
		if sub.run(text) {
			e.denyVerb, e.denyWhat = sub.denyVerb, sub.denyWhat
			return true
		}
	}
	if !evaluated {
		return e.deny(verb, what+sedUnevaluatedReason)
	}
	return false
}

// sedShellTexts returns the shell text each e command (the rest of its line,
// raw and decoded) and each s command carrying the e flag (its decoded
// replacement) runs, and what sedModel finds a bare e or s///e runs from the
// modelled pattern space (#4034). evaluated reports whether the model
// evaluated every command before each of them; a script sedParse cannot read
// is not evaluated, and falls back to sedShellTextsBytes, which fails closed.
//
// The byte scan's texts are always added, so a mis-parse can only add checks.
// A bare e runs a pattern space earlier commands built, and an unevaluated
// command may build it, so in either case each s replacement and a/i/c text,
// and their concatenation in script order, is checked too.
func sedShellTexts(script string) (out []string, evaluated bool) {
	out = sedShellTextsBytes(script)
	p, ok := sedParse(script)
	if !ok {
		return out, false
	}
	add := func(t string) {
		if strings.TrimSpace(t) != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	for _, t := range p.texts {
		add(t)
	}
	budget := sedModelBudget
	texts, evaluated := sedModel("", p.cmds, &budget)
	for _, t := range texts {
		add(t)
	}
	if p.bareExec || !evaluated {
		for _, t := range p.repls {
			add(t)
		}
		add(strings.Join(p.repls, ""))
		add(strings.Join(p.repls, " "))
	}
	return out, evaluated
}

// sedShellTextsBytes is sedShellTexts' fallback for a script sedParse cannot
// read. It uses the word-boundary rule sedExecsBytes does, and also reads
// every e and every s with no skipping, so a mis-parse cannot hide one.
func sedShellTextsBytes(script string) []string {
	var out []string
	bounds := sedCmdBoundaries(script)
	for i := 0; i < len(script); i++ {
		c := script[i]
		if i > 0 && isSedWordByte(script[i-1]) && !bounds[i] {
			continue
		}
		switch c {
		case 's':
			repl, flags, end, ok := sedSubst(script, i)
			if !ok {
				continue
			}
			if strings.ContainsRune(flags, 'e') && strings.TrimSpace(repl) != "" {
				out = append(out, repl)
			}
			i = end - 1
		case 'e':
			text, end := sedEText(script, i)
			out = sedAddText(out, text)
			i = end
		}
	}
	// Fail closed: an s inside a regex address can mis-parse as a substitution
	// and hide a later e command or s///e, so every e that sedExecs counts
	// contributes the rest of its line and every s that parses contributes
	// its e-flagged replacement, with no skipping.
	for i := 0; i < len(script); i++ {
		if script[i] == 's' {
			// Every s that parses, wherever it sits: a letter delimiter
			// (sx^xcmdxe) puts it after a word byte (#4020).
			repl, flags, _, ok := sedSubst(script, i)
			if ok && strings.ContainsRune(flags, 'e') && strings.TrimSpace(repl) != "" &&
				!slices.Contains(out, repl) {
				out = append(out, repl)
			}
			continue
		}
		if script[i] != 'e' || i > 0 && isSedWordByte(script[i-1]) && !bounds[i] {
			continue
		}
		text, _ := sedEText(script, i)
		out = sedAddText(out, text)
	}
	return out
}

// sedEText returns the text of the e command at script[i], the rest of its
// line, read from the next line after an e\ continuation (#4034), and the
// index of the newline that ends it.
func sedEText(script string, i int) (text string, end int) {
	j := i + 1
	for j < len(script) && (script[j] == ' ' || script[j] == '\t') {
		j++
	}
	if j+1 < len(script) && script[j] == '\\' && script[j+1] == '\n' {
		j += 2
	}
	end = strings.IndexByte(script[j:], '\n')
	if end < 0 {
		end = len(script)
	} else {
		end += j
	}
	return strings.TrimSpace(script[j:end]), end
}

// sedAddText appends text and its sedUnescape decoding to out, each once
// and only when not blank (#4034).
func sedAddText(out []string, text string) []string {
	for _, t := range []string{text, sedUnescape(text)} {
		if strings.TrimSpace(t) != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	return out
}

// sedSubst parses the s command at script[i]: its decoded replacement, its
// flag letters, and the index after them. ok is false when script[i] does not
// start a complete s command.
func sedSubst(script string, i int) (repl, flags string, end int, ok bool) {
	_, raw, flags, end, ok := sedSubstParts(script, i)
	if !ok {
		return "", "", 0, false
	}
	return sedUnescape(raw), flags, end, true
}

// sedSubstParts parses the s command at script[i] as sedSubst does, but
// returns its regex and replacement undecoded: only a backslash before the
// delimiter is removed (#4034).
func sedSubstParts(script string, i int) (pat, repl, flags string, end int, ok bool) {
	if i+1 >= len(script) {
		return "", "", "", 0, false
	}
	delim := script[i+1]
	if delim == '\\' || delim == '\n' || delim == ' ' || delim == ';' {
		return "", "", "", 0, false
	}
	var parts [2]string
	j := i + 2
	for k := 0; k < 2; k++ {
		var b strings.Builder
		for ; j < len(script) && script[j] != delim; j++ {
			if script[j] == '\\' && j+1 < len(script) {
				if script[j+1] != delim {
					b.WriteByte('\\')
				}
				j++
			}
			b.WriteByte(script[j])
		}
		if j >= len(script) {
			return "", "", "", 0, false
		}
		parts[k] = b.String()
		j++
	}
	f := j
	for j < len(script) && strings.IndexByte(sedSubstFlagLetters, script[j]) >= 0 || j < len(script) && script[j] >= '0' && script[j] <= '9' {
		j++
	}
	return parts[0], parts[1], script[f:j], j, true
}

// sedUnescape decodes sed's backslash escapes as GNU sed does in a
// replacement: \xHH, \oNNN and \dNNN are the byte, \cX is control-X, \n and
// \t are newline and tab, \U and \L convert case until \E, \u and \l
// convert the next character (#4034), and any other escaped byte is itself
// (so \/ is /). & and \1-\9 are left as & and the digit; sedExpand
// substitutes them.
func sedUnescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	return sedExpand(s, nil)
}

// sedExecs reports whether script may run a shell: an e command or an s
// command carrying the e flag. A script sedParse reads is answered from its
// parse, so a letter delimiter (szxzcmdze) counts and a path such as /home
// does not; any other script falls back to sedExecsBytes, which fails closed.
func sedExecs(script string) bool {
	if p, ok := sedParse(script); ok {
		return p.execs
	}
	return sedExecsBytes(script)
}

// sedExecsBytes is sedExecs' fallback: an e not preceded by a letter other
// than an s-command flag (so `ge` counts and `ye` does not), an e at a
// sedCmdBoundaries position (\xaxe), and any parsable s whose flags carry e
// wherever it sits (sx^xcmdxe) (#4020). It is broad, as sedWriteFiles' is: it
// only matters with a binDir condition.
func sedExecsBytes(script string) bool {
	bounds := sedCmdBoundaries(script)
	for i := 0; i < len(script); i++ {
		if script[i] == 'e' && (i == 0 || !isSedWordByte(script[i-1]) || bounds[i]) {
			return true
		}
		if script[i] == 's' {
			if _, flags, _, ok := sedSubst(script, i); ok && strings.ContainsRune(flags, 'e') {
				return true
			}
		}
	}
	return false
}

// sedCmdBoundaries reports, for each byte position, whether a command or flag
// letter may follow a letter there (#4020): where each parsable s command's
// flags start and end, so a letter delimiter (sxaxbxe) does not hide them, and
// after each \cREc address's closing delimiter (\xaxe). It scans every s and \
// with no word-byte skip and skips no byte, so a backslash it misreads as an
// address cannot hide an s after it: it fails closed. A position it reports
// overrides isSedWordByte in the byte rules.
func sedCmdBoundaries(script string) []bool {
	bounds := make([]bool, len(script)+1)
	for i := 0; i < len(script); i++ {
		switch script[i] {
		case 's':
			if _, flags, end, ok := sedSubst(script, i); ok {
				bounds[end-len(flags)] = true
				bounds[end] = true
			}
		case '\\':
			if i+1 >= len(script) || script[i+1] == '\\' || script[i+1] == '\n' {
				continue
			}
			delim := script[i+1]
			j := i + 2
			for ; j < len(script) && script[j] != '\n' && script[j] != delim; j++ {
				if script[j] == '\\' {
					j++
				}
			}
			if j < len(script) && script[j] == delim {
				bounds[j+1] = true
			}
		}
	}
	return bounds
}

// sedParsed is what sedParse reads from a sed script: whether it executes a
// shell and the shell text each e command and s///e replacement runs.
type sedParsed struct {
	execs bool
	texts []string
	// bareExec is set by an e command with no text, which runs the
	// pattern space; repls holds every s replacement and a/i/c text that
	// may have built it.
	bareExec bool
	repls    []string
	// unparsed marks a script sedParse could not read, which
	// sedInputCompleted denies (#4047).
	unparsed bool
	// cmds is every command in script order, for sedModel (#4034).
	cmds []sedCmd
}

// sedParse reads script as GNU sed does (#3885): commands separated by ;,
// newline or braces, each with up to two addresses (a line number, first~step,
// $, /re/ or \cREc, with I/M flags, +N and ~N after a comma, and !). It
// records every e command and every s command whose flags carry e; s and y
// accept any delimiter. ok is false for a command or form it does not know,
// and the caller then falls back to the byte rules, which fail closed.
func sedParse(script string) (p sedParsed, ok bool) {
	n := len(script)
	i := 0
	skipBlank := func() {
		for i < n && (script[i] == ' ' || script[i] == '\t') {
			i++
		}
	}
	// toEOL reads to the end of the line. Only a, i and c text continues
	// past a backslash-newline; comments, filenames and e text end at the
	// first newline, as in GNU sed.
	toEOL := func(cont bool) string {
		start := i
		for i < n && script[i] != '\n' {
			if cont && script[i] == '\\' && i+1 < n {
				i++
			}
			i++
		}
		return script[start:i]
	}
	// blocks holds, for each open {, whether its commands run conditionally.
	var blocks []bool
	regex := func(delim byte) bool {
		for i < n && script[i] != delim {
			if script[i] == '\\' {
				i++
			}
			if i < n && script[i] == '\n' {
				return false
			}
			i++
		}
		if i >= n {
			return false
		}
		i++
		return true
	}
	addr := func() (bool, bool) {
		switch {
		case i < n && script[i] >= '0' && script[i] <= '9':
			for i < n && (script[i] >= '0' && script[i] <= '9' || script[i] == '~') {
				i++
			}
		case i < n && script[i] == '$':
			i++
		case i < n && script[i] == '/':
			i++
			if !regex('/') {
				return false, false
			}
		case i+1 < n && script[i] == '\\':
			d := script[i+1]
			if d == '\n' || d == '\\' {
				return false, false
			}
			i += 2
			if !regex(d) {
				return false, false
			}
		default:
			return false, true
		}
		for i < n && (script[i] == 'I' || script[i] == 'M') {
			i++
		}
		return true, true
	}
	inBlock := func() bool { return len(blocks) > 0 && blocks[len(blocks)-1] }
	for {
		for i < n && strings.IndexByte(" \t\n;{}", script[i]) >= 0 {
			switch script[i] {
			case '{':
				blocks = append(blocks, inBlock())
			case '}':
				if len(blocks) > 0 {
					blocks = blocks[:len(blocks)-1]
				}
			}
			i++
		}
		if i >= n {
			return p, true
		}
		if script[i] == '#' {
			toEOL(false)
			continue
		}
		had, good := addr()
		if !good {
			return p, false
		}
		if had && i < n && script[i] == ',' {
			i++
			if i < n && (script[i] == '+' || script[i] == '~') {
				i++
				for i < n && script[i] >= '0' && script[i] <= '9' {
					i++
				}
			} else if a, g := addr(); !a || !g {
				return p, false
			}
		}
		skipBlank()
		neg := false
		for i < n && script[i] == '!' {
			neg = true
			i++
			skipBlank()
		}
		if i >= n {
			return p, false
		}
		c := script[i]
		i++
		cmd := sedCmd{name: c, cond: had || neg || inBlock()}
		switch c {
		case '{':
			blocks = append(blocks, cmd.cond)
			continue
		case '}':
			if len(blocks) > 0 {
				blocks = blocks[:len(blocks)-1]
			}
			continue
		case '=', 'd', 'D', 'g', 'G', 'h', 'H', 'n', 'N', 'p', 'P', 'x', 'z', 'F':
		case 'l', 'L', 'q', 'Q':
			skipBlank()
			for i < n && script[i] >= '0' && script[i] <= '9' {
				i++
			}
		case 'e':
			skipBlank()
			// e\ continues on the next line, as a, i and c do (#4034).
			if i+1 < n && script[i] == '\\' && script[i+1] == '\n' {
				i += 2
			}
			p.execs = true
			cmd.text = strings.TrimSpace(toEOL(false))
			p.cmds = append(p.cmds, cmd)
			if cmd.text != "" {
				p.texts = append(p.texts, cmd.text)
				if plain := sedUnescape(cmd.text); plain != cmd.text {
					p.texts = append(p.texts, plain)
				}
			} else {
				p.bareExec = true
			}
			continue
		case 'a', 'i', 'c':
			// GNU sed drops the blanks before one-line text, and the
			// backslash-newline before a\ text.
			skipBlank()
			cmd.text = sedUnescape(strings.TrimPrefix(toEOL(true), "\\\n"))
			p.cmds = append(p.cmds, cmd)
			p.repls = append(p.repls, cmd.text)
			continue
		case 'r', 'R', 'w', 'W':
			toEOL(false)
			continue
		case 'b', 't', 'T', ':', 'v':
			// A label ends at ;, newline or blank, as in GNU sed; what
			// follows must be a separator, or the parse fails closed.
			skipBlank()
			for i < n && strings.IndexByte("; \t\n", script[i]) < 0 {
				i++
			}
		case 's':
			pat, raw, flags, end, sok := sedSubstParts(script, i-1)
			if !sok {
				return p, false
			}
			cmd.pat, cmd.repl, cmd.flags = pat, raw, flags
			repl := sedUnescape(raw)
			i = end
			p.repls = append(p.repls, repl)
			if strings.ContainsRune(flags, 'e') {
				p.execs = true
				if strings.TrimSpace(repl) != "" {
					p.texts = append(p.texts, repl)
				}
			}
			if i < n && script[i] == 'w' {
				p.cmds = append(p.cmds, cmd)
				toEOL(false)
				continue
			}
		case 'y':
			if i >= n || script[i] == '\\' || script[i] == '\n' {
				return p, false
			}
			d := script[i]
			i++
			src := i
			if !regex(d) {
				return p, false
			}
			dst := i
			if !regex(d) {
				return p, false
			}
			cmd.pat = sedYSide(script[src:dst-1], d)
			cmd.repl = sedYSide(script[dst:i-1], d)
		default:
			return p, false
		}
		p.cmds = append(p.cmds, cmd)
		skipBlank()
		if i < n && strings.IndexByte(";\n}#", script[i]) < 0 {
			return p, false
		}
	}
}

// sedUnevaluatedReason ends a denial by the fail-closed rule of sedExecShell
// and sedInputCompleted (#4047).
const sedUnevaluatedReason = " that executes after a command the guard cannot evaluate"

// sedVerb labels denials from a sed script file.
const sedVerb = "sed -f"

// sedScriptTargetMax bounds the w/W targets the guard checks from one sed
// script file; a file with more is denied rather than walked (#3893).
const sedScriptTargetMax = 256

// sedScriptFile reads a sed -f script file (#3893) and checks the files its
// w/W commands and s///w flags write. A script that names binDir or
// NIGHTGAUGE_BIN is denied, as perl's is: sed's e command runs a shell. A
// script read from stdin is handled as perl's: denied when the command names
// binDir or NIGHTGAUGE_BIN, tracked as a piped program otherwise. A script
// path the guard cannot resolve is denied when the command names either. An
// executing script is checked by sedExecShell once, joined with sed's other
// -e scripts and -f files under the sed e verb (#4047), so a bin-dir path
// written with sed escapes or spelled through $HOME is denied (#3885).
func (e *binDirEval) sedScriptFile(f shVal) bool {
	if f.ok && stdinScriptPaths[f.val] {
		if e.mentions || e.namesBin {
			return e.deny(sedVerb, stdinProgramReason)
		}
		if e.inRedirect {
			return e.deny(sedVerb, inputRedirectReason)
		}
		e.arch.progs = append(e.arch.progs, sedVerb+" -")
		return false
	}
	// As perl's base-name check: another command naming the same file may
	// write it before sed reads it, in whatever order they run (#3883).
	if f.ok && strings.Count(e.command, filepath.Base(f.val)) > 1 {
		e.arch.progs = append(e.arch.progs, sedVerb+" "+f.val)
	}
	e.scriptWritten(sedVerb, f)
	if e.archivePath(f) == "" && (e.mentions || e.namesBin) {
		return e.deny(sedVerb, "a script that cannot be resolved in a command naming binDir")
	}
	b, read, deny := e.readScriptFile(sedVerb, f)
	if deny || !read {
		return deny
	}
	p := e.archivePath(f)
	if bytes.Contains(b, []byte(binDirEnvVar)) {
		return e.deny(sedVerb, "a script "+p+" naming "+binDirEnvVar)
	}
	for _, form := range e.forms {
		if bytes.Contains(b, []byte(form)) {
			return e.deny(sedVerb, "a script "+p+" naming "+form)
		}
	}
	targets := sedWriteFiles(string(b))
	if len(targets) > sedScriptTargetMax {
		return e.deny(sedVerb, "a script "+p+" with too many w commands to inspect")
	}
	for _, w := range targets {
		if e.checkTarget("sed w", shVal{val: w, ok: true, tainted: f.tainted}) {
			return true
		}
	}
	return false
}

// scriptWritten records a perl or sed script file inside a destination an
// earlier command wrote or extracted into, or read after a write the guard
// could not resolve (#3893). A script path that cannot be resolved counts
// as written once anything was written. Writes evaluated after the read (a
// loop's next pass, a background job started before them) are not seen here;
// the base-name check perl and sed apply covers only a writer that names the
// script file.
func (e *binDirEval) scriptWritten(verb string, op shVal) {
	p := e.archivePath(op)
	if p == "" && (e.ledger.unresolved || len(e.ledger.writes) > 0) ||
		p != "" && e.ledger.writtenBefore(p) {
		e.arch.written = append(e.arch.written, verb+" "+op.val)
	}
}

// sedWriteFiles returns the filename after each w/W in script that is not
// part of a word, or that follows an s command's flags or a \cREc address
// (sedCmdBoundaries): the rest of its line, leading blanks trimmed.
func sedWriteFiles(script string) []string {
	var out []string
	bounds := sedCmdBoundaries(script)
	off := 0
	for _, line := range strings.Split(script, "\n") {
		base := off
		off += len(line) + 1
		for i := 0; i < len(line); i++ {
			if line[i] != 'w' && line[i] != 'W' {
				continue
			}
			if i > 0 && isSedWordByte(line[i-1]) && !bounds[base+i] {
				continue
			}
			if f := strings.TrimLeft(line[i+1:], " \t"); f != "" {
				out = append(out, f)
			}
		}
	}
	return out
}

// isSedWordByte reports a byte that makes a following w part of a word
// rather than a command: a letter that is not an s-command flag.
func isSedWordByte(c byte) bool {
	if strings.IndexByte(sedSubstFlagLetters, c) >= 0 {
		return false
	}
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c == '_'
}

// perlProgram fails closed on a perl program, as interpreter does (#3877,
// #3879, #3883): rename, link, symlink, sysopen, mkdir, system, backticks,
// qx and File::Copy write as surely as open, so a program that names binDir or
// derives from NIGHTGAUGE_BIN is denied, and so is any program run from a cwd
// inside binDir. The program sources covered are -e/-E text, PERL5OPT and
// PERL5DB, a script file operand (read, never run, up to scriptFileMax), and
// stdin (`perl <<EOF`, `perl -`, `… | perl`), which is denied when the
// command names binDir or NIGHTGAUGE_BIN anywhere. A script fed by input
// redirection (`perl < f.pl`) is not read: lexShell drops input redirects, an
// accepted limit. A -e program's argument derived from NIGHTGAUGE_BIN is
// denied, as interpreter denies ruby's and node's (#3885).
//
// A -n/-p loop (perlOpts) runs its program once per input record with the
// record in $_, so a program that can run its input (perlRunsInputRE) executes
// input data the -e text never shows (#4019). Such a program, or an unresolved
// one, is judged by perlLoopInput, as sed's executing script is by sedInputs.
// A script file operand gets the same rule, with the loop set by the command
// line or the script's #! switches and its inputs after the script (#4160).
// A program that rewrites $_ before running it is caught only when its own
// text names a binDir form: an accepted limit.
func (e *binDirEval) perlProgram(args []shVal) bool {
	const verb = "perl -e"
	cwdInside := e.cwdOK && e.inside(e.cwd) || !e.cwdOK && e.cwdTaint
	for _, name := range []string{"PERL5OPT", "PERL5DB"} {
		v, set := e.envVar(name)
		if !set {
			continue
		}
		if v.tainted || !v.ok && e.mentions {
			return e.deny(perlVerb, name+" derived from "+binDirEnvVar)
		}
		for _, f := range e.forms {
			if v.ok && strings.Contains(v.val, f) {
				return e.deny(perlVerb, name+" naming "+f)
			}
		}
	}
	opts := perlOpts(args)
	runsInput := false
	for _, prog := range opts.progs {
		if !prog.ok {
			runsInput = true
			if prog.tainted || e.mentions {
				return e.deny(verb, "an unresolved program derived from "+binDirEnvVar)
			}
			// An unresolved program may write anywhere from a cwd inside
			// binDir, as sed's unresolved script (#4021).
			if cwdInside {
				return e.deny(verb, "an unresolved program run from the cwd "+e.cwd)
			}
			continue
		}
		if prog.tainted {
			return e.deny(verb, "a program derived from "+binDirEnvVar)
		}
		runsInput = runsInput || perlRunsInputRE.MatchString(prog.val)
		for _, f := range e.forms {
			if strings.Contains(prog.val, f) {
				return e.deny(verb, "a file under "+f)
			}
		}
		if cwdInside {
			return e.deny(verb, "a program run from the cwd "+e.cwd)
		}
	}
	if len(opts.progs) > 0 {
		// An argument derived from NIGHTGAUGE_BIN is a path the program
		// may write through $ARGV, as interpreter treats ruby's and node's
		// (#3885). A literal binDir argument stays allowed: the program
		// text, checked above, decides whether perl only reads it.
		for _, a := range args {
			if a.tainted {
				return e.deny(verb, "an argument derived from "+binDirEnvVar)
			}
		}
		if opts.loop && runsInput {
			return e.perlLoopInput(verb, opts.inputs, opts.seps)
		}
		return false
	}
	if e.interpreter("perl", args) {
		return true
	}
	// The script operand comes from perlOpts' walk, as the loop inputs do, so
	// a clustered option's separate value (-wI dir) is never read
	// as the script (#4161).
	op, ok := shVal{}, len(opts.inputs) > 0
	if ok {
		op = opts.inputs[0]
	}
	if !ok || op.ok && stdinScriptPaths[op.val] {
		if e.mentions || e.namesBin {
			return e.deny(perlVerb, stdinProgramReason)
		}
		// A program piped or redirected in from a file is never seen: a
		// redirect is denied, a pipe counts as a compound command (#3883).
		if e.inRedirect {
			return e.deny(perlVerb, inputRedirectReason)
		}
		// Tracked even beside a heredoc: another perl of the command may
		// read a pipe; a lone heredoc runs one command and passes.
		e.arch.progs = append(e.arch.progs, "perl -")
		return false
	}
	// The script is inspected now; another command of the same script may
	// write it before perl reads it (TOCTOU, #3883).
	// Only a script the command names twice (written, copied or moved by
	// another of its commands) is tracked, so `make && perl gen.pl` passes.
	// Counted by base name, so `./w.pl` and `w.pl` are one file.
	if op.ok && strings.Count(e.command, filepath.Base(op.val)) > 1 {
		e.arch.progs = append(e.arch.progs, "perl "+op.val)
	}
	e.scriptWritten(perlVerb, op)
	texts, read, deny := e.perlScript(op)
	if deny {
		return true
	}
	// A loop set on the command line or by the script's #! switches runs the
	// script once per record, as it runs -e text (#4160). An unread script
	// may run its input, as an unresolved -e program may.
	loop, seps, inputs := opts.loop, opts.seps, opts.inputs
	// Any of the script's texts may be the one perl runs (perlScriptTexts).
	runs := !read
	for _, t := range texts {
		sl, nul := perlShebangLoop(t, opts.skip)
		loop = loop || sl
		if nul {
			seps = perlRecordSepsNUL // splits a command-line loop too
		}
	}
	if !loop {
		return false
	}
	for _, t := range texts {
		runs = runs || perlRunsInputRE.Match(t)
	}
	if !runs {
		return false
	}
	// inputs[0] is the script; the loop reads perl's @ARGV after it.
	if len(inputs) > 0 {
		inputs = inputs[1:]
	}
	return e.perlLoopInput(perlVerb, inputs, seps)
}

// perlShebangLoop reports whether a script's #! line, whose interpreter word
// names perl, carries switches that set a -n/-p loop (perl honours them), and
// whether they hold any -0 (NUL separators, fail-closed, as perlRecordSepsNUL).
// b is one of perlScriptTexts; a UTF-8 BOM left on it is skipped, as perl
// skips one. Under -x (skip) it uses the first #! line naming perl, wherever
// it is (#4160).
func perlShebangLoop(b []byte, skip bool) (loop, nul bool) {
	b = bytes.TrimPrefix(b, []byte(utf8BOM))
	for len(b) > 0 {
		line := b
		rest := []byte(nil)
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			line, rest = b[:i], b[i+1:]
		}
		if bytes.HasPrefix(line, []byte("#!")) && bytes.Contains(line, []byte("perl")) {
			return perlShebangOpts(string(line[2:]))
		}
		if !skip {
			return false, false
		}
		b = rest
	}
	return false, false
}

// perlShebangOpts runs perlOpts over the switches after a #! line's perl word.
// It walks every word, so a separate -I value (all words up to the next "-",
// as perl reads it) is consumed and does not hide a later -n, and then only
// the words starting with "-", so a stray word does not end the walk. A loop
// in either counts (fail-closed, #4161).
func perlShebangOpts(line string) (loop, nul bool) {
	words := strings.Fields(line)
	k := -1
	for i, w := range words {
		if strings.Contains(w, "perl") {
			k = i
			break
		}
	}
	if k < 0 {
		return false, false
	}
	var all, dashed []shVal
	for _, w := range words[k+1:] {
		v := shVal{val: w, ok: true}
		if strings.HasPrefix(w, "-") {
			dashed = append(dashed, v)
		} else if n := len(all); n > 0 && !strings.HasPrefix(all[n-1].val, "-") {
			all[n-1].val += " " + w
			continue
		}
		all = append(all, v)
	}
	for _, ws := range [][]shVal{all, dashed} {
		o := perlOpts(ws)
		loop = loop || o.loop
		nul = nul || o.seps == perlRecordSepsNUL
	}
	return loop, nul
}

// perlRunsInputRE matches perl program text that can run the text it reads
// (#4019): system, exec, qx, readpipe, eval, a 2-arg open, sysopen, do FILE,
// require, a backtick, and a substitution whose flags hold two e (s///ee).
// It over-matches (open used for a read, a do block): the rule it feeds only
// fires in a command naming binDir or NIGHTGAUGE_BIN, over an input it can
// read, on a stdin redirected from a file, or on any other stdin in a compound
// command (#4161), so a false positive fails closed. A piped loop holding a
// harmless do block is refused: an accepted over-deny.
var perlRunsInputRE = regexp.MustCompile("`" +
	`|\b(system|exec|qx|readpipe|eval|open|sysopen|do|require)\b` +
	`|[^\w\s]\w*e\w*e\w*\s*($|[;}])`)

// Character sets and record separators for perlOpts (perlrun).
const (
	perlOctalDigits  = "01234567"
	perlHexDigits    = "0123456789abcdefABCDEF"
	perlDigits       = "0123456789"
	perlUnicodeFlags = "IOESioDALa\n\r"
	perlWordChars    = "_0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	perlLDigitsMax   = 3 // octal digits -l reads, plus a leading 0
	perlSpace        = " \t\n\r\f\v"
	// perlRecordSeps splits a loop's input into lines; perlRecordSepsNUL
	// also splits on NUL, for any -0 (fail-closed).
	perlRecordSeps    = "\n"
	perlRecordSepsNUL = "\n\x00"
)

// perlOptScan is what perlOpts reads from a perl command line. loop is set by
// -n or -p, and by -a and -F, which imply -n. seps holds the record
// separators: "\n", plus NUL for any -0 (fail-closed). progs are the -e/-E
// programs in order. inputs are the operands after the options: the loop's
// input when progs is not empty, or the script and then its input (#4160).
// skip reports -x, which skips the script's text to its first #!…perl line.
type perlOptScan struct {
	loop   bool
	seps   string
	progs  []shVal
	inputs []shVal
	skip   bool
}

// perlOpts is the one parser of perl's option clusters (#4019, #4161). It
// reads a cluster option by option, so a letter inside an option's value (the
// I of -CI) can neither hide nor forge an option. The rules are those perl
// 5.34 was observed to follow:
//   - e E I take the rest of the cluster, or the next argument (M m too: perl
//     refuses a separate module name, so reading one is harmless);
//   - x takes the rest of the cluster, V one starting with ":";
//   - i F take the text up to whitespace;
//   - d takes a rest starting with ":" or "=", after an optional t;
//   - D takes the word characters after it;
//   - 0 and l take octal digits (l at most three after a leading 0);
//   - C takes digits, or flag letters with any newlines and CRs among them;
//   - 0x takes hex digits only when they end the argument; otherwise it is -0
//     and then -x.
//
// After spaces the cluster goes on only past a "-" ('-i.bak -ne'); any other
// text there is dropped, as is the text after any other whitespace. Any other
// "-" in a cluster ends the options, as "--" does (-w-, -w-e). Any other
// character is an option without a value.
func perlOpts(args []shVal) (o perlOptScan) {
	o.seps = perlRecordSeps
	span := func(s, set string) int { return len(s) - len(strings.TrimLeft(s, set)) }
	upToSpace := func(s string) int {
		if n := strings.IndexAny(s, perlSpace); n >= 0 {
			return n
		}
		return len(s)
	}
	for j := 0; j < len(args); j++ {
		a := args[j]
		if !a.ok || !strings.HasPrefix(a.val, "-") || a.val == "-" {
			o.inputs = args[j:]
			return o
		}
		if a.val == "--" {
			o.inputs = args[j+1:]
			return o
		}
		if strings.HasPrefix(a.val, "--") {
			continue
		}
		letters := a.val[1:]
	cluster:
		for i := 0; i < len(letters); i++ {
			rest := letters[i+1:]
			switch letters[i] {
			case 'n', 'p', 'a':
				o.loop = true
			case 'F':
				o.loop = true
				i += upToSpace(rest)
			case 'i':
				i += upToSpace(rest)
			case 'e', 'E', 'I', 'M', 'm':
				v := shVal{val: rest, ok: true, tainted: a.tainted}
				if rest == "" {
					if j+1 == len(args) {
						break cluster
					}
					j++
					v = args[j]
				}
				if c := letters[i]; c == 'e' || c == 'E' {
					o.progs = append(o.progs, v)
				}
				break cluster
			case 'x':
				o.skip = true
				break cluster
			case 'V':
				if strings.HasPrefix(rest, ":") {
					break cluster
				}
			case ' ':
				i += span(rest, " ") + 1
				if i == len(letters) || letters[i] != '-' {
					break cluster
				}
			case '\t', '\n', '\r', '\f', '\v':
				break cluster
			case '-':
				o.inputs = args[j+1:]
				return o
			case 'd':
				if v := strings.TrimPrefix(rest, "t"); v != "" && (v[0] == ':' || v[0] == '=') {
					break cluster
				}
			case 'D':
				i += span(rest, perlWordChars)
			case '0':
				o.seps = perlRecordSepsNUL
				if hex, ok := strings.CutPrefix(rest, "x"); ok {
					o.skip = o.skip || hex == "" || span(hex, perlHexDigits) < len(hex)
					break cluster
				}
				i += span(rest, perlOctalDigits)
			case 'l':
				digits := perlLDigitsMax
				if strings.HasPrefix(rest, "0") {
					digits++
				}
				i += min(span(rest, perlOctalDigits), digits)
			case 'C':
				if n := span(rest, perlDigits); n > 0 {
					i += n
				} else {
					i += span(rest, perlUnicodeFlags)
				}
			}
		}
	}
	return o
}

// perlLoopInput judges the input of a -n/-p loop whose program can run it, or
// is unresolved (#4019), on the rule sed's executing script follows (#4021): a
// command naming binDir or NIGHTGAUGE_BIN is denied, wherever its input comes
// from, so `printf 'cp x DIR/gh' | perl -ne system` is. stdin redirected from
// a file is denied, as that file is never seen. A piped stdin is tracked in
// arch.progs, as sed's is: the pipe makes a compound command, which is denied
// as TOCTOU, since its writer may read a file another command changes (#4161).
// It is tracked even beside a heredoc, as `perl -` is; a lone heredoc passes.
// Input-file operands are read by execInputs, as sed's are.
func (e *binDirEval) perlLoopInput(verb string, inputs []shVal, seps string) bool {
	if e.mentions || e.namesBin {
		return e.deny(verb, "a -n/-p program running its input in a command naming binDir or "+binDirEnvVar)
	}
	stdin := len(inputs) == 0
	for _, in := range inputs {
		if in.ok && stdinScriptPaths[in.val] {
			stdin = true
		}
	}
	if stdin {
		if e.inRedirect {
			return e.deny(verb, inputRedirectReason)
		}
		e.arch.progs = append(e.arch.progs, verb+" -")
	}
	return e.execInputs(verb, perlVerb, inputs, seps, nil)
}

// inputRedirectRe matches an input redirect (`< f`, `0< f`), not a heredoc,
// herestring or process substitution.
var inputRedirectRe = regexp.MustCompile(`(^|[^<])<[^<(&]`)

// perlVerb labels denials from perl's non -e program sources.
const perlVerb = "perl"

// inputRedirectReason is the denial for a program read from an input redirect.
const inputRedirectReason = "a program read from an input redirect"

// stdinProgramReason is the denial for an interpreter program read from stdin.
const stdinProgramReason = "a program read from stdin in a command naming binDir"

// scriptFileMax caps how much of a perl or sed script file the guard reads.
const scriptFileMax = 1 << 20

// perlScript reads a perl script operand (never runs it) and denies one that
// names binDir or NIGHTGAUGE_BIN. It returns the script's texts
// (perlScriptTexts) and whether it was read, for the -n/-p loop rule (#4160).
func (e *binDirEval) perlScript(op shVal) (texts [][]byte, read, deny bool) {
	raw, read, deny := e.readScriptFile(perlVerb, op)
	if deny || !read {
		return nil, read, deny
	}
	texts = perlScriptTexts(raw)
	for _, name := range append([]string{binDirEnvVar}, e.forms...) {
		for _, t := range texts {
			if bytes.Contains(t, []byte(name)) {
				return texts, read, e.deny(perlVerb, "a script "+e.archivePath(op)+" naming "+name)
			}
		}
	}
	return texts, read, false
}

// perlScriptTexts returns the texts perl may read a script as (#4161), each
// checked on its own (fail-closed), without duplicates:
//   - the text decoded by its BOM;
//   - the raw bytes, which -x scans for a #! line whatever BOM comes first;
//   - each of those without NULs, so BOM-less UTF-16 and UTF-32 ASCII reads as
//     ASCII. The copy with NULs stays: -x skips a `#!/bin/pe\0rl` decoy line.
func perlScriptTexts(raw []byte) [][]byte {
	texts := [][]byte{raw}
	if b := perlDecodeScript(raw); !bytes.Equal(b, raw) {
		texts = append(texts, b)
	}
	for _, t := range texts {
		if bytes.IndexByte(t, 0) >= 0 {
			texts = append(texts, bytes.ReplaceAll(t, []byte{0}, nil))
		}
	}
	return texts
}

// utf8BOM is the byte order mark perl skips at the start of a UTF-8 script.
const utf8BOM = "\xEF\xBB\xBF"

// perlDecodeScript returns a script's text as UTF-8 (#4161): a UTF-8 BOM is
// dropped, and a UTF-32 (checked first) or UTF-16 BOM, big- or little-endian,
// decodes the rest. A truncated trailing unit is dropped and an invalid code
// point becomes U+FFFD. Text with no BOM is returned as it is. perl refuses
// UTF-32; it is decoded only so the guard fails closed on its text.
func perlDecodeScript(b []byte) []byte {
	var width int
	var order binary.ByteOrder
	switch {
	case bytes.HasPrefix(b, []byte(utf8BOM)):
		return b[len(utf8BOM):]
	case bytes.HasPrefix(b, []byte{0, 0, 0xFE, 0xFF}):
		width, order = 4, binary.BigEndian
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE, 0, 0}):
		width, order = 4, binary.LittleEndian
	case bytes.HasPrefix(b, []byte{0xFE, 0xFF}):
		width, order = 2, binary.BigEndian
	case bytes.HasPrefix(b, []byte{0xFF, 0xFE}):
		width, order = 2, binary.LittleEndian
	default:
		return b
	}
	b = b[width:]
	out := make([]byte, 0, len(b))
	if width == 4 {
		for ; len(b) >= 4; b = b[4:] {
			out = utf8.AppendRune(out, rune(order.Uint32(b)))
		}
		return out
	}
	units := make([]uint16, 0, len(b)/2)
	for ; len(b) >= 2; b = b[2:] {
		units = append(units, order.Uint16(b))
	}
	for _, r := range utf16.Decode(units) {
		out = utf8.AppendRune(out, r)
	}
	return out
}

// readScriptFile reads a perl or sed script file operand, never running it,
// up to scriptFileMax (#3893). read is false when there is nothing to inspect
// and deny is false: an unresolved or unreadable file is denied only when it
// derives from NIGHTGAUGE_BIN, the cwd is unknown and tainted, or (for an
// unreadable one) the command names binDir or NIGHTGAUGE_BIN.
func (e *binDirEval) readScriptFile(verb string, op shVal) (b []byte, read, deny bool) {
	p := e.archivePath(op)
	if p == "" {
		if op.tainted || !e.cwdOK && e.cwdTaint {
			return nil, false, e.deny(verb, "a script that cannot be resolved")
		}
		return nil, false, false
	}
	// Non-blocking and regular-only, as readGoEnvFile: a FIFO must not hang
	// the hook.
	fh, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if op.tainted || !e.cwdOK && e.cwdTaint || e.mentions || e.namesBin {
			return nil, false, e.deny(verb, "a script "+p+" that cannot be read: "+err.Error())
		}
		return nil, false, false
	}
	defer fh.Close()
	if fi, err := fh.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, false, e.deny(verb, "a script "+p+" that is not a regular file")
	}
	b, err = io.ReadAll(io.LimitReader(fh, scriptFileMax+1))
	if err != nil || len(b) > scriptFileMax {
		return nil, false, e.deny(verb, "a script "+p+" that cannot be inspected (unreadable or over 1 MiB)")
	}
	return b, true, false
}

// firstOperand is the first argument that is not an option: an interpreter's
// script operand. Options with a separate value are not modelled, so their
// value counts as the operand (fail-safe for the stdin check).
func firstOperand(args []shVal) (shVal, bool) {
	for _, a := range args {
		if a.ok && a.val == "--" {
			continue
		}
		if !a.ok || !strings.HasPrefix(a.val, "-") || a.val == "-" {
			return a, true
		}
	}
	return shVal{}, false
}

// flagWriterTargets returns the paths tar, unzip and go write under their
// flags (#3613): tar's C option or --directory (or "." when it extracts without
// one) and its archive when it creates one, unzip's d option (or "." unless it
// only lists or tests), and go's targets (goTargets).
func (e *binDirEval) flagWriterTargets(verb string, args []shVal) []shVal {
	switch verb {
	case "tar":
		return tarTargets(args)
	case "unzip":
		return unzipTargets(args)
	}
	return e.goTargets(args)
}

// tarValueLetters are tar's short options that take a value; in a dash
// cluster the first of them consumes the rest of the token or the next word.
const tarValueLetters = "fbCTXgKNLVH"

// tarCreateLetters are tar's modes that write the archive named by f: create,
// append and update.
const tarCreateLetters = "cru"

// longPrefix reports whether arg is name, or a getopt_long abbreviation of it
// at least minLen characters long, with or without an `=value`.
func longPrefix(arg, name string, minLen int) (val string, hasVal, ok bool) {
	n, v, has := strings.Cut(arg, "=")
	if len(n) < minLen || !strings.HasPrefix(name, n) {
		return "", false, false
	}
	return v, has, true
}

// tarOpts is what parseTar reads from tar's arguments: the write targets
// flagWriterTargets reports, plus the `-P` extract state, the archives, the
// extract directories and the member operands (#3877).
type tarOpts struct {
	targets  []shVal
	extract  bool
	absolute bool
	archive  []shVal
	dirs     []shVal
	operands []shVal
	// ignoreZeros is -i/--ignore-zeros: members past a zero block are read.
	ignoreZeros bool
	// rewrite is --transform/--xform: member names are rewritten, so the
	// archive's own names say nothing about where they land.
	rewrite bool
}

// base is the directory a member is extracted relative to: the last C value,
// composed with the earlier ones (#3883), or the cwd.
func (o tarOpts) base() shVal {
	if len(o.dirs) > 0 {
		return o.dirs[len(o.dirs)-1]
	}
	return shVal{val: ".", ok: true}
}

func tarTargets(args []shVal) []shVal { return parseTar(args).targets }

// isLong reports whether arg is name or an abbreviation of it, without a value.
func isLong(arg, name string, minLen int) bool {
	_, has, ok := longPrefix(arg, name, minLen)
	return ok && !has
}

// parseTar reads tar's mode, value options and operands into tarOpts.
func parseTar(args []shVal) tarOpts {
	var out, operands []shVal
	extract, create, dir, absolute, ignoreZeros, rewrite := false, false, false, false, false, false
	var archive []shVal
	// GNU tar resolves a relative -C against the previous one, so
	// `-C /p -C bin` extracts into /p/bin (#3883).
	var last *shVal
	addDir := func(t shVal) {
		if last != nil && t.ok && !filepath.IsAbs(t.val) {
			t = shVal{val: filepath.Join(last.val, t.val), ok: last.ok, tainted: last.tainted || t.tainted}
		}
		out, dir, last = append(out, t), true, &t
	}
	for j := 0; j < len(args); j++ {
		a := args[j]
		if !a.ok {
			if j > 0 {
				operands = append(operands, a)
			}
			continue
		}
		v := a.val
		next := func() (shVal, bool) {
			if j+1 < len(args) {
				j++
				return args[j], true
			}
			return shVal{}, false
		}
		if strings.HasPrefix(v, "--") {
			switch {
			case isLong(v, "--extract", 5) || isLong(v, "--get", 4):
				extract = true
			case v == "--create" || v == "--append" || v == "--update":
				create = true
			default:
				if _, _, ok := longPrefix(v, "--absolute-names", 4); ok {
					absolute = true
					continue
				}
				if _, _, ok := longPrefix(v, "--ignore-zeros", 4); ok {
					ignoreZeros = true
					continue
				}
				_, hasT, okT := longPrefix(v, "--transform", 4)
				_, hasX, okX := longPrefix(v, "--xform", 3)
				if okT || okX {
					rewrite = true
					if !hasT && !hasX {
						next()
					}
					continue
				}
				if val, has, ok := longPrefix(v, "--directory", 4); ok {
					if has {
						addDir(shVal{val: val, ok: true, tainted: a.tainted})
					} else if t, ok := next(); ok {
						addDir(t)
					}
				} else if val, has, ok := longPrefix(v, "--file", 6); ok {
					if has {
						archive = append(archive, shVal{val: val, ok: true, tainted: a.tainted})
					} else if t, ok := next(); ok {
						archive = append(archive, t)
					}
				}
			}
			continue
		}
		// A dash cluster (`-xzf`), or the old-style first word (`xf`, `czf`).
		oldStyle := j == 0 && !strings.HasPrefix(v, "-")
		if !oldStyle && !strings.HasPrefix(v, "-") {
			operands = append(operands, a)
			continue
		}
		letters := strings.TrimPrefix(v, "-")
		// Letters after a value letter are its value (`-fP` names archive P).
		// Old style takes values from the following words, so every letter
		// of the first word is a flag (`tar xfP a.tar` is -P).
		flags := letters
		if i := strings.IndexAny(letters, tarValueLetters); i >= 0 && !oldStyle {
			flags = letters[:i]
		}
		absolute = absolute || strings.ContainsRune(flags, 'P')
		ignoreZeros = ignoreZeros || strings.ContainsRune(flags, 'i')
		extract = extract || strings.ContainsRune(letters, 'x')
		create = create || strings.ContainsAny(letters, tarCreateLetters)
		if oldStyle {
			// Old style: each value letter takes the next words, in order.
			for _, c := range letters {
				if !strings.ContainsRune(tarValueLetters, c) {
					continue
				}
				t, ok := next()
				if !ok {
					break
				}
				switch c {
				case 'C':
					addDir(t)
				case 'f':
					archive = append(archive, t)
				}
			}
			continue
		}
		if i := strings.IndexAny(letters, tarValueLetters); i >= 0 {
			c, rest := letters[i], letters[i+1:]
			var t shVal
			if rest != "" {
				t = shVal{val: rest, ok: true, tainted: a.tainted}
			} else if n, ok := next(); ok {
				t = n
			} else {
				continue
			}
			switch c {
			case 'C':
				addDir(t)
			case 'f':
				archive = append(archive, t)
			}
		}
	}
	if create {
		out = append(out, archive...)
	}
	if extract && !dir {
		out = append(out, shVal{val: ".", ok: true})
	}
	var dirs []shVal
	for _, t := range out {
		if !containsVal(archive, t) {
			dirs = append(dirs, t)
		}
	}
	if extract && !dir {
		dirs = nil
	}
	return tarOpts{
		targets: out, extract: extract, absolute: absolute, archive: archive,
		dirs: dirs, operands: operands, ignoreZeros: ignoreZeros, rewrite: rewrite,
	}
}

// envOptionVars are the environment variables tar and unzip read as options
// ahead of their argv: GNU tar's TAR_OPTIONS, Info-ZIP unzip's UNZIP and
// UNZIPOPT (#3883).
var envOptionVars = map[string][]string{"tar": {"TAR_OPTIONS"}, "unzip": {"UNZIP", "UNZIPOPT"}}

// envOptions returns args with the options tar or unzip read from the
// environment put in front, as the tools do. A value the guard cannot model
// (unresolved, derived from NIGHTGAUGE_BIN, or quoted with tar's wordsplit
// quoting) is denied whenever it is non-empty.
func (e *binDirEval) envOptions(verb string, args []shVal) ([]shVal, bool) {
	var words []shVal
	for _, name := range envOptionVars[verb] {
		v, set := e.envVar(name)
		if !set || v.ok && strings.TrimSpace(v.val) == "" {
			continue
		}
		if !v.ok || v.tainted || strings.ContainsAny(v.val, `'"\`) {
			return args, e.deny(verb, name+" that cannot be modelled")
		}
		for _, w := range strings.Fields(v.val) {
			words = append(words, shVal{val: w, ok: true})
		}
	}
	if len(words) == 0 {
		return args, false
	}
	if verb == "tar" && len(args) > 0 && args[0].ok && !strings.HasPrefix(args[0].val, "-") {
		// GNU tar expands the old-style first word into dash options before
		// it prepends TAR_OPTIONS, so expand it here too: the -C order
		// decides where a chain lands.
		var exp []shVal
		j := 1
		for _, c := range args[0].val {
			exp = append(exp, shVal{val: "-" + string(c), ok: true, tainted: args[0].tainted})
			if strings.ContainsRune(tarValueLetters, c) && j < len(args) {
				exp = append(exp, args[j])
				j++
			}
		}
		args = append(exp, args[j:]...)
	}
	return append(words, args...), false
}

func containsVal(vs []shVal, v shVal) bool {
	for _, x := range vs {
		if x == v {
			return true
		}
	}
	return false
}

// unzipReadOnlyLetters are unzip's modes that write no member to disk: -l
// list, -t test, -v verbose list, -Z zipinfo, -p extract to stdout.
const unzipReadOnlyLetters = "ltvZp"

// unzipOpts is what parseUnzip reads: the write targets, the `-:` extract
// state, the archive and the -d directory (#3877).
type unzipOpts struct {
	targets  []shVal
	readOnly bool
	dotdot   bool
	archive  shVal
	dir      *shVal
}

func (o unzipOpts) base() shVal {
	if o.dir != nil {
		return *o.dir
	}
	return shVal{val: ".", ok: true}
}

func unzipTargets(args []shVal) []shVal { return parseUnzip(args).targets }

// parseUnzip reads unzip's short options and archive operand into unzipOpts;
// as for -d, a ':' counts only before d in a cluster.
func parseUnzip(args []shVal) unzipOpts {
	var out []shVal
	var o unzipOpts
	haveArchive := false
	readOnly, dir := false, false
	for j := 0; j < len(args); j++ {
		a := args[j]
		if !a.ok || !strings.HasPrefix(a.val, "-") || strings.HasPrefix(a.val, "--") {
			if !haveArchive && !(a.ok && strings.HasPrefix(a.val, "--")) {
				o.archive, haveArchive = a, true
			}
			continue
		}
		letters := a.val[1:]
		if i := strings.IndexByte(letters, 'd'); i >= 0 {
			o.dotdot = o.dotdot || strings.ContainsRune(letters[:i], ':')
		} else {
			o.dotdot = o.dotdot || strings.ContainsRune(letters, ':')
		}
		// d takes the rest of its token, else the next word (`-od DIR`).
		if i := strings.IndexByte(letters, 'd'); i >= 0 {
			if strings.ContainsAny(letters[:i], unzipReadOnlyLetters) {
				readOnly = true
			}
			if rest := letters[i+1:]; rest != "" {
				d := shVal{val: rest, ok: true, tainted: a.tainted}
				out, dir, o.dir = append(out, d), true, &d
			} else if j+1 < len(args) {
				j++
				d := args[j]
				out, dir, o.dir = append(out, d), true, &d
			}
			continue
		}
		if strings.ContainsAny(letters, unzipReadOnlyLetters) {
			readOnly = true
		}
	}
	if !dir && !readOnly {
		out = append(out, shVal{val: ".", ok: true})
	}
	o.targets, o.readOnly = out, readOnly
	return o
}

// goTargets returns the paths go writes (#3613, #3879): -o, the working
// directory for `go build` / `go test -c` without it, the install directory
// for `go install` ($GOBIN, else the first $GOPATH entry's bin, else
// $HOME/go/bin), and the GOBIN/GOPATH a `go env -w` persists. A leading
// `-C dir` makes every relative target relative to dir.
//
// #3887: go reads GOBIN, GOPATH and GOFLAGS from the GOENV file when the
// environment leaves them empty, so a value persisted there steers a later
// build. `go env -w`/`-u` rewrites that file, so the effective GOENV file is a
// target of both, and `go env -w GOFLAGS=-o=DIR/gh` persists an -o. A GOENV
// the script or environment sets is a target of any go command: one inside
// binDir is denied rather than modelled.
func (e *binDirEval) goTargets(args []shVal) []shVal {
	var out, envFile []shVal
	if _, set := e.envVar("GOENV"); set {
		if f, ok := e.goEnvFile(); ok {
			envFile = append(envFile, f)
		}
	}
	// GOFLAGS supplies default flags (`GOFLAGS=-o=DIR/gh go build`); an
	// unresolved one is an unresolved target. A `go env` builds nothing, so
	// its read of the GOENV file is dropped below (#3887).
	reads := len(e.ledger.reads)
	if f, set := e.goVar("GOFLAGS"); set {
		if !f.ok {
			out = append(out, f)
		} else {
			var flags []shVal
			for _, w := range strings.Fields(f.val) {
				flags = append(flags, shVal{val: w, ok: true, tainted: f.tainted})
			}
			args = append(flags, args...)
		}
	}
	sub, compileTest, envWrite := "", false, false
	var chdir *shVal
	for j := 0; j < len(args); j++ {
		a := args[j]
		if !a.ok {
			if envWrite {
				// An unresolved `go env -w`/`-u` argument may be any
				// variable (#3887).
				e.goEnvChanged()
			}
			continue
		}
		v := strings.TrimPrefix(a.val, "-") // Go's flag package accepts --o too.
		switch {
		case sub == "" && (v == "-C" || v == "C"):
			if j+1 < len(args) {
				j++
				c := args[j]
				chdir = &c
			}
		case sub == "" && (strings.HasPrefix(v, "-C=") || strings.HasPrefix(v, "C=")):
			_, val, _ := strings.Cut(v, "=")
			chdir = &shVal{val: val, ok: true, tainted: a.tainted}
		case sub == "" && !strings.HasPrefix(a.val, "-"):
			sub = a.val
		case sub == "env" && (v == "w" || v == "u"):
			if f, ok := e.goEnvFile(); ok && !envWrite {
				envFile = append(envFile, f)
			}
			envWrite = true
		case envWrite && goEnvModelled[a.val]:
			// `go env -u GOBIN` changes what a later go reads (#3887).
			e.goEnvChanged()
		case envWrite && assignRE.MatchString(a.val):
			name, val, _ := strings.Cut(a.val, "=")
			t := shVal{val: val, ok: true, tainted: a.tainted}
			if goEnvModelled[name] {
				e.goEnvChanged()
			}
			switch name {
			case "GOBIN":
				out = append(out, t)
			case "GOPATH":
				out = append(out, goPathBin(t))
			case "GOENV":
				out = append(out, t)
			case "GOFLAGS":
				out = append(out, goFlagsOutputs(t)...)
			}
		case v == "-o" || v == "o":
			if j+1 < len(args) {
				j++
				out = append(out, args[j])
			}
		case strings.HasPrefix(v, "o=") || strings.HasPrefix(v, "-o="):
			_, val, _ := strings.Cut(v, "=")
			out = append(out, shVal{val: val, ok: true, tainted: a.tainted})
		case v == "c":
			compileTest = true
		}
	}
	if len(out) == 0 && (sub == "build" || sub == "test" && compileTest) {
		// Without -o the executable lands in the working directory.
		out = append(out, shVal{val: ".", ok: true})
	}
	if sub == "install" {
		out = append(out, e.goInstallDir())
	}
	if sub == "env" {
		e.ledger.reads = e.ledger.reads[:reads]
	}
	out = append(out, envFile...)
	if chdir == nil {
		return out
	}
	for k, t := range out {
		switch {
		case !t.ok || filepath.IsAbs(t.val):
		case !chdir.ok:
			out[k] = shVal{tainted: chdir.tainted || t.tainted}
		default:
			out[k] = shVal{val: filepath.Join(chdir.val, t.val), ok: true, tainted: chdir.tainted || t.tainted}
		}
	}
	return out
}

// goInstallDir is where `go install` puts commands: $GOBIN, else the first
// $GOPATH entry's bin, else $HOME/go/bin.
func (e *binDirEval) goInstallDir() shVal {
	if v, set := e.goVar("GOBIN"); set && (!v.ok || v.val != "") {
		return v
	}
	if v, set := e.goVar("GOPATH"); set && (!v.ok || v.val != "") {
		return goPathBin(v)
	}
	if v, set := e.envVar("HOME"); set && v.ok && v.val != "" {
		return shVal{val: filepath.Join(v.val, "go", "bin"), ok: true, tainted: v.tainted}
	}
	return shVal{}
}

// envVar is a variable's value and whether the script or environment sets it.
func (e *binDirEval) envVar(name string) (shVal, bool) {
	if v, ok := e.vars[name]; ok {
		return v, true
	}
	if v, ok := os.LookupEnv(name); ok {
		return shVal{val: v, ok: true}, true
	}
	return shVal{}, false
}

// goVar is a go setting as cmd/go resolves it (#3887): a non-empty script or
// environment value wins, else the value persisted in the GOENV file.
func (e *binDirEval) goVar(name string) (shVal, bool) {
	if v, set := e.envVar(name); set && (!v.ok || v.val != "") {
		return v, true
	}
	if v, ok := e.goEnvFileVars()[name]; ok && (!v.ok || v.val != "") {
		return v, true
	}
	return e.envVar(name)
}

// goEnvOff is the GOENV value that disables the file.
const goEnvOff = "off"

// goEnvFile is the effective GOENV file: $GOENV when set and non-empty
// (unresolved stays unresolved), none for "off", else go/env under the user
// config directory, derived from the HOME and XDG_CONFIG_HOME the script or
// environment sets, as cmd/go derives it. The bool is false when there is no
// file.
func (e *binDirEval) goEnvFile() (shVal, bool) {
	if g, set := e.envVar("GOENV"); set && (!g.ok || g.val != "") {
		return g, !g.ok || g.val != goEnvOff
	}
	var dir shVal
	switch runtime.GOOS {
	case "windows", "plan9":
		d, err := os.UserConfigDir()
		if err != nil {
			return shVal{}, false
		}
		dir = shVal{val: d, ok: true}
	case "darwin", "ios":
		h, set := e.envVar("HOME")
		if !set || h.ok && h.val == "" {
			return shVal{}, false
		}
		dir = shVal{val: filepath.Join(h.val, "Library", "Application Support"), ok: h.ok, tainted: h.tainted}
	default:
		if x, set := e.envVar("XDG_CONFIG_HOME"); set && (!x.ok || filepath.IsAbs(x.val)) {
			dir = x
		} else if h, set := e.envVar("HOME"); set && (!h.ok || h.val != "") {
			dir = shVal{val: filepath.Join(h.val, ".config"), ok: h.ok, tainted: h.tainted}
		} else {
			return shVal{}, false
		}
	}
	if !dir.ok {
		return shVal{tainted: dir.tainted}, true
	}
	return shVal{val: filepath.Join(dir.val, "go", "env"), ok: true, tainted: dir.tainted}, true
}

// goEnvFileMax caps how much of a GOENV file the guard reads.
const goEnvFileMax = 64 << 10

// goEnvFileVars parses the effective GOENV file's KEY=VALUE lines (#3887).
// No file, or a missing one, contributes nothing. A file the script itself
// writes is no longer the one on disk, so it fails closed too. A file the guard cannot
// model (unresolved, relative, not a regular file, unreadable, over
// goEnvFileMax) fails closed: GOBIN, GOPATH and GOFLAGS read as unresolved
// targets. The file is opened once, non-blocking, so a FIFO cannot stall the
// hook and the cap holds however the file changes.
func (e *binDirEval) goEnvFileVars() map[string]shVal {
	f, has := e.goEnvFile()
	if !has {
		return nil
	}
	if f.ok && filepath.IsAbs(f.val) {
		e.ledger.reads = append(e.ledger.reads, f.val)
		if e.ledger.conflict() != "" {
			bad := shVal{tainted: true}
			return map[string]shVal{"GOBIN": bad, "GOPATH": bad, "GOFLAGS": bad}
		}
		if _, err := os.Lstat(f.val); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if out, ok := readGoEnvFile(f); ok {
			return out
		}
	}
	bad := shVal{tainted: true}
	return map[string]shVal{"GOBIN": bad, "GOPATH": bad, "GOFLAGS": bad}
}

func readGoEnvFile(f shVal) (map[string]shVal, bool) {
	fh, err := os.OpenFile(f.val, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer fh.Close()
	if fi, err := fh.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil, false
	}
	b, err := io.ReadAll(io.LimitReader(fh, goEnvFileMax+1))
	if err != nil || len(b) > goEnvFileMax {
		return nil, false
	}
	// Parsed as cmd/go reads it: a line counts only when its first byte is
	// A-Z and it has an '='; key and value are raw, untrimmed, and the last
	// line for a key wins. A spaced key is another variable to go.
	out := map[string]shVal{}
	for _, line := range strings.Split(string(b), "\n") {
		k, v, ok := strings.Cut(line, "=")
		if ok && line[0] >= 'A' && line[0] <= 'Z' {
			out[k] = shVal{val: v, ok: true, tainted: f.tainted}
		}
	}
	return out, true
}

// goFlagsOutputs are the -o values in a GOFLAGS value (#3887). go only
// accepts the -flag=value form in GOFLAGS, but a split -o value is taken too.
func goFlagsOutputs(t shVal) []shVal {
	if !t.ok {
		return []shVal{t}
	}
	var out []shVal
	words := strings.Fields(t.val)
	for i, w := range words {
		v := strings.TrimPrefix(strings.TrimPrefix(w, "-"), "-")
		switch {
		case v == "o" && i+1 < len(words):
			out = append(out, shVal{val: words[i+1], ok: true, tainted: t.tainted})
		case strings.HasPrefix(v, "o="):
			out = append(out, shVal{val: v[2:], ok: true, tainted: t.tainted})
		}
	}
	return out
}

// goPathBin is the bin directory of a GOPATH value's first entry.
func goPathBin(t shVal) shVal {
	if !t.ok {
		return t
	}
	first, _, _ := strings.Cut(t.val, string(filepath.ListSeparator))
	return shVal{val: filepath.Join(first, "bin"), ok: true, tainted: t.tainted}
}

// interpreter fails closed (#3613, #3879): a static check cannot tell a read
// from a write in arbitrary Python, Ruby, JavaScript, PHP, Lua, awk or
// AppleScript (#3887), so any argument derived from NIGHTGAUGE_BIN or naming
// binDir, or a run whose cwd is binDir, is denied. A program read from stdin
// (no script operand, or `-`) is denied when the command names binDir or
// NIGHTGAUGE_BIN anywhere, as a heredoc or pipe can carry it (#3883).
func (e *binDirEval) interpreter(verb string, args []shVal) bool {
	if e.cwdOK && e.inside(e.cwd) || !e.cwdOK && e.cwdTaint {
		return e.deny(verb, "from a working directory inside binDir")
	}
	if op, ok := firstOperand(args); (!ok || op.ok && stdinScriptPaths[op.val]) && (e.mentions || e.namesBin) {
		return e.deny(verb, stdinProgramReason)
	}
	for _, a := range args {
		if a.tainted || !a.ok && e.mentions {
			return e.deny(verb, "a script derived from "+binDirEnvVar)
		}
		if !a.ok {
			continue
		}
		for _, f := range e.forms {
			if strings.Contains(a.val, f) {
				return e.deny(verb, "a script naming "+f)
			}
		}
	}
	return false
}

// shellReserved are words that precede a simple command without being one:
// reserved words and grouping (`! cp`, `{ cp`, `then cp`, `do cp`).
var shellReserved = map[string]bool{
	"!": true, "{": true, "}": true, "if": true, "then": true, "else": true,
	"elif": true, "while": true, "until": true, "do": true, "fi": true, "done": true,
}

// wrapperOpt is what one prefix wrapper's options mean, so stripping can skip
// their values exactly and apply the ones that change the inner command.
// Sources: env(1), sudo(8), doas(1), timeout(1), chrt(1), nice(1), ionice(1),
// stdbuf(1), GNU time(1), xargs(1) (GNU and BSD), bash(1) exec. A short
// letter missing here is skipped as a flag, which is no worse than before
// #3650; long options resolve as getopt_long does (see long).
type wrapperOpt struct {
	valueShort    string   // letters taking a value: rest of the token, else the next word
	optionalShort string   // letters taking an optional value from the rest of the token only
	valueLong     []string // long options taking a value: `--x=V` or `--x V`
	optionalLong  []string // long options whose value is only `--x=V`
	flagLong      []string // long options taking no value
	// completeLong marks the long tables as complete, so a long option that
	// matches none of them is not a real option and fails closed.
	completeLong bool
	// leadingOperands are positional words before the command, even after
	// `--` (timeout DURATION, chrt PRIORITY).
	leadingOperands int
	assignments     bool // NAME=value words before the command (env, sudo)
	appendsStdin    bool // xargs: the command gains the items read from stdin
	// Roles, by short letter or long name: chdir moves the inner command's
	// cwd, split is `env -S` (its value is the command), replace is xargs's
	// replace string, output a file the wrapper writes.
	chdir, split, replace, output []string
}

const xargsDefaultReplace = "{}" // xargs -i / --replace without a value

// wrapperOpts has a row for every prefixWrappers name plus exec and builtin.
var wrapperOpts = map[string]wrapperOpt{
	"env": {
		valueShort:   "uCSaPLU",
		valueLong:    []string{"unset", "chdir", "split-string", "argv0"},
		optionalLong: []string{"block-signal", "default-signal", "ignore-signal"},
		flagLong: []string{"ignore-environment", "null", "debug", "list-signal-handling",
			"help", "version"},
		completeLong: true, assignments: true,
		chdir: []string{"C", "chdir"}, split: []string{"S", "split-string"},
	},
	"sudo": {
		valueShort: "aCcDgpRrTtUu", optionalShort: "h",
		valueLong: []string{"user", "group", "close-from", "chdir", "prompt", "chroot", "role",
			"type", "other-user", "command-timeout", "login-class", "auth-type", "host"},
		optionalLong: []string{"preserve-env"},
		flagLong: []string{"askpass", "background", "bell", "edit", "set-home", "help", "login",
			"remove-timestamp", "reset-timestamp", "list", "non-interactive",
			"preserve-groups", "stdin", "shell", "validate", "version"},
		completeLong: true, assignments: true, chdir: []string{"D", "chdir"},
	},
	"doas": {valueShort: "auC"},
	"timeout": {
		valueShort: "sk", valueLong: []string{"signal", "kill-after"},
		flagLong:     []string{"preserve-status", "foreground", "verbose", "help", "version"},
		completeLong: true, leadingOperands: 1,
	},
	"chrt": {
		valueShort: "TPD",
		valueLong:  []string{"sched-runtime", "sched-period", "sched-deadline"},
		flagLong: []string{"all-tasks", "batch", "deadline", "fifo", "idle", "other", "rr",
			"reset-on-fork", "max", "pid", "verbose", "help", "version"},
		completeLong: true, leadingOperands: 1,
	},
	"nice": {
		valueShort: "n", valueLong: []string{"adjustment"},
		flagLong: []string{"help", "version"}, completeLong: true,
	},
	"ionice": {
		valueShort: "cnpPu", valueLong: []string{"class", "classdata", "pid", "pgid", "uid"},
		flagLong: []string{"ignore", "help", "version"}, completeLong: true,
	},
	"stdbuf": {
		valueShort: "ioe", valueLong: []string{"input", "output", "error"},
		flagLong: []string{"help", "version"}, completeLong: true,
	},
	"time": {
		valueShort: "fo", valueLong: []string{"format", "output"},
		flagLong:     []string{"append", "portability", "verbose", "quiet", "help", "version"},
		completeLong: true, output: []string{"o", "output"},
	},
	"exec":    {valueShort: "a"},
	"command": {},
	"nohup":   {},
	"setsid":  {},
	"builtin": {},
	"xargs": {
		valueShort: "adEILnPsJRS", optionalShort: "iel",
		valueLong: []string{"arg-file", "delimiter", "max-args", "max-procs", "max-chars",
			"process-slot-var"},
		optionalLong: []string{"eof", "replace", "max-lines"},
		flagLong: []string{"interactive", "no-run-if-empty", "null", "open-tty", "show-limits",
			"verbose", "exit", "help", "version"},
		completeLong: true, appendsStdin: true, replace: []string{"I", "J", "i", "replace"},
	},
}

// longKind is how a long option takes its value.
type longKind int

const (
	longFlag longKind = iota
	longValue
	longOptional
	longUnknown // ambiguous, or unknown to a complete table: fail closed
)

// long resolves a long option name as getopt_long does: an exact name, else
// a unique prefix. An ambiguous prefix, or a name a complete table lacks, is
// longUnknown; with an incomplete table an unknown name is skipped as a flag.
func (o wrapperOpt) long(name string) (string, longKind) {
	kinds := []struct {
		names []string
		kind  longKind
	}{{o.valueLong, longValue}, {o.optionalLong, longOptional}, {o.flagLong, longFlag}}
	for _, k := range kinds {
		if slices.Contains(k.names, name) {
			return name, k.kind
		}
	}
	canon, kind, matches := "", longUnknown, 0
	for _, k := range kinds {
		for _, c := range k.names {
			if strings.HasPrefix(c, name) {
				canon, kind, matches = c, k.kind, matches+1
			}
		}
	}
	switch {
	case matches == 1:
		return canon, kind
	case matches == 0 && !o.completeLong:
		return name, longFlag
	}
	return name, longUnknown
}

// wrapOutput is a file a wrapper writes, after the first `after` chdirs.
type wrapOutput struct {
	verb  string
	val   shVal
	after int
}

// wrapInfo is what the stripped wrappers do to the inner command.
type wrapInfo struct {
	xargs      bool
	hasReplace bool
	replace    string
	chdirs     []shVal
	outputs    []wrapOutput
	split      *shVal   // env -S STRING: the command is STRING then splitRest
	splitRest  []string // raw words after the -S option
	assigns    []shVal  // expanded NAME=value words (env, sudo) the command sees
}

// role records what option key (a short letter or canonical long name) of
// wrapper name does with its value.
func (info *wrapInfo) role(name string, o wrapperOpt, key string, v shVal, have bool) {
	opt := "-" + key
	if len(key) > 1 {
		opt = "--" + key
	}
	switch {
	case slices.Contains(o.chdir, key) && have:
		info.chdirs = append(info.chdirs, v)
	case slices.Contains(o.output, key) && have:
		info.outputs = append(info.outputs,
			wrapOutput{verb: name + " " + opt, val: v, after: len(info.chdirs)})
	case slices.Contains(o.split, key) && have:
		info.split = &v
	case slices.Contains(o.replace, key):
		info.hasReplace = true
		info.replace = xargsDefaultReplace
		if have {
			info.replace = v.val
			if !v.ok {
				info.replace = "" // unknown: every word may contain it
			}
		}
	}
}

// unresolved returns a copy of vs with every value unresolved (taint kept).
func unresolved(vs []shVal) []shVal {
	out := make([]shVal, len(vs))
	for i, v := range vs {
		out[i] = shVal{tainted: v.tainted}
	}
	return out
}

// stripWrappers drops reserved words and prefix wrappers (sudo, env A=b,
// command, timeout N, …) so the real command is argv[0], skipping each
// wrapper's options with their values (wrapperOpts). It returns the stripped
// argv, the raw words and what the wrappers do to the command (#3650).
func (e *binDirEval) stripWrappers(argv []shVal, raw []string) ([]shVal, []string, wrapInfo) {
	var info wrapInfo
	for len(argv) > 0 && argv[0].ok {
		if shellReserved[argv[0].val] {
			argv, raw = argv[1:], raw[1:]
			continue
		}
		name := filepath.Base(argv[0].val)
		o, ok := wrapperOpts[name]
		if !ok {
			return argv, raw, info
		}
		j := 1
	opts:
		for j < len(argv) && argv[j].ok {
			a := argv[j]
			v := a.val
			switch {
			case v == "--":
				j++
				break opts
			case o.assignments && assignRE.MatchString(v):
				// The expanded word: `env "GOBIN=DIR"` assigns as surely as
				// `env GOBIN=DIR`.
				info.assigns = append(info.assigns, a)
				j++
				continue
			case !strings.HasPrefix(v, "-"):
				break opts
			case v == "-":
				j++
				continue
			}
			j++
			var key string
			var val shVal
			have := false
			if strings.HasPrefix(v, "--") {
				nm, inTok, hasEq := strings.Cut(v[2:], "=")
				canon, kind := o.long(nm)
				switch kind {
				case longUnknown:
					return unresolved(argv[j-1:]), raw[j-1:], info
				case longValue:
					if hasEq {
						val, have = shVal{val: inTok, ok: true, tainted: a.tainted}, true
					} else if j < len(argv) {
						val, have = argv[j], true
						j++
					}
				case longOptional:
					if hasEq {
						val, have = shVal{val: inTok, ok: true, tainted: a.tainted}, true
					}
				}
				key = canon
			} else {
				letter, inTok, needNext, _ := scanShortCluster(v, o.valueShort+o.optionalShort)
				if letter == 0 {
					continue
				}
				switch {
				case strings.IndexByte(o.optionalShort, letter) >= 0:
					if inTok != "" {
						val, have = shVal{val: inTok, ok: true, tainted: a.tainted}, true
					}
				case !needNext:
					val, have = shVal{val: inTok, ok: true, tainted: a.tainted}, true
				case j < len(argv):
					val, have = argv[j], true
					j++
				}
				key = string(letter)
			}
			info.role(name, o, key, val, have)
			if info.split != nil {
				info.splitRest = raw[j:]
				return argv[j:], raw[j:], info
			}
		}
		j = min(j+o.leadingOperands, len(argv))
		argv, raw = argv[j:], raw[j:]
		if o.appendsStdin {
			info.xargs = true
			if info.hasReplace {
				marked := slices.Clone(argv)
				for k, w := range marked {
					if !w.ok || strings.Contains(w.val, info.replace) {
						marked[k] = shVal{tainted: w.tainted}
					}
				}
				argv = marked
			}
		}
	}
	return argv, raw, info
}

// Short options that take a value, per `curl --help all` and `wget --help`.
// A letter after one of these in a cluster belongs to its value, never to the
// option set, so `curl -do x` is `-d o` and writes nothing (#3649).
const (
	curlValueLetters = "AbcCdDeEFHKmoPQrtTuUwxXYyz"
	wgetValueLetters = "aABDeiIlnoOPQRtTUwX"

	curlTargetLetters    = "o"  // -o <file>
	curlRemoteNameLetter = 'O'  // -O writes into the cwd
	wgetTargetLetters    = "OP" // -O <file>, -P <dir>
)

// scanShortCluster parses a single-dash option cluster such as `-sSLo<path>`
// with getopt semantics. flags holds the letters before the first
// value-taking letter; letter is that letter (0 when none), val the rest of
// the token, and needNext reports that the value is the next argument.
func scanShortCluster(v, valueLetters string) (letter byte, val string, needNext bool, flags string) {
	for i := 1; i < len(v); i++ {
		if strings.IndexByte(valueLetters, v[i]) >= 0 {
			return v[i], v[i+1:], i+1 == len(v), v[1:i]
		}
	}
	return 0, "", false, v[1:]
}

// clusterValue records a scanned cluster's value: a target letter's value is
// a write target (in-token, or the next argument via takeNext); any other
// value-taking letter's next-argument value is skipped (skipNext).
func clusterValue(letter byte, val string, needNext bool, targetLetters string, tainted bool, out []shVal) (_ []shVal, takeNext, skipNext bool) {
	if letter == 0 {
		return out, false, false
	}
	if strings.IndexByte(targetLetters, letter) >= 0 {
		if needNext {
			return out, true, false
		}
		return append(out, shVal{val: val, ok: true, tainted: tainted}), false, false
	}
	return out, false, needNext
}

// writeTargets returns the operands verb writes to.
func writeTargets(verb string, args []shVal) []shVal {
	var ops, out []shVal
	opts := true
	takeNext, skipNext := false, false
	for i := 0; i < len(args); i++ {
		a := args[i]
		if skipNext {
			skipNext = false
			continue
		}
		if takeNext {
			out = append(out, a)
			takeNext = false
			continue
		}
		v := a.val
		if opts && a.ok && v == "--" {
			opts = false
			continue
		}
		if opts && a.ok && strings.HasPrefix(v, "-") && v != "-" {
			switch verb {
			case "cp", "mv", "ln", "install": // rsync -t is --times
				if v == "-t" || v == "--target-directory" {
					takeNext = true
				} else if strings.HasPrefix(v, "--target-directory=") {
					out = append(out, shVal{val: strings.TrimPrefix(v, "--target-directory="), ok: true, tainted: a.tainted})
				} else if strings.HasPrefix(v, "-t") && !strings.HasPrefix(v, "--") {
					out = append(out, shVal{val: v[2:], ok: true, tainted: a.tainted})
				}
			case "curl":
				switch {
				case v == "--output" || v == "--output-dir":
					takeNext = true
				case strings.HasPrefix(v, "--output="):
					out = append(out, shVal{val: strings.TrimPrefix(v, "--output="), ok: true, tainted: a.tainted})
				case v == "--remote-name" || v == "--remote-name-all":
					out = append(out, shVal{val: ".", ok: true})
				case !strings.HasPrefix(v, "--"):
					letter, val, needNext, flags := scanShortCluster(v, curlValueLetters)
					if strings.ContainsRune(flags, curlRemoteNameLetter) {
						out = append(out, shVal{val: ".", ok: true})
					}
					out, takeNext, skipNext = clusterValue(letter, val, needNext, curlTargetLetters, a.tainted, out)
				}
			case "wget":
				switch {
				case v == "--output-document" || v == "--directory-prefix":
					takeNext = true
				case strings.HasPrefix(v, "--output-document="):
					out = append(out, shVal{val: strings.TrimPrefix(v, "--output-document="), ok: true, tainted: a.tainted})
				case strings.HasPrefix(v, "--directory-prefix="):
					out = append(out, shVal{val: strings.TrimPrefix(v, "--directory-prefix="), ok: true, tainted: a.tainted})
				case !strings.HasPrefix(v, "--"):
					letter, val, needNext, _ := scanShortCluster(v, wgetValueLetters)
					out, takeNext, skipNext = clusterValue(letter, val, needNext, wgetTargetLetters, a.tainted, out)
				}
			}
			continue
		}
		ops = append(ops, a)
	}
	switch verb {
	case "cp", "ln", "install", "rsync":
		if len(ops) >= 2 {
			out = append(out, ops[len(ops)-1])
		} else if verb == "ln" && len(ops) == 1 {
			out = append(out, shVal{val: ".", ok: true})
		}
	case "dd":
		for _, o := range ops {
			if strings.HasPrefix(o.val, "of=") {
				out = append(out, shVal{val: strings.TrimPrefix(o.val, "of="), ok: o.ok, tainted: o.tainted})
			} else if !o.ok && (o.tainted || strings.Contains(o.val, "of=")) {
				out = append(out, o)
			}
		}
	case "curl":
		// operands are URLs
	case "wget":
		if len(out) == 0 {
			out = append(out, shVal{val: ".", ok: true})
		}
	default: // mv, rm, unlink, truncate, chmod, tee
		out = append(out, ops...)
	}
	filtered := out[:0]
	for _, t := range out {
		if t.ok && (t.val == "-" || t.val == "/dev/null") {
			continue
		}
		filtered = append(filtered, t)
	}
	return filtered
}

// checkTarget decides one write target; true denies.
func (e *binDirEval) checkTarget(verb string, t shVal) bool {
	// go's own targets are modelled value by value (goTargets); every other
	// write is tracked against the GOENV files go reads (#3887).
	track := verb != "go"
	if !t.ok {
		e.ledger.unresolved = e.ledger.unresolved || track
		if t.tainted || e.mentions {
			return e.deny(verb, "an unresolved target derived from "+binDirEnvVar)
		}
		return false
	}
	p := t.val
	if !filepath.IsAbs(p) {
		if !e.cwdOK {
			e.ledger.unresolved = e.ledger.unresolved || track
			if t.tainted || e.cwdTaint || e.mentions {
				return e.deny(verb, p+" (relative to an unresolved directory)")
			}
			return false
		}
		p = filepath.Join(e.cwd, p)
	}
	if track {
		e.ledger.writes = append(e.ledger.writes, p)
	}
	if e.inside(p) {
		return e.deny(verb, filepath.Clean(p))
	}
	return false
}

func (e *binDirEval) inside(p string) bool {
	cands := []string{filepath.Clean(p), resolveExisting(p)}
	for _, c := range cands {
		for _, f := range e.forms {
			if c == f || strings.HasPrefix(c, f+string(filepath.Separator)) {
				return true
			}
		}
	}
	return false
}

// resolveExisting resolves the symlinks of p's longest existing ancestor and
// re-joins the rest.
func resolveExisting(p string) string {
	p = filepath.Clean(p)
	rest := ""
	for cur := p; ; {
		if r, err := filepath.EvalSymlinks(cur); err == nil {
			return filepath.Join(r, rest)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return p
		}
		rest = filepath.Join(filepath.Base(cur), rest)
		cur = parent
	}
}

func (e *binDirEval) lookup(name string) (string, shVal) {
	if v, ok := e.vars[name]; ok {
		return v.val, v
	}
	if v, ok := os.LookupEnv(name); ok {
		return v, shVal{val: v, ok: true}
	}
	return "", shVal{}
}

// expand evaluates one raw word.
func (e *binDirEval) expand(raw string) shVal {
	res := shVal{ok: true}
	var b strings.Builder
	add := func(v shVal) {
		b.WriteString(v.val)
		res.ok = res.ok && v.ok
		res.tainted = res.tainted || v.tainted
	}
	for i := 0; i < len(raw); {
		c := raw[i]
		switch {
		case c == '\'':
			j := strings.IndexByte(raw[i+1:], '\'')
			if j < 0 {
				b.WriteString(raw[i+1:])
				i = len(raw)
				continue
			}
			b.WriteString(raw[i+1 : i+1+j])
			i += j + 2
		case c == '"':
			i++
			for i < len(raw) && raw[i] != '"' {
				if raw[i] == '\\' && i+1 < len(raw) && strings.IndexByte("$`\"\\\n", raw[i+1]) >= 0 {
					b.WriteByte(raw[i+1])
					i += 2
					continue
				}
				if raw[i] == '$' || raw[i] == '`' {
					v, n := e.dollar(raw[i:])
					add(v)
					i += n
					continue
				}
				b.WriteByte(raw[i])
				i++
			}
			i++
		case c == '\\':
			if i+1 < len(raw) {
				b.WriteByte(raw[i+1])
			}
			i += 2
		case c == '$' || c == '`':
			v, n := e.dollar(raw[i:])
			add(v)
			i += n
		case c == '*' || c == '?' || c == '[':
			res.ok = false
			b.WriteByte(c)
			i++
		case c == '~' && i == 0:
			j := 1
			for j < len(raw) && raw[j] != '/' {
				j++
			}
			if j == 1 {
				_, h := e.lookup("HOME")
				add(h)
			} else {
				res.ok = false
			}
			i = j
		default:
			b.WriteByte(c)
			i++
		}
	}
	res.val = b.String()
	return res
}

var varNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)

// dollar expands the `$…` or backtick form at the start of s, returning the
// value and the bytes consumed.
func (e *binDirEval) dollar(s string) (shVal, int) {
	if s[0] == '`' {
		j := strings.IndexByte(s[1:], '`')
		if j < 0 {
			return e.subst(s[1:]), len(s)
		}
		return e.subst(s[1 : 1+j]), j + 2
	}
	if len(s) == 1 {
		return shVal{val: "$", ok: true}, 1
	}
	switch s[1] {
	case '(':
		end := matchParen(s, 1)
		if strings.HasPrefix(s, "$((") || end < 3 || s[end-1] != ')' {
			return shVal{ok: false, tainted: strings.Contains(s[:end], binDirEnvVar)}, end
		}
		return e.subst(s[2 : end-1]), end
	case '{':
		j := strings.IndexByte(s, '}')
		if j < 0 {
			return shVal{tainted: strings.Contains(s, binDirEnvVar)}, len(s)
		}
		body := s[2:j]
		name := varNameRE.FindString(body)
		rest := body[len(name):]
		_, v := e.lookup(name)
		switch {
		case name == "":
			return shVal{tainted: strings.Contains(body, binDirEnvVar)}, j + 1
		case rest == "":
			return v, j + 1
		case strings.HasPrefix(rest, ":-") || strings.HasPrefix(rest, "-"):
			if v.ok && v.val != "" {
				return v, j + 1
			}
			return e.expand(strings.TrimLeft(strings.TrimPrefix(rest, ":"), "-")), j + 1
		default:
			return shVal{tainted: v.tainted || strings.Contains(rest, binDirEnvVar)}, j + 1
		}
	}
	name := varNameRE.FindString(s[1:])
	if name == "" {
		return shVal{}, 2 // special parameter ($1, $?, $@ …)
	}
	_, v := e.lookup(name)
	return v, 1 + len(name)
}

// matchParen returns the index just past the `)` closing the `(` at s[open].
func matchParen(s string, open int) int {
	depth := 0
	var q byte
	for i := open; i < len(s); i++ {
		c := s[i]
		switch {
		case q != 0:
			if c == q {
				q = 0
			} else if c == '\\' && q == '"' {
				i++
			}
		case c == '\'' || c == '"':
			q = c
		case c == '\\':
			i++
		case c == '(':
			depth++
		case c == ')':
			depth--
			if depth == 0 {
				return i + 1
			}
		}
	}
	return len(s)
}

// subst statically evaluates a command substitution: dirname, basename, pwd,
// realpath and readlink -f; anything else is unresolved.
func (e *binDirEval) subst(inner string) shVal {
	taint := strings.Contains(inner, binDirEnvVar)
	stmts := lexShell(inner)
	if len(stmts) != 1 || len(stmts[0].redirs) > 0 || len(stmts[0].words) == 0 {
		return shVal{tainted: taint}
	}
	var argv []shVal
	for _, w := range stmts[0].words {
		v := e.expand(w)
		taint = taint || v.tainted
		argv = append(argv, v)
	}
	if !argv[0].ok {
		return shVal{tainted: taint}
	}
	var ops []shVal
	for _, a := range argv[1:] {
		if a.ok && strings.HasPrefix(a.val, "-") {
			if filepath.Base(argv[0].val) == "readlink" && a.val != "-f" && a.val != "-e" && a.val != "-m" {
				return shVal{tainted: taint}
			}
			continue
		}
		if !a.ok {
			return shVal{tainted: taint}
		}
		ops = append(ops, a)
	}
	cmd := filepath.Base(argv[0].val)
	if cmd == "pwd" {
		return shVal{val: e.cwd, ok: e.cwdOK, tainted: taint || e.cwdTaint}
	}
	if len(ops) != 1 {
		return shVal{tainted: taint}
	}
	p := ops[0].val
	switch cmd {
	case "dirname":
		return shVal{val: filepath.Dir(p), ok: true, tainted: taint}
	case "basename":
		return shVal{val: filepath.Base(p), ok: true, tainted: taint}
	case "realpath", "readlink":
		if cmd == "readlink" && len(argv)-1 == len(ops) {
			return shVal{tainted: taint} // plain readlink reads a link's text
		}
		if !filepath.IsAbs(p) {
			if !e.cwdOK {
				return shVal{tainted: taint}
			}
			p = filepath.Join(e.cwd, p)
		}
		return shVal{val: resolveExisting(p), ok: true, tainted: taint}
	}
	return shVal{tainted: taint}
}

// lexShell splits a script into simple commands at top-level `;`, `&`, `|`,
// `&&`, `||`, newlines and subshell parentheses, without breaking inside
// quotes, `$( … )` or backticks. Output redirection targets are collected per
// command; input redirections are dropped.
func lexShell(s string) []shStmt {
	var out []shStmt
	var cur shStmt
	var w strings.Builder
	inWord := false
	redirNext := 0 // 1 = next word is an output target, 2 = input (dropped)
	endWord := func() {
		if !inWord {
			return
		}
		word := w.String()
		w.Reset()
		inWord = false
		switch redirNext {
		case 1:
			cur.redirs = append(cur.redirs, word)
		case 2:
		default:
			cur.words = append(cur.words, word)
		}
		redirNext = 0
	}
	endStmt := func() {
		endWord()
		if len(cur.words) > 0 || len(cur.redirs) > 0 {
			out = append(out, cur)
		}
		cur = shStmt{}
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\'' || c == '"':
			j := i + 1
			for j < len(s) && s[j] != c {
				if c == '"' && s[j] == '\\' {
					j++
				} else if c == '"' && s[j] == '$' && j+1 < len(s) && s[j+1] == '(' {
					j = matchParen(s, j+1) - 1
				}
				j++
			}
			if j >= len(s) {
				j = len(s) - 1
			}
			w.WriteString(s[i : j+1])
			inWord = true
			i = j
		case c == '\\':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
				continue
			}
			w.WriteByte(c)
			if i+1 < len(s) {
				w.WriteByte(s[i+1])
				i++
			}
			inWord = true
		case c == '$' && i+1 < len(s) && s[i+1] == '(':
			end := matchParen(s, i+1)
			w.WriteString(s[i:end])
			inWord = true
			i = end - 1
		case c == '`':
			j := strings.IndexByte(s[i+1:], '`')
			end := len(s)
			if j >= 0 {
				end = i + 2 + j
			}
			w.WriteString(s[i:end])
			inWord = true
			i = end - 1
		case c == '#' && !inWord:
			for i < len(s) && s[i] != '\n' {
				i++
			}
			endStmt()
		case c == '>' || c == '<':
			// A pending all-digit word (2>) or & (&>) is an fd prefix.
			if inWord {
				pre := w.String()
				if strings.Trim(pre, "0123456789") == "" {
					w.Reset()
					inWord = false
				} else {
					endWord()
				}
			}
			kind := 1
			if c == '<' {
				kind = 2
			}
			for i+1 < len(s) && (s[i+1] == '>' || s[i+1] == '|' || s[i+1] == '<') {
				i++
			}
			if i+1 < len(s) && s[i+1] == '&' {
				i++ // >&2 duplicates an fd; a word target after >& still counts
				j := i + 1
				for j < len(s) && s[j] >= '0' && s[j] <= '9' {
					j++
				}
				if j > i+1 || (j < len(s) && s[j] == '-') {
					i = j
					if j < len(s) && s[j] == '-' {
						i++
					}
					i--
					continue
				}
			}
			redirNext = kind
		case c == '&' && i+1 < len(s) && s[i+1] == '>':
			endWord()
			// &> target
		case c == ';' || c == '&' || c == '|' || c == '\n' || c == '(' || c == ')':
			endStmt()
		case c == ' ' || c == '\t' || c == '\r':
			endWord()
		default:
			w.WriteByte(c)
			inWord = true
		}
	}
	endStmt()
	return out
}
