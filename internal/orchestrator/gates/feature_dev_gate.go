package gates

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

// FeatureDevGate verifies the post-conditions of feature-dev:
//
//  0. pipeline/dev-{N}.json EXISTS AND CARRIES ITS REQUIRED OBJECTS (#1076,
//     #1482). If it does not exist, records nothing, or is missing
//     `build_verification`, but git proves the workspace changed, it is
//     derived from git before any check below reads it. The handoff stopped
//     being a step the model had to remember; checks 1-6 now judge a document
//     that is guaranteed to describe the tree.
//  1. pipeline/dev-{N}.json exists and parses
//  2. files_changed records at least one created or modified file (a dev
//     stage that records zero file changes is a skill-no-op)
//  3. build_verification is RECORDED (#55): the dev completion contract
//     requires the skill to have run its verification step (`nightgauge
//     build run` — provider-neutral). A missing object means the skill
//     skipped verification entirely; status=="skipped" with the object
//     present is legitimate (repo with no build system, fast-track
//     docs-only change). Since #1482 this check is reached only when check 0
//     could not derive the object — i.e. when git also finds no work — so it
//     now convicts a stage that verified nothing AND produced nothing,
//     rather than one that did the work and filed the receipt wrong.
//  4. build_verification did not record status=="failed"
//  5. tests_status, when recorded, has no failing tests (#55)
//  6. GROUND TRUTH (#202): git agrees that the stage workspace actually
//     changed. Checks 1–5 all read the skill's report of itself, which #202
//     showed is not the same question — a stage can report its work
//     truthfully and still have done it where no later stage can see it.
//
// Check 6 fails open on every uncertainty (not a repo, no base ref resolves).
// A gate that runs after the money is spent must never accuse on an answer it
// could not compute.
//
// Checks 3 and 5 replaced the Claude-only `hooks: Stop:` completion gate
// that re-ran vitest+build in a Claude subagent — that hook silently never
// fired on any other adapter (spike #33 finding D2) and hardcoded this
// repo's npm workspace layout. The gate consumes the evidence the skill
// recorded on ANY adapter; feature-validate re-runs the suite for real
// (re-running here would double the cost).
//
// Check 0's derivation NEVER invents a verdict about quality: a derived
// document records `build_verification.status = "unverified"` and
// `handoff_source = "derived"`, and feature-validate re-runs the suite for
// real as it always did. It converts a terminal failure over work sitting on
// disk into a degraded-but-continuing run, and says so in the record.
type FeatureDevGate struct{}

// handoffSourceOrAuthored defaults an unset provenance to "authored".
//
// ensureDevHandoff leaves Source empty only when it declined to derive, and a
// gate that reaches its pass path after a decline is one whose handoff the
// stage wrote itself.
func handoffSourceOrAuthored(source string) string {
	if source == "" {
		return HandoffSourceAuthored
	}
	return source
}

// devContextStaleSlack absorbs filesystem mtime granularity, so a handoff
// written in the stage's first second is never read as older than the stage.
const devContextStaleSlack = time.Second

// devContextStale reports whether the dev context at path predates the stage
// that started at start (#2637). A missing or unstattable file is not stale —
// the existing no-op and unreadable paths own it. Stale requires the mtime to
// predate start-slack AND, when created_at parses as RFC3339, created_at to
// predate start too: a file this attempt rewrote has a fresh mtime even when
// the model copied a placeholder created_at, and must still be judged. With
// no parseable created_at, mtime alone decides.
func devContextStale(path string, start time.Time) ([]string, bool) {
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		return nil, false
	}
	mtime := info.ModTime()
	if !mtime.Before(start.Add(-devContextStaleSlack)) {
		return nil, false
	}
	createdAt := "absent"
	if data, err := os.ReadFile(path); err == nil {
		var doc struct {
			CreatedAt string `json:"created_at"`
		}
		if json.Unmarshal(data, &doc) == nil && doc.CreatedAt != "" {
			createdAt = doc.CreatedAt
			if t, err := time.Parse(time.RFC3339, doc.CreatedAt); err == nil && !t.Before(start) {
				return nil, false
			}
		}
	}
	return []string{
		fmt.Sprintf("file: %s", path),
		fmt.Sprintf("created_at: %s", createdAt),
		fmt.Sprintf("mtime: %s", mtime.UTC().Format(time.RFC3339)),
		fmt.Sprintf("stage started: %s", start.UTC().Format(time.RFC3339)),
	}, true
}

// Name implements StageGate.
func (FeatureDevGate) Name() string { return "feature-dev" }

// Verify implements StageGate.
func (FeatureDevGate) Verify(ctx context.Context, issueNumber int, workspace string) GateResult {
	return timedFull("feature-dev", func() (bool, string, []string, Kind, string, []string, int) {
		ctxPath := contextFilePath(workspace, "dev", issueNumber)

		// #2637: judge only a handoff THIS attempt wrote. A retry whose
		// feature-dev wrote nothing inherits the prior attempt's dev-N.json,
		// and judging its tests_status convicted the retry on evidence it
		// never produced (flutter#592). Checked before ensureDevHandoff and
		// every content check, so a stale file is never read for a verdict.
		if start, ok := StageStart(ctx); ok {
			if evidence, stale := devContextStale(ctxPath, start); stale {
				return false, "[dev-context-stale] dev context is from a prior attempt — not judged on its contents",
					evidence, KindFail, TerminalKindDevContextStale, nil, 0
			}
		}

		// #3533: ask whether THIS attempt changed anything. Every check below
		// asks only whether some work is present, so a leftover diff from an
		// earlier attempt passed a stage that exited after 31 s having done
		// nothing (#3510). Checked before ensureDevHandoff, which would derive
		// a passing handoff from that leftover diff.
		if evidence, unchanged := devWorktreeUnchanged(ctx, workspace, issueNumber); unchanged {
			return false, fmt.Sprintf("[dev-worktree-unchanged] feature-dev ended with the stage workspace byte-identical to its start while the plan lists %s", evidence[len(evidence)-1]),
				evidence[:len(evidence)-1], KindFail, TerminalKindDevWorktreeUnchanged, nil, 0
		}

		// #1076: guarantee the handoff EXISTS before judging what it says.
		// A stage that did the work and stopped advancing phases before
		// phase 14 leaves a complete implementation on disk and no receipt
		// for it; git can write that receipt, and the same probe that used
		// to only convict the absence now repairs it. Declines to derive
		// when git finds nothing, leaving the no-op paths below untouched.
		handoff := ensureDevHandoff(workspace, issueNumber, ctxPath, time.Now())
		if handoff.Verdict != nil {
			v := handoff.Verdict
			return false, v.Reason, v.Evidence, v.Kind, v.TerminalKind, v.Files, v.FileCount
		}

		data, err := os.ReadFile(ctxPath)
		if err != nil {
			if os.IsNotExist(err) {
				// #223 asked git BEFORE calling this a no-op, because a stage
				// that did the work and died before writing its handoff looks
				// identical here to a stage that did nothing. #1076 moved that
				// question into ensureDevHandoff above, which now WRITES the
				// answer rather than only reporting it — so reaching this line
				// means git already declined: there is no work to preserve and
				// this really is a no-op.
				return false, "dev context file missing", []string{
					fmt.Sprintf("expected %s", ctxPath),
				}, KindNoOp, "", nil, 0
			}
			return false, "failed to read dev context file", []string{err.Error()}, KindFail, TerminalKindStageContextUnreadable, nil, 0
		}

		// #1176 / #1182: apply the deliverable-schema policy BEFORE decoding.
		// The gate's only verb used to be `reject`, so a bookkeeping defect in
		// the receipt was punished exactly as hard as a substantive one — #1176
		// discarded a complete, lint-clean implementation because `files_changed`
		// was a flat array while `files_created`/`files_modified` carried every
		// value the schema wanted. The policy repairs that deterministically,
		// records the repair in the deliverable, and still fails the stage when a
		// value is genuinely absent. It is the SAME policy the TypeScript
		// context-file validator applies, so one defect can no longer be a
		// warning in one stage and a run-ender in the next.
		// #1076: the policy already ran, inside ensureDevHandoff — it has to,
		// because a repairable `files_changed` shape carries a real file list
		// that the zero-changes question would otherwise read as empty. Its
		// outcome is carried here rather than recomputed: the policy is
		// idempotent, so re-applying it would report Changed=false and drop
		// #1176's repair notes out of the run record.
		policy, policyErr := handoff.Policy, handoff.PolicyErr
		if policyErr == nil && !policy.OK() {
			evidence := append([]string{fmt.Sprintf("file: %s", ctxPath)}, policy.Summary()...)
			return false, "dev context does not match the expected schema and no total repair exists",
				evidence, KindFail, TerminalKindValidationError, nil, 0
		}
		if policyErr == nil && policy.Changed {
			// Re-read: the policy wrote the normalized document back.
			if repaired, err := os.ReadFile(ctxPath); err == nil {
				data = repaired
			}
		}

		var devCtx struct {
			FilesChanged struct {
				Created  []string `json:"created"`
				Modified []string `json:"modified"`
				Deleted  []string `json:"deleted"`
			} `json:"files_changed"`
			BuildVerification *struct {
				Ran    bool   `json:"ran"`
				Status string `json:"status"`
			} `json:"build_verification"`
			TestsStatus *struct {
				Failed *int `json:"failed"`
			} `json:"tests_status"`
		}
		if err := json.Unmarshal(data, &devCtx); err != nil {
			reason, ev := describeDecodeFailure("dev context", err)
			return false, reason, ev, KindFail, TerminalKindValidationError, nil, 0
		}

		fileTouches := len(devCtx.FilesChanged.Created) +
			len(devCtx.FilesChanged.Modified) +
			len(devCtx.FilesChanged.Deleted)
		if fileTouches == 0 {
			// Same as the missing-context path above: ensureDevHandoff already
			// asked git and declined, so the tree really is empty. #221's
			// feature-dev wrote 206 insertions across 7 files plus a new
			// package, ended its turn on `echo waiting-for-notification`
			// without writing its handoff, and this check reported "zero file
			// changes" to an operator staring at a worktree full of them —
			// that case no longer reaches here at all; it is repaired above.
			//
			// The dev skill said success but recorded zero file changes — no-op.
			return false, "dev context records zero file changes", []string{
				fmt.Sprintf("file: %s", ctxPath),
			}, KindNoOp, "", nil, 0
		}

		if devCtx.BuildVerification == nil {
			// The skill skipped its verification step entirely — the exact
			// gap the Claude-only Stop hook used to cover on one adapter (#55).
			//
			// #1482: ensureDevHandoff already offered to derive this object
			// from git and declined, so reaching this line means the stage
			// workspace is clean too. The convicted case is now "verified
			// nothing and produced nothing", not "did the work and wrote the
			// receipt in the wrong shape" — that one is a derived pass above.
			return false, "dev context lacks build_verification — the dev completion contract requires the verification step (nightgauge build run)", []string{
				fmt.Sprintf("file: %s", ctxPath),
			}, KindFail, TerminalKindDevBuildVerificationMissing, nil, 0
		}

		if devCtx.BuildVerification.Ran &&
			devCtx.BuildVerification.Status == "failed" {
			// Build failure is a real fault, not a no-op — work happened, it broke.
			return false, "dev context records build_verification.status=failed", []string{
				fmt.Sprintf("file: %s", ctxPath),
			}, KindFail, TerminalKindDevBuildVerificationFailed, nil, 0
		}

		if devCtx.TestsStatus != nil && devCtx.TestsStatus.Failed != nil &&
			*devCtx.TestsStatus.Failed > 0 {
			return false, "dev context records failing tests", []string{
				fmt.Sprintf("file: %s", ctxPath),
				fmt.Sprintf("tests_status.failed=%d", *devCtx.TestsStatus.Failed),
			}, KindFail, TerminalKindDevTestsFailed, nil, 0
		}

		// Ground truth (#202). Every check above reads the skill's own report
		// of itself. A stage can describe its work perfectly honestly and
		// still have performed it somewhere no later stage will look, so the
		// last word belongs to git.
		//
		// #202: feature-dev spent 31 minutes on #173, wrote a dev context
		// truthfully listing five changed files, and passed this gate. The
		// files were in an agent-isolation worktree
		// (`.claude/worktrees/agent-<id>`); `.worktrees/issue-173` — the only
		// tree the pipeline reads — was clean, its branch tip an ancestor of
		// main. feature-validate then spent another $0.87 to discover that,
		// and reported it as its own `validation_failed`. Total $5.33 for zero
		// output, attributed to the wrong stage.
		declared := append(append(append([]string{}, devCtx.FilesChanged.Created...), devCtx.FilesChanged.Modified...), devCtx.FilesChanged.Deleted...)
		work := inspectDevWork(workspace, declared)
		if work.Determined && !work.HasWork {
			evidence := []string{
				fmt.Sprintf("workspace: %s", workspace),
				fmt.Sprintf("dev context claims created=%d modified=%d deleted=%d",
					len(devCtx.FilesChanged.Created),
					len(devCtx.FilesChanged.Modified),
					len(devCtx.FilesChanged.Deleted)),
				"git: working tree clean and no commits on the branch its base lacks",
			}
			for _, s := range work.Stranded {
				evidence = append(evidence, "work stranded in sibling worktree: "+s)
			}
			// The `[dev-produced-no-changes]` marker mirrors the
			// `[no-changes-produced]` / `[adapter-auth-failed]` pattern: the
			// scheduler wraps this reason into a "premature turn end:" error
			// string, so without a stable marker the text-based classifiers
			// (Go ClassifyTerminalKind, the SDK health classifier) would bucket
			// it as premature_turn_end while the gate path reports
			// dev_produced_no_changes. Two classifiers disagreeing about one
			// failure is how a kind becomes untrustworthy in the dashboards.
			return false, "[dev-produced-no-changes] dev reported file changes but produced none in the stage workspace — the working tree is clean and the branch is level with its base", evidence, KindNoOp, TerminalKindDevProducedNoChanges, nil, 0
		}

		passEvidence := []string{
			fmt.Sprintf("created=%d modified=%d deleted=%d build=%s",
				len(devCtx.FilesChanged.Created),
				len(devCtx.FilesChanged.Modified),
				len(devCtx.FilesChanged.Deleted),
				devCtx.BuildVerification.Status),
		}
		// A repair that passes silently is a repair nobody fixes. The notes ride
		// the GateResult into the run record, so a skill emitting a stale shape
		// stays visible even when the gate lets the work through (#1176).
		passEvidence = append(passEvidence, policy.Summary()...)
		// #1076: provenance rides into the run record on every passing run,
		// not only the repaired ones. "This deliverable came from git, not
		// from the stage" is the single most important thing a reader of a
		// derived pass needs to know, and a field that only appears in the
		// degraded case is a field nobody builds a query on.
		passEvidence = append(passEvidence, fmt.Sprintf("handoff_source=%s", handoffSourceOrAuthored(handoff.Source)))
		passEvidence = append(passEvidence, handoff.Notes...)
		if work.Mode == "bookkeeping" {
			passEvidence = append(passEvidence, fmt.Sprintf("deliverable=bookkeeping declared=%d confirmed=%d", work.DeclaredCount, work.ConfirmedCount))
		}
		return true, "dev context records file changes, a recorded build verification, and no failing tests", passEvidence, KindOK, "", handoff.Files, handoff.FileCount
	})
}

// devWorktreeUnchanged reports whether the stage workspace is byte-identical
// to its fingerprint at dispatch while planning-{N}.json lists at least one
// file to create or modify and a diff from an earlier attempt is present
// (#3533). It fails open: no start fingerprint, an unfingerprintable tree, no
// work present, or an absent, unreadable or empty plan all report false. With
// no work present the gate's no-op paths (#202, #3163) own the verdict, and
// pre-empting them would skip the partial-re-run relap (#1051). On true, the last evidence element is the "N file(s) to create or
// modify" phrase the reason quotes.
func devWorktreeUnchanged(ctx context.Context, workspace string, issueNumber int) ([]string, bool) {
	start, ok := StageStartFingerprint(ctx)
	if !ok {
		return nil, false
	}
	end, err := WorkTreeFingerprint(workspace)
	if err != nil || end != start {
		return nil, false
	}
	if work := inspectDevWork(workspace, nil); !work.Determined || !work.HasWork {
		return nil, false
	}
	data, err := os.ReadFile(contextFilePath(workspace, "planning", issueNumber))
	if err != nil {
		return nil, false
	}
	var plan struct {
		FilesToCreate []string `json:"files_to_create"`
		FilesToModify []string `json:"files_to_modify"`
	}
	if json.Unmarshal(data, &plan) != nil {
		return nil, false
	}
	planned := append(append([]string{}, plan.FilesToCreate...), plan.FilesToModify...)
	if len(planned) == 0 {
		return nil, false
	}
	sample := planned
	if len(sample) > 5 {
		sample = sample[:5]
	}
	return []string{
		fmt.Sprintf("workspace: %s", workspace),
		fmt.Sprintf("start tree: %s", start),
		fmt.Sprintf("end tree: %s", end),
		fmt.Sprintf("planned files: %d (%s)", len(planned), strings.Join(sample, ", ")),
		fmt.Sprintf("%d file(s) to create or modify", len(planned)),
	}, true
}
