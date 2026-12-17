package gates

import (
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/ci"
	"github.com/nightgauge/nightgauge/internal/gitstate"
)

// ProtectedPathsGateName names the protected-path check on the run record.
const ProtectedPathsGateName = "protected_paths"

// PipelineProtectedPaths are repository paths no pipeline stage may change
// (#1970). Each is a control whose own configuration the pipeline is gated by:
// `.github/publication-boundary.yaml` is the fail-closed allowlist of the
// publication-boundary check, so a stage that could edit it could widen the
// gate to pass its own output. Changes to these paths land only in a
// human-authored pull request that changes nothing else (enforced in CI by
// scripts/check-boundary-allowlist-isolation.sh).
//
// Paths are repository-relative with forward slashes, exactly as git prints
// them.
var PipelineProtectedPaths = []string{
	".github/publication-boundary.yaml",
}

// CheckProtectedPaths reports whether the stage workspace changed a
// PipelineProtectedPaths entry. It looks in two places, because either alone
// can be evaded: the working tree and index (`git status`, covering an edit
// not yet committed and a staged deletion) and the branch's commits since its
// merge-base with the default base (`git diff base...HEAD`, covering an edit
// a stage committed).
//
// It is independent of the per-stage gate registry, so NIGHTGAUGE_DISABLE_GATES
// cannot turn it off. A workspace that is not a git repository has nothing
// to protect and passes; a branch with no resolvable base is checked on the
// working tree alone.
func CheckProtectedPaths(workspace string) GateResult {
	start := time.Now()
	res := GateResult{
		GateName:  ProtectedPathsGateName,
		Timestamp: start.UTC().Format(time.RFC3339),
	}

	hits := map[string]bool{}
	local, err := protectedWorktreeHits(workspace)
	if err != nil {
		res.Passed = true
		res.Kind = KindOK
		res.Reason = "workspace is not a git repository; no protected paths to check"
		res.DurationMs = time.Since(start).Milliseconds()
		return res
	}
	for _, p := range local {
		hits[p] = true
	}
	if committed, ok := ci.ChangedFilesAgainstDefaultBaseResolved(workspace); ok {
		for _, p := range committed {
			if isPipelineProtected(p) {
				hits[p] = true
			}
		}
	}

	res.DurationMs = time.Since(start).Milliseconds()
	if len(hits) == 0 {
		res.Passed = true
		res.Kind = KindOK
		res.Reason = "no pipeline-protected path changed"
		return res
	}
	for _, p := range PipelineProtectedPaths {
		if hits[p] {
			res.Evidence = append(res.Evidence, p)
		}
	}
	res.Passed = false
	res.Kind = KindFail
	res.Reason = fmt.Sprintf(
		"stage modified pipeline-protected path(s) %s: the pipeline may not change the "+
			"publication-boundary allowlist that gates its own output (#1970). Revert the "+
			"change; a human applies any allowlist change in a separate pull request",
		strings.Join(res.Evidence, ", "))
	return res
}

func isPipelineProtected(path string) bool {
	path = strings.TrimPrefix(strings.TrimSpace(path), "./")
	for _, p := range PipelineProtectedPaths {
		if path == p {
			return true
		}
	}
	return false
}

// protectedStateInputs are the files beyond HEAD, the index and the refs that
// `git status` and `ls-files -v` read for the protected paths: the paths
// themselves, and the repository's ignore files that could hide an untracked
// one (each .gitignore from the root down to the path's directory, and
// info/exclude). A global core.excludesFile is not hashed.
func protectedStateInputs() gitstate.Inputs {
	seen := map[string]bool{}
	var files []string
	for _, p := range PipelineProtectedPaths {
		for d := path.Dir(p); ; d = path.Dir(d) {
			ignore := path.Join(d, ".gitignore")
			if !seen[ignore] {
				seen[ignore] = true
				files = append(files, ignore)
			}
			if d == "." || d == "/" {
				break
			}
		}
	}
	files = append(files, PipelineProtectedPaths...)
	return gitstate.Inputs{WorktreeFiles: files, CommonFiles: []string{"info/exclude"}}
}

// protectedWorktreeHits lists the protected paths the working tree or index
// changes: `git status` covers an edit, a staged change and a deletion, and
// `ls-files -v` a skip-worktree or assume-unchanged bit that hides an edit
// from status. The pair is memoized on the repository state and the protected
// files' content (#4192), because the scheduler runs it after every stage. An
// error means status failed: the workspace is not a git repository.
func protectedWorktreeHits(workspace string) ([]string, error) {
	return gitstate.Cached("gates.protected", workspace, protectedStateInputs(),
		func() ([]string, error) {
			args := append([]string{"status", "--porcelain=v1", "--untracked-files=all", "--"},
				PipelineProtectedPaths...)
			status, err := gitOutput(workspace, args...)
			if err != nil {
				return nil, err
			}
			var hits []string
			for _, p := range statusPaths(status) {
				if isPipelineProtected(p) {
					hits = append(hits, p)
				}
			}
			// `ls-files -v` prints any tag other than `H` for a hidden path.
			lsArgs := append([]string{"ls-files", "-v", "--"}, PipelineProtectedPaths...)
			if ls, lsErr := gitOutput(workspace, lsArgs...); lsErr == nil {
				for _, line := range strings.Split(strings.TrimRight(ls, "\n"), "\n") {
					if len(line) > 2 && line[0] != 'H' && isPipelineProtected(line[2:]) {
						hits = append(hits, line[2:])
					}
				}
			}
			return hits, nil
		}, gitstate.CloneSlice[string])
}
