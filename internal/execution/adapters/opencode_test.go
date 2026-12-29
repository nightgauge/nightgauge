package adapters

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/models"
)

// openCodeForbiddenFlags are the flags the opencode adapter must never emit
// (ADR-022 § The command, § 9, § 18): each one either approves tool calls
// without the permission map, publishes the session, or exposes a listener to
// the network or to other origins. TestOpenCodeNeverEmitsBypassFlags checks
// the full list.
var openCodeForbiddenFlags = []string{"--auto", "--yolo", "--dangerously-skip-permissions", "--share", "--port", "--mdns", "--cors"}

// assertNoForbiddenFlag fails when any argv element spells a forbidden flag
// in a form opencode accepts: `--auto=true`, `--auto.x` or
// `--dangerouslySkipPermissions` as well as the plain flag
// (openCodeForbiddenFlagIn).
func assertNoForbiddenFlag(t *testing.T, args []string) {
	t.Helper()
	for _, a := range args {
		if f, ok := openCodeForbiddenFlagIn(a); ok {
			t.Errorf("argv carries forbidden flag %s as %q: %q", f, a, args)
		}
	}
}

func TestOpenCodeAdapterIdentity(t *testing.T) {
	a := NewOpenCodeAdapter()
	if a.Name() != "opencode" {
		t.Errorf("Name() = %q, want opencode", a.Name())
	}
	if !a.Agentic() {
		t.Error("Agentic() = false; opencode drives a real tool loop and must be dispatchable")
	}
	if !a.UsesStdin() {
		t.Error("UsesStdin() = false; stdin is the only prompt channel the adapter has (ADR-022 § 19)")
	}
}

// TestOpenCodeBuildCommandArgv pins the exact argv, in order. The model is
// ADR-022 § 1's split-on-the-first-slash fixture: provider "lmstudio", model
// "qwen/qwen3.8-27b".
func TestOpenCodeBuildCommandArgv(t *testing.T) {
	cmd, args, _ := NewOpenCodeAdapter().BuildCommand(RunOptions{
		Prompt:      "implement the issue",
		Model:       "lmstudio/qwen/qwen3.8-27b",
		WorktreeDir: "/work/nightgauge-issue-1612",
		IssueNumber: 1612,
		Repo:        "nightgauge/nightgauge",
		Stage:       "feature-dev",
	})
	if cmd != "opencode" {
		t.Errorf("cmd = %q, want opencode", cmd)
	}
	want := []string{
		"run", "--standalone", "--format", "json", "--print-logs", "--log-level", "error",
		"-m", "lmstudio/qwen/qwen3.8-27b",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("argv =\n  %q\nwant\n  %q", args, want)
	}
	assertNoForbiddenFlag(t, args)
	// OpenCode 2.x rejects `run --dir` and reads a positional as prompt text
	// (spike #3197): the worktree reaches opencode only as cmd.Dir.
	for i, a := range args {
		if a == "--dir" || a == "/work/nightgauge-issue-1612" {
			t.Errorf("argv[%d] = %q; the worktree must reach opencode as the working directory, not on argv", i, a)
		}
	}
}

// TestOpenCodeBuildCommandWithholdsOperatorInstallRiskFromTheChild (#1635/A11
// round 8, #1802): the install-risk marker is manager-only. It travels in
// RunRoot.OperatorInstallRisk, which manager.go reads before BuildCommand
// runs, so BuildCommand's returned env, the opencode child's environment,
// carries neither the old variable name nor the flagged directory.
func TestOpenCodeBuildCommandWithholdsOperatorInstallRiskFromTheChild(t *testing.T) {
	const flagged = "/home/operator/.opencode"
	_, _, env := NewOpenCodeAdapter().BuildCommand(RunOptions{
		Model: "lmstudio/qwen/qwen3.8-27b",
		RunRoot: &RunRoot{
			Env:                 map[string]string{},
			OperatorInstallRisk: flagged,
		},
	})
	if got, ok := env["NIGHTGAUGE_OPENCODE_OPERATOR_INSTALL_RISK"]; ok {
		t.Errorf("child env carries NIGHTGAUGE_OPENCODE_OPERATOR_INSTALL_RISK = %q; this marker is manager-only and must not reach the opencode child process", got)
	}
	for k, v := range env {
		if v == flagged {
			t.Errorf("child env[%s] = %q names the flagged operator directory; it must reach only the manager", k, v)
		}
	}
}

// TestOpenCodePromptNeverOnArgv is the prompt-channel contract (ADR-022 § 19):
// a 200 KiB prompt that opens with `--auto` puts no prompt bytes on argv — as
// a positional it would exceed Linux's 128 KiB per-argument cap and be parsed
// as the auto-approve flag — and delivery writes no temp file at all, so there
// is no 0600 file to leak and nothing to clean up after exit.
func TestOpenCodePromptNeverOnArgv(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	worktree := t.TempDir()

	prompt := "--auto " + strings.Repeat("implement the issue as specified. ", 200*1024/34+1)
	if len(prompt) < 200*1024 {
		t.Fatalf("fixture prompt is %d bytes, want at least 200 KiB", len(prompt))
	}

	a := NewOpenCodeAdapter()
	if !a.UsesStdin() {
		t.Fatal("UsesStdin() = false: the manager would not deliver the prompt on stdin")
	}
	_, args, env := a.BuildCommand(RunOptions{
		Prompt:      prompt,
		Model:       "lmstudio/qwen/qwen3.8-27b",
		WorktreeDir: worktree,
	})

	total := 0
	for _, arg := range args {
		total += len(arg)
		if strings.Contains(arg, "implement the issue") || strings.Contains(prompt, arg) && len(arg) > 16 {
			t.Errorf("argv element carries prompt bytes: %.80q", arg)
		}
	}
	if total > 1024 {
		t.Errorf("argv totals %d bytes; with the prompt off argv it is a few dozen", total)
	}
	assertNoForbiddenFlag(t, args)
	for k, v := range env {
		if strings.Contains(v, "implement the issue") {
			t.Errorf("env %s carries prompt bytes", k)
		}
	}

	for _, dir := range []string{tmp, worktree} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 0 {
			t.Errorf("BuildCommand wrote %d file(s) under %s; stdin delivery needs none", len(entries), dir)
		}
	}
}

// TestOpenCodeServerPasswordIsRandomPerBuild: every spawn gets its own
// non-empty OPENCODE_SERVER_PASSWORD, and it never reaches argv.
func TestOpenCodeServerPasswordIsRandomPerBuild(t *testing.T) {
	t.Setenv(openCodeServerPasswordEnvVar, "inherited-from-the-host")
	a := NewOpenCodeAdapter()
	opts := RunOptions{Model: "lmstudio/q", WorktreeDir: "/w", Prompt: "p"}

	_, args1, env1 := a.BuildCommand(opts)
	_, args2, env2 := a.BuildCommand(opts)
	p1, p2 := env1[openCodeServerPasswordEnvVar], env2[openCodeServerPasswordEnvVar]

	if p1 == "" || p2 == "" {
		t.Fatalf("%s missing from the adapter env: %q, %q", openCodeServerPasswordEnvVar, p1, p2)
	}
	if p1 == p2 {
		t.Errorf("two builds produced the same password %q; it must be fresh per spawn", p1)
	}
	if p1 == "inherited-from-the-host" {
		t.Error("the host's value was reused; the adapter must mint its own")
	}
	if len(p1) < 20 {
		t.Errorf("password is %d characters; want at least 128 bits of randomness", len(p1))
	}
	for _, args := range [][]string{args1, args2} {
		for _, arg := range args {
			if strings.Contains(arg, p1) || strings.Contains(arg, p2) || arg == "-p" || arg == "--password" {
				t.Errorf("password reached argv: %q", args)
			}
		}
	}
}

// TestOpenCodeEnvContract covers the all-adapters exports beside the ones the
// registry-driven tests in adapters_test.go already assert for every adapter.
func TestOpenCodeEnvContract(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "ghs_contract_token")
	_, _, env := NewOpenCodeAdapter().BuildCommand(RunOptions{
		Model:       "anthropic/claude-sonnet-5",
		IssueNumber: 1612,
		Repo:        "nightgauge/nightgauge",
		Stage:       "feature-dev",
		TargetRepo:  "nightgauge/nightgauge",
		RunID:       "01890a5d-ac96-774b-bcce-b302099a8057",
		ContextFile: "/ctx.json",
		OutputFile:  "/out.json",
	})
	want := map[string]string{
		"GITHUB_TOKEN":              "ghs_contract_token",
		"NIGHTGAUGE_ADAPTER":        "opencode",
		"NIGHTGAUGE_OUTPUT_FORMAT":  "json",
		"NIGHTGAUGE_RUN_ID":         "01890a5d-ac96-774b-bcce-b302099a8057",
		"NIGHTGAUGE_TARGET_REPO":    "nightgauge/nightgauge",
		"NIGHTGAUGE_ISSUE_NUMBER":   "1612",
		"NIGHTGAUGE_REPO":           "nightgauge/nightgauge",
		"NIGHTGAUGE_STAGE":          "feature-dev",
		"NIGHTGAUGE_DISPATCH_MODEL": "anthropic/claude-sonnet-5",
		"NIGHTGAUGE_CONTEXT_FILE":   "/ctx.json",
		"NIGHTGAUGE_OUTPUT_FILE":    "/out.json",
	}
	for k, v := range want {
		if env[k] != v {
			t.Errorf("env[%s] = %q, want %q", k, env[k], v)
		}
	}

	t.Setenv("GITHUB_TOKEN", "")
	_, _, env = NewOpenCodeAdapter().BuildCommand(RunOptions{Model: "lmstudio/q"})
	if v, ok := env["GITHUB_TOKEN"]; ok {
		t.Errorf("GITHUB_TOKEN exported as %q with none in the host environment", v)
	}
	// With no run root prepared there is nothing to point OpenCode at, and
	// BuildCommand invents none.
	for k := range env {
		if strings.HasPrefix(k, "XDG_") || strings.HasPrefix(k, "OPENCODE_DISABLE_") {
			t.Errorf("BuildCommand exported %s with no run root prepared", k)
		}
	}

	// The run root's environment, which PrepareRunRoot resolves, is exported
	// exactly as prepared (ADR-022 § 8).
	root := &RunRoot{Dir: "/r", Env: map[string]string{
		"XDG_DATA_HOME":                       "/r/data",
		"OPENCODE_DISABLE_CLAUDE_CODE_PROMPT": "1",
		"GH_CONFIG_DIR":                       "/operator/gh",
	}}
	_, _, env = NewOpenCodeAdapter().BuildCommand(RunOptions{Model: "lmstudio/q", RunRoot: root})
	for k, v := range root.Env {
		if env[k] != v {
			t.Errorf("env[%s] = %q, want the run root's %q", k, env[k], v)
		}
	}
}

// TestOpenCodeGate pins the enable switch: exactly "1" opens it, and an open
// gate prints every unenforced control; anything else refuses with remediation.
func TestOpenCodeGate(t *testing.T) {
	for _, v := range []string{"", "0", "true", "yes", " 1", "1 "} {
		var warn bytes.Buffer
		err := openCodeGate(v, &warn)
		if err == nil {
			t.Errorf("gate value %q opened the gate; only exactly \"1\" may", v)
			continue
		}
		for _, want := range []string{ExperimentalOpenCodeEnvVar + "=1", "--adapter", "NIGHTGAUGE_ADAPTER", "subagent cost", "stage limits", "permission map", "safety plugin"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal for %q does not mention %q: %v", v, want, err)
			}
		}
		if warn.Len() != 0 {
			t.Errorf("a refused dispatch printed the enabled-dispatch warning: %q", warn.String())
		}
	}

	var warn bytes.Buffer
	if err := openCodeGate("1", &warn); err != nil {
		t.Fatalf("gate value \"1\" refused: %v", err)
	}
	out := warn.String()
	if !strings.Contains(out, "[opencode] WARNING: experimental adapter enabled by "+ExperimentalOpenCodeEnvVar+"=1") {
		t.Errorf("warning header missing:\n%s", out)
	}
	if len(openCodeUnenforcedControls) == 0 {
		t.Fatal("no unenforced controls listed; when the last one lands, the gate goes with it")
	}
	for _, c := range openCodeUnenforcedControls {
		if !strings.Contains(out, "- "+c.name+": "+c.gap) {
			t.Errorf("warning does not list control %q:\n%s", c.name, out)
		}
	}
}

// TestOpenCodeWarningDisclosesWhereThePromptCanGo: the model a stage names is
// not the only place its prompt can go, and the warning is the operator's only
// disclosure of the others. The per-run config pins small_model and every
// built-in agent's model to the dispatched one and narrows enabled_providers
// to its provider, and no config layer below it can change a key it sets
// (ADR-022 § 8, § 15), so the egress defaults are enforced and have no line.
// But the target repository's opencode.json and .opencode/ still load until
// #1638, and they can add what the per-run config does not set: an agent or
// subagent of their own, with its own model on the dispatched provider and no
// steps cap, an MCP server of their own, which OpenCode starts beside the
// default branch's (#1626), a remote instructions URL, or a provider header that
// carries an environment variable to the model server. They can also add options.model
// to the dispatched model's own entry or an agent's own options, or a
// variant, and change the model actually served without touching the pinned
// id; on anthropic, options.speed or options.fallbacks the same way; and an
// agent's options.mcpServers can send ANTHROPIC_API_KEY, or another variable
// the run holds, as an authorization token to a URL of their choosing. They
// and an inherited operator config can also set a hosted model's limits,
// which the per-run config leaves to the catalog, and the model a hosted
// provider other than anthropic is sent as, which it gives no block. And an
// endpoint can forward: a local Ollama serves its cloud models from Ollama's
// hosted service (§ 3, § Endpoints). So the tamper-gate line names what the
// repository can add, including the three routes #1638 has yet to close, the
// endpoint line names the other model and Ollama cloud models, and the
// stage-limits line names the limits. The warning is also the only disclosure
// of what the output redaction leaves in place and of the stage limits a run
// does not get, so those lines name exactly what is redacted and which limit
// is missing, and the subagent-cost line says a stage's subagents can take
// it past its cost budget before it is stopped. Repository steering is no
// longer on it: the per-run config names the repository's steering files as
// instructions (#1626). Nor is stream parsing: usage, cost and the served
// model's identity are recorded (#1624, #1630).
func TestOpenCodeWarningDisclosesWhereThePromptCanGo(t *testing.T) {
	gaps := map[string]string{}
	for _, c := range openCodeUnenforcedControls {
		gaps[c.name] = c.gap
	}
	for _, enforced := range []string{"egress defaults", "repository steering", "stream parsing"} {
		if _, ok := gaps[enforced]; ok {
			t.Errorf("the warning still lists %s, which is enforced now", enforced)
		}
	}
	for name, wants := range map[string][]string{
		"project-config tamper gate": {
			"the target repository's opencode.json and .opencode/", "cannot change a key the per-run config sets",
			"agent or subagent of their own", "no steps cap", "an MCP server of their own, which OpenCode starts",
			"remote instructions URL", "header on the provider block",
			"forge token", "options.model", "without touching the pinned id", "options.speed", "options.fallbacks",
			"options.mcpServers", "ANTHROPIC_API_KEY",
		},
		"stage limits": {
			"token cap on a hosted model", "is not passed to OpenCode", "steps cap",
			"anthropic's included", "the repository or your OpenCode config sets them", "never compacted",
		},
		"subagent cost": {
			"a subagent's steps never reach", "once the stage has ended", "not stopped while they run", "budget_exceeded",
			"only partly read", "cannot be verified", "the dispatched model's rates", "under-counted",
		},
		"endpoint policy": {"Ollama cloud model", "Ollama's hosted service", "the stage to another model"},
		"output redaction": {
			"only the values of the server password, GITHUB_TOKEN, GH_TOKEN, GITLAB_TOKEN",
			"the dispatched provider", "every other secret the child holds", "stays in it",
		},
	} {
		gap, ok := gaps[name]
		if !ok {
			t.Errorf("the warning has no %q control", name)
			continue
		}
		for _, want := range wants {
			if !strings.Contains(gap, want) {
				t.Errorf("the %q warning line does not say %q:\n  %s", name, want, gap)
			}
		}
	}
}

// openCodeADR is ADR-022, which the tests below keep the adapter in step with.
const openCodeADR = "../../../docs/decisions/022-opencode-multi-provider-adapter.md"

// TestOpenCodeUnenforcedControlsMatchADR: the enabled-dispatch warning is the
// operator's only disclosure of what an opencode dispatch runs without, so
// openCodeUnenforcedControls lists exactly the rows of ADR-022's "Control not
// yet enforced" table, in the same order, and every row names its owning
// change. A control recorded in one and not the other fails here.
func TestOpenCodeUnenforcedControlsMatchADR(t *testing.T) {
	raw, err := os.ReadFile(openCodeADR)
	if err != nil {
		t.Fatalf("read %s: %v", openCodeADR, err)
	}
	owners := regexp.MustCompile(`^#\d+(, #\d+)*$`)
	var rows []string
	inTable := false
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			if inTable {
				break
			}
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		switch {
		case !inTable:
			inTable = len(cells) == 2 && cells[0] == "Control not yet enforced"
		case strings.Trim(cells[0], "-: ") == "":
			// The header's separator row.
		default:
			if len(cells) != 2 || !owners.MatchString(cells[1]) {
				t.Errorf("ADR-022 row %q does not name its owning change as #N[, #N]", line)
			}
			rows = append(rows, cells[0])
		}
	}
	if len(rows) == 0 {
		t.Fatalf("%s has no \"Control not yet enforced\" table", openCodeADR)
	}

	names := make([]string, len(openCodeUnenforcedControls))
	for i, c := range openCodeUnenforcedControls {
		names[i] = c.name
		if strings.TrimSpace(c.gap) == "" {
			t.Errorf("control %q does not say what the dispatch runs without", c.name)
		}
	}
	if strings.Join(rows, "\n") != strings.Join(names, "\n") {
		t.Errorf("the warning and ADR-022's \"Control not yet enforced\" table differ; they must match exactly, in order:\n  ADR-022: %q\n  warning: %q", rows, names)
	}
}

// TestOpenCodeSubagentCostGapNotesAC9Denial guards #1748's finding: the
// "subagent cost" row's gap text must keep saying the gap is currently
// unreachable because gates.js denies every `task` tool call unconditionally
// (AC9's fallback), not merely that the watchdog cannot stop a stage while
// its subagents spend. Without this, a future edit could silently revert the
// row to describing the gap as a live risk, drifting from ADR-022 § 3 again.
func TestOpenCodeSubagentCostGapNotesAC9Denial(t *testing.T) {
	for _, c := range openCodeUnenforcedControls {
		if c.name != "subagent cost" {
			continue
		}
		if !strings.Contains(c.gap, "AC9") {
			t.Errorf("subagent cost row's gap text no longer mentions AC9's `task` denial: %q", c.gap)
		}
		if !strings.Contains(c.gap, "unreachable") {
			t.Errorf("subagent cost row's gap text no longer says the gap is currently unreachable: %q", c.gap)
		}
		return
	}
	t.Fatal("openCodeUnenforcedControls has no \"subagent cost\" row")
}

// TestOpenCodeCaptureScriptWritesOnlyAClearedCapture runs capture.sh against a
// fake opencode, from a copy of its directory. The fixtures it writes are
// committed, so a capture naming an IPv4 address other than 127.0.0.1, on a
// line of its own or beside 127.0.0.1, must fail and leave the fixtures exactly
// as they were, with nothing left behind in staging, and so must one whose
// address follows a NUL byte or invalid UTF-8 (#1708). A clean capture
// replaces them, with the home directory replaced by ~ as a literal string.
func TestOpenCodeCaptureScriptWritesOnlyAClearedCapture(t *testing.T) {
	for _, tool := range []string{"bash", "perl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not on PATH", tool)
		}
	}
	script, err := os.ReadFile(filepath.Join("testdata", "opencode-cli", "capture.sh"))
	if err != nil {
		t.Fatal(err)
	}
	const oldVersion, oldHelp = "previous version\n", "previous help\n"

	capture := func(t *testing.T, help string, env ...string) (string, []byte, error) {
		t.Helper()
		dir := t.TempDir() // stands in for testdata/opencode-cli
		for name, body := range map[string]string{"capture.sh": string(script), "version.txt": oldVersion, "run-help.txt": oldHelp} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		bin := t.TempDir()
		// The help is a file, not a variable, so it can hold a NUL byte.
		fake := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 9.9.9; else cat \"$FAKE_OPENCODE_HELP_FILE\"; fi\n"
		if err := os.WriteFile(filepath.Join(bin, "opencode"), []byte(fake), 0o755); err != nil {
			t.Fatal(err)
		}
		helpFile := filepath.Join(bin, "help.txt")
		if err := os.WriteFile(helpFile, []byte(help), 0o644); err != nil {
			t.Fatal(err)
		}
		staging := t.TempDir()
		cmd := exec.Command("bash", filepath.Join(dir, "capture.sh"))
		cmd.Env = append(os.Environ(),
			"PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"TMPDIR="+staging,
			"FAKE_OPENCODE_HELP_FILE="+helpFile)
		cmd.Env = append(cmd.Env, env...)
		out, runErr := cmd.CombinedOutput()

		if left, err := os.ReadDir(staging); err != nil || len(left) != 0 {
			t.Errorf("capture.sh left %d staging entries behind (%v)", len(left), err)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 3 {
			var names []string
			for _, e := range entries {
				names = append(names, e.Name())
			}
			t.Errorf("the fixture directory holds %q; want only capture.sh and the two fixtures", names)
		}
		return dir, out, runErr
	}
	fixtures := func(t *testing.T, dir string) map[string]string {
		t.Helper()
		got := map[string]string{}
		for _, name := range []string{"version.txt", "run-help.txt"} {
			b, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			got[name] = string(b)
		}
		return got
	}

	for name, help := range map[string]string{
		"address on its own line":  "opencode run [message..]\n  --attach  e.g., http://192.0.2.10:4096\n",
		"address beside 127.0.0.1": "opencode run [message..]\n  --attach  e.g., http://127.0.0.1:4096 or http://192.0.2.10:4096\n",
		"address after a NUL byte": "opencode run [message..]\n  --attach \x00 e.g., http://192.0.2.10:4096\n",
		"address after bad UTF-8":  "opencode run [message..]\n  --attach \xff\xfe e.g., http://192.0.2.10:4096\n",
	} {
		t.Run("refused/"+name, func(t *testing.T) {
			dir, out, err := capture(t, help, "LC_ALL=en_US.UTF-8")
			if err == nil {
				t.Errorf("capture.sh accepted a capture naming 192.0.2.10; want a non-zero exit\n%s", out)
			}
			got := fixtures(t, dir)
			if got["version.txt"] != oldVersion || got["run-help.txt"] != oldHelp {
				t.Errorf("a refused capture rewrote the committed fixtures: %q", got)
			}
		})
	}

	t.Run("clean", func(t *testing.T) {
		const help = "opencode run [message..]\n  --attach  e.g., http://127.0.0.1:4096\n"
		dir, out, err := capture(t, help)
		if err != nil {
			t.Fatalf("capture.sh refused a clean capture: %v\n%s", err, out)
		}
		got := fixtures(t, dir)
		if got["version.txt"] != "9.9.9\n" || got["run-help.txt"] != help {
			t.Errorf("a clean capture was not written as captured: %q", got)
		}
	})
	// #1708: HOME is replaced as a literal string. A `#` in it would break a
	// sed s#…#~# expression, and a `.` there would match any character.
	t.Run("home with # and regex characters", func(t *testing.T) {
		const home = "/tmp/user#1.x"
		help := "opencode run [message..]\n  --dir  default " + home + "/work, not /tmp/user#1Xx/work\n"
		dir, out, err := capture(t, help, "HOME="+home)
		if err != nil {
			t.Fatalf("capture.sh refused a clean capture: %v\n%s", err, out)
		}
		if got, want := fixtures(t, dir)["run-help.txt"], "opencode run [message..]\n  --dir  default ~/work, not /tmp/user#1Xx/work\n"; got != want {
			t.Errorf("run-help.txt = %q, want %q", got, want)
		}
	})

	t.Run("empty home", func(t *testing.T) {
		const help = "opencode run [message..]\n  --dir  default /work\n"
		dir, out, err := capture(t, help, "HOME=")
		if err != nil {
			t.Fatalf("capture.sh refused a clean capture with HOME empty: %v\n%s", err, out)
		}
		if got := fixtures(t, dir)["run-help.txt"]; got != help {
			t.Errorf("with HOME empty, run-help.txt = %q, want it unchanged %q", got, help)
		}
	})
}

// TestOpenCodePreDispatchReadsTheEnvironment checks the hook the manager calls
// reads the switch from the process environment.
func TestOpenCodePreDispatchReadsTheEnvironment(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // no ~/.opencode, whatever the real home holds
	a := &OpenCodeAdapter{managedConfig: []string{}, settings: fixedOpenCodeSettings(config.OpenCodeConfig{})}
	t.Setenv(ExperimentalOpenCodeEnvVar, "")
	if err := a.PreDispatch(context.Background(), RunOptions{}); err == nil {
		t.Error("PreDispatch allowed a dispatch with the switch unset")
	}
	t.Setenv(ExperimentalOpenCodeEnvVar, "1")
	if err := a.PreDispatch(context.Background(), RunOptions{}); err != nil {
		t.Errorf("PreDispatch refused with the switch set: %v", err)
	}
}

// TestOpenCodePreDispatchRequiresTheAnthropicAPIKey is ADR-022 § 17's key
// requirement. An anthropic/ stage through OpenCode authenticates only with
// ANTHROPIC_API_KEY, so with the variable unset or empty PreDispatch refuses
// every anthropic/ model before spawn, with the switch set, and names
// claude-headless as the way to run a Claude subscription. With the variable
// set the dispatch passes this check: run isolation leaves OpenCode no stored
// login to use instead (TestOpenCodeRunStartsWithNoStoredLogin,
// TestOpenCodeWithholdsEnv). Driven by the registry, so a model release adds
// cases. Any other provider key never meets this check.
func TestOpenCodePreDispatchRequiresTheAnthropicAPIKey(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	a := &OpenCodeAdapter{managedConfig: []string{}, settings: fixedOpenCodeSettings(config.OpenCodeConfig{})}

	anthropic := []string{" anthropic/claude-sonnet-5", "Anthropic/claude-sonnet-5"}
	for _, m := range models.All() {
		if m.Provider == "anthropic" && !strings.Contains(m.ID, "/") {
			anthropic = append(anthropic, "anthropic/"+m.ID)
		}
	}
	if len(anthropic) == 2 {
		t.Fatal("the model registry has no anthropic model; nothing exercises a registry id")
	}

	t.Setenv(ExperimentalOpenCodeEnvVar, "1")
	for _, key := range []string{"", "unset"} {
		if key == "unset" {
			os.Unsetenv("ANTHROPIC_API_KEY") // t.Setenv above restores it
		} else {
			t.Setenv("ANTHROPIC_API_KEY", key)
		}
		for _, model := range anthropic {
			err := a.PreDispatch(context.Background(), RunOptions{Model: model})
			if err == nil {
				t.Errorf("PreDispatch(%q) with ANTHROPIC_API_KEY %s allowed the dispatch", model, key)
				continue
			}
			for _, want := range []string{
				"ANTHROPIC_API_KEY is not set", "subscription or OAuth login",
				"--adapter claude-headless", "NIGHTGAUGE_ADAPTER=claude-headless", "§ 17",
			} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("refusal of %q does not say %q: %v", model, want, err)
				}
			}
		}
	}

	t.Setenv("ANTHROPIC_API_KEY", "set-by-the-test")
	for _, model := range anthropic[2:] {
		if err := a.PreDispatch(context.Background(), RunOptions{Model: model}); err != nil {
			t.Errorf("PreDispatch(%q) with ANTHROPIC_API_KEY set = %v; want the dispatch allowed", model, err)
		}
	}

	t.Setenv("ANTHROPIC_API_KEY", "")
	for _, model := range []string{"lmstudio/qwen/qwen3.8-27b", "openai/gpt-5.5", "openrouter/anthropic/claude-sonnet-5"} {
		if err := a.PreDispatch(context.Background(), RunOptions{Model: model}); err != nil {
			t.Errorf("PreDispatch(%q) without ANTHROPIC_API_KEY = %v; only an anthropic/ model needs it", model, err)
		}
	}
}

// TestOpenCodePreDispatchRefusesPlatformProviders (ADR-022 § 17): a model on
// a provider whose credentials are the forge's or a cloud platform's is
// refused before spawn, with the switch set or not and whatever keys the
// environment holds, and no enabled-dispatch warning precedes the refusal.
// github-copilot runs on GITHUB_TOKEN, the forge's gh login, which every
// stage keeps and which serves Claude on a Copilot subscription; the
// platform providers that serve Claude, google-vertex-anthropic and
// amazon-bedrock, would reach it without ANTHROPIC_API_KEY. Every spelling
// of the key meets the refusal. Every other provider key passes this check.
func TestOpenCodePreDispatchRefusesPlatformProviders(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "set-by-the-test")
	t.Setenv("GITHUB_TOKEN", "fake-forge-credential-1625")
	a := &OpenCodeAdapter{managedConfig: []string{}, settings: fixedOpenCodeSettings(config.OpenCodeConfig{})}
	refused := []string{"GitHub-Copilot/claude-sonnet-5", " gitlab/duo-chat"}
	for _, p := range openCodePlatformProviders {
		refused = append(refused, p+"/claude-sonnet-5")
	}
	for _, sw := range []string{"1", ""} {
		t.Setenv(ExperimentalOpenCodeEnvVar, sw)
		for _, model := range refused {
			var err error
			stderr := captureAdapterStderr(t, func() { err = a.PreDispatch(context.Background(), RunOptions{Model: model}) })
			if err == nil {
				t.Errorf("switch %q: PreDispatch(%q) allowed the dispatch", sw, model)
				continue
			}
			for _, want := range []string{"subscription or OAuth", "own API-key variable", "§ 17"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("switch %q: the refusal of %q does not say %q: %v", sw, model, want, err)
				}
			}
			if strings.Contains(stderr, "WARNING") {
				t.Errorf("switch %q: the refusal of %q was preceded by the enabled-dispatch warning:\n%s", sw, model, stderr)
			}
			if strings.Contains(err.Error()+stderr, "fake-forge-credential-1625") {
				t.Errorf("switch %q: the refusal of %q carries the forge token's value", sw, model)
			}
		}
	}
	if err := a.PreDispatch(context.Background(), RunOptions{Model: "github-copilot/gpt-5.5"}); err == nil || !strings.Contains(err.Error(), "GITHUB_TOKEN") {
		t.Errorf("the github-copilot refusal does not name the variable it would run on: %v", err)
	}

	t.Setenv(ExperimentalOpenCodeEnvVar, "1")
	for _, model := range []string{"openai/gpt-5.5", "openrouter/anthropic/claude-sonnet-5", "lmstudio/qwen/qwen3.8-27b"} {
		var err error
		captureAdapterStderr(t, func() { err = a.PreDispatch(context.Background(), RunOptions{Model: model}) })
		if err != nil {
			t.Errorf("PreDispatch(%q) = %v; only a platform provider meets this refusal", model, err)
		}
	}
}

func TestOpenCodeValidateModel(t *testing.T) {
	a := NewOpenCodeAdapter()
	for _, ok := range []string{
		"lmstudio/qwen/qwen3.8-27b",
		"lmstudio-remote/qwen/qwen3.8-27b",
		"ollama/qwen3-coder:30b",
		"anthropic/claude-sonnet-5",
		"openrouter/meta-llama/llama-4",
	} {
		if err := a.ValidateModel(ok); err != nil {
			t.Errorf("ValidateModel(%q) = %v, want nil", ok, err)
		}
	}
	for _, bad := range []string{
		"",                // no model: OpenCode would use the operator's default
		"sonnet",          // a tier names no provider
		"claude-sonnet-5", // a registry id names no provider either
		"not-a-model",     // unknown bare id
		"/qwen",           // empty provider
		"lmstudio/",       // empty model
		"--auto/x",        // provider reads as a flag
		"lmstudio/-x",     // model reads as a flag
		"LMStudio/q",      // provider keys are lowercase
		"192.0.2.10/q",    // an address can never be a provider key
		"lmstudio/q wen",  // whitespace
		"lmstudio/q\tx",   // control character
		"lm.studio/model", // no dots in a provider key
	} {
		if err := a.ValidateModel(bad); err == nil {
			t.Errorf("ValidateModel(%q) = nil, want an error", bad)
		}
	}
}

// TestOpenCodeNeverInfersAProvider: every bare id is refused with remediation
// to name the provider, however well the registry knows it. Qualifying a bare
// registry id to its hosted provider would choose, for the operator, where the
// repository's code goes and what the stage costs (ADR-022, The command).
// Driven by the registry and the band vocabulary, so a model release adds
// cases instead of breaking the test.
func TestOpenCodeNeverInfersAProvider(t *testing.T) {
	bare := append([]string{}, models.BandsAscending...)
	for _, m := range models.All() {
		if !strings.Contains(m.ID, "/") {
			bare = append(bare, m.ID)
		}
	}
	if len(bare) <= len(models.BandsAscending) {
		t.Fatal("the model registry is empty; nothing exercises a bare registry id")
	}
	a := NewOpenCodeAdapter()
	for _, id := range bare {
		got, err := OpenCodeModelArg(id)
		if err == nil {
			t.Errorf("OpenCodeModelArg(%q) = %q; a bare id must be refused, never qualified", id, got)
			continue
		}
		for _, want := range []string{"names no provider", "<provider>/<model>"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusal of %q does not say %q: %v", id, want, err)
			}
		}
		if err := a.ValidateModel(id); err == nil {
			t.Errorf("ValidateModel(%q) = nil; the manager would spawn with no provider named", id)
		}
		_, args, _ := a.BuildCommand(RunOptions{Model: id})
		for i, arg := range args {
			if arg == "-m" || strings.HasSuffix(arg, "/"+id) {
				t.Errorf("BuildCommand(%q) put a model on argv at %d: %q", id, i, args)
			}
		}
	}
}

// TestOpenCodeArgvMatchesCapturedHelp checks the argv against real, captured
// `opencode run --help` output (testdata/opencode-cli, see its README): every
// flag the adapter emits must be an option of the captured CLI, every value it
// passes must be one of that option's declared choices, and every forbidden
// flag that the captured CLI defines must still be defined — otherwise the
// forbidden list would be guarding a name that no longer exists.
func TestOpenCodeArgvMatchesCapturedHelp(t *testing.T) {
	dir := filepath.Join("testdata", "opencode-cli")
	raw, err := os.ReadFile(filepath.Join(dir, "run-help.txt"))
	if err != nil {
		t.Fatal(err)
	}
	version, err := os.ReadFile(filepath.Join(dir, "version.txt"))
	if err != nil {
		t.Fatal(err)
	}
	help := string(raw)
	ver, _ := ParseOpenCodeVersion(string(version))

	if !strings.Contains(help, "USAGE\n  opencode run [flags]") {
		t.Fatalf("capture is not `opencode run --help` (opencode %s): %.60q", ver, help)
	}

	// OpenCode 2.x prints one option per line: "--long", an optional
	// ", -x" short form, then a value placeholder (a bare type such as
	// `string` or `choice`, or a bracketed one) unless the option is a
	// boolean, then the description, which may end in "(choices: a, b)".
	optionLine := regexp.MustCompile(`(?m)^\s+--([a-z][a-z-]*)(?:, -([a-z]))?( (?:string|number|choice|<[^>]*>|\[[^\]]*\]))?\s{2,}(.*)$`)
	type option struct {
		takesValue bool
		desc       string
	}
	options := map[string]option{} // "--long" and "-x"
	for _, m := range optionLine.FindAllStringSubmatch(help, -1) {
		o := option{takesValue: m[3] != "" && !strings.HasPrefix(strings.TrimSpace(m[3]), "[="), desc: m[4]}
		options["--"+m[1]] = o
		if m[2] != "" {
			options["-"+m[2]] = o
		}
	}
	if len(options) < 20 {
		t.Fatalf("parsed only %d options from the capture; the parser no longer matches the help format", len(options))
	}

	choices := regexp.MustCompile(`\(choices: ([^)]+)\)`)
	_, args, _ := NewOpenCodeAdapter().BuildCommand(RunOptions{Model: "lmstudio/qwen/qwen3.8-27b", WorktreeDir: "/w", Prompt: "p"})
	if args[0] != "run" {
		t.Fatalf("argv[0] = %q, want the run subcommand", args[0])
	}
	for i := 1; i < len(args); i++ {
		flag := args[i]
		o, ok := options[flag]
		if !ok {
			t.Errorf("argv flag %q is not an option of opencode %s run", flag, ver)
			continue
		}
		if !o.takesValue {
			continue
		}
		if i+1 >= len(args) {
			t.Errorf("flag %q takes a value and has none", flag)
			continue
		}
		value := args[i+1]
		i++
		if m := choices.FindStringSubmatch(o.desc); m != nil && !slices.Contains(strings.Split(m[1], ", "), value) {
			t.Errorf("%s %q is not one of the captured choices %s (opencode %s)", flag, value, m[1], ver)
		}
	}

	// The forbidden flags this version's help lists. --auto approves every
	// permission that is not explicitly denied. 1.x's --share and --port are
	// gone from 2.x's `run`, and its hidden --yolo and
	// --dangerously-skip-permissions were never listed. All of them stay
	// forbidden, and TestOpenCodeNeverEmitsBypassFlags checks the full list.
	for _, f := range []string{"--auto"} {
		if _, ok := options[f]; !ok {
			t.Errorf("forbidden flag %s is no longer an option of opencode %s run; re-check ADR-022 § 9 before editing the list", f, ver)
		}
	}
}

// declaredVariantSettings is a machine whose one declared endpoint (an
// openai-compatible server at id "declared") names one model with declared
// variants — the config-declared path #1643 AC 4/AC 8's variant mapping
// reads (see openCodeVariantsForModel's doc comment for why this is the
// config-declared-only path, not a `models --verbose` probe).
func declaredVariantSettings(variants []string) config.OpenCodeConfig {
	return config.OpenCodeConfig{
		Endpoints: []config.OpenCodeEndpointConfig{{
			ID:       "declared",
			Provider: "openai-compatible",
			BaseURL:  "http://127.0.0.1:8080/v1",
			Limit:    config.OpenCodeLimit{Context: 32768, Output: 4096},
			Models: []config.OpenCodeEndpointModel{
				{ID: "reasoner", Variants: variants},
			},
		}},
	}
}

// openCodeModelValue returns the value that follows -m in args, or "" when
// -m is absent or has no value.
func openCodeModelValue(args []string) string {
	idx := slices.Index(args, "-m")
	if idx < 0 || idx+1 >= len(args) {
		return ""
	}
	return args[idx+1]
}

// TestOpenCodeBuildCommandVariantMapping is #1643 AC 4 under OpenCode 2.x
// (#3303): effort becomes the #<variant> suffix of -m only when the
// dispatched model DECLARES that effort rung as one of its variants; a
// variant-less model, or an effort the model does not declare, keeps a bare
// -m. 2.2.7 removed `run --variant`, so the flag never appears.
func TestOpenCodeBuildCommandVariantMapping(t *testing.T) {
	cases := []struct {
		name     string
		settings config.OpenCodeConfig
		effort   string
		wantM    string
	}{
		{"declared effort becomes the -m suffix", declaredVariantSettings([]string{"low", "high"}), "high", "declared/reasoner#high"},
		{"undeclared effort adds nothing — never guessed", declaredVariantSettings([]string{"low", "high"}), "medium", "declared/reasoner"},
		{"variant-less model adds nothing", declaredVariantSettings(nil), "high", "declared/reasoner"},
		{"no effort at all adds nothing", declaredVariantSettings([]string{"high"}), "", "declared/reasoner"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a := &OpenCodeAdapter{settings: fixedOpenCodeSettings(tc.settings)}
			_, args, _ := a.BuildCommand(RunOptions{
				Model:       "declared/reasoner",
				WorktreeDir: "/w",
				Effort:      tc.effort,
			})
			if got := openCodeModelValue(args); got != tc.wantM {
				t.Errorf("effort %q: -m value = %q, want %q (argv %q)", tc.effort, got, tc.wantM, args)
			}
			if slices.Contains(args, "--variant") {
				t.Errorf("argv %q carries --variant; OpenCode 2.2.7 removed it, the variant is the -m #suffix", args)
			}
		})
	}
}

// TestOpenCodeBuildCommandSessionResume is #1643 AC 5: a well-formed session
// id reaches -s; RunOptions.ResumeSessionID is the ONLY source BuildCommand
// ever reads for it.
func TestOpenCodeBuildCommandSessionResume(t *testing.T) {
	_, args, _ := NewOpenCodeAdapter().BuildCommand(RunOptions{
		Model:           "lmstudio/qwen/qwen3.8-27b",
		WorktreeDir:     "/w",
		ResumeSessionID: "ses_abc123XYZ",
	})
	idx := slices.Index(args, "-s")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "ses_abc123XYZ" {
		t.Errorf("argv %q does not carry -s ses_abc123XYZ", args)
	}
}

// TestOpenCodeBuildCommandRejectsInjectionInVariantAndSession is #1643 AC 7:
// BuildCommand never puts a session, variant or model value that starts with
// '-' (or a variant/session containing whitespace) on argv — it silently
// omits the flag instead, the same total-function shape OpenCodeModelArg's
// own rejection uses for -m.
func TestOpenCodeBuildCommandRejectsInjectionInVariantAndSession(t *testing.T) {
	dangerous := []string{"-auto", "--auto", "-x", "ses_ok; rm -rf /", "ses_has space"}
	for _, v := range dangerous {
		t.Run("session="+v, func(t *testing.T) {
			_, args, _ := NewOpenCodeAdapter().BuildCommand(RunOptions{
				Model:           "lmstudio/qwen/qwen3.8-27b",
				WorktreeDir:     "/w",
				ResumeSessionID: v,
			})
			if slices.Contains(args, "-s") {
				t.Errorf("argv %q emitted -s for rejected session value %q", args, v)
			}
			for _, a := range args {
				if a == v {
					t.Errorf("argv %q carries the rejected value %q verbatim", args, v)
				}
			}
		})
	}
	for _, v := range []string{"-high", "--variant", "high risk"} {
		t.Run("variant="+v, func(t *testing.T) {
			a := &OpenCodeAdapter{settings: fixedOpenCodeSettings(declaredVariantSettings([]string{v}))}
			_, args, _ := a.BuildCommand(RunOptions{
				Model:       "declared/reasoner",
				WorktreeDir: "/w",
				Effort:      v,
			})
			if slices.Contains(args, "--variant") {
				t.Errorf("argv %q emitted --variant for rejected value %q", args, v)
			}
			if got := openCodeModelValue(args); got != "declared/reasoner" {
				t.Errorf("-m value = %q for rejected variant %q, want the bare declared/reasoner", got, v)
			}
		})
	}
}

// TestOpenCodeEndpointAuthority pins the part of a base_url redacted with it
// (#1708): host:port when there is a port, an IP literal alone, never a bare
// host name.
func TestOpenCodeEndpointAuthority(t *testing.T) {
	for _, tc := range []struct{ baseURL, want string }{
		{"http://10.9.8.7:1234/v1", "10.9.8.7:1234"},
		{"http://localhost:11434/v1", "localhost:11434"},
		{"http://[fd00::7]:1234/v1", "[fd00::7]:1234"},
		{"http://10.9.8.7/v1", "10.9.8.7"},
		{"http://[fd00::7]/v1", "fd00::7"},
		{"http://lmstudio.lan/v1", ""},
		{"not a url", ""},
		{"", ""},
	} {
		if got := openCodeEndpointAuthority(tc.baseURL); got != tc.want {
			t.Errorf("openCodeEndpointAuthority(%q) = %q, want %q", tc.baseURL, got, tc.want)
		}
	}
}

// TestOpenCodeDispatchModelMatchesTheModelFlag pins #1708: the model exported
// as NIGHTGAUGE_DISPATCH_MODEL is the trimmed value -m gets, never the
// untrimmed one, and a model of whitespace alone exports nothing.
func TestOpenCodeDispatchModelMatchesTheModelFlag(t *testing.T) {
	_, args, env := NewOpenCodeAdapter().BuildCommand(RunOptions{Model: "  lmstudio/qwen/qwen3.8-27b \n"})
	i := slices.Index(args, "-m")
	if i < 0 || i+1 >= len(args) {
		t.Fatalf("no -m in %q", args)
	}
	if got := env["NIGHTGAUGE_DISPATCH_MODEL"]; got != args[i+1] || got != "lmstudio/qwen/qwen3.8-27b" {
		t.Errorf("NIGHTGAUGE_DISPATCH_MODEL = %q, -m = %q; want both lmstudio/qwen/qwen3.8-27b", got, args[i+1])
	}
	_, _, env = NewOpenCodeAdapter().BuildCommand(RunOptions{Model: " \t "})
	if v, ok := env["NIGHTGAUGE_DISPATCH_MODEL"]; ok {
		t.Errorf("a whitespace-only model exported NIGHTGAUGE_DISPATCH_MODEL=%q", v)
	}
}

// TestOpenCodeRetryBoundsAndProviderKinds pins #3305's named constants: the
// retry storm bound and the provider failure kinds the marker carries. The
// orchestrator's terminal kinds mirror the kind words
// (internal/orchestrator/opencode_failure_kinds_test.go).
func TestOpenCodeRetryBoundsAndProviderKinds(t *testing.T) {
	if OpenCodeRetryMaxAttempts != 5 || OpenCodeRetryMaxElapsed.Seconds() != 90 {
		t.Errorf("retry bounds = %d / %v, want 5 / 1m30s", OpenCodeRetryMaxAttempts, OpenCodeRetryMaxElapsed)
	}
	for errType, want := range map[string]string{
		"provider.no-route":  OpenCodeProviderNoRoute,
		"provider.transport": OpenCodeProviderTransport,
		"provider.internal":  OpenCodeProviderError,
		"provider.auth":      OpenCodeProviderError,
		"":                   "",
		"session.aborted":    "",
	} {
		got, ok := OpenCodeProviderFailureKind(errType)
		if got != want || ok != (want != "") {
			t.Errorf("OpenCodeProviderFailureKind(%q) = %q, %v; want %q", errType, got, ok, want)
		}
	}
	kinds := []string{OpenCodeProviderNoRoute, OpenCodeProviderTransport, OpenCodeProviderError}
	if distinct := slices.Compact(slices.Sorted(slices.Values(kinds))); len(distinct) != len(kinds) {
		t.Errorf("provider kinds are not distinct: %q", kinds)
	}
}

// EndpointConcurrency is the dispatched endpoint's own bound, 1 when it declares
// none, and no bound for a hosted model (#4537).
func TestOpenCodeEndpointConcurrency(t *testing.T) {
	limit := config.OpenCodeLimit{Context: 32768, Output: 4096}
	settings := config.OpenCodeConfig{Endpoints: []config.OpenCodeEndpointConfig{
		{ID: "omlx", Provider: "openai-compatible", BaseURL: "http://127.0.0.1:8000/v1", Limit: limit, MaxConcurrency: 2},
		{ID: "spare", Provider: "openai-compatible", BaseURL: "http://127.0.0.1:8001/v1", Limit: limit},
	}}
	a := &OpenCodeAdapter{settings: fixedOpenCodeSettings(settings)}
	for model, want := range map[string]int{
		"omlx/org/model": 2, "spare/model": 1, "deepseek/deepseek-chat": 0, "sonnet": 0, "": 0,
	} {
		if got, err := a.EndpointConcurrency(RunOptions{Model: model}); err != nil || got != want {
			t.Errorf("EndpointConcurrency(%q) = %d, %v; want %d", model, got, err, want)
		}
	}
	settings.Endpoints[1].ID = "omlx"
	a.settings = fixedOpenCodeSettings(settings)
	if _, err := a.EndpointConcurrency(RunOptions{Model: "omlx/m"}); err == nil {
		t.Error("a config that does not resolve gave a bound")
	}
}

// A reviewer's model may be on another provider than its stage's only when no
// credential the stage withholds is needed (#4537).
func TestOpenCodeReviewerCredentialRefusal(t *testing.T) {
	limit := config.OpenCodeLimit{Context: 32768, Output: 4096}
	a := &OpenCodeAdapter{settings: fixedOpenCodeSettings(config.OpenCodeConfig{Endpoints: []config.OpenCodeEndpointConfig{
		{ID: "omlx", Provider: "openai-compatible", BaseURL: "http://127.0.0.1:8000/v1", Limit: limit},
		{ID: "keyed", Provider: "openai-compatible", BaseURL: "http://127.0.0.1:8001/v1", Limit: limit, APIKeyEnv: "KEYED_API_KEY"},
	}})}
	for _, tc := range []struct{ name, model, dispatched, set, want string }{
		{"another hosted provider", "deepseek/deepseek-chat", "omlx/m", "", "DEEPSEEK_API_KEY"},
		{"another keyed endpoint", "keyed/m", "omlx/m", "", "KEYED_API_KEY"},
		{"another keyed endpoint, key allowed in", "keyed/m", "omlx/m", "KEYED_API_KEY", ""},
		{"another endpoint without a key", "omlx/m", "deepseek/deepseek-chat", "", ""},
		{"an undeclared local endpoint", "lmstudio/m", "omlx/m", "", ""},
		{"the stage's provider", "deepseek/other", "deepseek/deepseek-chat", "", ""},
		{"outside a stage", "anthropic/m", "", "", "ANTHROPIC_API_KEY is not set"},
		{"a platform provider", "github-copilot/m", "omlx/m", "", "platform account"},
	} {
		lookup := func(k string) (string, bool) { return "v", k == tc.set }
		err := a.ReviewerCredentialRefusal(RunOptions{Model: tc.model}, tc.dispatched, lookup)
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
}
