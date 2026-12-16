package state

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/runstate"
)

// IssueHolder names another live process that is running an issue (#3937).
type IssueHolder struct {
	PID int
	// Daemon is true when PID holds the workspace's serve lease.
	Daemon bool
	// Source is the evidence that named the holder: "current-run" or "run-state".
	Source string
}

// LiveIssueHolder reports whether a live process other than this one is
// running issue in any checkout of repoRoot's clone. Only LIVE evidence
// counts: an in-flight current-run.json sidecar whose writer PID is alive, or
// a `running` run-state.json whose last attempt's PID is alive. A paused run
// or a snapshot's timestamp does not, so `run <N>` can still resume a paused
// issue; that is why ActiveIssuesForRoot is not reused here.
//
// An error means the scan could not look, never that nothing holds the issue.
func LiveIssueHolder(repoRoot string, issue int) (IssueHolder, bool, error) {
	return liveIssueHolder(repoRoot, issue, os.Getpid())
}

func liveIssueHolder(repoRoot string, issue, self int) (IssueHolder, bool, error) {
	if issue <= 0 {
		return IssueHolder{}, false, nil
	}
	roots, err := issueHolderCheckoutRoots(repoRoot)
	if err != nil {
		return IssueHolder{}, false, err
	}
	found := func(pid int, source string) (IssueHolder, bool, error) {
		h := IssueHolder{PID: pid, Source: source}
		if lease, held := runstate.InspectServeLease(repoRoot); held && lease.Known && lease.PID == pid {
			h.Daemon = true
		}
		return h, true, nil
	}
	// A sidecar that cannot be read in one checkout must not hide a live
	// holder in another: keep scanning, and report the warning only when
	// nothing was found.
	var firstWarning string
	for _, root := range roots {
		if p, err := layout.CheckoutPath(root, layout.CheckoutCurrentRun); err == nil {
			n, pid, warning := sidecarInFlightIssue(p)
			if n == issue && pid != self {
				return found(pid, "current-run")
			}
			if warning != "" && firstWarning == "" {
				firstWarning = warning
			}
		}
		if dir, err := layout.CheckoutDir(root); err == nil {
			if busy, info := runstate.DetectConcurrent(dir); busy && info != nil &&
				info.IssueNumber == issue && info.HolderPID != self {
				return found(info.HolderPID, "run-state")
			}
		}
	}
	if firstWarning != "" {
		return IssueHolder{}, false, fmt.Errorf("live issue holder: %s", firstWarning)
	}
	return IssueHolder{}, false, nil
}

// issueHolderCheckoutRoots lists every checkout root of repoRoot's clone,
// falling back to repoRoot alone when the clone has no per-clone state root.
func issueHolderCheckoutRoots(repoRoot string) ([]string, error) {
	if !filepath.IsAbs(repoRoot) {
		return nil, fmt.Errorf("live issue holder: repo root %q is not absolute", repoRoot)
	}
	dir, err := PipelineStateDir(repoRoot)
	if err != nil {
		return nil, fmt.Errorf("live issue holder: %w", err)
	}
	clone, ok := layout.CloneRootOf(dir)
	if !ok {
		return []string{repoRoot}, nil
	}
	roots, err := checkoutRoots(filepath.Dir(clone))
	if err != nil {
		return nil, fmt.Errorf("live issue holder: %w", err)
	}
	return roots, nil
}

// Describe renders the holder for a refusal message.
func (h IssueHolder) Describe() string {
	if h.Daemon {
		return fmt.Sprintf("the nightgauge daemon (pid %d)", h.PID)
	}
	return fmt.Sprintf("another process (pid %d)", h.PID)
}
