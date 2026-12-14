package ci

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/nightgauge/nightgauge/internal/detect"
)

// DiscoverResult is the output of DiscoverCommands.
type DiscoverResult struct {
	Commands []string `json:"commands"`
	// Checks carries the same commands as Commands, in order, with the
	// workflow and step each came from so a caller can report what it ran.
	Checks       []Check `json:"checks"`
	WorkflowPath string  `json:"workflow_path"`
	// WorkflowPaths lists every workflow that contributed commands.
	WorkflowPaths []string `json:"workflow_paths"`
	Framework     string   `json:"framework"` // "node" | "go" | "flutter" | "unknown"
	Timestamp     string   `json:"timestamp"`
}

// Check is one locally runnable command and where it came from.
type Check struct {
	Command  string `json:"command"`
	Workflow string `json:"workflow"`
	Step     string `json:"step"`
}

// workflowYAML is used for YAML unmarshalling of GitHub Actions workflow files.
type workflowYAML struct {
	On   yaml.Node          `yaml:"on"`
	Env  map[string]string  `yaml:"env"`
	Jobs map[string]jobYAML `yaml:"jobs"`
}

type jobYAML struct {
	Name  string            `yaml:"name"`
	Env   map[string]string `yaml:"env"`
	Steps []stepYAML        `yaml:"steps"`
}

type stepYAML struct {
	Name string            `yaml:"name"`
	Uses string            `yaml:"uses"`
	Run  string            `yaml:"run"`
	Env  map[string]string `yaml:"env"`
}

// unsafePatterns identify runner setup that cannot or must not run on a
// developer machine. A run: block containing any of them is dropped whole.
var unsafePatterns = []string{
	"$github_", "${github_", "${{", "$runner_temp", "${runner_temp}",
	"::error", "::warning", "::notice", "::group", "::endgroup",
	"sudo ", "apt-get", "playwright install", "go install", "pip install",
	"pip3 install", "git config --global", "git config --system",
	"xvfb-run",
}

// unsafeCommands match runner-only git commands as whole words, so that
// `git fetch-pack` or `git pushd`-like names are not mistaken for them.
var unsafeCommands = regexp.MustCompile(`\bgit\s+(fetch|push)(\s|$)`)

// skipPatterns are substrings that identify install/setup steps to exclude.
var skipPatterns = []string{
	"npm ci", "npm install", "checkout", "setup-node", "setup-go",
	"upload-artifact", "download-artifact", "actions/",
}

// DiscoverCommands parses CI workflows to extract locally runnable check
// commands. When workflowPath is empty, it scans every workflow under
// .github/workflows/ that runs on pull_request or merge_group; an explicit
// path is parsed regardless of its triggers. Falls back to standard commands
// derived from project type when no workflow yields a command; overrides (the
// merged `commands.*` config, loaded by the caller because this package cannot
// import internal/config) replace or add to that fallback slot by slot.
// Commands parsed from workflows are the repository's own CI and are never
// rewritten (#3493).
func DiscoverCommands(_ context.Context, workdir, workflowPath string, overrides detect.CommandOverrides) (DiscoverResult, error) {
	ts := time.Now().UTC().Format(time.RFC3339)

	var paths []string
	if workflowPath != "" {
		paths = []string{workflowPath}
	} else {
		for _, pattern := range []string{"*.yml", "*.yaml"} {
			matches, _ := filepath.Glob(filepath.Join(workdir, ".github", "workflows", pattern))
			paths = append(paths, matches...)
		}
		sort.Strings(paths)
	}

	var checks []Check
	var used []string
	seen := make(map[string]bool)
	for _, p := range paths {
		added := false
		for _, c := range parseWorkflowChecks(p, workflowPath == "") {
			if seen[c.Command] {
				continue
			}
			seen[c.Command] = true
			checks = append(checks, c)
			added = true
		}
		if added {
			used = append(used, p)
		}
	}

	framework := detectFramework(workdir)

	var commands []string
	for _, c := range checks {
		commands = append(commands, c.Command)
	}
	if len(commands) == 0 {
		commands = fallbackCommands(workdir, framework, overrides)
	}

	first := ""
	if len(used) > 0 {
		first = used[0]
	} else if workflowPath != "" {
		first = workflowPath
	}
	if checks == nil {
		checks = []Check{}
	}
	if used == nil {
		used = []string{}
	}

	return DiscoverResult{
		Commands:      commands,
		Checks:        checks,
		WorkflowPath:  first,
		WorkflowPaths: used,
		Framework:     framework,
		Timestamp:     ts,
	}, nil
}

// DiscoverCommandsJSON is a convenience wrapper returning JSON bytes.
func DiscoverCommandsJSON(ctx context.Context, workdir, workflowPath string, overrides detect.CommandOverrides) ([]byte, error) {
	result, err := DiscoverCommands(ctx, workdir, workflowPath, overrides)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

// triggersOnPR reports whether the workflow's `on:` runs on pull_request or
// merge_group, in string, list or map form.
func triggersOnPR(on *yaml.Node) bool {
	wanted := func(v string) bool { return v == "pull_request" || v == "merge_group" }
	switch on.Kind {
	case yaml.ScalarNode:
		return wanted(on.Value)
	case yaml.SequenceNode:
		for _, n := range on.Content {
			if n.Kind == yaml.ScalarNode && wanted(n.Value) {
				return true
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(on.Content); i += 2 {
			if wanted(on.Content[i].Value) {
				return true
			}
		}
	}
	return false
}

// parseWorkflowChecks returns the safe-to-run checks of one workflow. When
// requirePR is set a workflow that does not run on pull_request/merge_group
// yields nothing. The unit of filtering is the whole run: block.
func parseWorkflowChecks(wfPath string, requirePR bool) []Check {
	data, err := os.ReadFile(wfPath)
	if err != nil {
		return nil
	}

	var wf workflowYAML
	if err := yaml.Unmarshal(data, &wf); err != nil {
		return nil
	}
	if requirePR && !triggersOnPR(&wf.On) {
		return nil
	}

	workflow := filepath.Base(wfPath)
	var checks []Check
	seen := make(map[string]bool)

	jobNames := make([]string, 0, len(wf.Jobs))
	for name := range wf.Jobs {
		jobNames = append(jobNames, name)
	}
	sort.Strings(jobNames)

	for _, jobName := range jobNames {
		job := wf.Jobs[jobName]
		for i, step := range job.Steps {
			if strings.TrimSpace(step.Run) == "" {
				continue
			}
			if bindsRunnerEnv(step.Env) || referencesRunnerBoundEnv(step.Run, wf.Env, job.Env) {
				continue
			}
			stepName := step.Name
			if stepName == "" {
				stepName = fmt.Sprintf("%s step %d", jobName, i+1)
			}
			for _, cmd := range blockCommands(step.Run) {
				if !seen[cmd] {
					seen[cmd] = true
					checks = append(checks, Check{Command: cmd, Workflow: workflow, Step: stepName})
				}
			}
		}
	}
	return checks
}

// WorkflowStep is one step of a workflow job as written: its job's display
// name (the job key when it has none), the step's name, its run: block and
// its uses: action. Position is the step's 1-based position in its job, the
// N of DiscoverCommands' "<job> step N" (#3205).
// Unlike DiscoverCommands it keeps every step, including runner-bound ones a
// developer machine cannot run, because it answers a different question: what
// the steps of a CI job were (#3198).
type WorkflowStep struct {
	Workflow string
	Job      string
	Name     string
	Run      string
	Uses     string
	Position int
}

// ListWorkflowSteps returns every step of every job in workdir's
// .github/workflows that runs on pull_request or merge_group, in file, job
// and step order.
func ListWorkflowSteps(workdir string) []WorkflowStep {
	var paths []string
	for _, pattern := range []string{"*.yml", "*.yaml"} {
		matches, _ := filepath.Glob(filepath.Join(workdir, ".github", "workflows", pattern))
		paths = append(paths, matches...)
	}
	sort.Strings(paths)
	var out []WorkflowStep
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		var wf workflowYAML
		if err := yaml.Unmarshal(data, &wf); err != nil || !triggersOnPR(&wf.On) {
			continue
		}
		jobKeys := make([]string, 0, len(wf.Jobs))
		for k := range wf.Jobs {
			jobKeys = append(jobKeys, k)
		}
		sort.Strings(jobKeys)
		for _, k := range jobKeys {
			job := wf.Jobs[k]
			jobName := job.Name
			if jobName == "" {
				jobName = k
			}
			for i, st := range job.Steps {
				out = append(out, WorkflowStep{Workflow: filepath.Base(p), Job: jobName, Name: st.Name, Run: st.Run, Uses: st.Uses, Position: i + 1})
			}
		}
	}
	return out
}

// StepKind is what a workflow step does, judged from its run: block.
type StepKind string

const (
	// StepCheck runs at least one of the repository's own checks (format,
	// lint, typecheck, build or test). A check anywhere in the block decides
	// it, whatever setup surrounds it.
	StepCheck StepKind = "check"
	// StepSetup only prepares the environment: a known environment action
	// (ClassifyStep), or a block whose every segment is recognised setup (a package
	// install, a cache key, runner configuration) and none a check.
	StepSetup StepKind = "setup"
	// StepOther is anything else: a command neither rule recognises (`go
	// vet`, a custom script). A failure in it is treated as the PR's own,
	// never as infrastructure (#3198).
	StepOther StepKind = "other"
)

// setupSegmentPatterns identify a command segment that prepares the
// environment rather than checking the code. Matched case-insensitively, and
// only on a segment no check rule matched.
var setupSegmentPatterns = []string{
	"install", "deps", "dependencies", "apt-get", "brew ", "git config",
	"$github_output", "${github_output}", "$github_env", "${github_env}",
	"$github_path", "${github_path}", "mkdir ", "cache",
}

// manifestInstallPatterns are package-manager installs that read the
// repository's own manifest or lockfile. A PR can break those files, so a
// failure here is never infrastructure: the segment is other (#3198 review).
var manifestInstallPatterns = []string{
	"npm ci", "npm install", "npm i ", "yarn install", "pnpm install", "bun install",
	"pip install -r", "pip install -e", "pip install .", "pip3 install -r",
	"poetry install", "uv sync", "pipenv install", "bundle install",
	"go mod download", "cargo fetch", "composer install", "flutter pub get",
	"dart pub get",
}

// setupActionPrefixes are uses: actions that only prepare the runner. Any
// other action (golangci-lint-action, codeql analyze, a test action) may run
// a check, so it is other, never setup (#3198 review).
var setupActionPrefixes = []string{
	"actions/checkout@", "actions/setup-", "actions/cache@", "actions/cache/",
	"actions/download-artifact@", "actions/upload-artifact@",
	"actions/create-github-app-token@", "docker/setup-", "docker/login-action@",
	"pnpm/action-setup@", "dtolnay/rust-toolchain@", "subosito/flutter-action@",
}

// ClassifyStep classifies one workflow step. A uses: step with no run: block
// is setup only when its action is a known environment action; otherwise it
// is other, so a failure in it counts as the PR's own.
func ClassifyStep(uses, run string, discovered []string) StepKind {
	if strings.TrimSpace(run) == "" && strings.TrimSpace(uses) != "" {
		if hasAnyPrefix(strings.ToLower(strings.TrimSpace(uses)), setupActionPrefixes) {
			return StepSetup
		}
		return StepOther
	}
	return ClassifyRunBlock(run, discovered)
}

// neutralSegmentPrefixes are shell bookkeeping that says nothing either way.
var neutralSegmentPrefixes = []string{"echo ", "set ", "export ", "cd ", "printf "}

// ClassifyRunBlock classifies a run: block, segment by segment: each logical
// line split on && and ||. It fails safe toward "the repository's own
// check" (#3198):
//
//  1. a segment ClassifyCommand names a check (`eslint --cache`,
//     `jest --no-cache`, `go test ./internal/cache/...`), or that is such a
//     command from discovered, with or without more arguments (the repository's commands,
//     ci.DiscoverCommands), is a check, and one check segment makes the
//     block StepCheck. The one exception is `playwright install`, which
//     downloads browsers;
//  2. a segment that is another discovered command, with or without more
//     arguments, is never setup,
//     unless that discovered command itself looks like setup;
//  3. only a segment that matches neither, and carries a setup pattern, is
//     setup. The block is
//
// StepSetup only when it is empty (a uses: step) or every non-neutral segment
// is setup. Anything else is StepOther.
func ClassifyRunBlock(run string, discovered []string) StepKind {
	if strings.TrimSpace(run) == "" {
		return StepSetup
	}
	// The discovered segments that are the repository's own: a check, or a
	// command with no setup pattern (`bash scripts/check-licenses.sh`). A
	// discovered segment that looks like setup (`bash
	// scripts/playwright-os-deps.sh`) keeps its setup reading.
	var ownChecks, ownOther []string
	for _, d := range discovered {
		for _, line := range splitLogicalCommands(d) {
			for _, seg := range splitShellChain(line) {
				lower := strings.ToLower(seg)
				switch {
				case seg == "" || hasAnyPrefix(lower, neutralSegmentPrefixes):
				case ClassifyCommand(seg) != "unknown":
					ownChecks = append(ownChecks, lower)
				case !shouldSkip(seg) && !containsAny(lower, setupSegmentPatterns):
					ownOther = append(ownOther, lower)
				}
			}
		}
	}
	check, setup, other := false, false, false
	for _, line := range splitLogicalCommands(run) {
		if line == "" || line[0] == '#' {
			continue
		}
		for _, seg := range splitShellChain(line) {
			lower := strings.ToLower(seg)
			switch {
			case strings.Contains(lower, "playwright install"):
				// `playwright install[-deps]` downloads browsers or OS
				// packages; a workspace path such as `-w packages/e2e-tests`
				// must not make it a test.
				setup = true
			case hasCommandPrefix(lower, ownChecks) || ClassifyCommand(seg) != "unknown":
				check = true
			case containsAny(lower+" ", manifestInstallPatterns):
				// Reads a manifest the PR may have changed: never setup.
				other = true
			case hasCommandPrefix(lower, ownOther):
				// A discovered command is never setup, whatever flag it
				// carries (`bash scripts/verify.sh --cache-dir x`).
				other = true
			case seg == "" || hasAnyPrefix(lower, neutralSegmentPrefixes) &&
				!strings.Contains(lower, "github_"):
			case shouldSkip(seg) || containsAny(lower, setupSegmentPatterns):
				setup = true
			default:
				other = true
			}
		}
	}
	switch {
	case check:
		return StepCheck
	case setup && !other:
		return StepSetup
	default:
		return StepOther
	}
}

func splitShellChain(line string) []string {
	var out []string
	for _, a := range strings.Split(line, "&&") {
		for _, b := range strings.Split(a, "||") {
			out = append(out, strings.TrimSpace(b))
		}
	}
	return out
}

// hasCommandPrefix reports whether seg is one of cmds, or one of them followed
// by more arguments. A whole-command match, so a short discovered fragment
// (`fi`, `exit 1`) never matches inside another command.
func hasCommandPrefix(seg string, cmds []string) bool {
	for _, c := range cmds {
		if seg == c || strings.HasPrefix(seg, c+" ") {
			return true
		}
	}
	return false
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// blockCommands turns one run: block into commands. A block with any unsafe
// or setup line is dropped whole. A block of several logical lines is returned
// whole as one newline-joined command, because
// its lines (if/fi, loops, `rc=$?`, `wait`) are fragments on their own. A
// single-line block is one command. Backslash continuations are joined (#194).
func blockCommands(run string) []string {
	var lines []string
	for _, line := range splitLogicalCommands(run) {
		if line == "" || line[0] == '#' {
			continue
		}
		if isUnsafe(line) || shouldSkip(line) {
			return nil
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 {
		return nil
	}
	return []string{strings.Join(lines, "\n")}
}

// bindsRunnerEnv reports whether a step's own env: carries a ${{ }}
// expression. That env exists only to feed the step — often to a script that
// reads it rather than to the run: text — so locally the step cannot mean what
// it means on the runner (#2503).
func bindsRunnerEnv(env map[string]string) bool {
	for _, v := range env {
		if strings.Contains(v, "${{") {
			return true
		}
	}
	return false
}

// envReference matches a shell read of name: $NAME or ${NAME...}.
func envReference(name string) *regexp.Regexp {
	return regexp.MustCompile(`\$(` + name + `\b|\{` + name + `[}:#%/^,-])`)
}

// referencesRunnerBoundEnv reports whether run reads a variable whose env:
// value (workflow or job level; the innermost wins) is a ${{ }}
// expression. Locally that variable is empty, so the command cannot mean what
// it means on the runner (#2503).
func referencesRunnerBoundEnv(run string, levels ...map[string]string) bool {
	merged := make(map[string]string)
	for _, env := range levels {
		for k, v := range env {
			merged[k] = v
		}
	}
	for name, value := range merged {
		if !strings.Contains(value, "${{") || !environmentName.MatchString(name) {
			continue
		}
		// name is a validated identifier (environmentName), so it is
		// regexp-safe; one compile per runner-bound variable per step.
		if envReference(name).MatchString(run) {
			return true
		}
	}
	return false
}

func isUnsafe(line string) bool {
	lower := strings.ToLower(line)
	for _, p := range unsafePatterns {
		if strings.Contains(lower, p) {
			return true
		}
	}
	return unsafeCommands.MatchString(lower)
}

// splitLogicalCommands splits a run: block into logical commands, joining
// backslash-continued physical lines into one. A trailing `\` (optionally
// followed by spaces/tabs, which YAML block scalars can leave behind) means
// the next line continues the command. Comment lines interleaved between
// continuations terminate the pending command — a `#` fragment inside a
// continuation would change shell semantics, and real workflows put comments
// between commands, not inside them.
func splitLogicalCommands(run string) []string {
	var logical []string
	var pending strings.Builder

	flush := func() {
		if pending.Len() > 0 {
			logical = append(logical, strings.TrimSpace(pending.String()))
			pending.Reset()
		}
	}

	for _, raw := range strings.Split(run, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || line[0] == '#' {
			// Blank/comment lines end any pending continuation; emit comment
			// lines as-is so the caller's existing filters see them.
			flush()
			if line != "" {
				logical = append(logical, line)
			}
			continue
		}

		if cont, ok := strings.CutSuffix(line, `\`); ok {
			pending.WriteString(strings.TrimSpace(cont))
			pending.WriteString(" ")
			continue
		}

		pending.WriteString(line)
		flush()
	}
	flush()

	return logical
}

func shouldSkip(line string) bool {
	lower := strings.ToLower(line)
	for _, pattern := range skipPatterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

// detectFramework delegates to the shared detector so internal/ci and
// internal/build cannot disagree about the same project (#195).
func detectFramework(workdir string) string {
	return detect.Framework(workdir)
}

// fallbackCommands lists the checks run when no workflow yields one, in slot
// order format, lint, typecheck, analyze, build, test. Each slot runs its
// override when one is configured, else the framework's detected command,
// else nothing (#3493). Flutter's `dart fix --apply` is a fix-up step, not a
// check slot, and stays first.
func fallbackCommands(workdir, framework string, overrides detect.CommandOverrides) []string {
	detected := map[detect.Slot]string{}
	var commands []string
	switch framework {
	case detect.FrameworkNode:
		detected = nodeCommands(workdir)
	case detect.FrameworkGo:
		detected[detect.SlotBuild] = "go build ./..."
		detected[detect.SlotTest] = "go test ./..."
	case detect.FrameworkFlutter:
		commands = append(commands, "dart fix --apply")
		detected[detect.SlotAnalyze] = detect.FlutterAnalyzeCommand(workdir, "")
		detected[detect.SlotTest] = "flutter test"
	}
	for _, slot := range detect.CommandSlots {
		if c := overrides.For(slot); c != "" {
			commands = append(commands, c)
		} else if c := detected[slot]; c != "" {
			commands = append(commands, c)
		}
	}
	if commands == nil {
		return []string{}
	}
	return commands
}

// nodeScriptSlots maps package.json scripts to the slot each one fills.
var nodeScriptSlots = []struct {
	script string
	slot   detect.Slot
}{
	{"format:check", detect.SlotFormat},
	{"lint", detect.SlotLint},
	{"typecheck", detect.SlotTypecheck},
	{"build", detect.SlotBuild},
	{"test", detect.SlotTest},
}

func nodeCommands(workdir string) map[detect.Slot]string {
	commands := map[detect.Slot]string{}
	data, err := os.ReadFile(filepath.Join(workdir, "package.json"))
	if err != nil {
		return commands
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return commands
	}
	for _, s := range nodeScriptSlots {
		if _, ok := pkg.Scripts[s.script]; ok {
			commands[s.slot] = "npm run " + s.script
		}
	}
	return commands
}

// ClassifyCommand names the kind of check a command runs: "format", "lint",
// "typecheck", "build", "test", or "unknown" for anything else (an install
// script, a cache step). pr-merge uses it to tell the repository's own checks
// from environment setup in a merge-group job (#3198).
func ClassifyCommand(cmd string) string {
	lower := strings.ToLower(cmd)
	switch {
	case strings.Contains(lower, "format") || strings.Contains(lower, "prettier") ||
		strings.Contains(lower, "black") || strings.Contains(lower, "dprint"):
		return "format"
	case strings.Contains(lower, "lint") || strings.Contains(lower, "eslint") ||
		strings.Contains(lower, "pylint"):
		return "lint"
	case strings.Contains(lower, "typecheck") || strings.Contains(lower, "tsc") ||
		strings.Contains(lower, "mypy"):
		return "typecheck"
	case strings.Contains(lower, "build") || strings.Contains(lower, "compile"):
		return "build"
	case strings.Contains(lower, "test") || strings.Contains(lower, "vitest") ||
		strings.Contains(lower, "jest") || strings.Contains(lower, "pytest"):
		return "test"
	default:
		return "unknown"
	}
}

var environmentName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}
