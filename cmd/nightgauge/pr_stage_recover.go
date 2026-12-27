package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/orchestrator/gates"
	"github.com/nightgauge/nightgauge/internal/orchestrator/recovery"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/spf13/cobra"
)

// Outcomes of `pr-stage recover`, the JSON contract the VS Code path reacts to.
const (
	prRecoverRecovered = "recovered"
	prRecoverRewind    = "rewind"
	prRecoverEscalated = "escalated"
	prRecoverUnmatched = "unmatched"
)

const conflictResolutionSignal = "CONFLICT_RESOLUTION_NEEDED"

// prRecoverResultJSON is the wire shape of `pr-stage recover`.
type prRecoverResultJSON struct {
	Outcome          string          `json:"outcome"`
	Action           string          `json:"action,omitempty"`
	Reason           string          `json:"reason"`
	ConflictingFiles []string        `json:"conflicting_files"`
	BacktrackSignal  json.RawMessage `json:"backtrack_signal,omitempty"`
	MaxDevRedispatch int             `json:"max_dev_redispatch"`
}

// prRecoverDefaultTimeoutSec covers one CI wait on the new head plus one merge,
// each sized by config.ResolvePRMergeCIWait (#2980).
func prRecoverDefaultTimeoutSec(workspace string) int {
	return 2 * prMergeDefaultTimeoutSec(workspace)
}

// runPrStageRecover runs the shared registry for a refused pr-merge. try is the
// registry call, a seam for tests. runID names the pipeline run: the
// code-failure rewind is bounded once per check per run (#3198), so a
// code-failure refusal without one escalates rather than rewinding unbounded.
// updates is how many branch updates the stage run has already made: a recovery
// that re-runs the merge draws on the same limit (#4362). repo is the run's
// owner/name, or "" when the caller could not resolve it; a merge re-run by
// recovery refuses to update a PR in another repository (#4367).
func runPrStageRecover(
	ctx context.Context,
	workspace string,
	issue, pr int,
	repo, reason, runID string,
	updates int,
	try func(context.Context, recovery.StageFailure) (recovery.RecoveryResult, bool),
) (prRecoverResultJSON, error) {
	out := prRecoverResultJSON{
		ConflictingFiles: []string{},
		MaxDevRedispatch: recovery.GetConflictMaxDevRedispatch(workspace),
	}
	codeFailure := recovery.IsQueueCodeFailureText(reason)
	if codeFailure && runID == "" {
		out.Outcome = prRecoverEscalated
		out.Reason = "merge-group code failure with no run id; the once-per-check rewind bound cannot hold"
		return out, nil
	}
	// recovery.Default registers the code-failure action unconditionally;
	// only conflict recovery is gated by conflict_recovery.enabled.
	if !codeFailure && !recovery.GetConflictRecoveryEnabled(workspace) {
		out.Outcome = prRecoverUnmatched
		out.Reason = "pipeline.recovery.conflict_recovery.enabled is false"
		return out, nil
	}

	pipelineDir, err := layout.PipelineStateDir(workspace)
	if err != nil {
		return out, fmt.Errorf("resolve pipeline state dir: %w", err)
	}
	if !codeFailure {
		// This refusal is a new conflict. A context left by an earlier one
		// would send feature-dev at stale blobs.
		contextPath := filepath.Join(pipelineDir, fmt.Sprintf("conflict-context-%d.json", issue))
		if err := os.Remove(contextPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return out, fmt.Errorf("clear stale conflict context: %w", err)
		}
	}

	res, matched := try(pmstages.WithBranchUpdateBudget(ctx, updates), recovery.StageFailure{
		RunID:       runID,
		Repo:        repo,
		Stage:       state.StagePRMerge,
		GateKind:    gates.KindNoOp,
		Reason:      reason,
		StageError:  reason,
		PRNumber:    pr,
		IssueNumber: issue,
		Workspace:   workspace,
	})
	if !matched {
		out.Outcome = prRecoverUnmatched
		out.Reason = "no recovery action matched"
		return out, nil
	}
	out.Action = res.Action
	out.Reason = res.Reason
	out.ConflictingFiles = conflictingFiles(res.Evidence)

	switch {
	case res.Recovered:
		out.Outcome = prRecoverRecovered
	case res.FollowUp == recovery.FollowUpStageCanResume:
		signalType := conflictResolutionSignal
		if res.Action == recovery.MergeQueueCodeFailureAction {
			signalType = recovery.MergeQueueCodeFailureSignal
		}
		signal, err := readRewindSignal(filepath.Join(pipelineDir, fmt.Sprintf("feedback-%d.json", issue)), signalType)
		if err != nil {
			out.Outcome = prRecoverEscalated
			out.Reason = fmt.Sprintf("%s; no usable rewind signal: %v", res.Reason, err)
			break
		}
		out.Outcome = prRecoverRewind
		out.BacktrackSignal = signal
	default:
		out.Outcome = prRecoverEscalated
	}
	return out, nil
}

// conflictingFiles extracts the de-duplicated conflicting_file= evidence.
func conflictingFiles(evidence []string) []string {
	files := []string{}
	seen := map[string]bool{}
	for _, e := range evidence {
		if f, ok := strings.CutPrefix(e, "conflicting_file="); ok && !seen[f] {
			seen[f] = true
			files = append(files, f)
		}
	}
	return files
}

// readRewindSignal returns the newest signal of signalType in the feedback file.
func readRewindSignal(path, signalType string) (json.RawMessage, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var file struct {
		Signals []json.RawMessage `json:"signals"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return nil, err
	}
	for i := len(file.Signals) - 1; i >= 0; i-- {
		var head struct {
			SignalType string `json:"signal_type"`
		}
		if json.Unmarshal(file.Signals[i], &head) == nil && head.SignalType == signalType {
			return file.Signals[i], nil
		}
	}
	return nil, fmt.Errorf("%s has no %s signal", filepath.Base(path), signalType)
}

// prStageRecoverCmd runs `nightgauge pr-stage recover`.
func prStageRecoverCmd() *cobra.Command {
	var (
		repo       string
		reason     string
		runID      string
		workdir    string
		outputJSON bool
		timeoutSec int
		updates    int
	)
	cmd := &cobra.Command{
		Use:   "recover <issue-number>",
		Short: "Run merge-queue recovery for a refused pr-merge — the TS-path recovery seam (#2841, #3339)",
		Long: `Run the recovery registry the Go scheduler uses against a merge-queue conflict
or merge-group code-failure refusal, so the VS Code path shares its actions
instead of porting them. Pass --run-id: a code failure rewinds to feature-dev
once per failed check per run, and escalates without a run id.
Outcome is recovered, rewind (with backtrack_signal), escalated or unmatched.
Exit 0 means a result was produced; the caller reads outcome, not the exit code.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			if updates < 0 {
				return fmt.Errorf("--branch-updates-used must not be negative (got %d)", updates)
			}
			repo = strings.TrimSpace(repo)
			if repo != "" && !ownerRepoPattern.MatchString(repo) {
				return fmt.Errorf("malformed --repo %q: expected owner/name", repo)
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			cfg := authenticatePrStageGh(workspace)
			if !cmd.Flags().Changed("timeout") {
				timeoutSec = prRecoverDefaultTimeoutSec(workspace)
			}
			ctx, cancel := prStageContext(cmd, timeoutSec)
			defer cancel()

			registry := recovery.Default(workspace, newPrStageMergeRunner(cfg), nil)
			try := func(ctx context.Context, f recovery.StageFailure) (recovery.RecoveryResult, bool) {
				return registry.TryRecover(ctx, f, 0)
			}
			out, err := runPrStageRecover(ctx, workspace, issue, readPrNumber(workspace, issue), repo, reason, runID, updates, try)
			if err != nil {
				return err
			}
			if !outputJSON {
				fmt.Fprintf(cmd.OutOrStdout(), "%s: %s\n", out.Outcome, out.Reason)
				return nil
			}
			data, err := json.Marshal(out)
			if err != nil {
				return fmt.Errorf("marshal pr-stage recover: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "The run's repository as owner/name (a BEHIND PR in another repository is not updated)")
	cmd.Flags().StringVar(&reason, "reason", "", "The refusal reason pr-merge reported")
	cmd.Flags().StringVar(&runID, "run-id", "", "The pipeline run id; bounds the code-failure rewind once per check per run")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Emit JSON instead of human output")
	cmd.Flags().IntVar(&timeoutSec, "timeout", 0, "Overall timeout in seconds (default: derived from the pr-merge budget)")
	cmd.Flags().IntVar(&updates, "branch-updates-used", 0,
		"Branch updates this stage run has already made (branch_updates of the refused merge result)")
	_ = cmd.MarkFlagRequired("reason")
	return cmd
}

// readPrNumber reads pr-{N}.json; 0 when it cannot be read.
func readPrNumber(workspace string, issue int) int {
	dir, err := layout.PipelineStateDir(workspace)
	if err != nil {
		return 0
	}
	data, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("pr-%d.json", issue)))
	if err != nil {
		return 0
	}
	var pr struct {
		PRNumber int `json:"pr_number"`
	}
	if json.Unmarshal(data, &pr) != nil {
		return 0
	}
	return pr.PRNumber
}
