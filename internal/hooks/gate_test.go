package hooks

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
)

func makeGateInput(toolName string, toolInput interface{}) []byte {
	ti, _ := json.Marshal(toolInput)
	input := GateInput{
		ToolName:  toolName,
		ToolInput: ti,
	}
	data, _ := json.Marshal(input)
	return data
}

// mainProtected is the push-gate policy that reproduces the pre-#2124
// hardcoded main/master gate.
var mainProtected = &config.PushGateConfig{ProtectedBranches: []string{"main", "master"}}

func evalMainProtected(input []byte, mode config.SanitizationMode) GateDecision {
	return EvaluateGateWithPolicy(input, mode, GatePolicy{PushGate: mainProtected})
}

// TestGateDefaultsBlockNoPush locks the #2124 default: with no hooks.push_gate
// configuration the hook blocks no push; repository rulesets decide.
func TestGateDefaultsBlockNoPush(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "")
	for _, cmd := range []string{
		"git push origin main",
		"git push -f origin main",
		"git push --force origin master",
		"git push origin +main",
		"git push --mirror --force origin",
		"bash -c 'git push -f origin main'",
	} {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		if got := EvaluateGate(input, config.SanitizationModeBlock); got.Decision != "allow" {
			t.Errorf("default: expected allow for %q, got block: %s", cmd, got.Reason)
		}
		if got := EvaluateGateWithPolicy(input, config.SanitizationModeBlock, GatePolicy{PushGate: &config.PushGateConfig{}}); got.Decision != "allow" {
			t.Errorf("empty policy: expected allow for %q, got block: %s", cmd, got.Reason)
		}
	}
}

func TestGateAllowsSafeCommands(t *testing.T) {
	safe := []string{
		"ls -la",
		"npm run build",
		"git status",
		"git commit -m 'test'",
		"echo hello",
		"cat README.md",
		"git push origin feat/42-my-branch",
	}

	for _, cmd := range safe {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "allow" {
			t.Errorf("expected allow for %q, got block: %s", cmd, result.Reason)
		}
	}
}

func TestGateBlocksPushToMain(t *testing.T) {
	blocked := []string{
		"git push origin main",
		"git push origin master",
		"git push origin feat/42:main",
		"git push origin HEAD:master",
		"git push origin +main",
		"GH_TOKEN=abc git push origin main", // env-prefixed still caught
	}

	for _, cmd := range blocked {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := evalMainProtected(input, config.SanitizationModeBlock)
		if result.Decision != "block" {
			t.Errorf("expected block for %q, got allow", cmd)
		}
	}
}

// TestGateAllowsProseMentioningGitOps locks in the #4069 fix: a command that
// merely *mentions* a blocked operation inside quoted prose (echo, commit
// message, --body, heredoc) must NOT be blocked, because the operation parser
// only inspects the real git argv.
func TestGateAllowsProseMentioningGitOps(t *testing.T) {
	allowed := []string{
		`git commit -m "fix push to main bug"`,
		`echo "git push origin main is blocked"`,
		`gh pr create --base main`,
		`gh pr create --base main --title "merge to main" --body "resets --hard nothing"`,
		`git commit -m "cleanup: remove prune helper"`,
		`echo "this would reset --hard but is just text"`,
		`gh issue comment 5 --body "non-destructive SQLite migration"`,
		"cat <<EOF\ngit push origin main\nreset --hard HEAD\nEOF",
	}
	for _, cmd := range allowed {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "allow" {
			t.Errorf("expected allow for %q, got block: %s", cmd, result.Reason)
		}
	}
}

// TestGateBlocksBypassVectors covers the bypasses found in the #4069 adversarial
// review: git global options before the verb, shell/prefix wrappers, subshells,
// fully-qualified refspecs, and quoted heredoc delimiters. Each MUST still block.
func TestGateBlocksBypassVectors(t *testing.T) {
	blocked := []string{
		// git global options shift the verb off argv[1]
		"git -C /repo push origin main",
		"git -c http.sslVerify=false push origin master",
		"git --no-pager push origin main",
		"git --git-dir=.git push origin main",
		"git -C /repo reset --hard HEAD",
		"git -C /repo branch -D main",
		"git -C /repo clean -fdx",
		"git -C /repo update-ref -d refs/heads/x",
		// shell / prefix wrappers hide the command
		"bash -c 'git push origin main'",
		`sh -c "git push --force origin main"`,
		"xargs git push origin main",
		"env git push origin main",
		"sudo git push origin main",
		"timeout 5 git reset --hard HEAD",
		// subshell / command substitution
		"( git reset --hard HEAD )",
		// fully-qualified refspecs
		"git push origin HEAD:refs/heads/main",
		"git push origin refs/heads/main",
		"git push origin main:refs/heads/main",
		// quoted/escaped heredoc delimiter must not swallow the trailing push
		"cat <<\\EOF > notes.txt\nsome notes\nEOF\ngit push origin main",
		"cat <<E'O'F\nbody\nEOF\ngit push origin main",
	}
	for _, cmd := range blocked {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := evalMainProtected(input, config.SanitizationModeBlock)
		if result.Decision != "block" {
			t.Errorf("BYPASS: expected block for %q, got allow", cmd)
		}
	}
}

// TestGateSkipWorkflowGateOverride verifies the explicit, text-free escape hatch.
func TestGateSkipWorkflowGateOverride(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "1")
	// Operation gate would normally block; override allows it.
	input := makeGateInput("Bash", BashToolInput{Command: "git push origin main"})
	if got := evalMainProtected(input, config.SanitizationModeBlock); got.Decision != "allow" {
		t.Errorf("override should allow push-to-main, got block: %s", got.Reason)
	}
	// Secret-read gate stays ON even with the override.
	input = makeGateInput("Bash", BashToolInput{Command: "cat .env"})
	if got := evalMainProtected(input, config.SanitizationModeBlock); got.Decision != "block" {
		t.Error("override must NOT disable the secret-read gate")
	}
}

// With protected_branches [main, master], force pushes to them are blocked
// (#2124); the feature-branch and block_force_push cases live in
// gate_forcepush_test.go.
func TestGateBlocksForcePushToMain(t *testing.T) {
	blocked := []string{
		"git push -f origin main",
		"git push --force origin master",
		"git push --force-with-lease origin HEAD:main",
		"git push origin +main",
		"git push --mirror --force origin",
		"git push --all -f origin",
	}

	for _, cmd := range blocked {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := evalMainProtected(input, config.SanitizationModeBlock)
		if result.Decision != "block" {
			t.Errorf("expected block for %q, got allow", cmd)
		}
	}
}

func TestGateBlocksDestructiveGit(t *testing.T) {
	blocked := []string{
		"git reset --hard HEAD~1",
		"git clean -f",
		"git clean -fd",
		"git checkout .",
		"git restore .",
		"git branch -D feat/x",
		"git worktree remove --force .worktrees/x",
		"git update-ref -d refs/heads/x",
	}

	for _, cmd := range blocked {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "block" {
			t.Errorf("expected block for %q, got allow", cmd)
		}
	}
}

// TestGateAllowsSafeGitVerbs ensures the destructive-git parser does not
// over-block benign neighbours of the destructive verbs.
func TestGateAllowsSafeGitVerbs(t *testing.T) {
	allowed := []string{
		"git clean -n",            // dry-run, no -f
		"git checkout feat/42",    // not the bare-dot restore-all
		"git branch -d merged/x",  // lowercase -d is a safe (merged-only) delete
		"git reset --soft HEAD~1", // soft reset keeps the worktree
		"git clean --dry-run",
	}
	for _, cmd := range allowed {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "allow" {
			t.Errorf("expected allow for %q, got block: %s", cmd, result.Reason)
		}
	}
}

func TestGateBlocksSecretReads(t *testing.T) {
	blocked := []string{
		"cat .env",
		"less server.pem",
		"head private.key",
		"tail app.secret",
	}

	for _, cmd := range blocked {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "block" {
			t.Errorf("expected block for %q, got allow", cmd)
		}
	}
}

func TestGateBlocksSecretWrites(t *testing.T) {
	blocked := []string{
		"echo TOKEN=xyz > .env",
		"printf 'key' > private.key",
		"echo data >> server.pem",
	}

	for _, cmd := range blocked {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "block" {
			t.Errorf("expected block for %q, got allow", cmd)
		}
	}
}

func TestGateBlocksSensitiveFileEdits(t *testing.T) {
	sensitiveFiles := []string{
		"/project/.env",
		"/project/server.pem",
		"/project/private.key",
		"/project/credentials.json",
		"/project/secrets.yaml",
	}

	for _, fp := range sensitiveFiles {
		input := makeGateInput("Edit", FileToolInput{FilePath: fp})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "block" {
			t.Errorf("expected block for editing %q, got allow", fp)
		}
	}
}

func TestGateAllowsSafeFileEdits(t *testing.T) {
	safeFiles := []string{
		"/project/README.md",
		"/project/main.go",
		"/project/package.json",
		"/project/src/index.ts",
	}

	for _, fp := range safeFiles {
		input := makeGateInput("Write", FileToolInput{FilePath: fp})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision != "allow" {
			t.Errorf("expected allow for writing %q, got block: %s", fp, result.Reason)
		}
	}
}

func TestGateBlocksGitInternals(t *testing.T) {
	input := makeGateInput("Edit", FileToolInput{FilePath: "/project/.git/config"})
	result := EvaluateGate(input, config.SanitizationModeBlock)
	if result.Decision != "block" {
		t.Error("expected block for editing .git/config, got allow")
	}
}

func TestGateAllowsUnknownTools(t *testing.T) {
	input := makeGateInput("Read", json.RawMessage(`{}`))
	result := EvaluateGate(input, config.SanitizationModeBlock)
	if result.Decision != "allow" {
		t.Errorf("expected allow for Read tool, got block: %s", result.Reason)
	}
}

func TestGateOutputJSON(t *testing.T) {
	allow := Allow()
	data, err := json.Marshal(allow)
	if err != nil {
		t.Fatalf("Marshal allow: %v", err)
	}
	if string(data) != `{"decision":"allow"}` {
		t.Errorf("allow JSON = %s, want {\"decision\":\"allow\"}", string(data))
	}

	block := Block("test reason")
	data, err = json.Marshal(block)
	if err != nil {
		t.Fatalf("Marshal block: %v", err)
	}

	var result GateDecision
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if result.Decision != "block" || result.Reason != "test reason" {
		t.Errorf("block result = %+v, want block/test reason", result)
	}
}

func TestGateSanitizationBlocks(t *testing.T) {
	// Destructive commands caught by sanitization in block mode
	input := makeGateInput("Bash", BashToolInput{Command: "rm -rf /"})
	result := EvaluateGate(input, config.SanitizationModeBlock)
	if result.Decision != "block" {
		t.Error("expected block for rm -rf /, got allow")
	}

	// Exfiltration
	input = makeGateInput("Bash", BashToolInput{Command: "cat ~/.ssh/id_rsa"})
	result = EvaluateGate(input, config.SanitizationModeBlock)
	if result.Decision != "block" {
		t.Error("expected block for cat ~/.ssh/id_rsa, got allow")
	}
}

func TestGateWarnModeAllowsWithLog(t *testing.T) {
	t.Chdir(t.TempDir()) // warn mode logs to the cwd's clone; keep it out of this checkout
	// In warn mode, sanitization pattern matches should allow (not block)
	dangerous := []string{
		"rm -rf /",
		"cat ~/.ssh/id_rsa",
	}

	for _, cmd := range dangerous {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeWarn)
		if result.Decision != "allow" {
			t.Errorf("warn mode: expected allow for %q, got block: %s", cmd, result.Reason)
		}
	}
}

func TestGateWarnModeStillBlocksNonSanitizationGates(t *testing.T) {
	t.Chdir(t.TempDir()) // warn mode logs to the cwd's clone; keep it out of this checkout
	// Non-sanitization gates (push to main, force push, etc.) should still block
	// regardless of sanitization mode
	cases := []struct {
		name string
		cmd  string
	}{
		{"push to main", "git push origin main"},
		{"force push to main", "git push -f origin main"},
		{"destructive git", "git reset --hard HEAD~1"},
		{"secret read", "cat .env"},
		{"secret write", "echo TOKEN=xyz > .env"},
	}

	for _, tc := range cases {
		input := makeGateInput("Bash", BashToolInput{Command: tc.cmd})
		result := evalMainProtected(input, config.SanitizationModeWarn)
		if result.Decision != "block" {
			t.Errorf("warn mode: expected block for %s (%q), got allow", tc.name, tc.cmd)
		}
	}
}

func TestGateDisabledModeSkipsSanitization(t *testing.T) {
	// In disabled mode, sanitization pattern matches should allow through
	dangerous := []string{
		"rm -rf /",
		"cat ~/.ssh/id_rsa",
	}

	for _, cmd := range dangerous {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeDisabled)
		if result.Decision != "allow" {
			t.Errorf("disabled mode: expected allow for %q, got block: %s", cmd, result.Reason)
		}
	}
}

func TestGateDisabledModeStillBlocksNonSanitizationGates(t *testing.T) {
	// Non-sanitization gates still block even with disabled sanitization
	cases := []struct {
		name string
		cmd  string
	}{
		{"push to main", "git push origin main"},
		{"force push to main", "git push -f origin main"},
		{"destructive git", "git reset --hard HEAD~1"},
		{"secret read", "cat .env"},
		{"secret write", "echo TOKEN=xyz > .env"},
	}

	for _, tc := range cases {
		input := makeGateInput("Bash", BashToolInput{Command: tc.cmd})
		result := evalMainProtected(input, config.SanitizationModeDisabled)
		if result.Decision != "block" {
			t.Errorf("disabled mode: expected block for %s (%q), got allow", tc.name, tc.cmd)
		}
	}
}

func TestGateFileGatesNotAffectedByMode(t *testing.T) {
	t.Chdir(t.TempDir()) // warn mode logs to the cwd's clone; keep it out of this checkout
	// File gates (sensitive files, git internals) should block regardless of mode
	modes := []config.SanitizationMode{
		config.SanitizationModeWarn,
		config.SanitizationModeBlock,
		config.SanitizationModeDisabled,
	}

	for _, mode := range modes {
		input := makeGateInput("Edit", FileToolInput{FilePath: "/project/.env"})
		result := EvaluateGate(input, mode)
		if result.Decision != "block" {
			t.Errorf("mode %q: expected block for editing .env, got allow", mode)
		}

		input = makeGateInput("Edit", FileToolInput{FilePath: "/project/.git/config"})
		result = EvaluateGate(input, mode)
		if result.Decision != "block" {
			t.Errorf("mode %q: expected block for editing .git/config, got allow", mode)
		}
	}
}

// #1970: a pipeline stage may not edit the publication-boundary allowlist;
// an interactive session (no NIGHTGAUGE_STAGE) may.
func TestGateBlocksBoundaryAllowlistInPipelineStage(t *testing.T) {
	for _, fp := range []string{
		"/project/.github/publication-boundary.yaml",
		".github/publication-boundary.yaml",
	} {
		input := makeGateInput("Edit", FileToolInput{FilePath: fp})

		t.Setenv("NIGHTGAUGE_STAGE", "")
		if r := EvaluateGate(input, config.SanitizationModeBlock); r.Decision != "allow" {
			t.Errorf("interactive edit of %q blocked: %s", fp, r.Reason)
		}

		t.Setenv("NIGHTGAUGE_STAGE", "feature-dev")
		if r := EvaluateGate(input, config.SanitizationModeBlock); r.Decision != "block" ||
			!strings.Contains(r.Reason, "#1970") {
			t.Errorf("pipeline edit of %q: got %s %q, want block citing #1970", fp, r.Decision, r.Reason)
		}
	}

	t.Setenv("NIGHTGAUGE_STAGE", "feature-dev")
	other := makeGateInput("Write", FileToolInput{FilePath: "/project/.github/other-publication-boundary.yaml"})
	if r := EvaluateGate(other, config.SanitizationModeBlock); r.Decision != "allow" {
		t.Errorf("unrelated file blocked: %s", r.Reason)
	}
}

func TestIsSecretWrite(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{`echo "FOO=bar" > .env.example`, false},
		{`echo "FOO=bar" > .env.sample`, false},
		{`echo "FOO=bar" > .env.template`, false},
		{`echo "FOO=bar" > .ENV.EXAMPLE`, false},
		{`echo "FOO=bar" > .ENV.TEMPLATE`, false},
		{`echo "FOO=bar" >> .env.example`, false},
		{`echo "FOO=bar" >.env.sample`, false},
		{`printf 'x' > "config/.env.template"`, false},
		{`echo "X=1" > .env`, true},
		{`echo "X=1" > .env.local`, true},
		{`echo "X=1" >> .env`, true},
		{`echo "X=1" > .env.example.local`, true},
		{`printf 'k' > server.pem`, true},
		{`echo k > private.key`, true},
		{`echo k > api.secret`, true},
		{`echo k > server.example.pem`, true},
		{`echo a > .env.example; echo b > .env`, true},
		{`echo a > .env.example && echo b >> "prod.env"`, true},
		{`echo x > docs/secrets.md`, false},
		{`echo k >| .env`, true},
		{`echo k >& server.pem`, true},
		{`echo x > .env;ls`, true},
		{`echo x > .env|cat`, true},
		{`echo x > .env</dev/null`, true},
		{"echo k > .env`true`", true},
		{`echo x 2>&1 > .env`, true},
		{`echo x 2>/dev/null > .env`, true},
	}
	for _, tc := range cases {
		if got := isSecretWrite(tc.cmd); got != tc.want {
			t.Errorf("isSecretWrite(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestGateAllowsTemplateWrites(t *testing.T) {
	allowed := []string{
		`echo "FOO=bar" > .env.example`,
		`echo "FOO=bar" >> .env.sample`,
		`printf 'x' > "config/.env.template"`,
	}
	for _, cmd := range allowed {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision == "block" {
			t.Errorf("expected allow for %q, got block: %s", cmd, result.Reason)
		}
	}
}

func TestIsSecretRead(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		{"cat .env.example", false},
		{"head .env.sample", false},
		{"tail .env.template", false},
		{"less .ENV.EXAMPLE", false},
		{`cat "config/.env.example"`, false},
		{"more docs/secrets.md", false},
		{"cat .env", true},
		{`cat ".env"`, true},
		{"cat .env.local", true},
		{"cat .env.example.local", true},
		{"cat server.example.pem", true},
		{"cat .env.example .env", true},
		{"head -n 5 private.key", true},
		{"tail app.secret", true},
	}
	for _, tc := range cases {
		if got := isSecretRead(tc.cmd); got != tc.want {
			t.Errorf("isSecretRead(%q) = %v, want %v", tc.cmd, got, tc.want)
		}
	}
}

func TestGateAllowsTemplateReads(t *testing.T) {
	for _, cmd := range []string{"cat .env.example", "head .env.sample", "tail .env.template"} {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		result := EvaluateGate(input, config.SanitizationModeBlock)
		if result.Decision == "block" {
			t.Errorf("expected allow for %q, got block: %s", cmd, result.Reason)
		}
	}
}

// TestGateAllowsPipelineContextWriteOutsidePipeline locks #2851 AC 2: with no
// pipeline env, the Bash PreToolUse gates allow feature-validate's context
// write through `nightgauge layout write pipeline`.
func TestGateAllowsPipelineContextWriteOutsidePipeline(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "")
	t.Setenv("NIGHTGAUGE_STAGE", "")
	t.Setenv("NIGHTGAUGE_ISSUE_NUMBER", "")
	for _, cmd := range []string{
		`jq -n '{validation_status: "passed"}' | "${NIGHTGAUGE_BIN:-nightgauge}" layout write pipeline "validate-${ISSUE_NUMBER}.json" >/dev/null`,
		`"${NIGHTGAUGE_BIN:-nightgauge}" layout write pipeline validate-2851.json --from /tmp/validate.json`,
		`nightgauge layout write pipeline validate-2851.json < /tmp/validate.json`,
	} {
		input := makeGateInput("Bash", BashToolInput{Command: cmd})
		if got := EvaluateGate(input, config.SanitizationModeBlock); got.Decision != "allow" {
			t.Errorf("workflow gate blocked %q: %s", cmd, got.Reason)
		}
		if got := evalMainProtected(input, config.SanitizationModeBlock); got.Decision != "allow" {
			t.Errorf("push-gated workflow gate blocked %q: %s", cmd, got.Reason)
		}
		if got := EvaluateCarefulGate(input); got.Decision != "allow" {
			t.Errorf("careful gate blocked %q: %s", cmd, got.Reason)
		}
		if got := EvaluateGateBackground(input); got.Decision != "allow" {
			t.Errorf("background gate blocked %q: %s", cmd, got.Reason)
		}
	}
}
