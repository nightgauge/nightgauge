package format

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// FormatResult is the structured output of a format run (project-wide, or the
// branch's changed files on the Dart path). Distinct from internal/hooks/format.go,
// which operates per-file. Ran=false with a non-empty Formatter means the formatter
// was detected but had nothing to do; Output says why.
type FormatResult struct {
	Ran       bool   `json:"ran"`
	Formatter string `json:"formatter"`
	Output    string `json:"output"`
	Timestamp string `json:"timestamp"`
}

// Options tunes a format run.
type Options struct {
	// Base is the branch the Dart path diffs against to find changed files.
	// Empty means the repository default branch.
	Base string
}

// RunFormat detects the project formatter in workdir and runs it.
// Detection order: npm format → .prettierrc* → dprint.json → go.mod → pubspec.yaml.
// The Dart path formats only the branch's changed files outside analyzer.exclude.
// On the npm path, a format-script command that is not installed returns a
// *MissingFormatterError (errors.Is ErrFormatterMissing), with Ran=false when
// detected before npm runs.
func RunFormat(ctx context.Context, workdir string, opts Options) (FormatResult, error) {
	switch {
	case hasPkgScript(workdir, "format"):
		return runNPMFormat(ctx, workdir)

	case hasPrettierConfig(workdir):
		return run(ctx, workdir, "npx prettier", "npx", "prettier", "--write", ".")

	case fileExists(filepath.Join(workdir, "dprint.json")):
		return run(ctx, workdir, "dprint", "npx", "dprint", "fmt")

	case fileExists(filepath.Join(workdir, "go.mod")):
		return run(ctx, workdir, "go fmt", "go", "fmt", "./...")

	case fileExists(filepath.Join(workdir, "pubspec.yaml")):
		return runDart(ctx, workdir, opts)
	}

	return FormatResult{
		Ran:       false,
		Formatter: "",
		Timestamp: time.Now().UTC().Format(time.RFC3339),
	}, nil
}

// RunFormatJSON is a convenience wrapper returning JSON bytes.
func RunFormatJSON(ctx context.Context, workdir string, opts Options) ([]byte, error) {
	result, err := RunFormat(ctx, workdir, opts)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func run(ctx context.Context, workdir, formatterName string, name string, args ...string) (FormatResult, error) {
	out, err := runCmd(ctx, workdir, name, args...)
	ts := time.Now().UTC().Format(time.RFC3339)
	if err != nil {
		return FormatResult{Ran: true, Formatter: formatterName, Output: out, Timestamp: ts}, err
	}
	return FormatResult{Ran: true, Formatter: formatterName, Output: out, Timestamp: ts}, nil
}

func runMulti(ctx context.Context, workdir, formatterName string, cmds [][]string) (FormatResult, error) {
	var combined strings.Builder
	ts := time.Now().UTC().Format(time.RFC3339)
	for _, c := range cmds {
		out, err := runCmd(ctx, workdir, c[0], c[1:]...)
		combined.WriteString(out)
		if err != nil {
			return FormatResult{Ran: true, Formatter: formatterName, Output: combined.String(), Timestamp: ts}, err
		}
	}
	return FormatResult{Ran: true, Formatter: formatterName, Output: combined.String(), Timestamp: ts}, nil
}

func hasPkgScript(workdir, script string) bool {
	scripts, data, err := readPkgScripts(workdir)
	if data == nil {
		return false
	}
	if err != nil {
		return strings.Contains(string(data), `"`+script+`"`)
	}
	_, ok := scripts[script]
	return ok
}

// readPkgScripts returns package.json's scripts, the raw bytes (nil when the
// file is unreadable) and any JSON decode error.
func readPkgScripts(workdir string) (map[string]string, []byte, error) {
	data, err := os.ReadFile(filepath.Join(workdir, "package.json"))
	if err != nil {
		return nil, nil, err
	}
	var pkg struct {
		Scripts map[string]string `json:"scripts"`
	}
	if err := json.Unmarshal(data, &pkg); err != nil {
		return nil, data, err
	}
	return pkg.Scripts, data, nil
}

func hasPrettierConfig(workdir string) bool {
	patterns := []string{
		".prettierrc", ".prettierrc.json", ".prettierrc.js", ".prettierrc.cjs",
		".prettierrc.yaml", ".prettierrc.yml", ".prettierrc.toml",
		"prettier.config.js", "prettier.config.cjs", "prettier.config.mjs",
	}
	for _, p := range patterns {
		if fileExists(filepath.Join(workdir, p)) {
			return true
		}
	}
	return false
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func runCmd(ctx context.Context, workdir string, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = workdir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

// ErrFormatterMissing is the sentinel every MissingFormatterError matches with
// errors.Is: the project's formatter is not installed, so nothing was formatted.
var ErrFormatterMissing = errors.New("formatter is not installed")

// MissingFormatterError reports that `npm run format` cannot run because the
// command its script invokes is absent (typically node_modules was never
// installed). Command is empty when only the shell's exit 127 identified it.
type MissingFormatterError struct {
	Runner  string // the formatter path that needed the command: "npm run format"
	Command string // the missing command; "" when only exit 127 identified it
	Workdir string // where to run the install remedy
}

func (e *MissingFormatterError) Error() string {
	if e.Command == "" {
		return fmt.Sprintf("a command in the %s script is not installed (exit 127); "+
			"run `npm ci` in %s and retry", e.Runner, e.Workdir)
	}
	return fmt.Sprintf("formatter %q is not installed (%s needs it in node_modules/.bin); "+
		"run `npm ci` in %s and retry", e.Command, e.Runner, e.Workdir)
}

// Is makes errors.Is(err, ErrFormatterMissing) true.
func (e *MissingFormatterError) Is(target error) bool { return target == ErrFormatterMissing }

// notInNodeModulesBin are commands npm itself supplies, plus shell builtins a script may
// start with; none of them lives in node_modules/.bin.
var notInNodeModulesBin = map[string]bool{
	"npm": true, "npx": true, "node": true, "cd": true, "echo": true,
	"exit": true, "true": true, "false": true, "test": true, "[": true,
	"export": true, "set": true, ":": true, "exec": true,
}

const (
	npmFormatName       = "npm run format"
	exitCommandNotFound = 127 // sh: command not found
)

// runNPMFormat runs the package.json format script after checking that the
// command it starts with is installed, so a missing node_modules reports the
// command and the remedy instead of a bare exit status 127.
func runNPMFormat(ctx context.Context, workdir string) (FormatResult, error) {
	ts := time.Now().UTC().Format(time.RFC3339)
	if c := formatScriptCommand(workdir); c != "" && !commandAvailable(workdir, c) {
		return FormatResult{Ran: false, Formatter: npmFormatName, Timestamp: ts},
			&MissingFormatterError{Runner: npmFormatName, Command: c, Workdir: workdir}
	}
	res, err := run(ctx, workdir, npmFormatName, "npm", "run", "format")
	if err == nil {
		return res, nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == exitCommandNotFound {
		return res, &MissingFormatterError{Runner: npmFormatName, Workdir: workdir}
	}
	out := strings.TrimSpace(res.Output)
	if out != "" {
		return res, fmt.Errorf("%s failed: %w\n%s", npmFormatName, err, out)
	}
	return res, fmt.Errorf("%s failed: %w", npmFormatName, err)
}

// formatScriptCommand returns the first command of scripts.format, skipping
// leading VAR=value assignments; "" when there is none to check.
func formatScriptCommand(workdir string) string {
	scripts, _, err := readPkgScripts(workdir)
	if err != nil {
		return ""
	}
	for _, tok := range strings.Fields(scripts["format"]) {
		if i := strings.Index(tok, "="); i > 0 && !strings.ContainsAny(tok[:i], "/\"'$") {
			continue
		}
		if strings.ContainsAny(tok, "\"'$`(){}|&;<>") || notInNodeModulesBin[tok] {
			return ""
		}
		return tok
	}
	return ""
}

// commandAvailable reports whether npm would find cmd: in node_modules/.bin of
// workdir or any ancestor (npm prepends those to PATH), or on PATH itself.
func commandAvailable(workdir, cmd string) bool {
	if strings.Contains(cmd, "/") {
		p := cmd
		if !filepath.IsAbs(p) {
			p = filepath.Join(workdir, p)
		}
		return fileExists(p)
	}
	dir, err := filepath.Abs(workdir)
	if err != nil {
		dir = workdir
	}
	for {
		if fileExists(filepath.Join(dir, "node_modules", ".bin", cmd)) {
			return true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	_, err = exec.LookPath(cmd)
	return err == nil
}
