package ci

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/detect"
)

func TestDiscoverCommands_NoWorkflow_NodeFallback(t *testing.T) {
	dir := t.TempDir()
	pkgJSON := `{"scripts":{"format:check":"prettier --check .","lint":"eslint .","build":"tsc","test":"vitest"}}`
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Framework != "node" {
		t.Errorf("expected framework=node, got %s", result.Framework)
	}
	if len(result.Commands) == 0 {
		t.Error("expected non-empty commands from fallback")
	}
	// Verify expected commands are present
	cmdMap := make(map[string]bool)
	for _, c := range result.Commands {
		cmdMap[c] = true
	}
	for _, expected := range []string{"npm run format:check", "npm run lint", "npm run build", "npm run test"} {
		if !cmdMap[expected] {
			t.Errorf("expected command %q in fallback, got %v", expected, result.Commands)
		}
	}
}

func TestDiscoverCommands_NoFiles_EmptyFallback(t *testing.T) {
	dir := t.TempDir()
	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Framework != "unknown" {
		t.Errorf("expected framework=unknown, got %s", result.Framework)
	}
	if result.WorkflowPath != "" {
		t.Errorf("expected empty workflow_path, got %s", result.WorkflowPath)
	}
}

func TestDiscoverCommands_GoMod_Fallback(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com\ngo 1.21\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.Framework != "go" {
		t.Errorf("expected framework=go, got %s", result.Framework)
	}
	cmdMap := make(map[string]bool)
	for _, c := range result.Commands {
		cmdMap[c] = true
	}
	if !cmdMap["go build ./..."] {
		t.Errorf("expected 'go build ./...' in fallback commands, got %v", result.Commands)
	}
	if !cmdMap["go test ./..."] {
		t.Errorf("expected 'go test ./...' in fallback commands, got %v", result.Commands)
	}
}

func TestDiscoverCommands_WorkflowParsing(t *testing.T) {
	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	workflowYAML := `
on: pull_request
jobs:
  build:
    steps:
      - name: Check out code
        uses: actions/checkout@v4
      - name: Install deps
        run: npm ci
      - name: Lint
        run: npm run lint
      - name: Build
        run: npm run build
      - name: Test
        run: npm run test -- --run
`
	wfPath := filepath.Join(wfDir, "ci.yml")
	if err := os.WriteFile(wfPath, []byte(workflowYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.WorkflowPath != wfPath {
		t.Errorf("expected workflow_path=%s, got %s", wfPath, result.WorkflowPath)
	}
	// npm ci should be filtered; lint, build, test should remain
	cmdMap := make(map[string]bool)
	for _, c := range result.Commands {
		cmdMap[c] = true
	}
	if cmdMap["npm ci"] {
		t.Error("npm ci should have been filtered out")
	}
	if !cmdMap["npm run lint"] {
		t.Errorf("expected npm run lint, got %v", result.Commands)
	}
	if !cmdMap["npm run build"] {
		t.Errorf("expected npm run build, got %v", result.Commands)
	}
}

// TestSplitLogicalCommands covers backslash-continuation joining (#194): a
// continued `flutter test` invocation got split into three fragments and
// exec'd each separately, producing phantom hard-gate failures (`--tags=e2e`
// executed as a program).
func TestSplitLogicalCommands(t *testing.T) {
	cases := []struct {
		name string
		run  string
		want []string
	}{
		{
			name: "backslash continuation joins into one command",
			run: "flutter test integration_test/sync_e2e \\\n" +
				"  --tags=e2e \\\n" +
				"  --dart-define=API_URL=http://localhost:8080\n",
			want: []string{
				"flutter test integration_test/sync_e2e --tags=e2e --dart-define=API_URL=http://localhost:8080",
			},
		},
		{
			name: "trailing whitespace after the backslash still continues",
			run:  "npm run build \\ \n  --workspace app\n",
			want: []string{"npm run build --workspace app"},
		},
		{
			name: "comments interleaved terminate a pending continuation",
			run: "npm run lint \\\n" +
				"# a stray comment\n" +
				"npm run test\n",
			want: []string{"npm run lint", "# a stray comment", "npm run test"},
		},
		{
			name: "plain multi-line block splits per line",
			run:  "npm run lint\nnpm run test\n",
			want: []string{"npm run lint", "npm run test"},
		},
		{
			name: "trailing continuation at end of block flushes",
			run:  "npm run lint \\",
			want: []string{"npm run lint"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := splitLogicalCommands(tc.run)
			if len(got) != len(tc.want) {
				t.Fatalf("got %d commands %v, want %d %v", len(got), got, len(tc.want), tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Errorf("command[%d] = %q, want %q", i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestDiscoverCommands_BackslashContinuation(t *testing.T) {
	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}

	workflowYAML := `
on: [pull_request]
jobs:
  integration:
    steps:
      - name: E2E
        run: |
          flutter test integration_test/sync_e2e \
            --tags=e2e \
            --dart-define=API_URL=http://localhost:8080
          flutter analyze
`
	wfPath := filepath.Join(wfDir, "ci.yml")
	if err := os.WriteFile(wfPath, []byte(workflowYAML), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// A multi-line block is returned whole (run through a shell), not as
	// per-line fragments; the continuation is still joined.
	want := []string{
		"flutter test integration_test/sync_e2e --tags=e2e --dart-define=API_URL=http://localhost:8080\nflutter analyze",
	}
	if len(result.Commands) != len(want) {
		t.Fatalf("commands = %v, want %v", result.Commands, want)
	}
	for i := range want {
		if result.Commands[i] != want[i] {
			t.Errorf("commands[%d] = %q, want %q", i, result.Commands[i], want[i])
		}
	}
}

func TestDiscoverCommands_ExplicitWorkflowPath(t *testing.T) {
	dir := t.TempDir()
	wfContent := `
jobs:
  ci:
    steps:
      - name: Run checks
        run: npm run format:check
      - name: Setup
        run: npm install
`
	wfPath := filepath.Join(dir, "custom.yml")
	if err := os.WriteFile(wfPath, []byte(wfContent), 0o644); err != nil {
		t.Fatal(err)
	}

	result, err := DiscoverCommands(context.Background(), dir, wfPath, detect.CommandOverrides{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.WorkflowPath != wfPath {
		t.Errorf("expected workflow_path=%s, got %s", wfPath, result.WorkflowPath)
	}
	// npm install filtered, format:check kept
	if len(result.Commands) != 1 || result.Commands[0] != "npm run format:check" {
		t.Errorf("expected [npm run format:check], got %v", result.Commands)
	}
}

func TestClassifyFailureType(t *testing.T) {
	cases := []struct {
		cmd  string
		want string
	}{
		{"npm run format:check", "format"},
		{"npx prettier --check .", "format"},
		{"npm run lint", "lint"},
		{"eslint src", "lint"},
		{"npm run typecheck", "typecheck"},
		{"tsc --noEmit", "typecheck"},
		{"npm run build", "build"},
		{"go build ./...", "build"},
		{"npm run test", "test"},
		{"go test ./...", "test"},
		{"npx vitest run", "test"},
		{"something-else", "unknown"},
	}
	for _, c := range cases {
		got := ClassifyCommand(c.cmd)
		if got != c.want {
			t.Errorf("ClassifyCommand(%q) = %q, want %q", c.cmd, got, c.want)
		}
	}
}

func TestShouldSkip(t *testing.T) {
	cases := []struct {
		line string
		want bool
	}{
		{"npm ci", true},
		{"npm install", true},
		{"actions/checkout@v4", true},
		{"setup-node --node-version 20", true},
		{"upload-artifact -name dist", true},
		{"npm run lint", false},
		{"go build ./...", false},
		{"dart analyze", false},
	}
	for _, c := range cases {
		got := shouldSkip(c.line)
		if got != c.want {
			t.Errorf("shouldSkip(%q) = %v, want %v", c.line, got, c.want)
		}
	}
}

func TestDetectFramework(t *testing.T) {
	t.Run("node", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte("{}"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectFramework(dir); got != "node" {
			t.Errorf("expected node, got %s", got)
		}
	})
	t.Run("go", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\ngo 1.21\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectFramework(dir); got != "go" {
			t.Errorf("expected go, got %s", got)
		}
	})
	t.Run("flutter", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "pubspec.yaml"), []byte("name: app"), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := detectFramework(dir); got != "flutter" {
			t.Errorf("expected flutter, got %s", got)
		}
	})
	t.Run("unknown", func(t *testing.T) {
		dir := t.TempDir()
		if got := detectFramework(dir); got != "unknown" {
			t.Errorf("expected unknown, got %s", got)
		}
	})
}

func writeTestWorkflow(t *testing.T, dir, name, body string) {
	t.Helper()
	wfDir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(wfDir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestDiscoverCommands_MultipleWorkflowsAndTriggers(t *testing.T) {
	dir := t.TempDir()
	writeTestWorkflow(t, dir, "ci.yml", "on: pull_request\njobs:\n  a:\n    steps:\n      - name: Build\n        run: go build ./...\n")
	writeTestWorkflow(t, dir, "lint.yaml", "on:\n  merge_group:\n    types: [checks_requested]\njobs:\n  l:\n    steps:\n      - name: Prettier\n        run: npm run format:check\n")
	writeTestWorkflow(t, dir, "release.yml", "on:\n  push:\n    tags: ['v*']\njobs:\n  r:\n    steps:\n      - name: Publish\n        run: npm publish\n")

	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	want := []Check{
		{Command: "go build ./...", Workflow: "ci.yml", Step: "Build"},
		{Command: "npm run format:check", Workflow: "lint.yaml", Step: "Prettier"},
	}
	if len(result.Checks) != len(want) {
		t.Fatalf("checks = %+v, want %+v", result.Checks, want)
	}
	for i := range want {
		if result.Checks[i] != want[i] {
			t.Errorf("checks[%d] = %+v, want %+v", i, result.Checks[i], want[i])
		}
	}
	if len(result.WorkflowPaths) != 2 {
		t.Errorf("workflow_paths = %v, want 2 entries", result.WorkflowPaths)
	}
}

func TestDiscoverCommands_DropsRunnerSetup(t *testing.T) {
	dir := t.TempDir()
	writeTestWorkflow(t, dir, "ci.yml", `on: pull_request
jobs:
  a:
    steps:
      - run: git config --global user.name bot
      - run: echo "X=1" >> "$GITHUB_ENV"
      - run: echo "## s" >> "$GITHUB_STEP_SUMMARY"
      - run: sudo apt-get install -y jq
      - run: npx playwright install --with-deps
      - run: go install example.com/tool@latest
      - run: pip install -r requirements.txt
      - run: echo "v=${{ github.sha }}"
      - name: Mixed
        run: |
          echo ok
          echo "y=1" >> "$GITHUB_OUTPUT"
      - name: Real
        run: npm run lint
`)
	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Commands) != 1 || result.Commands[0] != "npm run lint" {
		t.Errorf("commands = %q, want only npm run lint", result.Commands)
	}
}

func TestDiscoverCommands_CompoundBlockReturnedWhole(t *testing.T) {
	dir := t.TempDir()
	writeTestWorkflow(t, dir, "ci.yml", `on: pull_request
jobs:
  a:
    steps:
      - name: Gofmt
        run: |
          U="$(gofmt -l .)"
          if [ -n "$U" ]; then
            echo "$U"
            exit 1
          fi
`)
	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Checks) != 1 || !strings.HasPrefix(result.Checks[0].Command, "U=") ||
		!strings.HasSuffix(result.Checks[0].Command, "\nfi") {
		t.Fatalf("expected one whole block, got %q", result.Commands)
	}
}

func TestDiscoverCommands_DropsRunnerBoundEnvAndRunnerOnlyTools(t *testing.T) {
	dir := t.TempDir()
	writeTestWorkflow(t, dir, "ci.yml", `on: pull_request
env:
  BASE_SHA: ${{ github.event.pull_request.base.sha }}
jobs:
  a:
    env:
      CHANGE_CLASS: ${{ needs.classify.outputs.class }}
      LITERAL: bar
    steps:
      - name: Workflow-bound
        run: bash scripts/boundary.sh "$BASE_SHA" HEAD
      - name: Job-bound
        run: bash scripts/ci-change-class.sh ${CHANGE_CLASS}
      - name: Step-bound
        env:
          ANALYZE_RESULT: ${{ needs.analyze.result }}
        run: test "$ANALYZE_RESULT" = success
      - name: Step-bound, read by the script
        env:
          NG_BASE_SHA: ${{ github.event.pull_request.base.sha }}
        run: bash scripts/ci-change-class.sh
      - name: Step literal env
        env:
          MODE: strict
        run: npm run lint
      - name: Literal env
        run: echo "$LITERAL"
      - name: Prefix name only
        run: echo "$BASE_SHAX"
      - name: Headless
        run: xvfb-run --auto-servernum npm test
      - name: Tags
        run: git fetch --tags --force --quiet origin
`)
	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"npm run lint", `echo "$LITERAL"`, `echo "$BASE_SHAX"`}
	if len(result.Commands) != len(want) {
		t.Fatalf("commands = %q, want %q", result.Commands, want)
	}
	for i := range want {
		if result.Commands[i] != want[i] {
			t.Errorf("commands[%d] = %q, want %q", i, result.Commands[i], want[i])
		}
	}
}

func TestIsUnsafe_GitFetchPushWholeCommand(t *testing.T) {
	cases := map[string]bool{
		"git fetch origin main": true,
		"git push":              true,
		"git  fetch --depth=1":  true,
		"git fetch-pack origin": false,
		"git pushurl-check":     false,
		"npm run lint":          false,
		"xvfb-run -a npm test":  true,
	}
	for line, want := range cases {
		if got := isUnsafe(line); got != want {
			t.Errorf("isUnsafe(%q) = %v, want %v", line, got, want)
		}
	}
}

func TestClassifyRunBlock(t *testing.T) {
	discovered := []string{"go build ./...", "npx eslint .", "bash scripts/playwright-os-deps.sh"}
	for run, want := range map[string]StepKind{
		"go build ./...": StepCheck,
		"timeout 25m go test -json ./... > go-test.json &\nplain=$!\nwait \"$plain\"": StepCheck,
		"":                                   StepSetup, // a uses: step
		"npm ci":                             StepOther, // reads the PR's lockfile
		"npm install":                        StepOther,
		"pip install -r requirements.txt":    StepOther,
		"bash scripts/playwright-os-deps.sh": StepSetup, // discovered, yet not a check
		"git config --global user.name ci":   StepSetup,
		"sudo apt-get install -y xvfb":       StepSetup,
		"npx playwright install --with-deps chromium":       StepSetup,
		"npx -w packages/e2e-tests playwright install-deps": StepSetup,
		// A check always wins over a setup word (#3198 operator steer).
		"eslint --cache .":                StepCheck,
		"npx jest --no-cache":             StepCheck,
		"go test ./internal/cache/...":    StepCheck,
		"go build ./... && mkdir -p dist": StepCheck,
		`echo "version=$(node -p "require('./p.json').devDependencies['@playwright/test']")" >> "$GITHUB_OUTPUT"`: StepCheck,
		"python3 -m pip install --quiet pytest && python3 -m pytest x -q":                                         StepCheck,
		"npm ci\nnpm run -w packages/x test":                                                                      StepCheck,
		// Neither a check nor setup: other, which pr-merge treats as code.
		"go vet ./...":                                        StepOther,
		"bash scripts/check-something.sh":                     StepOther,
		"npm ci\n./custom-verify":                             StepOther,
		"sudo apt-get update && sudo apt-get install -y xvfb": StepSetup,
		"echo hello":                                          StepOther,
	} {
		if got := ClassifyRunBlock(run, discovered); got != want {
			t.Errorf("ClassifyRunBlock(%q) = %q, want %q", run, got, want)
		}
	}
}

func TestClassifyStep_UsesActions(t *testing.T) {
	for uses, want := range map[string]StepKind{
		"actions/checkout@v4":              StepSetup,
		"actions/setup-go@v5":              StepSetup,
		"actions/cache@v4":                 StepSetup,
		"golangci/golangci-lint-action@v6": StepOther,
		"github/codeql-action/analyze@v3":  StepOther,
		"some-org/run-tests-action@v1":     StepOther,
	} {
		if got := ClassifyStep(uses, "", nil); got != want {
			t.Errorf("ClassifyStep(%q) = %q, want %q", uses, got, want)
		}
	}
	if got := ClassifyStep("", "go test ./...", nil); got != StepCheck {
		t.Errorf("run step = %q, want check", got)
	}
}

func TestClassifyRunBlock_DiscoveredCommandIsNeverSetup(t *testing.T) {
	run := "bash scripts/verify.sh --cache-dir /tmp/v"
	if got := ClassifyRunBlock(run, nil); got != StepSetup {
		t.Fatalf("precondition: without discovery %q = %q, want setup", run, got)
	}
	if got := ClassifyRunBlock(run, []string{"bash scripts/verify.sh"}); got != StepOther {
		t.Errorf("a discovered command carrying a setup word: %q = %q, want other", run, got)
	}
	// A discovered command that itself looks like setup keeps that reading.
	if got := ClassifyRunBlock("bash scripts/playwright-os-deps.sh", []string{"bash scripts/playwright-os-deps.sh"}); got != StepSetup {
		t.Errorf("discovered setup script = %q, want setup", got)
	}
}

func TestListWorkflowSteps_KeepsEveryStepOfPRWorkflows(t *testing.T) {
	dir := t.TempDir()
	wfDir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	ci := "on: [pull_request, merge_group]\njobs:\n  go:\n    name: Go build & test\n    steps:\n" +
		"      - uses: actions/checkout@v4\n      - name: Test\n        env:\n          X: ${{ secrets.X }}\n" +
		"        run: |\n          go test ./...\n          echo done\n"
	release := "on: push\njobs:\n  rel:\n    steps:\n      - run: go build ./...\n"
	for name, body := range map[string]string{"ci.yml": ci, "release.yml": release} {
		if err := os.WriteFile(filepath.Join(wfDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	got := ListWorkflowSteps(dir)
	if len(got) != 2 {
		t.Fatalf("steps = %+v, want the two steps of ci.yml only", got)
	}
	if got[1].Job != "Go build & test" || got[1].Name != "Test" || ClassifyRunBlock(got[1].Run, nil) != StepCheck {
		t.Errorf("runner-bound multi-line test step not kept: %+v", got[1])
	}
	if got[0].Position != 1 || got[1].Position != 2 {
		t.Errorf("positions = %d, %d, want 1, 2 (the N of \"<job> step N\")", got[0].Position, got[1].Position)
	}
}

func TestFallbackCommands_FlutterAnalyze(t *testing.T) {
	none := detect.CommandOverrides{}
	bare := t.TempDir()
	if got := fallbackCommands(bare, "flutter", none); got[1] != "flutter analyze" {
		t.Errorf("neither: got %v", got)
	}
	withScript := t.TempDir()
	if err := os.MkdirAll(filepath.Join(withScript, "scripts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(withScript, "scripts", "flutter-analyze.sh"), []byte("exit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if got := fallbackCommands(withScript, "flutter", none); got[1] != "bash scripts/flutter-analyze.sh" {
		t.Errorf("script: got %v", got)
	}
	if got := fallbackCommands(withScript, "flutter", detect.CommandOverrides{Analyze: "make analyze"}); got[1] != "make analyze" {
		t.Errorf("override: got %v", got)
	}
}

// TestFallbackCommands_Overrides pins the slot rule (#3493): an override
// replaces the detected command for its slot, fills a slot the framework
// lacks, and every command lands in format, lint, typecheck, analyze, build,
// test order.
func TestFallbackCommands_Overrides(t *testing.T) {
	node := t.TempDir()
	pkgJSON := `{"scripts":{"format:check":"x","lint":"x","typecheck":"x","build":"x","test":"x"}}`
	if err := os.WriteFile(filepath.Join(node, "package.json"), []byte(pkgJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()

	cases := []struct {
		name      string
		dir       string
		framework string
		overrides detect.CommandOverrides
		want      []string
	}{
		{"node detected", node, "node", detect.CommandOverrides{},
			[]string{"npm run format:check", "npm run lint", "npm run typecheck", "npm run build", "npm run test"}},
		{"node every slot replaced", node, "node",
			detect.CommandOverrides{Format: "f", Lint: "l", Typecheck: "tc", Build: "b", Test: "t"},
			[]string{"f", "l", "tc", "b", "t"}},
		{"go detected", empty, "go", detect.CommandOverrides{},
			[]string{"go build ./...", "go test ./..."}},
		{"go test replaced, lint added", empty, "go",
			detect.CommandOverrides{Test: "go test -race ./...", Lint: "golangci-lint run"},
			[]string{"golangci-lint run", "go build ./...", "go test -race ./..."}},
		{"flutter test replaced", empty, "flutter",
			detect.CommandOverrides{Test: "flutter test --coverage", Format: "dart format --set-exit-if-changed ."},
			[]string{"dart fix --apply", "dart format --set-exit-if-changed .", "flutter analyze", "flutter test --coverage"}},
		{"unknown framework, overrides only", empty, "unknown",
			detect.CommandOverrides{Build: "make", Test: "make check"},
			[]string{"make", "make check"}},
		{"unknown framework, nothing", empty, "unknown", detect.CommandOverrides{}, []string{}},
		{"blank override keeps detected", empty, "go", detect.CommandOverrides{Build: "  "},
			[]string{"go build ./...", "go test ./..."}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := fallbackCommands(tc.dir, tc.framework, tc.overrides)
			if strings.Join(got, "|") != strings.Join(tc.want, "|") || got == nil {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

// TestDiscoverCommands_OverridesLeaveWorkflowChecks pins the boundary: a
// command parsed from the repository's own workflow is never rewritten.
func TestDiscoverCommands_OverridesLeaveWorkflowChecks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	wfDir := filepath.Join(dir, ".github", "workflows")
	if err := os.MkdirAll(wfDir, 0o755); err != nil {
		t.Fatal(err)
	}
	wf := "on: pull_request\njobs:\n  t:\n    steps:\n      - run: go test ./...\n"
	if err := os.WriteFile(filepath.Join(wfDir, "ci.yml"), []byte(wf), 0o644); err != nil {
		t.Fatal(err)
	}
	result, err := DiscoverCommands(context.Background(), dir, "", detect.CommandOverrides{Test: "make test", Lint: "make lint"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(result.Commands, "|") != "go test ./..." {
		t.Errorf("commands = %q, want the workflow's own check only", result.Commands)
	}
}
