package hooks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

const pluginHooksDir = "claude-plugins/nightgauge/hooks"

// stubBinary writes a stand-in for the binary that records its argv in calls
// and then runs body.
func stubBinary(t *testing.T, body string) (bin, calls string) {
	t.Helper()
	dir := t.TempDir()
	bin, calls = filepath.Join(dir, "nightgauge"), filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$*\" >>'" + calls + "'\n" + body + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, calls
}

// helpText is what a binary that predates `hook pre-tool-use` does with it:
// cobra prints the parent command's help and exits 0.
const helpText = `echo "Claude Code hook implementations"; echo; echo "Usage:"`

// TestPreToolUseWrapper pins what Claude Code sees for each answer the binary
// can give. Claude Code runs the tool call unless it gets a deny decision or
// exit 2, so an answer that is neither must never reach it from a gate that did
// not run.
func TestPreToolUseWrapper(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the hook wrappers are bash-only")
	}
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	optedIn := gittestRepo(t)
	optIn(t, optedIn)
	notOptedIn := gittestRepo(t)
	const deny = `{"hookSpecificOutput":{"hookEventName":"PreToolUse","permissionDecision":"deny","permissionDecisionReason":"r"}}`

	cases := []struct {
		name, body, cwd    string
		wantCode           int
		wantOut, wantErr   string // substrings; "" means none
		wantLog, wrapperSh string
	}{
		{name: "allow is silent", body: "exit 0", cwd: optedIn},
		{name: "deny passes through", body: "printf '%s\\n' '" + deny + "'", cwd: optedIn, wantOut: deny},
		{name: "a failing binary blocks", body: "echo boom >&2; exit 1", cwd: notOptedIn, wantCode: 2, wantErr: "blocked without being checked"},
		{name: "a deny from a failing binary still blocks", body: "printf '%s\\n' '" + deny + "'; exit 1", cwd: optedIn, wantCode: 2, wantErr: "exit 1"},
		{name: "an old binary denies where opted in", body: helpText, cwd: optedIn, wantOut: "older than the plugin", wantLog: "[hook-denied]"},
		{name: "an old binary skips elsewhere", body: helpText, cwd: notOptedIn, wantLog: "[hook-skipped]"},
		{name: "session start announces an old binary", body: helpText, cwd: notOptedIn, wantOut: "NOT enforcing", wantLog: "[hook-skipped]", wrapperSh: "binary-check.sh"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wrapper := tc.wrapperSh
			if wrapper == "" {
				wrapper = "pre-tool-use.sh"
			}
			bin, calls := stubBinary(t, tc.body)
			stdout, stderr, code, log := runHookWrapper(t, repoRoot, wrapper, tc.cwd, map[string]string{"NIGHTGAUGE_BIN": bin})
			if code != tc.wantCode {
				t.Errorf("exit %d, want %d (stderr %q)", code, tc.wantCode, stderr)
			}
			for _, c := range []struct{ what, got, want string }{
				{"stdout", stdout, tc.wantOut}, {"stderr", stderr, tc.wantErr}, {"log", log, tc.wantLog},
			} {
				if (c.want == "" && c.got != "") || !strings.Contains(c.got, c.want) {
					t.Errorf("%s = %q, want %q", c.what, c.got, c.want)
				}
			}
			if stdout != "" && !json.Valid([]byte(stdout)) {
				t.Errorf("stdout is not one JSON document: %q", stdout)
			}
			// One process of the binary per tool call, and no token lookup.
			if got, _ := readFileIfExists(t, calls); got != "hook pre-tool-use\n" {
				t.Errorf("the binary was called with %q, want one `hook pre-tool-use`", got)
			}
		})
	}
}

// TestGateHooksBlockOnFailure pins the hooks.json side of a gate: a hook whose
// wrapper declares the `gate` policy also blocks when Claude Code cancels it at
// its time limit, which no script can do for itself, and one Bash call starts
// one gate.
func TestGateHooksBlockOnFailure(t *testing.T) {
	repoRoot, err := findRepoRoot()
	if err != nil {
		t.Fatalf("findRepoRoot: %v", err)
	}
	dir := filepath.Join(repoRoot, filepath.FromSlash(pluginHooksDir))
	data, err := os.ReadFile(filepath.Join(dir, "hooks.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct {
				Command   string `json:"command"`
				Timeout   int    `json:"timeout"`
				Async     bool   `json:"async"`
				OnFailure string `json:"onFailure"`
			} `json:"hooks"`
		} `json:"hooks"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	scriptRe := regexp.MustCompile(`/hooks/([a-z-]+\.sh)`)
	gates, bashHooks := 0, 0
	for event, groups := range doc.Hooks {
		for _, group := range groups {
			for _, h := range group.Hooks {
				m := scriptRe.FindStringSubmatch(h.Command)
				if m == nil {
					t.Errorf("%s: no hook script in %q", event, h.Command)
					continue
				}
				if event == "PreToolUse" && regexp.MustCompile(`^(?:`+group.Matcher+`)$`).MatchString("Bash") {
					bashHooks++
				}
				script, err := os.ReadFile(filepath.Join(dir, m[1]))
				if err != nil {
					t.Fatal(err)
				}
				isGate := strings.Contains(string(script), "NIGHTGAUGE_HOOK_ON_MISSING_BINARY=gate")
				if !isGate {
					if h.OnFailure != "" {
						t.Errorf("%s %s is not a gate but sets onFailure %q", event, m[1], h.OnFailure)
					}
					continue
				}
				gates++
				if h.OnFailure != "block" || h.Async {
					t.Errorf("%s %s is a gate: want onFailure \"block\" and not async, got %q async=%v", event, m[1], h.OnFailure, h.Async)
				}
				if h.Timeout < 60 {
					t.Errorf("%s %s: a %d s limit blocks calls on a busy machine, want at least 60", event, m[1], h.Timeout)
				}
			}
		}
	}
	if gates != 2 {
		t.Errorf("found %d gate hooks, want 2 (pre-tool-use.sh, prompt-sanitize.sh)", gates)
	}
	if bashHooks != 1 {
		t.Errorf("a Bash call starts %d PreToolUse hooks, want 1", bashHooks)
	}
}
