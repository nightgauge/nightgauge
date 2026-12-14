package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"text/template"
)

// clientIDSymbol is the linker symbol release builds set to the public GitHub
// OAuth client ID (#4124).
const clientIDSymbol = "github.com/nightgauge/nightgauge/internal/platform.GitHubOAuthClientID"

const (
	clientIDVar    = "NIGHTGAUGE_RELEASE_GITHUB_CLIENT_ID"
	sampleClientID = "Iv1.0123456789abcdef"
	testVersion    = "0.0.0"
	guardMessage   = "has characters outside"
)

// envWithout returns the process environment minus the client-ID build input,
// so a value exported in the developer's shell cannot leak into a test.
func envWithout(name string) []string {
	var out []string
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, name+"=") {
			out = append(out, kv)
		}
	}
	return out
}

func runMake(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("make"); err != nil {
		t.Fatalf("HARNESS ERROR: make not on PATH: %v", err)
	}
	cmd := exec.Command("make", append([]string{"-C", repoRoot}, args...)...)
	cmd.Env = envWithout(clientIDVar)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func goBuildLines(t *testing.T, out string) []string {
	t.Helper()
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "go build") {
			lines = append(lines, l)
		}
	}
	if len(lines) == 0 {
		t.Fatalf("HARNESS ERROR: make -n printed no go build line:\n%s", out)
	}
	return lines
}

func TestReleaseLDFlagsEmbedClientIDOnlyWhenSet(t *testing.T) {
	out, err := runMake(t, "-n", "build-release-targets", "VERSION="+testVersion, clientIDVar+"="+sampleClientID)
	if err != nil {
		t.Fatalf("HARNESS ERROR: make -n with the client ID: %v\n%s", err, out)
	}
	want := "-X " + clientIDSymbol + "=" + sampleClientID
	for _, l := range goBuildLines(t, out) {
		if !strings.Contains(l, want) {
			t.Errorf("release build line does not embed the client ID (%q): %s", want, l)
		}
	}

	out, err = runMake(t, "-n", "build-release-targets", "VERSION="+testVersion)
	if err != nil {
		t.Fatalf("HARNESS ERROR: make -n without the client ID: %v\n%s", err, out)
	}
	for _, l := range goBuildLines(t, out) {
		if strings.Contains(l, clientIDSymbol) {
			t.Errorf("release build line sets the client ID with the input unset: %s", l)
		}
	}
}

func TestReleaseClientIDGuard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value *string
		ok    bool
	}{
		{"unset", nil, true},
		{"empty", strPtr(""), true},
		{"github app id", strPtr(sampleClientID), true},
		{"oauth app id", strPtr("Ov23li0123456789ABCD"), true},
		{"injected linker flag", strPtr("x -X main.version=evil"), false},
		{"unbalanced quote", strPtr("Iv1.abc'x"), false},
		{"balanced quote injection", strPtr("a' in *) ;; esac; case 'b"), false},
		{"double quote injection", strPtr(`a" ; true ; "b`), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"check-release-client-id"}
			if tc.value != nil {
				args = append(args, clientIDVar+"="+*tc.value)
			}
			out, err := runMake(t, args...)
			if (err == nil) != tc.ok {
				t.Errorf("guard ok=%v, want %v\n%s", err == nil, tc.ok, out)
			}
			// A rejection must come from the guard's own check, not a shell
			// syntax error that happens to exit non-zero.
			if !tc.ok && !strings.Contains(out, guardMessage) {
				t.Errorf("guard rejected without its message %q:\n%s", guardMessage, out)
			}
		})
	}
}

func strPtr(s string) *string { return &s }

func TestGoReleaserLDFlagsEmbedClientIDOnlyWhenSet(t *testing.T) {
	lines := ldflagsLines(t, filepath.Join(repoRoot, ".goreleaser.yml"), true)
	if len(lines) != 1 {
		t.Fatalf("HARNESS ERROR: want exactly one ldflags item in .goreleaser.yml, got %v", lines)
	}
	var item string
	for _, l := range lines {
		item = strings.TrimSpace(l)
	}
	tmpl, err := template.New("ldflags").Option("missingkey=error").Parse(item)
	if err != nil {
		t.Fatalf("parse ldflags template: %v", err)
	}
	render := func(env map[string]string) string {
		var b bytes.Buffer
		data := map[string]any{"Version": testVersion, "Env": env}
		if err := tmpl.Execute(&b, data); err != nil {
			t.Fatalf("execute ldflags template (env %v): %v", env, err)
		}
		return b.String()
	}
	want := "-X " + clientIDSymbol + "=" + sampleClientID
	if got := render(map[string]string{clientIDVar: sampleClientID}); !strings.Contains(got, want) {
		t.Errorf("GoReleaser ldflags with the input set lack %q: %s", want, got)
	}
	for _, env := range []map[string]string{{}, {clientIDVar: ""}} {
		if got := render(env); strings.Contains(got, clientIDSymbol) {
			t.Errorf("GoReleaser ldflags set the client ID with env %v: %s", env, got)
		}
	}
}

var literalClientID = regexp.MustCompile(`Iv1\.[0-9a-f]{16}|(Iv|Ov)23li[0-9A-Za-z]{14}`)

func TestLiteralClientIDPattern(t *testing.T) {
	for _, id := range []string{sampleClientID, "Ov23li0123456789ABCD", "Iv23li0123456789abCD"} {
		if !literalClientID.MatchString(id) {
			t.Errorf("literalClientID misses %q", id)
		}
	}
	if literalClientID.MatchString("${{ vars." + clientIDVar + " }}") {
		t.Error("literalClientID matches the variable reference")
	}
}

// workflowStepWith returns the workflow step (from its `- name:` line to the next)
// that contains marker.
func workflowStepWith(src, marker string) string {
	i := strings.Index(src, marker)
	if i < 0 {
		return ""
	}
	start := strings.LastIndex(src[:i], "- name:")
	if start < 0 {
		start = 0
	}
	end := strings.Index(src[i:], "- name:")
	if end < 0 {
		return src[start:]
	}
	return src[start : i+end]
}

func TestReleaseWorkflowsReadClientIDFromVariable(t *testing.T) {
	ref := "${{ vars." + clientIDVar + " }}"
	for _, wf := range []string{".github/workflows/release.yml", ".github/workflows/staging.yml"} {
		b, err := os.ReadFile(filepath.Join(repoRoot, wf))
		if err != nil {
			t.Fatalf("HARNESS ERROR: %v", err)
		}
		for _, marker := range []string{"run: make build-all", "uses: goreleaser/goreleaser-action@"} {
			step := workflowStepWith(string(b), marker)
			if step == "" {
				t.Fatalf("HARNESS ERROR: %s has no step with %q", wf, marker)
			}
			if !strings.Contains(step, clientIDVar+": "+ref) {
				t.Errorf("%s: the %q step does not set %s from %s", wf, marker, clientIDVar, ref)
			}
		}
	}
	files := []string{"Makefile", ".goreleaser.yml", "scripts/clean-install-e2e.sh"}
	wfs, err := filepath.Glob(filepath.Join(repoRoot, ".github/workflows/*.yml"))
	if err != nil || len(wfs) == 0 {
		t.Fatalf("HARNESS ERROR: no workflows found: %v", err)
	}
	for _, w := range wfs {
		rel, err := filepath.Rel(repoRoot, w)
		if err != nil {
			t.Fatalf("HARNESS ERROR: %v", err)
		}
		files = append(files, rel)
	}
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(repoRoot, f))
		if err != nil {
			t.Fatalf("HARNESS ERROR: %v", err)
		}
		if m := literalClientID.Find(b); m != nil {
			t.Errorf("%s carries a literal GitHub client ID %q; read it from the Actions variable", f, m)
		}
	}
}

// TestReleaseFlagEmbedsClientIDInBinary proves the -X lands: if the symbol is
// renamed, moved or made a const, -X is silently ignored and every text check
// above stays green while shipped binaries carry no ID.
func TestReleaseFlagEmbedsClientIDInBinary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the CLI")
	}
	out := filepath.Join(t.TempDir(), "nightgauge")
	cmd := exec.Command("go", "build", "-trimpath",
		"-ldflags", "-X "+clientIDSymbol+"="+sampleClientID,
		"-o", out, "./cmd/nightgauge")
	cmd.Dir = repoRoot
	cmd.Env = append(envWithout(clientIDVar), "CGO_ENABLED=0")
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("HARNESS ERROR: go build: %v\n%s", err, b)
	}
	bin, err := os.ReadFile(out)
	if err != nil {
		t.Fatalf("HARNESS ERROR: %v", err)
	}
	if !bytes.Contains(bin, []byte(sampleClientID)) {
		t.Errorf("binary built with -X %s=%s does not contain the ID; the symbol no longer takes -X",
			clientIDSymbol, sampleClientID)
	}
}
