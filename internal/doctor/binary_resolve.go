package doctor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// ResolveBinaryStep identifies which cascade step resolved the binary.
type ResolveBinaryStep string

const (
	StepEnvOverride      ResolveBinaryStep = "NIGHTGAUGE_BIN"
	StepPath             ResolveBinaryStep = "PATH"
	StepRepoBin          ResolveBinaryStep = "repo_bin"
	StepCanonicalRepoBin ResolveBinaryStep = "canonical_repo_bin"
	StepUserShim         ResolveBinaryStep = "user_shim"
	StepGoBin            ResolveBinaryStep = "go_bin"
)

// devRepoBinEnv is the development setting that opens the two repository
// steps. It is environment-only on purpose: .nightgauge/config.yaml is
// repository content, so a hostile repository could turn its own gate on
// (#2758).
const devRepoBinEnv = "NIGHTGAUGE_DEV_REPO_BIN"

// coreModuleLine is the go.mod line of a Nightgauge core checkout.
const coreModuleLine = "module github.com/nightgauge/nightgauge"

// coreOriginURLs are the accepted remote.origin.url values, after removing one
// trailing ".git". Exact matches: a substring test would accept
// https://evil.example/github.com/nightgauge/nightgauge.
var coreOriginURLs = []string{
	"git@github.com:nightgauge/nightgauge",
	"https://github.com/nightgauge/nightgauge",
	"ssh://git@github.com/nightgauge/nightgauge",
}

// shimCodeRequirement is the designated requirement the per-user shim's
// target must satisfy before step 3a runs it (#2776, #3286): Apple anchor,
// Developer ID intermediate, Developer ID Application leaf, Nightgauge team
// RZJPN7Y7BG. A bare `codesign --verify` is not enough — an ad-hoc re-signed
// tampered binary passes it. guard.sh carries this exact string; a parity test
// pins it.
const shimCodeRequirement = `anchor apple generic and certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists and certificate leaf[subject.OU] = "RZJPN7Y7BG"`

// shimSignatureGOOS is the platform the signature check keys on. Only
// darwin binaries carry a platform code signature; elsewhere the check is
// unsupported and selection is unchanged. A var so tests can exercise the
// darwin branch (with a stub codesign on PATH) on any host.
var shimSignatureGOOS = runtime.GOOS

// verifyShimSignature reports whether path may be run by step 3a: true on a
// non-darwin platform (no signature to check), otherwise only when
// `codesign --verify --strict -R=<shimCodeRequirement>` succeeds. codesign
// is PATH-resolved, as in guard.sh; whoever controls PATH already wins at
// step 1. A missing codesign or a timeout is a failure to verify.
func verifyShimSignature(path string) bool {
	if shimSignatureGOOS != "darwin" {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, "codesign", "--verify", "--strict", "-R="+shimCodeRequirement, path).Run() == nil
}

// ResolvedBinary is the result of walking the cascade.
type ResolvedBinary struct {
	Path string
	Step ResolveBinaryStep // empty when unresolved
	// ShimRejected: step 3a found the per-user shim but refused it because its
	// target (followed through symlinks) could not be resolved to an
	// executable file or failed verifyShimSignature (#3286). ShimTarget is
	// the resolved target, empty when it could not be resolved.
	ShimRejected bool
	ShimTarget   string
}

// UserShimPath is the per-user shim the VS Code extension links to its own
// bundled binary on activation (#2765): ~/.nightgauge/bin/nightgauge. It is
// the one stable location that works from any editor running the extension
// and from any terminal.
func UserShimPath(home string) string {
	return filepath.Join(home, ".nightgauge", "bin", "nightgauge")
}

// VerifiedShimTarget returns the per-user shim's target, followed through
// symlinks, when the shim exists and the target is an executable that passes
// verifyShimSignature; "" otherwise. The extension links the shim to its
// active bundle on activation, so this is the installed extension's binary —
// the reference the doctor's stale-build check compares against (#2929).
func VerifiedShimTarget(home string) string {
	if home == "" {
		return ""
	}
	shim := UserShimPath(home)
	if !isExecutable(shim) {
		return ""
	}
	target, err := filepath.EvalSymlinks(shim)
	if err != nil || !isExecutable(target) || !verifyShimSignature(target) {
		return ""
	}
	return target
}

// ResolveBinary walks the same cascade documented in
// claude-plugins/nightgauge/hooks/lib/guard.sh (#3234, #4029, #277, #2929):
//
//  0. $NIGHTGAUGE_BIN
//  1. PATH (exec.LookPath)
//  2. <repo-root>/bin/nightgauge (git rev-parse --show-toplevel), only when
//     repoBinTrusted accepts the root
//  3. <canonical-repo-root>/bin/nightgauge (git rev-parse --git-common-dir),
//     under the same gate
//  4. ~/.nightgauge/bin/nightgauge — the extension-written shim (#2765),
//     signature-gated on its target (#3286); called step 3a in guard.sh
//  5. ~/go/bin/nightgauge
//
// No editor-specific path is consulted: the VS Code extensions glob (step 4)
// was retired in #2929. binary_resolve_test.go asserts guard.sh resolves
// identically for each filesystem-based step AND pins the ORDER via an
// adjacent-pair precedence matrix run through both implementations.
func ResolveBinary() ResolvedBinary {
	home, homeErr := os.UserHomeDir()
	if homeErr != nil {
		home = ""
	}

	// 0. $NIGHTGAUGE_BIN — only when it points at an executable file.
	if envBin := os.Getenv("NIGHTGAUGE_BIN"); envBin != "" && isExecutable(envBin) {
		return ResolvedBinary{Path: envBin, Step: StepEnvOverride}
	}

	// 1. PATH lookup.
	if path, err := exec.LookPath("nightgauge"); err == nil {
		return ResolvedBinary{Path: path, Step: StepPath}
	}

	// 2-3. Repository builds, development only (#2758). Tested first, so with
	// the setting off no git command runs and no repository file is read.
	if os.Getenv(devRepoBinEnv) == "1" {
		if repoRoot, err := gitRevParse("--show-toplevel"); err == nil && repoBinTrusted(repoRoot) {
			return ResolvedBinary{Path: filepath.Join(repoRoot, "bin", "nightgauge"), Step: StepRepoBin}
		}
		if gitCommonDir, err := gitRevParse("--git-common-dir"); err == nil && gitCommonDir != "" {
			canonicalRepo := filepath.Dir(gitCommonDir)
			if repoBinTrusted(canonicalRepo) {
				return ResolvedBinary{Path: filepath.Join(canonicalRepo, "bin", "nightgauge"), Step: StepCanonicalRepoBin}
			}
		}
	}

	// 3a. The per-user shim the extension writes on activation (#2765). Its
	// target, followed through symlinks, must pass the signature gate (#3286);
	// otherwise anyone able to write the shim chooses the binary hooks run.
	shimRejected, shimTarget := false, ""
	if home != "" {
		if shim := UserShimPath(home); isExecutable(shim) {
			target, err := filepath.EvalSymlinks(shim)
			if err == nil && isExecutable(target) && verifyShimSignature(target) {
				return ResolvedBinary{Path: shim, Step: StepUserShim}
			}
			shimRejected = true
			if err == nil {
				shimTarget = target
			}
		}
	}

	// 5. ~/go/bin/nightgauge.
	if home != "" {
		candidate := filepath.Join(home, "go", "bin", "nightgauge")
		if isExecutable(candidate) {
			return ResolvedBinary{Path: candidate, Step: StepGoBin,
				ShimRejected: shimRejected, ShimTarget: shimTarget}
		}
	}
	return ResolvedBinary{ShimRejected: shimRejected, ShimTarget: shimTarget}
}

// repoBinTrusted reports whether root is a verified Nightgauge core checkout
// holding an executable bin/nightgauge: the exact module line in go.mod and an
// exact origin URL. guard.sh's _ng_repo_bin_trusted is the same rule (#2758).
// Callers test devRepoBinEnv first.
func repoBinTrusted(root string) bool {
	if root == "" || !isExecutable(filepath.Join(root, "bin", "nightgauge")) {
		return false
	}
	gomod, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil || !slices.Contains(strings.Split(string(gomod), "\n"), coreModuleLine) {
		return false
	}
	out, err := exec.Command("git", "-C", root, "config", "--get", "remote.origin.url").Output()
	if err != nil {
		return false
	}
	return slices.Contains(coreOriginURLs, strings.TrimSuffix(trimTrailingNewline(string(out)), ".git"))
}

// isExecutable reports whether path exists, is a regular file, and has at
// least one executable bit set.
func isExecutable(path string) bool {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return false
	}
	return info.Mode()&0o111 != 0
}

// gitRevParse runs `git rev-parse <arg>` in the current working directory and
// returns its trimmed output. Errors (no git, not a repo) are returned as-is
// so callers can treat them as "step not applicable", mirroring guard.sh's
// `2>/dev/null || true` fallback.
func gitRevParse(arg string) (string, error) {
	cmd := exec.Command("git", "rev-parse", arg)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return trimTrailingNewline(string(out)), nil
}

func trimTrailingNewline(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
