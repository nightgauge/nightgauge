package scan

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// ErrGitleaksUnavailable marks a missing gitleaks binary, so a caller can tell
// "not installed" apart from "failed to run".
var ErrGitleaksUnavailable = errors.New("gitleaks is not installed")

// GitleaksDetectArgs returns the gitleaks arguments that scan the commits in
// logRange. gitleaks reads patches through `git log -p`, which honours
// repository-controlled attributes and config, so a branch could hide its own
// added lines from the scan (#3828). The git-log options:
//   - --text: a `-diff` or `binary` attribute would print "Binary files differ".
//   - --no-textconv: a diff.<driver>.textconv command would replace the content
//     (and run a repository-chosen command during the scan).
//   - --no-color: color.ui/color.diff=always would wrap lines in escapes
//     gitleaks cannot parse.
//   - --no-ext-diff: a precaution; git log runs external diff drivers only
//     with --ext-diff, which a future default must not turn on.
//
// The pre-push gate, the pr-create secret-stop rescan and the pipeline-reset
// checkpoint commit (#4434) all use it.
func GitleaksDetectArgs(logRange string) []string {
	return []string{
		"detect",
		"--source", ".",
		"--log-opts", "--no-color --text --no-textconv --no-ext-diff " + logRange,
		"--no-banner",
	}
}

// RunGitleaks runs gitleaks in workdir over the commits in logRange, with the
// invocation and output parsing of the pre-push security gate
// (internal/hooks/pre_push.go), and returns GitleaksFindings' count. env is
// appended to the process environment.
//
// The error is ErrGitleaksUnavailable only when no gitleaks is installed. Any
// other error means the scan did not run: a gitleaks that is found but cannot
// be used (exec.ErrDot), or a non-zero exit without leak output.
func RunGitleaks(ctx context.Context, workdir, logRange string, env []string) (int, error) {
	bin, err := exec.LookPath("gitleaks")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return 0, ErrGitleaksUnavailable
		}
		return 0, fmt.Errorf("find gitleaks: %w", err)
	}
	cmd := exec.CommandContext(ctx, bin, GitleaksDetectArgs(logRange)...)
	cmd.Dir = workdir
	cmd.Env = append(cmd.Environ(), env...)
	out, err := cmd.CombinedOutput()
	return GitleaksFindings(out, err)
}

// GitleaksFindings reads the finding count from a finished gitleaks run. A
// positive count is a lower bound: gitleaks lists each finding only with
// --verbose, and without it any number of findings counts as one.
func GitleaksFindings(out []byte, err error) (int, error) {
	if err == nil {
		return 0, nil
	}
	text := string(out)
	if strings.Contains(text, "leaks found") || strings.Contains(text, "RuleID:") {
		n := strings.Count(text, "RuleID:")
		if n == 0 {
			n = 1
		}
		return n, nil
	}
	// The output is not echoed: a partial run may have printed finding lines,
	// and this error reaches stage failure text.
	return 0, fmt.Errorf("gitleaks exited without a leak report: %w", err)
}
