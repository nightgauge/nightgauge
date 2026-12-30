package adapters

// The OpenCode permission map and the project-config tamper gate (ADR-022
// § 9, § 8; #1638).
//
// BuildOpenCodeConfig (opencode_config.go) is the sole authority for a
// dispatch's per-run config, so the permission map it sets on
// openCodeConfigJSON.Permission is built here and nowhere else: the same
// builder that already resolves the endpoint and pins the dispatched model
// also derives `permission` from the stage's RunOptions.AllowedTools. This is
// a separate write path from addNightgaugePluginToConfig (opencode.go), which
// decodes the builder's own output generically to add the top-level `plugin`
// key #1635 needs — that decode-and-re-encode round-trips whatever this file
// sets on `permission` unchanged, because it touches no other key.
//
// A stage's tools are governed by #1624's Claude Code → OpenCode tool table,
// OpenCodeToolForClaudeTool (adapter.go) — already read by failure
// classification (opencode_usage.go's OpenCodeAutoRejectMarker), so this
// file consults the same table rather than a second copy of it
// (openCodePermissionKeyForClaudeTool). Both are keyed on OpenCode 2.x's
// action names (#3304). 2.x offers exactly these tools (spike #3197 § 2,
// § 3): edit, execute, glob, grep, question, read, shell, skill, subagent,
// webfetch, websearch and write. The shared table has no entry for
// NotebookEdit, WebSearch or Skill; openCodeSupplementaryToolPermission covers
// exactly those three, a disjoint name set from the shared table's, so the two
// can never disagree. TodoWrite and AskUserQuestion map to nothing: 2.x has
// no todo tool, and question is always denied (below).
//
// Every generated map sets exactly these keys, explicitly, one per 2.x tool
// plus three controls:
//
//   - "*" is the default any other permission (an MCP tool's, for instance)
//     resolves to. It is always "deny": nothing outside this map's explicit
//     keys is ever granted by default, and an empty or missing AllowedTools
//     never produces a "*": "allow" map.
//   - "subagent", "execute" and "question" are always "deny", whatever the
//     stage grants; openCodePermissionMap records why for each. A bare deny
//     also drops the tool from the list OpenCode offers the model, so no step
//     is spent on a guaranteed refusal.
//   - "doom_loop" is always "deny" — the issue: "makes the upstream loop
//     guard an explicit failure."
//   - "external_directory" is never a plain allow/deny scalar: it is always
//     the pattern map openCodeExternalDirectoryPermission builds, "*":
//     "deny" plus the allow-list (openCodeExternalDirectoryAllowList).
//   - "shell", "read", "edit" and "write" are always pattern maps too, even
//     when the stage's tools grant nothing: the deny-list backstop
//     (openCodeShellDenyBackstop, openCodeSecretDenyBackstop,
//     openCodeProjectConfigDenyBackstop) is present in every map, per the
//     issue's own acceptance criterion, not only when the base tool is
//     allowed. "write" carries the same backstop as "edit": 2.x governs it
//     separately, so it must not be the unguarded way to the same file.
//
// No value is ever "ask": ADR-022 § 9 forbids it outright, because a
// permission that resolves to "ask" is auto-rejected by opencode itself and
// the process exits 0 — a silent stop that reads as success.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/nightgauge/nightgauge/internal/gitworktree"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/opencodeallow"
)

// openCodeAllow and openCodeDeny are the only two actions a generated
// permission map ever uses. openCodeAsk is deliberately not a constant here:
// nothing in this file may emit it (ADR-022 § 9).
const (
	openCodeAllow = "allow"
	openCodeDeny  = "deny"
)

// openCodeSupplementaryToolPermission maps the Claude Code AllowedTools base
// names (after stripping a "(...)" scope, openCodeToolScope) that #1624's
// table, OpenCodeToolForClaudeTool (adapter.go), does not know to the opencode
// permission key each governs. The shared table is consulted first — it is
// what failure classification (opencode_usage.go's OpenCodeAutoRejectMarker)
// already reads, so the permission map this file builds and the marker that
// later classifies a rejection of it must never disagree on a name they both
// know. It covers Bash, Read, Write, Edit, MultiEdit, Glob, Grep, Task and
// WebFetch. This table holds only NotebookEdit, WebSearch and Skill, so the
// two own disjoint name sets. A tool absent from both (TodoWrite,
// AskUserQuestion, an MCP tool such as "mcp__foo__bar") sets no permission
// key directly: it is covered by the top-level "*" default, always "deny".
var openCodeSupplementaryToolPermission = map[string]string{
	"NotebookEdit": "edit",
	"WebSearch":    "websearch",
	"Skill":        "skill",
}

// openCodePermissionKeyForClaudeTool is openCodeSupplementaryToolPermission
// layered under OpenCodeToolForClaudeTool (#1624): the shared table wins for
// any name it knows.
func openCodePermissionKeyForClaudeTool(name string) (string, bool) {
	if key, ok := OpenCodeToolForClaudeTool(name); ok {
		return key, true
	}
	key, ok := openCodeSupplementaryToolPermission[name]
	return key, ok
}

// openCodeShellDenyBackstop are the shell patterns the issue's deny-list
// backstop names, always denied whatever the stage's tools grant. Enforcement
// is #1635's careful-gate plugin; this is the backstop, and a glob deny-list
// can be routed around (`sh -c`, a variable), so it is not the only control.
var openCodeShellDenyBackstop = []string{"rm -rf *", "rm -fr *", "git push --force*", "git push -f*", "git push * --force*"}

// openCodeSecretDenyBackstop are the read/edit patterns the issue's deny-list
// backstop names ("*.env", ".env*", "**/.ssh/**", "**/id_rsa*" and the gh
// hosts pattern — TestOpenCodeDenyListBackstopComplete's golden checks these
// five are present, independent of this var, so a shorter var still fails
// that test), plus "**/*.env" and "**/.env*".
//
// opencode 1.18.30's Wildcard.match turns "*" into the regex ".*", which DOES
// cross a "/" (#1638 fix round finding — see openCodeTmpDirAllowPatterns
// below, where the same premise, applied to external_directory, had a real
// consequence): "*.env" alone already denies a nested file at any depth
// whose name literally ends in ".env" (apps/web/prod.env is denied by
// "*.env" with no "**/" prefix at all), because its regex is anchored only
// at the string's end. "**/*.env" restates that; it is not what makes the
// nested case work. An earlier round's comment here said the opposite
// ("'*' cannot cross a '/'"), which was wrong.
//
// ".env*" is different: its regex is anchored at the string's START
// (^\.env.*$), and a nested file's worktree-relative path starts with its
// directory name, never literally ".env" — so ".env*" alone really is
// root-only, for that reason, not because "*" cannot cross "/". "**/.env*"
// is the addition that does new work: it is what catches a nested dotfile
// such as apps/web/.env.local, which "*.env" does not catch either (the name
// ends in ".local", not ".env"). Without "**/.env*", a Read-granted stage's
// read "*": allow backstop is the last matching rule for that file, and it
// is readable (#1638 fix round finding: a routed #1752 request,
// TestProbeA9NestedEnvLocalRead).
//
// "*.env.*" and "**/*.env.*" widen this past ".env"/".env*"'s own shape (a
// file whose name STARTS with, or literally IS, ".env"): opencode 1.18.30's
// own bundled default `read` guard denies both "*.env" and "*.env.*"
// (ADR-022's failure-wording amendment, "A stage allowed Read that reaches
// for *.env"), and a file such as config/prod.env.local — ".env" is an
// INFIX, the name neither starts nor ends with it — matches neither of this
// backstop's other patterns at any depth, root or nested, without this pair
// (#1638 fix round finding, a routed #1752 request).
var openCodeSecretDenyBackstop = []string{
	"*.env", ".env*", "**/*.env", "**/.env*", "*.env.*", "**/*.env.*",
	"**/.ssh/**", "**/id_rsa*", openCodeGhHostsPattern,
}

// openCodeGhHostsPattern matches gh's hosts file under any GH_CONFIG_DIR
// (opencode_isolation.go points GH_CONFIG_DIR at the operator's own gh
// config directory, so the pattern cannot be a fixed absolute path).
const openCodeGhHostsPattern = "**/gh/hosts.yml"

// openCodeProjectConfigDenyBackstop are the edit-only patterns the issue
// names: a stage must never rewrite the OpenCode config the next stage in the
// same worktree loads (the tamper gate, openCodeProjectConfigTamperCheck
// below, is the other half of that control).
var openCodeProjectConfigDenyBackstop = []string{"opencode.json*", ".opencode/**"}

// openCodePatternMap is an insertion-ordered permission pattern object
// (PermissionObjectConfig, opencode's config schema). Observed on 1.18.30
// (ADR-022 § 8), a merged permission map keeps the key order of the lowest
// config layer that has the key and applies the LAST matching rule, so within
// one object, order carries meaning. Go's map[string]string marshals with its
// keys sorted alphabetically (encoding/json), which cannot be trusted to keep
// "*" first and a deny-list backstop last in general, so this type marshals
// in the order set was called, once per pattern (a later set on the same
// pattern replaces its action in place, not at the end).
type openCodePatternMap struct {
	keys   []string
	values map[string]string
}

func newOpenCodePatternMap() *openCodePatternMap {
	return &openCodePatternMap{values: map[string]string{}}
}

func (m *openCodePatternMap) set(pattern, action string) *openCodePatternMap {
	if _, ok := m.values[pattern]; !ok {
		m.keys = append(m.keys, pattern)
	}
	m.values[pattern] = action
	return m
}

// MarshalJSON writes m's entries as a JSON object in insertion order — never
// the alphabetical order encoding/json would give map[string]string.
func (m *openCodePatternMap) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, k := range m.keys {
		if i > 0 {
			b.WriteByte(',')
		}
		kb, err := json.Marshal(k)
		if err != nil {
			return nil, err
		}
		b.Write(kb)
		b.WriteByte(':')
		vb, err := json.Marshal(m.values[k])
		if err != nil {
			return nil, err
		}
		b.Write(vb)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// openCodePermissionJSON is opencode's `permission` config value. Every field
// is set explicitly by openCodePermissionMap; none is ever "ask" (ADR-022
// § 9). Struct fields marshal in declaration order, which is what fixes the
// top-level key order — no two top-level keys govern the same tool, so
// nothing here depends on THEIR relative order the way a single pattern
// map's entries depend on each other's.
type openCodePermissionJSON struct {
	Wildcard          string              `json:"*"`
	Read              *openCodePatternMap `json:"read"`
	Edit              *openCodePatternMap `json:"edit"`
	Write             *openCodePatternMap `json:"write"`
	Glob              string              `json:"glob"`
	Grep              string              `json:"grep"`
	Shell             *openCodePatternMap `json:"shell"`
	Subagent          string              `json:"subagent"`
	WebFetch          string              `json:"webfetch"`
	WebSearch         string              `json:"websearch"`
	Skill             string              `json:"skill"`
	Execute           string              `json:"execute"`
	Question          string              `json:"question"`
	DoomLoop          string              `json:"doom_loop"`
	ExternalDirectory *openCodePatternMap `json:"external_directory"`
}

// openCodeToolGrant is what a stage's AllowedTools grants one opencode
// permission key: the bare tool (grants everything the key governs) and/or
// one or more scopes (a Claude Code scoped entry, "Bash(git *)", grants only
// that pattern).
type openCodeToolGrant struct {
	bare   bool
	scopes []string
}

// openCodeToolScope cuts entry at its first "(", the same place
// OpenCodeToolForClaudeTool cuts (strings.Cut(name, "(")), so the base name
// this returns is always what that function would resolve. When entry also
// ends in ")", the text between is returned as the scope, trimmed — the
// content of "Bash(git *)"'s parentheses; a malformed entry with no closing
// paren still yields the right base name, just no scope.
func openCodeToolScope(entry string) (name, scope string, scoped bool) {
	t := strings.TrimSpace(entry)
	i := strings.Index(t, "(")
	if i == -1 {
		return t, "", false
	}
	name = strings.TrimSpace(t[:i])
	if !strings.HasSuffix(t, ")") {
		return name, "", false
	}
	return name, strings.TrimSpace(t[i+1 : len(t)-1]), true
}

// openCodeToolGrants reads allowedTools into one openCodeToolGrant per
// opencode permission key it names.
func openCodeToolGrants(allowedTools []string) map[string]*openCodeToolGrant {
	grants := map[string]*openCodeToolGrant{}
	for _, entry := range allowedTools {
		name, scope, scoped := openCodeToolScope(entry)
		key, ok := openCodePermissionKeyForClaudeTool(name)
		if !ok {
			continue
		}
		g := grants[key]
		if g == nil {
			g = &openCodeToolGrant{}
			grants[key] = g
		}
		if scoped {
			if scope != "" {
				g.scopes = append(g.scopes, scope)
			}
		} else {
			g.bare = true
		}
	}
	return grants
}

// openCodeEditGrant is what the edit action is granted: Edit's own grant and
// Write's. OpenCode 2.7.0 decides whether to offer its write tool by the edit
// action, so a stage or reviewer given Write without Edit was offered no way
// to write at all (#4552). Write already reaches every file Edit does, so the
// union widens nothing.
func openCodeEditGrant(grants map[string]*openCodeToolGrant) *openCodeToolGrant {
	edit, write := grants["edit"], grants["write"]
	if edit == nil {
		return write
	}
	if write == nil {
		return edit
	}
	return &openCodeToolGrant{
		bare:   edit.bare || write.bare,
		scopes: slices.Concat(edit.scopes, write.scopes),
	}
}

// openCodeScalarPermission is "allow" when g grants anything (bare or
// scoped — a key with no pattern support treats a scope as a bare grant,
// since none of the six stage skills scope a tool this loosely today), else
// "deny". Never "ask".
func openCodeScalarPermission(g *openCodeToolGrant) string {
	if g != nil && (g.bare || len(g.scopes) > 0) {
		return openCodeAllow
	}
	return openCodeDeny
}

// openCodeShellPermission is always a pattern map: "*" from g, every scoped
// pattern g grants, the deny-list backstop, then the bin-dir write denies for
// binDir (openCodeShellBinDirDenyPatterns; none when binDir is ""), including
// its `../` forms relative to worktreeDir's git top-level. The denies
// come last, so they win even over a scoped allow that overlaps them.
func openCodeShellPermission(g *openCodeToolGrant, binDir, worktreeDir string) *openCodePatternMap {
	pm := newOpenCodePatternMap()
	base := openCodeDeny
	if g != nil && g.bare {
		base = openCodeAllow
	}
	pm.set("*", base)
	if g != nil {
		for _, scope := range g.scopes {
			pm.set(scope, openCodeAllow)
		}
	}
	for _, pattern := range openCodeShellDenyBackstop {
		pm.set(pattern, openCodeDeny)
	}
	for _, pattern := range openCodeShellBinDirDenyPatterns(binDir, worktreeDir) {
		pm.set(pattern, openCodeDeny)
	}
	return pm
}

// openCodeShellBinDirWriteVerbs are the commands that write, replace or
// remove a file named as an argument; the careful gate's runtime resolver
// shares the list (#3622).
var openCodeShellBinDirWriteVerbs = hooks.BinDirWriteVerbs

// openCodeShellVerbBoundaries are the characters that can precede a command
// word inside a command line: a verb counts only after one of these (or at
// the start), so `git add` never matches `dd`. Newline, tab and carriage
// return cover multi-line and tab-separated scripts, and `/` covers a
// path-qualified verb (`/bin/cp`, `/usr/bin/install`) (#3623).
var openCodeShellVerbBoundaries = []string{
	" ", "\t", "\n", "\r", "\"", "'", ";", "&", "|", "(", "`", "/",
}

// openCodeShellCommandStarts are the characters after which a command word
// starts: a space and the shell's command separators (#3627). The set is
// kept short for the config's size limit: a split verb after a tab or inside
// backticks routes around it. Quotes, `/`
// and `\` are absent, so `grep -P '\d\d'` holds no command start.
var openCodeShellCommandStarts = []string{" ", ";", "&", "|", "("}

// openCodeShellContinuationBoundaries are the characters a write verb may
// follow on a continued line or in joined text (#3638): the quotes, `/`
// (`/bin/cp src \`), tab and backtick, then the command starts. Each costs one
// pattern per verb, so newline and carriage return are left out: no line
// OpenCode checks on its own holds one, and in joined text a verb after a
// newline is caught by the per-form `\n` boundary when the target is whole.
var openCodeShellContinuationBoundaries = append(
	[]string{"\"", "'", "/", "\t", "`"}, openCodeShellCommandStarts...)

// openCodeShellBareVerbSuffixes end a write verb that stands alone on a
// command line (#3623). Newline is absent: OpenCode splits lines before it
// matches, so no line it checks ends in one. `?` takes the trailing space or
// tab in one pattern instead of two (#3890), paying for the interpreter
// denies; a bare verb plus one character (`cpp` alone on a line) is denied
// too, accepted as fail-safe.
var openCodeShellBareVerbSuffixes = []string{"", "?"}

// openCodeShellContinuation is the glob tail of a line that ends in a
// line-continuation backslash (#3627).
const openCodeShellContinuation = "\\"

// openCodeShellJoined matches a backslash-newline inside one command's text
// and whatever follows it (#3627).
const openCodeShellJoined = "\\\n*"

// openCodeShellQuotedVerbSpellings are the whole-word spellings of verb the
// shell still runs as verb: alias-bypassing `\cp` and quoted `"cp"`, `'cp'`
// (#3627).
func openCodeShellQuotedVerbSpellings(verb string) []string {
	return []string{"\\" + verb, "\"" + verb + "\"", "'" + verb + "'"}
}

// openCodeShellSplitVerbQuotes are inserted at one interior gap of a write
// verb to spell it so the shell still runs it: `c”p`, `c""p`, `c\p`, and
// through the single `'` or `"` also `'c'p`, `c'p'`, `"c"p` and `c"p"`
// (#3627). A spelling with two or more splits, ANSI-C quoting (`$'\x63p'`)
// or a verb built from variables still routes around the globs.
var openCodeShellSplitVerbQuotes = []string{"''", "\"\"", "'", "\"", "\\"}

// openCodeShellSplitVerbSpellings returns verb with each entry of
// openCodeShellSplitVerbQuotes inserted at each interior gap (#3627).
func openCodeShellSplitVerbSpellings(verb string) []string {
	var out []string
	for i := 1; i < len(verb); i++ {
		for _, q := range openCodeShellSplitVerbQuotes {
			out = append(out, verb[:i]+q+verb[i:])
		}
	}
	return out
}

// openCodeShellBinDirFormComponents is the fewest trailing path components a
// bin-dir form is cut to (#4163). Two would be too broad: a form such as
// `/dist/bin` would deny ordinary build output in a repository.
const openCodeShellBinDirFormComponents = 3

// openCodeShellBinDirForms returns the spellings of binDir a shell command can
// name: binDir with and without symlinks resolved, and each relative to the
// worktree's git top-level (#1638). Forms that end in one suffix of at least
// two path components are returned as that suffix alone: each form holds it,
// so its patterns deny whatever theirs did, and one pattern set per group
// instead of one per form (up to six) keeps OpenCode's config under Linux's
// 128 KiB limit on the one variable that carries it (#3627).
//
// Each form is then cut to its last openCodeShellBinDirFormComponents
// components (#4163): it is repeated in every per-form pattern, so a long
// install path dominated the config. A string holding the full form holds the
// suffix, so its patterns deny a superset. A suffix is lengthened one
// component at a time while any of its patterns matches a run of the binary
// through the untrimmed form: a dropped prefix component that starts with a
// write verb (`/home/rmiller/…`) would otherwise deny running the binary. A
// write to another directory ending in the same components is denied too,
// accepted as fail-safe.
func openCodeShellBinDirForms(binDir, worktreeDir string) []string {
	forms := openCodePathForms(binDir)
	absForms := append([]string(nil), forms...)
	if worktreeDir != "" {
		root, ok := openCodeGitTopLevel(worktreeDir)
		if !ok {
			root = worktreeDir
		}
		for _, r := range openCodePathForms(root) {
			for _, f := range absForms {
				rel, err := filepath.Rel(r, f)
				if err != nil || !strings.HasPrefix(rel, "../") {
					continue
				}
				if !slices.Contains(forms, rel) {
					forms = append(forms, rel)
				}
			}
		}
	}
	var groups []string
	for _, f := range forms {
		merged := false
		for i, g := range groups {
			if suffix := openCodeCommonPathSuffix([]string{g, f}); strings.Count(suffix, "/") >= 2 {
				groups[i] = suffix
				merged = true
				break
			}
		}
		if !merged {
			groups = append(groups, f)
		}
	}
	// No two groups share a suffix of two or more components, so no two
	// trimmed forms are equal.
	for i, g := range groups {
		groups[i] = openCodeTrimBinDirForm(g)
	}
	return groups
}

// openCodeShellBinDirRunProbe stands for any file run from binDir: whether a
// pattern names the directory depends only on the form before it, so any
// file name decides it the same way (#4163).
const openCodeShellBinDirRunProbe = "/gh"

// openCodeTrimBinDirForm returns the shortest suffix of form that starts at a
// path separator, holds at least openCodeShellBinDirFormComponents
// components, and whose per-form patterns match no run of a file from form
// (#4163). A form with no such suffix is returned unchanged.
func openCodeTrimBinDirForm(form string) string {
	run := form + openCodeShellBinDirRunProbe
	for n := openCodeShellBinDirFormComponents; ; n++ {
		cut := len(form)
		for k := 0; k < n; k++ {
			i := strings.LastIndex(form[:cut], "/")
			if i <= 0 {
				return form
			}
			cut = i
		}
		suffix := form[cut:]
		denies := false
		for _, p := range openCodeShellBinDirFormPatterns(suffix) {
			if openCodeGlobMatch(run, p) {
				denies = true
				break
			}
		}
		if !denies {
			return suffix
		}
	}
}

// openCodeGlobMatch is openCodeWildcardMatch without its process-wide regexp
// cache, for the one-off probes openCodeTrimBinDirForm makes (#4163): `*`
// matches any run of characters, `?` one character, anchored at both ends.
func openCodeGlobMatch(target, pattern string) bool {
	t, p := []rune(target), []rune(pattern)
	ti, pi, star, mark := 0, 0, -1, 0
	for ti < len(t) {
		switch {
		case pi < len(p) && (p[pi] == '?' || p[pi] == t[ti]):
			ti++
			pi++
		case pi < len(p) && p[pi] == '*':
			star, mark = pi, ti
			pi++
		case star >= 0:
			mark++
			ti, pi = mark, star+1
		default:
			return false
		}
	}
	for pi < len(p) && p[pi] == '*' {
		pi++
	}
	return pi == len(p)
}

// openCodeCommonPathSuffix returns the longest suffix every form shares that
// starts at a path separator ("/a/b" of "/x/a/b" and "../a/b"), or "" (#3627).
// A form equal to that suffix less its leading "/" never occurs: each
// relative form starts with "../".
func openCodeCommonPathSuffix(forms []string) string {
	if len(forms) == 0 {
		return ""
	}
	if len(forms) == 1 {
		return forms[0]
	}
	suffix := forms[0]
	for _, f := range forms[1:] {
		for !strings.HasSuffix(f, suffix) {
			i := strings.Index(suffix[1:], "/")
			if i < 0 {
				return ""
			}
			suffix = suffix[i+1:]
		}
	}
	if !strings.HasPrefix(suffix, "/") {
		return ""
	}
	return suffix
}

// openCodeShellBinDirDenyPatterns denies a shell command that writes into
// binDir (NIGHTGAUGE_BIN's directory), the bash leg of the bin-dir guard
// (#1638). OpenCode 2.2.7 refused such a `cp` through external_directory. 2.3.2
// does not: its shell scanner derives external_directory resources only from
// the arguments of cd, chdir, pushd, popd, push-location and set-location, so
// `cp payload <binDir>/gh` completed (#3608).
//
// OpenCode anchors a shell glob at both ends of the command text, so each
// pattern is unanchored (#3615): `*<sep><verb><argsep>*<form>*` matches the verb after
// any command boundary (`sh -c "cp …"`, `a && cp …`, `xargs cp …`), and
// `*>*<form>*` matches any redirection into binDir (`>`, `>>`, `2>`, `&>`). The forms
// (openCodeShellBinDirForms) are the trailing components of every absolute
// form of binDir (openCodePathForms) and, when binDir lies outside
// the worktree, its `../` path relative to each form of the worktree's git
// top-level (worktreeDir itself outside a git checkout; none when worktreeDir
// is ""). A binDir inside the worktree (the dev-only `bin/`) gets no
// relative form: `*cp *bin*` would deny unrelated writes, and the edit/write
// maps deny it. A path assembled from variables, or a relative path after
// `cd`, routes around a glob; `nightgauge hook careful-gate` resolves those
// at runtime and denies them (#3622), and the edit and write maps deny binDir.
// Running a binary from binDir stays allowed: no write verb, `>` or
// interpreter precedes the path. An interpreter is any command word holding a
// hooks.BinDirInterpreterGlobs name, then a space, before binDir (#3890). A sed
// script that runs a command (e command, s///e flag) before binDir is denied
// through the sed row of hooks.BinDirFlagWriters (#4164). A command that
// writes elsewhere and then runs the binary
// (`rm -f x && <binDir>/gh …`) is denied too, accepted as fail-safe.
//
// OpenCode checks each line of a multi-line command as its own command, so a
// split `cp\n<src> <binDir>/gh` leaves a bare `cp` line and an argument line
// no binDir pattern can catch without denying a run of the binary (#3623).
// Each write verb is therefore also denied as a bare command (`cp`, `cp?`,
// `/bin/cp`, `\cp`, `"cp"`, `'cp'`): a write verb with no arguments
// writes nothing, and one denied line refuses the whole call. `which cp` and
// `ls /bin/cp` stay allowed.
//
// Escaped, quoted and brace-expanded verbs (`\cp src dst`, `"cp" src dst`,
// `{cp,src,dst}`) get their own per-form patterns (#3627). A split spelling
// (`c”p`, `c\p`, `'c'p`) is nonsense in an ordinary command, so it is denied
// anywhere in a line, whatever the line writes to: one pattern per spelling,
// not per binDir form, which keeps the map small enough for the single
// environment variable that carries OpenCode's config.
//
// A line that ends in a line-continuation backslash hides its next line from
// a per-line matcher (#3627), so it is denied when it holds a write verb after
// a boundary (`cp src \`, `npm install x \`), when it ends in a proper prefix
// of one (`c\` + newline + `p src dst`), or when it holds a redirection
// (`echo x > /opt/ng\` + newline + `bin/gh`), wherever it points. A
// multi-line `curl …\` or `cmd 2>&1 \` is therefore refused in OpenCode
// stages, accepted as fail-safe, and so is a continued line naming a verb
// after `/`, a tab or a backtick (`ls /usr/bin/install \`), since a verb
// there can run (#3638). OpenCode 2.4.2 checks one parsed command at
// a time and keeps a continued command whole, backslash-newline included, so
// each continuation deny is also emitted for that joined text. A prefix whose
// shorter suffix is already a denied prefix adds nothing and is omitted (#4171).
func openCodeShellBinDirDenyPatterns(binDir, worktreeDir string) []string {
	if binDir == "" {
		return nil
	}
	forms := openCodeShellBinDirForms(binDir, worktreeDir)
	keptPrefixes := map[string]bool{}
	for _, p := range openCodeContinuationPrefixes(openCodeShellBinDirWriteVerbs) {
		keptPrefixes[p] = true
	}
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	for _, verb := range openCodeShellBinDirWriteVerbs {
		for _, suffix := range openCodeShellBareVerbSuffixes {
			add(verb + suffix)
			for _, spelling := range openCodeShellQuotedVerbSpellings(verb) {
				add(spelling + suffix)
			}
		}
		add("/*/" + verb)
		for _, spelling := range openCodeShellSplitVerbSpellings(verb) {
			if strings.Contains(spelling, "\\") {
				// `l\n` and `d\d` are ordinary text (`printf 'total\n'`,
				// `grep -P '\d\d'`): a backslash split counts only where a
				// command word starts.
				add(spelling + "*")
				for _, sep := range openCodeShellCommandStarts {
					add("*" + sep + spelling + "*")
				}
				continue
			}
			add("*" + spelling + "*")
		}
		// Continuation: the whole verb, then each proper prefix at line end.
		add(verb + "*" + openCodeShellContinuation)
		add("*\\" + verb + "*" + openCodeShellContinuation)
		for _, sep := range openCodeShellContinuationBoundaries {
			add("*" + sep + verb + "*" + openCodeShellContinuation)
		}
		for i := 1; i < len(verb); i++ {
			// No boundary: a line ending in a letter run glued to the
			// backslash is denied whatever precedes it, one pattern per prefix.
			if keptPrefixes[verb[:i]] {
				add("*" + verb[:i] + openCodeShellContinuation)
			}
		}
	}
	add("*>*" + openCodeShellContinuation)
	// OpenCode keeps a continued command in one parsed command, its text
	// holding the backslash-newline, so the same denies hold across it.
	for _, verb := range openCodeShellBinDirWriteVerbs {
		add(verb + "*" + openCodeShellJoined)
		add("*\\" + verb + "*" + openCodeShellJoined)
		for _, sep := range openCodeShellContinuationBoundaries {
			add("*" + sep + verb + "*" + openCodeShellJoined)
		}
		for i := 1; i < len(verb); i++ {
			add("*" + verb[:i] + "\\\n" + verb[i:] + "*")
		}
	}
	add("*>*" + openCodeShellJoined)
	// Flag-gated writers (#3613) are not write verbs: a read (`sed -n p`,
	// `tar -tf`) on a binDir file stays allowed. Each gets its bare-verb
	// denies for the split `sed\n-i …`; its per-form patterns carry none of
	// the split-spelling or continuation denies that would refuse lines
	// merely ending in a prefix of the verb.
	for _, w := range hooks.BinDirFlagWriters {
		for _, suffix := range openCodeShellBareVerbSuffixes {
			add(w.Verb + suffix)
		}
	}
	for _, form := range forms {
		for _, p := range openCodeShellBinDirFormPatterns(form) {
			add(p)
		}
	}
	return out
}

// openCodeContinuationPrefixes returns the distinct proper prefixes of verbs,
// in first-seen order, dropping any prefix with a proper suffix in the set:
// `*Y\` matches every line `*X\` matches when X ends in Y (#4171).
func openCodeContinuationPrefixes(verbs []string) []string {
	var all []string
	set := map[string]bool{}
	for _, verb := range verbs {
		for i := 1; i < len(verb); i++ {
			if p := verb[:i]; !set[p] {
				set[p] = true
				all = append(all, p)
			}
		}
	}
	var kept []string
	for _, p := range all {
		subsumed := false
		for j := 1; j < len(p); j++ {
			if set[p[j:]] {
				subsumed = true
				break
			}
		}
		if !subsumed {
			kept = append(kept, p)
		}
	}
	return kept
}

// openCodeShellBinDirFormPatterns returns the denies that name one bin-dir
// form: a write verb or redirection into it, a flag-gated writer's write
// flag, an environment variable naming it as a write directory, and an
// interpreter naming it (#3613, #3879, #3887, #3890).
func openCodeShellBinDirFormPatterns(form string) []string {
	var out []string
	// One pattern per boundary, with `?` for the character after the verb,
	// keeps the config under Linux's 128 KiB limit on the one variable that
	// carries it (#3627): a pattern per argument separator and per quoting
	// overflowed it. `?` also takes `"cp"`, `'cp'`, `/cp"` and `{cp,`, and a
	// word that merely starts with a verb (`mvn`, `cpp`) in a command naming
	// binDir is denied too, accepted as fail-safe.
	perFormBoundaries := append([]string{"\\", "{"}, openCodeShellVerbBoundaries...)
	for _, verb := range openCodeShellBinDirWriteVerbs {
		out = append(out, verb+"?*"+form+"*")
		for _, sep := range perFormBoundaries {
			out = append(out, "*"+sep+verb+"?*"+form+"*")
		}
	}
	out = append(out, "*>*"+form+"*")
	for _, w := range hooks.BinDirFlagWriters {
		for _, frag := range w.Globs {
			out = append(out, "*"+w.Verb+frag+form+"*")
		}
	}
	// A variable naming a later write directory (`GOBIN=DIR go install`,
	// `go env -w GOBIN=DIR`, #3879), a GOENV file go writes or a GOFLAGS
	// carrying -o (#3887).
	for _, v := range hooks.BinDirEnvWriters {
		out = append(out, "*"+v+"=*"+form+"*")
	}
	// An interpreter naming binDir (`node22 -e '…' <binDir>/gh`, #3890). The
	// space keeps a form's dropped path prefix (`/home/ubuntu` before a
	// suffix form) from supplying the name, so running the binary stays
	// allowed. A word merely containing one before binDir (`ls node_modules
	// <binDir>`) is denied too, accepted as fail-safe.
	for _, g := range hooks.BinDirInterpreterGlobs {
		out = append(out, "*"+g+"* *"+form+"*")
	}
	return out
}

// openCodeReadPermission is always a pattern map: "*" from g, every scoped
// pattern g grants, then the secret deny-list backstop.
func openCodeReadPermission(g *openCodeToolGrant) *openCodePatternMap {
	pm := newOpenCodePatternMap()
	base := openCodeDeny
	if g != nil && g.bare {
		base = openCodeAllow
	}
	pm.set("*", base)
	if g != nil {
		for _, scope := range g.scopes {
			pm.set(scope, openCodeAllow)
		}
	}
	for _, pattern := range openCodeSecretDenyBackstop {
		pm.set(pattern, openCodeDeny)
	}
	return pm
}

// openCodeEditPermission builds the edit and the write permission alike: 2.x
// gives write its own action (#3304). It is always a pattern map: "*" from g, every scoped
// pattern g grants, the secret and project-config deny-list backstops, and a
// deny for every pattern in denyDirPatterns — the read-only half of the
// external_directory allow-list's directory entries (manager.go's
// NIGHTGAUGE_SKILL_DIR, and the running binary's own NIGHTGAUGE_BIN dir,
// #1638 fix round finding 8): a stage may Read under either, but never Edit
// or Write into it. Without this deny, external_directory's allow of
// NIGHTGAUGE_BIN plus edit's own default "*": "allow" (every stage skill
// grants Edit and Write) lets a stage plant an executable on the operator's
// PATH.
func openCodeEditPermission(g *openCodeToolGrant, denyDirPatterns []string) *openCodePatternMap {
	pm := newOpenCodePatternMap()
	base := openCodeDeny
	if g != nil && g.bare {
		base = openCodeAllow
	}
	pm.set("*", base)
	if g != nil {
		for _, scope := range g.scopes {
			pm.set(scope, openCodeAllow)
		}
	}
	for _, pattern := range openCodeSecretDenyBackstop {
		pm.set(pattern, openCodeDeny)
	}
	for _, pattern := range openCodeProjectConfigDenyBackstop {
		pm.set(pattern, openCodeDeny)
	}
	for _, pattern := range denyDirPatterns {
		pm.set(pattern, openCodeDeny)
	}
	return pm
}

// openCodeExternalDirectoryPermission is always a pattern map: "*": "deny",
// then every pattern in allow as "allow".
func openCodeExternalDirectoryPermission(allow []string) *openCodePatternMap {
	pm := newOpenCodePatternMap()
	pm.set("*", openCodeDeny)
	for _, pattern := range allow {
		pm.set(pattern, openCodeAllow)
	}
	return pm
}

// openCodeTmpDirAllowPatterns are the external_directory allow-list entries
// for the /tmp literal every six stage skills use (skills/nightgauge-{issue-
// pickup,feature-planning,feature-dev,feature-validate,pr-create,pr-merge}),
// FLAT, directly under /tmp with no subdirectory.
//
// #1638 fix round finding (AC4, ADR-022's dated amendment): opencode 1.18.30
// asks external_directory for dirname(file)+"/*", never the file's own
// path — a probe of a per-file allow entry (`/tmp/automerge.err`, or the
// same with a real wildcard) against a real read/write of exactly that path
// was refused every time, because the pattern that would have to match is
// the literal six-character string "/tmp/*" (a literal "*" character, not a
// wildcard placeholder), not the file's own name at all. A per-file
// allow-list can therefore never work on this binary; only an entry that
// matches that literal string does, one per resolved form of /tmp (macOS
// resolves /tmp to /private/tmp, ADR-022 § 9's last bullet).
//
// A second #1638 fix round finding, dated after that amendment, corrects it:
// opencode 1.18.30's own Wildcard.match (bundled source:
// `o.replace(/[.+^${}()|[\]\\]/g,"\\$&").replace(/\*/g,".*").replace(/\?/g,".")`,
// tested anchored `^...$`) turns a CONFIGURED "*" into the regex ".*", which
// DOES cross a "/". A pattern of "/tmp/*" therefore matches every nested
// request too, not only the flat one: a two-levels-down file's own request,
// "/tmp/a/b/*", matches "^/tmp/.*$" exactly as the flat request "/tmp/*"
// does. That is wider than ADR-022's own recorded cost (every file directly
// under /tmp or /private/tmp) — it is the whole tree, at any depth, for read
// and edit both (openCodeWildcardMatch models this matcher exactly;
// openCodeTmpCoverageMissing, opencode_guard_test.go, uses it to check
// coverage the same way opencode itself would, not by string equality).
//
// This entry is "/tmp/?", not "/tmp/*": "?" turns into the regex ".", one
// character, never "/". The flat request string is always the literal
// "/tmp/*" (opencode's own construction, above), whose only character after
// "/tmp/" is the literal "*" — "/tmp/?" matches that one character exactly.
// A nested request such as "/tmp/a/b/*" has more than one character after
// "/tmp/" and does not match "/tmp/?" at all. This is the narrowest pattern
// that still allows the flat case, and it depends only on opencode's own
// dirname+"/*" construction always producing that exact six-character
// string for a flat /tmp file, never on the real file name underneath it.
//
// The accepted cost is now what ADR-022's amendment always intended: every
// stage skill's read and edit tools can reach any OTHER file directly under
// /tmp or /private/tmp, not only its own — never a nested one, and never a
// /tmp symlink target outside every allow-listed directory (that request's
// own dirname+"/*" is the symlink's OWN path under /tmp, still exactly
// "/tmp/*" when the symlink itself is flat, so this narrowing does not by
// itself close a flat symlink; the secret and project-config deny-list
// backstops below are lexical on whichever path string the request carries,
// so they do not follow a symlink to its target either — a known,
// unaffected gap, not one this pattern change purports to close). The
// follow-up that moves the six stage skills to a per-run scratch directory
// (so this allow entry can be narrowed further or removed) still stands.
// The secret and project-config deny-list backstops (openCodeSecretDenyBackstop,
// openCodeProjectConfigDenyBackstop) still win over this allow where they
// apply, since edit's own deny entries are checked last (§ "external_directory
// allow-list" / openCodeEditPermission).
//
// TestOpenCodeTmpAllowListCoversStageSkills asserts every stage skill's own
// /tmp literal stays FLAT: a skill that ever needs a NESTED /tmp subdirectory
// needs its own
// dirname(file)+"/*" entry added here explicitly, this pair does not cover
// it — and, since that request string is never the bare "/tmp/*" this
// narrowed entry matches, whatever pattern covers it necessarily reopens a
// nested-tree hazard for that one path, same as the pre-narrowing "/tmp/*"
// did for the whole tree.
var openCodeTmpDirAllowPatterns = []string{"/tmp/?", "/private/tmp/?"}

// openCodeTmpLiteralRE matches a /tmp/... path literal in skill markdown or
// shell text: /tmp/ followed by a run of characters that cannot appear
// outside a path in shell (whitespace, a backslash escape and shell
// metacharacters end it — a source line inside a double-quoted shell string
// often escapes its own closing quote, "\"/tmp/x\"", and the backslash is
// never part of the path).
var openCodeTmpLiteralRE = regexp.MustCompile("/tmp/[^\\s\"'`<>;&|)\\\\]+")

// openCodeShellVarRE matches a shell variable expansion within a scanned
// literal: $(...), ${...}, $$, or a bare $NAME.
var openCodeShellVarRE = regexp.MustCompile(`\$\([^)]*\)|\$\{[^}]*\}|\$\$|\$[A-Za-z_][A-Za-z0-9_]*`)

// openCodeNormalizeTmpLiteral replaces every shell variable expansion in lit
// with "*" and collapses a run of "*" into one. Exported to this
// package's tests as the reference normalization; the scan itself
// (openCodeScanStageSkillTmpLiterals) substitutes a whole file's shell
// variables before extracting a literal, not after (openCodeCollapseStars),
// because a substitution such as $(basename "$FIXED_FILE") holds a quote
// that would otherwise cut the literal match short before its own closing
// paren.
func openCodeNormalizeTmpLiteral(lit string) string {
	return openCodeCollapseStars(openCodeShellVarRE.ReplaceAllString(lit, "*"))
}

// openCodeCollapseStars collapses a run of "*" in s into one.
func openCodeCollapseStars(s string) string {
	for strings.Contains(s, "**") {
		s = strings.ReplaceAll(s, "**", "*")
	}
	return s
}

// openCodeStageSkillDirs are the six stage skills the /tmp coverage scan and
// the external-directory allow-list (NIGHTGAUGE_SKILL_DIR) are scoped to.
var openCodeStageSkillDirs = []string{
	"nightgauge-issue-pickup",
	"nightgauge-feature-planning",
	"nightgauge-feature-dev",
	"nightgauge-feature-validate",
	"nightgauge-pr-create",
	"nightgauge-pr-merge",
}

// openCodeScanStageSkillTmpLiterals scans skillsRoot/<each of
// openCodeStageSkillDirs> for /tmp/... literals (openCodeTmpLiteralRE),
// normalizes each (openCodeNormalizeTmpLiteral) and returns the sorted,
// de-duplicated set found. TestOpenCodeTmpAllowListCoversStageSkills is what
// checks every one of them is covered by openCodeTmpDirAllowPatterns, under
// opencode's own dirname(file)+"/*" matching (openCodeTmpRequestPattern).
func openCodeScanStageSkillTmpLiterals(skillsRoot string) ([]string, error) {
	seen := map[string]bool{}
	var out []string
	for _, name := range openCodeStageSkillDirs {
		dir := filepath.Join(skillsRoot, name)
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			// Shell variables are substituted across the WHOLE file first,
			// not per matched literal: a nested substitution such as
			// $(basename "$FIXED_FILE") holds a quote, which would
			// otherwise cut openCodeTmpLiteralRE's own match short before
			// the substitution's closing paren, because a quote ends a
			// literal. Substituting first removes every quote a shell
			// substitution could hold, so the literal scan after it never
			// sees one.
			normalized := openCodeShellVarRE.ReplaceAllString(string(raw), "*")
			for _, m := range openCodeTmpLiteralRE.FindAllString(normalized, -1) {
				n := openCodeCollapseStars(m)
				if !seen[n] {
					seen[n] = true
					out = append(out, n)
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Strings(out)
	return out, nil
}

// openCodeTmpRequestPattern is the external_directory pattern opencode
// 1.18.30 itself asks permission for when a tool call touches lit, a
// worktree-external /tmp/... path found in a stage skill: dirname(lit) +
// "/*" — never lit's own path (#1638 fix round finding, AC4). This is what
// TestOpenCodeTmpAllowListCoversStageSkills checks every scanned literal
// against openCodeTmpDirAllowPatterns with (via openCodeWildcardMatch, a
// second #1638 fix round finding), so the test's own notion of "covered"
// matches opencode's real matching, not a literal string containment check
// or exact-equality check on the source list.
func openCodeTmpRequestPattern(lit string) string {
	return filepath.ToSlash(filepath.Dir(lit)) + "/*"
}

// openCodeWildcardEscapeRE is opencode 1.18.30's own Wildcard.match escape
// set (bundled source: `o.replace(/[.+^${}()|[\]\\]/g,"\\$&")`) — every
// regex metacharacter EXCEPT "*" and "?", which the same function goes on to
// treat specially, below.
var openCodeWildcardEscapeRE = regexp.MustCompile(`[.+^${}()|\[\]\\]`)

// openCodeWildcardMatch reports whether target matches pattern the way
// opencode 1.18.30's own Wildcard.match does (bundled source:
// `o.replace(/[.+^${}()|[\]\\]/g,"\\$&").replace(/\*/g,".*").replace(/\?/g,".")`,
// then `new RegExp("^"+l+"$","s").test(e)`): every regex metacharacter in
// pattern other than "*" and "?" is escaped FIRST, then "*" becomes ".*"
// (crosses "/") and "?" becomes "." (one character, including "/"), and the
// result is matched anchored at both ends. This is the function every
// pattern this file writes into a config is really evaluated against — an
// exact string-equality or containment check on the source pattern list, as
// openCodeTmpCoverageMissing (opencode_guard_test.go) used before the #1638
// fix round finding that added this function, models a different, weaker
// rule than the one opencode itself enforces.
func openCodeWildcardMatch(target, pattern string) bool {
	if re, ok := openCodeWildcardCache.Load(pattern); ok {
		return re.(*regexp.Regexp).MatchString(target)
	}
	escaped := openCodeWildcardEscapeRE.ReplaceAllString(pattern, `\$0`)
	escaped = strings.ReplaceAll(escaped, "*", ".*")
	escaped = strings.ReplaceAll(escaped, "?", ".")
	re := regexp.MustCompile("(?s)^" + escaped + "$")
	openCodeWildcardCache.Store(pattern, re)
	return re.MatchString(target)
}

// openCodeWildcardCache holds each pattern's compiled regexp. Compiling on
// every call made the bin-dir permission sweep run for minutes under -race
// and pushed the package past CI's 10-minute test timeout (#3623).
var openCodeWildcardCache sync.Map

// openCodeDirPatterns returns the external_directory allow pattern(s) for
// dir's content, recursively, each with "/**" appended: dir as given, and,
// when it differs, dir resolved through symlinks (best effort — a failure to
// resolve just skips the second form rather than refusing the config). Both
// forms are needed, empirically, not only on macOS's well-known /tmp ->
// /private/tmp: a bounded probe against opencode 1.18.30 (TestOpenCodeIncludesReadAllowed)
// found a tool call's own filePath reported unresolved
// (/var/folders/.../T/skill/_includes/note.md) even though the same
// directory's macOS TMPDIR prefix is a symlink (/var -> /private/var), so an
// allow-list built only from the resolved form did not match it. A dir given
// already resolved also gets its system-alias form (openCodePathForms), so
// /private/tmp/x is matched as /tmp/x too (#1651). nil when dir is "".
func openCodeDirPatterns(dir string) []string {
	var patterns []string
	for _, form := range openCodePathForms(dir) {
		patterns = append(patterns, form+"/**")
	}
	return patterns
}

// openCodeSystemAliases are the top-level system symlinks a worktree is
// reached through: /tmp, which points at /private/tmp on macOS. A path the
// operator names under a macOS TMPDIR (/var/folders/...) is named in that
// form, which openCodePathForms keeps as given.
var openCodeSystemAliases = []string{"/tmp"}

// openCodePathForms is every form in which a tool call can name path, cleaned
// and de-duplicated: as given, resolved through symlinks, and the resolved
// form re-rooted on a system alias (openCodeSystemAliases) that resolves to
// its prefix — /private/tmp/wt is also /tmp/wt on macOS, and a model handed
// either form uses it (#1651: a step's /tmp/... path was rejected by an
// allow-list that listed only /private/tmp/...). EvalSymlinks cannot find the
// alias forms, which point AT the path rather than out of it. Resolution is
// best effort: a path that does not resolve keeps only its given form. nil
// when path is "".
func openCodePathForms(path string) []string {
	if path == "" {
		return nil
	}
	forms := []string{filepath.Clean(path)}
	add := func(p string) {
		p = filepath.Clean(p)
		for _, f := range forms {
			if f == p {
				return
			}
		}
		forms = append(forms, p)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return forms
	}
	add(resolved)
	for _, alias := range openCodeSystemAliases {
		target, err := filepath.EvalSymlinks(alias)
		if err != nil || target == alias {
			continue
		}
		if rel, err := filepath.Rel(target, resolved); err == nil && rel != ".." && !strings.HasPrefix(rel, "../") {
			add(filepath.Join(alias, rel))
		}
	}
	return forms
}

// openCodeWorktreeRelativeDirPatterns returns the edit-deny pattern(s) for
// dir, expressed the way opencode 1.18.30's edit, write AND read tools ask
// permission: `patterns:[path.relative(Instance.worktree, file)]` (bundled
// source: `n.ask({permission:"edit",patterns:[qo.relative(y.worktree,u)]...})`).
// Instance.worktree is the git worktree root for a git repository, and "/"
// for a directory that is not one.
//
// ADR-022's 2026-09-15 amendment, and the openCodeEditDenyPatterns this
// function replaces, recorded a different, wrong rule ("a pattern starting
// with / never matches for edit"; "a pattern with no glob metacharacter never
// matches"). Both were artifacts of that amendment's own fixture, a plain
// t.TempDir() with no .git, where Instance.worktree really is "/" and a
// leading-slash-stripped absolute path happens to equal the correct relative
// form by coincidence. A second, bounded probe against the real binary in an
// actual git worktree (TestProbeA9SkillEditInGitWorktree, ADR-022's
// 2026-09-15 correction) found the old, absolute-path-derived pattern never
// matches there: an edit of NIGHTGAUGE_SKILL_DIR/_includes/note.md succeeded
// when it must be denied (AC2).
//
// worktreeDir's own git top-level (openCodeGitTopLevel, a filesystem walk-up
// for a ".git" entry — never a `git` subprocess, so this function, like
// openCodePermissionMap, stays pure) is the relative root when worktreeDir is
// one; "/" otherwise, matching opencode's own non-git fallback exactly, which
// TestOpenCodeIncludesReadAllowed's bare t.TempDir() fixture still exercises
// deliberately. Every real dispatch's WorktreeDir IS the git worktree
// Manager.RunStage created, so this finds it as its own top-level directly.
//
// Both the given and the symlink-resolved form of the resolved root and of
// dir are combined (openCodeDirPatterns' own reasoning: opencode can report
// either form for either path, independently, under macOS's /var ->
// /private/var), de-duplicated.
func openCodeWorktreeRelativeDirPatterns(worktreeDir, dir string) []string {
	if dir == "" {
		return nil
	}
	root := string(filepath.Separator)
	if worktreeDir != "" {
		if top, ok := openCodeGitTopLevel(worktreeDir); ok {
			root = top
		}
	}
	roots := openCodePathForms(root)
	dirs := openCodePathForms(dir)
	var out []string
	seen := map[string]bool{}
	for _, rt := range roots {
		for _, d := range dirs {
			rel, err := filepath.Rel(rt, d)
			if err != nil {
				continue
			}
			p := filepath.ToSlash(rel) + "/**"
			if !seen[p] {
				seen[p] = true
				out = append(out, p)
			}
		}
	}
	return out
}

// openCodeReadOnlyDirEditPatterns denies edits under dir in both forms OpenCode
// asks in: relative to the worktree (openCodeWorktreeRelativeDirPatterns), and,
// for a file outside the worktree on 2.7.0, the absolute path the call named.
// With only the first, a stage on 2.7.0 could edit its own skill files (#4552,
// TestOpenCodeIncludesEditDeniedInGitWorktree).
//
// The absolute form is there for every name the external_directory allow-list
// admits dir under: below an allow-listed root, or in the worktree, in each of
// that root's path forms (a binary built into the repository's own bin/ is
// reached as /tmp/wt/bin and as /private/tmp/wt/bin). A directory it does not
// admit gets none, because external_directory refuses it and the config has a
// size budget.
func openCodeReadOnlyDirEditPatterns(opts RunOptions, dir string) []string {
	patterns := openCodeWorktreeRelativeDirPatterns(opts.WorktreeDir, dir)
	for _, root := range append(OpenCodeExternalDirectoryAllowRoots(opts), opts.WorktreeDir) {
		rootForms := openCodePathForms(root)
		for _, below := range openCodePathsBelow(rootForms, openCodePathForms(dir)) {
			for _, form := range rootForms {
				pattern := filepath.ToSlash(filepath.Join(form, below)) + "/**"
				if !slices.Contains(patterns, pattern) {
					patterns = append(patterns, pattern)
				}
			}
		}
	}
	return patterns
}

// openCodePathsBelow is each distinct relative path from one of roots down to
// one of dirs, "." when they are the same. A pair where dir is not below root
// gives nothing.
func openCodePathsBelow(roots, dirs []string) []string {
	var below []string
	for _, root := range roots {
		for _, dir := range dirs {
			rel, err := filepath.Rel(root, dir)
			if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || slices.Contains(below, rel) {
				continue
			}
			below = append(below, rel)
		}
	}
	return below
}

// openCodeWorktreeAliasConfigDenyPatterns carries the project-config edit
// backstop (openCodeProjectConfigDenyBackstop) to the worktree's other forms.
// An edit's pattern is its path relative to OpenCode's worktree, so a file
// named through another form of the worktree — /tmp/wt/opencode.json when
// OpenCode runs in /private/tmp/wt, which the external_directory allow-list
// now admits (#1651) — asks as "../../../tmp/wt/opencode.json", which the
// bare "opencode.json*" pattern does not match. This denies the config paths
// under each such relative prefix, and under the form's absolute path, which is
// how 2.7.0 asks (#4552). nil when worktreeDir is "", is not in a git
// repository, or has one form only.
func openCodeWorktreeAliasConfigDenyPatterns(worktreeDir string) []string {
	if worktreeDir == "" {
		return nil
	}
	top, ok := openCodeGitTopLevel(worktreeDir)
	if !ok {
		return nil
	}
	forms := openCodePathForms(top)
	var out []string
	seen := map[string]bool{}
	for _, root := range forms {
		for _, form := range forms {
			rel, err := filepath.Rel(root, form)
			if err != nil || rel == "." {
				continue
			}
			for _, prefix := range []string{filepath.ToSlash(rel), form} {
				for _, p := range openCodeProjectConfigDenyBackstop {
					pattern := prefix + "/" + p
					if !seen[pattern] {
						seen[pattern] = true
						out = append(out, pattern)
					}
				}
			}
		}
	}
	return out
}

// openCodeGitTopLevel walks dir and its ancestors for a ".git" entry (file or
// directory, so a linked worktree's own gitdir pointer file counts, not just
// a primary checkout's .git directory), the same directory `git rev-parse
// --show-toplevel` would report — a filesystem walk-up, deliberately never a
// `git` subprocess, so openCodeWorktreeRelativeDirPatterns stays pure. ok is
// false when no ancestor (up to the filesystem root) has one: dir is not
// inside a git repository at all.
func openCodeGitTopLevel(dir string) (top string, ok bool) {
	d := filepath.Clean(dir)
	for {
		if _, err := os.Lstat(filepath.Join(d, ".git")); err == nil {
			return d, true
		}
		parent := filepath.Dir(d)
		if parent == d {
			return "", false
		}
		d = parent
	}
}

// openCodeSkillDir is the directory RunOptions.SkillPath names (manager.go's
// own NIGHTGAUGE_SKILL_DIR: filepath.Dir(skillPath), read by the
// NIGHTGAUGE_SKILL_DIR upsertEnvVar call), or "" when the dispatch names none.
func openCodeSkillDir(opts RunOptions) string {
	if opts.SkillPath == "" {
		return ""
	}
	return filepath.Dir(opts.SkillPath)
}

// openCodeReadOnlySkillsRoot is the skills tree the skill was rendered from
// (opencodeallow.SkillsRoot, #2191) when it lies outside the worktree: the
// external_directory allow-list admits it so the rendered skill's absolute
// read directives resolve, and the edit map denies it so that admission is
// read-only. A tree inside the worktree is "" here: it is the repository's
// own source (the core repo editing its skills/), which the stage may change
// like any other file, and it needs no external_directory entry.
func openCodeReadOnlySkillsRoot(opts RunOptions) string {
	root := opencodeallow.SkillsRootOf(opts.SkillPath)
	if root == "" || opencodeallow.InsideWorktree(opts.WorktreeDir, root) {
		return ""
	}
	return root
}

// openCodeExternalDirectoryAllowList is ADR-022 § "external_directory
// allow-list": the worktree in each of its forms (ADR-022's 2026-09-22
// amendment, #1651), NIGHTGAUGE_SKILL_DIR, the context and output file dirs
// when they are outside the worktree, and the six stage skills' /tmp literals
// in both /tmp and /private/tmp forms.
//
// The NIGHTGAUGE_BIN dir is deliberately NOT here (#1638 fix round finding
// 5/9, item 4): a scan of the six stage skills' own committed text finds
// every $NIGHTGAUGE_BIN reference is `BINARY="${NIGHTGAUGE_BIN:-}"` followed
// by running $BINARY (bash execution, never gated by external_directory —
// this ADR's own "the external_directory check is a lexical backstop; bash
// redirection is not covered by it anyway") or
// `export PATH="$(dirname "$BINARY"):$PATH"` (a shell variable assignment,
// not a Read/cat/cd of a path under it) — no skill Reads, cats or cds into
// NIGHTGAUGE_BIN. Allow-listing it bought a stage nothing the six skills
// actually use, while letting a Read tool call inspect the running
// nightgauge binary's own directory (a self-hosted repo's own build output,
// on a machine where NIGHTGAUGE_BIN is the checkout's own bin/, or any
// sibling files an operator placed beside the binary). binDir no longer
// reaches this function (openCodePermissionMap's own edit-deny backstop,
// openCodeWorktreeRelativeDirPatterns, still denies EDITING it as defense in
// depth, belt-and-suspenders past external_directory's own "*": "deny"
// default already refusing everything else there).
func openCodeExternalDirectoryAllowList(opts RunOptions) []string {
	// The worktree itself, in every form (#1651). OpenCode needs no
	// permission for a path inside its own instance directory, but it
	// compares lexically, against the directory as the process sees it
	// (resolved): a tool call naming the worktree through a symlink — /tmp/wt
	// for /private/tmp/wt — is "external" and was refused.
	allow := openCodeDirPatterns(opts.WorktreeDir)
	for _, root := range OpenCodeExternalDirectoryAllowRoots(opts) {
		if root == opencodeallow.TmpRoot || root == opencodeallow.PrivateTmpRoot {
			// The literal, narrower openCodeTmpDirAllowPatterns below is
			// what opencode's own lexical matcher actually needs for these
			// two roots (see that var's own doc comment) — openCodeDirPatterns'
			// "/**" form would be a different, wider pattern than the one
			// that has been probed against the real binary.
			continue
		}
		allow = append(allow, openCodeDirPatterns(root)...)
	}
	allow = append(allow, openCodeTmpDirAllowPatterns...)
	return allow
}

// openCodeAllowOptions projects RunOptions' three allow-list-relevant fields
// into opencodeallow.Options.
func openCodeAllowOptions(opts RunOptions) opencodeallow.Options {
	return opencodeallow.Options{
		SkillPath:   opts.SkillPath,
		WorktreeDir: opts.WorktreeDir,
		ContextFile: opts.ContextFile,
		OutputFile:  opts.OutputFile,
		// The run's knowledge base (#2194): allow-listed for read AND write,
		// the one external root the edit map does not deny.
		KnowledgeDir: opts.KnowledgeDir,
		// The skills tree the render resolved, read-only (#2191).
		SkillsRoot: openCodeReadOnlySkillsRoot(opts),
		// The render's rewritten include copies, read-only (#2789).
		IncludeCacheDir: opencodeallow.GrantedIncludeCacheRoot(),
	}
}

// OpenCodeExternalDirectoryAllowRoots returns the resolved directories a read
// outside the worktree is allowed to touch: NIGHTGAUGE_SKILL_DIR, the
// context/output file directories (when outside the worktree), and the
// /tmp, /private/tmp scratch roots — the same set
// openCodeExternalDirectoryAllowList encodes as glob patterns, as plain
// directories for a caller that resolves symlinks itself rather than
// pattern-matching a request string. Delegates to internal/opencodeallow,
// the actual source of truth shared with internal/hooks' dispatch-time gate
// (#1816) — that package cannot import this one (an import cycle:
// opencodeplugin -> hooks -> adapters -> opencodeplugin), so the roots logic
// lives there and this is a thin, RunOptions-shaped wrapper around it, kept
// so openCodeExternalDirectoryAllowList's own callers and this package's
// tests still read naturally. TestOpenCodeExternalDirectoryGateRootsMatchAllowList
// checks openCodeExternalDirectoryAllowList is still built from exactly
// these roots.
func OpenCodeExternalDirectoryAllowRoots(opts RunOptions) []string {
	return opencodeallow.Roots(openCodeAllowOptions(opts))
}

// OpenCodeStageBinDir is the directory of an OpenCode stage's own copy of the
// nightgauge binary under the run's root runRoot, or "" for no root (#3688).
func OpenCodeStageBinDir(runRoot string) string {
	if runRoot == "" {
		return ""
	}
	return filepath.Join(runRoot, "bin")
}

// OpenCodeBinDir is the running nightgauge binary's directory (the binary
// manager.go exports to stages as NIGHTGAUGE_BIN), the source of the
// permission map's external_directory allow-list entry for it (#1638).
// Exported so the adapter's PrepareRunRoot (opencode.go) and the `nightgauge
// opencode config` verb (cmd/nightgauge/opencode.go) call the identical
// function — TestOpenCodeConfigVerbMatchesTheAdapter checks their output
// byte for byte, which a divergent BinDir between the two paths would break.
// Best-effort: a failure to resolve the running binary never refuses the
// config, the same way manager.go's hostBinaryPath's failure never blocks a
// spawn.
//
// The protected directory comes only from the running binary
// (os.Executable). This adapter runs no binary-discovery cascade, so it has
// no per-user shim rung (~/.nightgauge/bin/nightgauge), and the
// NIGHTGAUGE_BIN and PATH this process sees do not move it: discovery and
// the shim rung live in the skills' preflight cascade and guard.sh step 3a
// (#3613).
func OpenCodeBinDir() string {
	if dir := openCodeBinDirOverride.Load(); dir != nil {
		return *dir
	}
	self, err := os.Executable()
	if err != nil || self == "" {
		return ""
	}
	return filepath.Dir(self)
}

// openCodeBinDirOverride replaces os.Executable's directory in
// OpenCodeBinDir for a test (SwapOpenCodeBinDirForTest).
var openCodeBinDirOverride atomic.Pointer[string]

// SwapOpenCodeBinDirForTest makes OpenCodeBinDir return dir until the
// returned function restores it. The go test binary lives in a randomly
// named build directory, which the permission map would otherwise carry into
// a golden (TestOpenCodeConfigGolden).
func SwapOpenCodeBinDirForTest(dir string) (restore func()) {
	prev := openCodeBinDirOverride.Swap(&dir)
	return func() { openCodeBinDirOverride.Store(prev) }
}

// openCodePermissionMap builds the ADR-022 § 9 / #1638 permission map for
// opts. binDir is OpenCodeBinDir()'s result, threaded in by the caller so
// this function stays pure (BuildOpenCodeConfig's own contract). stageBinDir
// is the directory of the stage's own binary copy (#3688): edit and write
// deny it, and nothing else here names it — the shell deny-list keeps binDir
// alone, because the parent's verification of the copy is the boundary.
func openCodePermissionMap(opts RunOptions, binDir, stageBinDir string) *openCodePermissionJSON {
	grants := openCodeToolGrants(opts.AllowedTools)
	var editDenyDirPatterns []string
	for _, readOnly := range []string{
		openCodeSkillDir(opts), binDir, stageBinDir, openCodeReadOnlySkillsRoot(opts),
		// The include cache is granted for read only, like the skills tree (#2789).
		opencodeallow.GrantedIncludeCacheRoot(),
	} {
		editDenyDirPatterns = append(editDenyDirPatterns, openCodeReadOnlyDirEditPatterns(opts, readOnly)...)
	}
	editDenyDirPatterns = append(editDenyDirPatterns, openCodeWorktreeAliasConfigDenyPatterns(opts.WorktreeDir)...)
	return &openCodePermissionJSON{
		Wildcard: openCodeDeny,
		Read:     openCodeReadPermission(grants["read"]),
		Edit:     openCodeEditPermission(openCodeEditGrant(grants), editDenyDirPatterns),
		Write:    openCodeEditPermission(grants["write"], editDenyDirPatterns),
		Glob:     openCodeScalarPermission(grants["glob"]),
		Grep:     openCodeScalarPermission(grants["grep"]),
		Shell:    openCodeShellPermission(grants["shell"], binDir, opts.WorktreeDir),
		// subagent is denied whatever the stage grants: gates.js refuses
		// every subagent call (ADR-022 AC9, #1748), and OpenCode drops a tool
		// whose permission is a bare deny from the tool list it offers the
		// model, so no step is spent on a guaranteed refusal. A granted task
		// also made OpenCode's own truncation notice tell the model to
		// delegate to the Task tool (#2178).
		Subagent:  openCodeDeny,
		WebFetch:  openCodeScalarPermission(grants["webfetch"]),
		WebSearch: openCodeScalarPermission(grants["websearch"]),
		Skill:     openCodeScalarPermission(grants["skill"]),
		// execute is 2.x's code-execution tool. Neither the shell deny-list
		// backstop nor the careful-gate plugin governs it, and no stage's
		// allowed-tools names an equivalent, so it is denied whatever the
		// stage grants (#3304).
		Execute: openCodeDeny,
		// question asks the user and waits for an answer. A headless run has
		// no one to answer — the autonomy contract, the reason
		// AskUserQuestion is disabled — and "ask" is forbidden (ADR-022 § 9),
		// so it is denied whatever the stage grants (#3304).
		Question:          openCodeDeny,
		DoomLoop:          openCodeDeny,
		ExternalDirectory: openCodeExternalDirectoryPermission(openCodeExternalDirectoryAllowList(opts)),
	}
}

// The project-config tamper gate (ADR-022 § 8; #1638).
//
// openCodeProjectConfigTamperCheck refuses a dispatch when the worktree's
// opencode.json, opencode.jsonc or .opencode/ differ from the base branch:
// modified, staged, untracked, git-ignored, committed on top of the base tip,
// or hidden from git's own diff machinery by a skip-worktree or
// assume-unchanged bit. A stage must not rewrite the OpenCode config the next
// stage in the same worktree runs under (addNightgaugePluginToConfig and
// BuildOpenCodeConfig together are the only writers Nightgauge itself uses;
// this gate is what refuses one a stage wrote on its own).
//
// Three independent legs, each scoped to exactly those paths, because no
// single git command catches everything a stage could do:
//
//  1. `git status --porcelain=v1 --ignored --untracked-files=all` — every
//     difference from HEAD and the index: modified, staged, untracked or
//     git-ignored. git itself does not follow a symlink to list untracked
//     files inside its target, so a symlinked .opencode is reported as itself
//     — the issue's "symlinks are compared as links, not followed" — without
//     this function resolving anything by hand.
//  2. `git diff --name-only <base> -- <paths>` against the worktree's base
//     (openCodeTamperGateBase) — status alone only ever sees a difference
//     from HEAD, which is wrong once a stage commits its tamper:
//     Manager.RunStage reuses one worktree across every stage of a run, and a
//     later stage's HEAD is whatever an earlier stage committed. The base is
//     the commit the worktree was created at, which ensureWorktree records in
//     the worktree's own git admin directory (gitworktree.BaseCommitFile,
//     #1825): not the live default-branch ref, which both refused a worktree
//     created from a primary checkout already carrying an unmerged config
//     change and could be moved by a stage to hide a committed tamper. A
//     worktree with no record (created before #1825, or not by the pipeline)
//     falls back to the merge-base with the default branch, and one with no
//     resolvable default branch at all skips this leg; both say so on warn.
//     Every other failure resolving the base or running the diff refuses.
//  3. `git ls-files -v -- <paths>` — a path a stage marked skip-worktree or
//     assume-unchanged (`git update-index --skip-worktree`/`--assume-unchanged`)
//     is invisible to both (1) and (2): git's own diff and status machinery
//     is told to assume it matches the index and never inspect its content.
//     ls-files -v reports every tracked path's flag regardless (uppercase
//     "H" is the normal, unmarked state; anything else is the bit itself,
//     which is offending on its own — a legitimate dispatch never sets one on
//     these paths).
//
// Nothing under those paths is ever read; only named.
//
// worktreeDir == "" is the one open case, kept lenient rather than refused: a
// caller that names no worktree at all is not a real dispatch (every one
// names Manager.RunStage's own worktree), and dozens of PreDispatch tests
// across this package construct a RunOptions with no WorktreeDir to test
// something else entirely. Once worktreeDir is non-empty, though, this
// function fails CLOSED, never open, on anything git itself cannot confirm
// clean: a worktreeDir git reports is not a git repository (a stage's
// dispatch config named a path outside any checkout, or one whose .git a
// prior stage removed or corrupted) refuses with that reason, it does not
// silently pass — #1638 fix round finding: the prior version treated "not a
// git repository" as "nothing to compare, so allow it", exactly backwards
// for a gate whose whole job is refusing an unverifiable worktree. A git
// status failure for any OTHER reason (git missing from PATH, a corrupt
// object database) already returned a refusal below and is unchanged.
func openCodeProjectConfigTamperCheck(ctx context.Context, worktreeDir string) error {
	return openCodeProjectConfigTamperCheckTo(ctx, worktreeDir, os.Stderr)
}

// openCodeProjectConfigTamperCheckTo is openCodeProjectConfigTamperCheck with
// the writer leg 2's fallback and skip notices go to.
func openCodeProjectConfigTamperCheckTo(ctx context.Context, worktreeDir string, warn io.Writer) error {
	if worktreeDir == "" {
		return nil
	}
	const gitProtectedPathsDoc = "opencode.json, opencode.jsonc or .opencode/"
	protectedPaths := []string{"opencode.json", "opencode.jsonc", ".opencode"}

	seen := map[string]bool{}
	var paths []string
	add := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		paths = append(paths, p)
	}

	// Leg 1: everything status sees relative to HEAD and the index.
	// --untracked-files=all is explicit, not left to git's default or an
	// operator's global status.showUntrackedFiles: the default ("normal")
	// collapses an entirely untracked directory to one line (".opencode/",
	// naming no file inside it), and the issue requires each offending path
	// named.
	statusArgs := append([]string{"status", "--porcelain=v1", "--ignored", "--untracked-files=all", "--"}, protectedPaths...)
	out, err := openCodeGitOutput(ctx, worktreeDir, statusArgs...)
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			stderr := strings.TrimSpace(string(exitErr.Stderr))
			if strings.Contains(stderr, "not a git repository") {
				return fmt.Errorf(
					"opencode: refused: %s is not a git repository, so its %s cannot be verified against a base branch. "+
						"See docs/decisions/022-opencode-multi-provider-adapter.md § 8",
					worktreeDir, gitProtectedPathsDoc)
			}
			return fmt.Errorf("opencode: checking %s for project-config tamper: git status: %s", worktreeDir, stderr)
		}
		return fmt.Errorf("opencode: checking %s for project-config tamper: %w", worktreeDir, err)
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) < 4 {
			continue
		}
		add(line[3:])
	}

	// Leg 2: committed on top of the worktree's base, which status alone
	// misses in a worktree a later stage reuses.
	base, notice, err := openCodeTamperGateBase(ctx, worktreeDir)
	if err != nil {
		return fmt.Errorf(
			"opencode: refused: cannot resolve the base %s's %s is compared against: %v. "+
				"See docs/decisions/022-opencode-multi-provider-adapter.md § 8",
			worktreeDir, gitProtectedPathsDoc, err)
	}
	if notice != "" {
		fmt.Fprintf(warn, "opencode: tamper gate: %s: %s\n", worktreeDir, notice)
	}
	if base != "" {
		diffArgs := append([]string{"diff", "--no-ext-diff", "--no-textconv", "--name-only", base, "--"}, protectedPaths...)
		diffOut, err := openCodeGitOutput(ctx, worktreeDir, diffArgs...)
		if err != nil {
			return fmt.Errorf(
				"opencode: refused: cannot diff %s's %s against its base %s: %s. "+
					"See docs/decisions/022-opencode-multi-provider-adapter.md § 8",
				worktreeDir, gitProtectedPathsDoc, base, openCodeGitErrText(err))
		}
		for _, line := range strings.Split(strings.TrimSpace(diffOut), "\n") {
			add(line)
		}
	}

	// Leg 3: a skip-worktree or assume-unchanged bit on a protected path
	// hides a working-tree edit from both legs above.
	lsArgs := append([]string{"ls-files", "-v", "--"}, protectedPaths...)
	if lsOut, err := openCodeGitOutput(ctx, worktreeDir, lsArgs...); err == nil {
		for _, line := range strings.Split(strings.TrimRight(lsOut, "\n"), "\n") {
			if len(line) < 3 || line[0] == 'H' {
				continue
			}
			add(line[2:])
		}
	}

	if len(paths) == 0 {
		return nil
	}
	sort.Strings(paths)
	return fmt.Errorf(
		"opencode: refused: %s's %s differs from the base branch (modified, untracked, git-ignored, committed on top of the base tip, or skip-worktree/assume-unchanged): %s. "+
			"A stage must not rewrite the OpenCode config the next stage in this worktree runs under. See docs/decisions/022-opencode-multi-provider-adapter.md § 8",
		worktreeDir, gitProtectedPathsDoc, strings.Join(paths, ", "))
}

// openCodeTamperGateBase resolves the commit openCodeProjectConfigTamperCheck's
// second leg diffs worktreeDir against (#1825).
//
// The worktree's recorded creation commit (gitworktree.BaseCommitFile in its
// own git admin directory) wins. A record that exists but is unreadable,
// malformed or names no commit is an error: something wrote it, and the gate
// cannot tell a damaged record from a stage hiding a tamper behind one.
//
// With no record, the base is the merge-base of HEAD with the default branch
// (openCodeTamperGateBaseRef), and notice says so: that ref is live and shared
// with the primary checkout, so the comparison is weaker. A failed merge-base
// (shallow history, unrelated histories) is an error. With no default branch
// to resolve either, base is "" and notice says the leg was skipped.
func openCodeTamperGateBase(ctx context.Context, worktreeDir string) (base, notice string, err error) {
	gitDir, err := openCodeGitOutput(ctx, worktreeDir, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return "", "", fmt.Errorf("git rev-parse --absolute-git-dir: %s", openCodeGitErrText(err))
	}
	recordPath := filepath.Join(strings.TrimSpace(gitDir), gitworktree.BaseCommitFile)
	data, readErr := os.ReadFile(recordPath)
	switch {
	case readErr == nil:
		sha := strings.TrimSpace(string(data))
		if !openCodeCommitSHA.MatchString(sha) {
			return "", "", fmt.Errorf("recorded base commit in %s is malformed: %q", recordPath, sha)
		}
		if !openCodeGitRefExists(ctx, worktreeDir, sha+"^{commit}") {
			return "", "", fmt.Errorf("recorded base commit %s (%s) names no commit in this repository", sha, recordPath)
		}
		return sha, "", nil
	case !errors.Is(readErr, fs.ErrNotExist):
		return "", "", fmt.Errorf("reading recorded base commit: %w", readErr)
	}

	baseRef, ok := openCodeTamperGateBaseRef(ctx, worktreeDir)
	if !ok {
		return "", "no recorded creation commit and no default branch to compare against; committed changes to the OpenCode config are not checked", nil
	}
	mergeBase, err := openCodeGitOutput(ctx, worktreeDir, "merge-base", "HEAD", baseRef)
	if err != nil {
		return "", "", fmt.Errorf("git merge-base HEAD %s: %s", baseRef, openCodeGitErrText(err))
	}
	mergeBase = strings.TrimSpace(mergeBase)
	if mergeBase == "" {
		return "", "", fmt.Errorf("git merge-base HEAD %s printed nothing", baseRef)
	}
	return mergeBase, fmt.Sprintf("no recorded creation commit; comparing against the merge-base with %s, a live ref a stage can move", baseRef), nil
}

// openCodeCommitSHA is a full SHA-1 or SHA-256 object name.
var openCodeCommitSHA = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)

// openCodeGitErrText is a failed git invocation's stderr when it has one.
func openCodeGitErrText(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
			return stderr
		}
	}
	return err.Error()
}

// openCodeTamperGateBaseRef resolves the ref openCodeTamperGateBase falls back
// to when a worktree carries no recorded creation commit: the remote's default branch when
// one is configured (a real pipeline worktree always has an "origin" remote —
// Manager.RunStage clones it from the target repository), else the local
// branch of the same name, mirroring internal/execution's own
// resolveBaseRef/detectDefaultBranch (worktree_sweep.go). Duplicated locally
// rather than imported: internal/execution imports this package (adapters),
// so the reverse import would cycle. ok is false when neither a remote nor a
// local ref for the resolved default branch name exists — a repository with
// no commit reachable from anywhere but HEAD, which openCodeTamperGateBase
// reports as a skipped leg, not as a refusal.
func openCodeTamperGateBaseRef(ctx context.Context, worktreeDir string) (ref string, ok bool) {
	defaultBranch := "main"
	if out, err := openCodeGitOutput(ctx, worktreeDir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
		if name := strings.TrimPrefix(strings.TrimSpace(out), "origin/"); name != "" {
			defaultBranch = name
		}
	} else {
		for _, candidate := range []string{"main", "master"} {
			if openCodeGitRefExists(ctx, worktreeDir, "refs/remotes/origin/"+candidate) || openCodeGitRefExists(ctx, worktreeDir, "refs/heads/"+candidate) {
				defaultBranch = candidate
				break
			}
		}
	}
	if openCodeGitRefExists(ctx, worktreeDir, "refs/remotes/origin/"+defaultBranch) {
		return "origin/" + defaultBranch, true
	}
	if openCodeGitRefExists(ctx, worktreeDir, "refs/heads/"+defaultBranch) {
		return defaultBranch, true
	}
	return "", false
}

// openCodeGitRefExists reports whether ref resolves to a commit in dir.
func openCodeGitRefExists(ctx context.Context, dir, ref string) bool {
	return openCodeGitCommand(ctx, dir, "rev-parse", "--verify", "--quiet", ref).Run() == nil
}

// openCodeGitOutput runs a git command in dir and returns its trimmed-of-
// nothing stdout (the caller trims what it needs: a porcelain listing's
// leading status columns are significant).
func openCodeGitOutput(ctx context.Context, dir string, args ...string) (string, error) {
	out, err := openCodeGitCommand(ctx, dir, args...).Output()
	return string(out), err
}

// openCodeGitHardeningArgs are prepended to every git invocation the tamper
// gate makes (#1826). The gate runs in the unisolated orchestrator process,
// against a worktree a Bash-capable stage has just had write access to: a
// stage can `git config core.fsmonitor '<script>'` there with no path
// argument for external_directory to check, and the gate's own `git status`
// would then run that script outside every OpenCode isolation boundary.
// Command-line -c overrides every config file, so the worktree's repo-local
// config can no longer name a program for these invocations to execute.
var openCodeGitHardeningArgs = []string{
	"-c", "core.fsmonitor=false",
	"-c", "core.hooksPath=/dev/null",
}

// openCodeGitCommand builds a tamper-gate git invocation in dir: the
// hardening overrides above, and GIT_CONFIG_NOSYSTEM=1 so the system-wide
// config is not read either.
func openCodeGitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	full := append(append([]string{}, openCodeGitHardeningArgs...), "-C", dir)
	cmd := exec.CommandContext(ctx, "git", append(full, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1")
	return cmd
}
