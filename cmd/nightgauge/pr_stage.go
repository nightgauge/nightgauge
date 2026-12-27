package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	"github.com/nightgauge/nightgauge/internal/config"
	gitpkg "github.com/nightgauge/nightgauge/internal/git"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
	"github.com/nightgauge/nightgauge/internal/queuewait"
	"github.com/nightgauge/nightgauge/pkg/types"
	"github.com/spf13/cobra"
)

// prStageCmd exposes the deterministic-first pr-create / pr-merge runners as a
// standalone CLI seam (Issue #300).
//
// Motivation: the VSCode dogfood path executes the legacy TypeScript
// HeadlessOrchestrator.runPipeline (one instance per ConcurrentPipelineManager
// slot, inside each issue's worktree), NOT the Go scheduler's stage loop. The
// scheduler's deterministic-first hooks (tryDeterministicPRCreate /
// tryDeterministicPRMerge) therefore never fire on that path, so every dogfood
// run paid for an LLM pr-create + pr-merge session. Rather than reimplement the
// decision matrix, rich-body rendering, and bounded CI-wait a SECOND time in
// TypeScript (which would immediately drift from the Go source of truth), this
// verb lets the TS orchestrator invoke the EXACT runners the scheduler uses and
// react to a small, stable JSON contract.
//
// Contract (stdout, one line of JSON on a produced result):
//
//	{ "stage": "pr-create"|"pr-merge", "path": "created"|"merged"|"punt"|"refused"|"blocked",
//	  "pr_number": N, "pr_url": "...", "pr_state": "...", "reason": "...",
//	  "rate_limited": bool, "duration_ms": N, "terminal_detail": "..." }
//
// Exit codes:
//
//	0 — a result was produced (created / merged / punt / refused /
//	    rate-limited). The caller reads `path` + `rate_limited` from the JSON,
//	    never the exit code, to decide skip-LLM vs LLM-fallthrough vs defer.
//	    `refused` (pr-merge only, issue 1675) fails the stage: never fall
//	    through to the LLM skill. `blocked` (pr-create only, #3419) does the
//	    same: a recorded security_scan stop still holds after the rescan, and
//	    terminal_detail carries the finding count or the scan error.
//	1 — CLI/setup error (bad args, unresolved repo, client build failure). The
//	    caller falls through to the LLM path — the safe default.
func prStageCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "pr-stage",
		Short: "Run a deterministic-first PR stage (create|merge) — the TS-path seam (#300)",
		Long: `Invoke the deterministic pr-create / pr-merge runners the Go scheduler uses,
from outside the scheduler. The legacy TypeScript HeadlessOrchestrator (the
VSCode dogfood path) shells out to these verbs to run pr-create/pr-merge
deterministic-FIRST — skipping the LLM skill when context is rich enough (create)
or the PR is cleanly mergeable, waiting out in-flight CI (merge) — mirroring the
scheduler contract instead of maintaining a second, divergent implementation.`,
	}
	cmd.AddCommand(prStageCreateCmd())
	cmd.AddCommand(prStageNoDiffStopCmd())
	cmd.AddCommand(prStageMergeCmd())
	cmd.AddCommand(prStageBudgetCmd())
	cmd.AddCommand(prStageQueueWaitCmd())
	cmd.AddCommand(prStageTitleCmd())
	cmd.AddCommand(prStageRecoverCmd())
	cmd.AddCommand(prStageReviewRoundCmd())
	cmd.AddCommand(prStageReviewGateCmd())
	cmd.AddCommand(prStageResumePointCmd())
	cmd.AddCommand(prStageRefreshBaseCmd())
	cmd.AddCommand(prStageRecheckBlockerCmd())
	return cmd
}

// prStageResultJSON is the exact wire shape parsed by the TypeScript shim
// (HeadlessOrchestrator.runDeterministicPrStage). Keep the field names stable —
// they are an external contract.
type prStageResultJSON struct {
	Stage       string `json:"stage"`
	Path        string `json:"path"`
	PRNumber    int    `json:"pr_number,omitempty"`
	PRURL       string `json:"pr_url,omitempty"`
	PRState     string `json:"pr_state,omitempty"`
	Reason      string `json:"reason"`
	RateLimited bool   `json:"rate_limited"`
	DurationMs  int64  `json:"duration_ms"`
	// BranchUpdates (pr-merge) is how many times this stage run has merged the
	// base into the PR, --branch-updates-used included (#4362). The caller
	// passes it back on the stage run's next merge call.
	BranchUpdates int `json:"branch_updates,omitempty"`
	// Phases are the transitions the deterministic runner reported, in order
	// (#1397). The scheduler path writes these straight to the run's
	// RuntimeState and to the live view; this path runs in a SEPARATE PROCESS
	// with neither, so it returns them for the caller to replay. Omitted when
	// empty so a punt before the first phase does not emit `"phases": null`.
	Phases []orchestrator.PhaseTransition `json:"phases,omitempty"`

	// Commit-owner outcome (#1179), additive — the TS shim ignores unknown
	// fields. pr-create is the pipeline's commit owner, so its verdict must be
	// observable from the path the extension actually drives.
	CommitMade   bool   `json:"commit_made,omitempty"`
	CommitSHA    string `json:"commit_sha,omitempty"`
	CommitReason string `json:"commit_reason,omitempty"`

	// No-diff settlement (#3012), additive. Settled and IssueClosed are set
	// only on a no-diff-against-base punt: the verb has already commented the
	// criteria and closed the issue when every one is met, so the caller ends
	// the run with TerminalDetail instead of running the LLM pr-create skill.
	// TerminalDetail is also set on a `blocked` result (#3419), carrying the
	// security rescan's detail.
	Settled        bool   `json:"settled,omitempty"`
	IssueClosed    bool   `json:"issue_closed,omitempty"`
	TerminalDetail string `json:"terminal_detail,omitempty"`
}

// prStageNoDiffSettler settles a no-diff punt and returns the terminal detail.
type prStageNoDiffSettler func(ctx context.Context, issueNumber int, res pmstages.PRCreateResult) (string, bool)

// applyPrStageNoDiffSettlement settles a no-diff-against-base punt in place
// (#3012). Path and Reason stay punt/no-diff-against-base; every other result
// is left untouched.
func applyPrStageNoDiffSettlement(ctx context.Context, out *prStageResultJSON, issueNumber int,
	res pmstages.PRCreateResult, settle prStageNoDiffSettler) {
	if out.Path != string(pmstages.CreatePathPunt) || out.Reason != pmstages.ReasonNoDiffAgainstBase {
		return
	}
	detail, closed := settle(ctx, issueNumber, res)
	out.Settled = true
	out.IssueClosed = closed
	out.TerminalDetail = detail
}

// newPrStageNoDiffSettler resolves the issue's node id and runs the shared
// orchestrator.SettleNoDiff with a reader of the issue body. A failed lookup
// settles with no node id, which records nothing and parks the issue.
func newPrStageNoDiffSettler(client *gh.Client, repo string) prStageNoDiffSettler {
	return func(ctx context.Context, issueNumber int, res pmstages.PRCreateResult) (string, bool) {
		svc := gh.NewIssueService(client)
		nodeID := ""
		owner, name := splitRepo("", repo)
		if issue, err := svc.GetIssueWithRelations(ctx, owner, name, issueNumber, gh.NoRelations); err != nil {
			fmt.Fprintf(os.Stderr, "pr-stage create: no-diff settle could not read #%d: %v\n", issueNumber, err)
		} else if issue != nil {
			nodeID = issue.NodeID
		}
		// The settle reads the body afresh, only when every criterion is
		// met, to check its Delivery order (#3510).
		return orchestrator.SettleNoDiff(ctx, svc, svc, nodeID,
			orchestrator.IssueBodyReader(svc, owner, name, issueNumber), issueNumber, res)
	}
}

// resolvePrStageWorkspace resolves the workdir the runner reads context from and
// runs `gh` in. Defaults to the process cwd. The deterministic runners project
// issue/dev/validate context from `*-{N}.json` in <workdir>'s pipeline state directory;
// on worktree-isolated dogfood runs those files live ONLY in the worktree (they
// are gitignored per-worktree local state, #288), so the caller MUST pass the
// worktree path via --workdir.
func resolvePrStageWorkspace(workdir string) (string, error) {
	if workdir != "" {
		return workdir, nil
	}
	wd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("resolve workspace: %w", err)
	}
	return wd, nil
}

// authenticatePrStageGh exports the pipeline's configured GitHub token as
// GH_TOKEN/GITHUB_TOKEN so the runners' deterministic `gh`/git subprocesses and
// the in-process client authenticate as the pipeline identity — not the ambient
// active `gh` account (mirrors gate.go's rationale, #3890). Best-effort.
func authenticatePrStageGh(workspace string) *config.Config {
	cfg, err := config.Load(workspace)
	if err != nil || cfg == nil {
		return nil
	}
	exportConfiguredGitHubToken(cfg, cfg.Owner)
	return cfg
}

func emitPrStageResult(result prStageResultJSON, outputJSON bool) error {
	if outputJSON {
		data, err := json.Marshal(result)
		if err != nil {
			return fmt.Errorf("marshal pr-stage result: %w", err)
		}
		fmt.Println(string(data))
		return nil
	}
	fmt.Printf("%s: %s", result.Stage, result.Path)
	if result.PRNumber > 0 {
		fmt.Printf(" (PR #%d)", result.PRNumber)
	}
	if result.Reason != "" {
		fmt.Printf(" — %s", result.Reason)
	}
	if result.RateLimited {
		fmt.Print(" [rate-limited: defer]")
	}
	fmt.Printf(" (%dms)\n", result.DurationMs)
	return nil
}

// prStageCreateCmd runs `nightgauge pr-stage create <issue>`.
func prStageCreateCmd() *cobra.Command {
	var (
		repo       string
		workdir    string
		outputJSON bool
		timeoutSec int
	)
	cmd := &cobra.Command{
		Use:          "create <issue-number>",
		Short:        "Deterministic-first pr-create (renders a rich PR from context, or punts)",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issueNumber, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			if repo == "" {
				return fmt.Errorf("--repo owner/name is required for pr-stage create")
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			cfg := authenticatePrStageGh(workspace)

			// Build the client scoped to the run's workspace config (not the
			// process cwd) so worktree-mode invocations resolve the pipeline
			// identity for the target repo. Falls back to the env token when no
			// config is present. A typed-nil *config.Config must NOT be boxed into
			// the interface (it would read as non-nil and nil-deref), so pass a
			// nil resolver explicitly in that case.
			var resolver gh.TokenResolver
			owner := ""
			if cfg != nil {
				resolver = cfg
				owner = cfg.Owner
			}
			client, clientErr := gh.NewClientFromConfig(resolver, owner, "")
			if clientErr != nil {
				return fmt.Errorf("build GitHub client: %w", clientErr)
			}

			ctx, cancel := prStageContext(cmd, timeoutSec)
			defer cancel()

			// #1397: the runners report phases through a reporter on the
			// context. The scheduler attaches one backed by RuntimeState and
			// the live IPC events; out of process there is neither, so record
			// the transitions, stream them to stderr as they happen, and hand
			// the full array back in the result. The array alone would leave a
			// caller at 0/14 until the process exits.
			phases := newPrStagePhaseRecorder(cmd, outputJSON)
			runner := orchestrator.NewDefaultPRCreateRunner(client)
			res, runErr := runner.Run(pmstages.WithPhaseReporter(ctx, phases), issueNumber, repo, workspace)

			out := prStageResultJSON{
				Stage:      "pr-create",
				Path:       string(res.Path),
				PRNumber:   res.PRNumber,
				PRURL:      res.PRURL,
				Reason:     res.Reason,
				DurationMs: res.DurationMs,

				CommitMade:   res.CommitPerformed,
				CommitSHA:    res.CommitSHA,
				CommitReason: res.CommitReason,

				Phases: phases.Transitions(),
			}
			if runErr != nil {
				// Mirror the scheduler: an unexpected runner error is a punt to
				// the LLM path, never a rate-limit defer.
				out.Path = string(pmstages.CreatePathPunt)
				out.Reason = fmt.Sprintf("%s: %v", pmstages.ReasonUnexpected, runErr)
			} else if out.Path == string(pmstages.CreatePathBlocked) {
				// The rescan's finding count or error (#3419), counts only.
				out.TerminalDetail = res.Detail
			} else if out.Path == string(pmstages.CreatePathPunt) {
				out.RateLimited = orchestrator.ReasonIndicatesRateLimit(res.Reason)
				applyPrStageNoDiffSettlement(ctx, &out, issueNumber, res, newPrStageNoDiffSettler(client, repo))
			}
			return emitPrStageResult(out, outputJSON)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "Target repository as owner/name (required)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Emit JSON instead of human output")
	cmd.Flags().IntVar(&timeoutSec, "timeout", 120, "Overall timeout in seconds (0 = no CLI timeout)")
	return cmd
}

// prStageMergeCmd runs `nightgauge pr-stage merge <issue>`.
func prStageMergeCmd() *cobra.Command {
	var (
		repo       string
		workdir    string
		outputJSON bool
		timeoutSec int
		updates    int
	)
	cmd := &cobra.Command{
		Use:   "merge <issue-number>",
		Short: "Deterministic-first pr-merge (waits out in-flight CI, then merges, or punts)",
		Long: fmt.Sprintf(`Read pr-{N}.json from --workdir, evaluate the merge decision matrix, and — when
the ONLY blocker is in-flight CI — poll the bounded CI-wait budget before merging
rather than punting to the LLM. A PR that is only behind its base is updated by
merging the base into it, at most %d times per stage run, then waited on again;
when the base's merge queue already accepts it, it is enqueued without an update.
A structural blocker (conflict, failed check, blocking review) punts. A GitHub
rate limit reports rate_limited=true so the caller DEFERS instead of running the
LLM into an exhausted bucket (#3976).`, gh.MaxBranchUpdates),
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issueNumber, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			if updates < 0 {
				return fmt.Errorf("--branch-updates-used must not be negative (got %d)", updates)
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			cfg := authenticatePrStageGh(workspace)

			if !cmd.Flags().Changed("timeout") {
				timeoutSec = prMergeDefaultTimeoutSec(workspace)
			}
			ctx, cancel := prStageContext(cmd, timeoutSec)
			defer cancel()

			// #1397 — see the pr-create verb above.
			phases := newPrStagePhaseRecorder(cmd, outputJSON)
			runner := newPrStageMergeRunner(cfg)
			ctx = pmstages.WithBranchUpdateBudget(ctx, updates)
			res, runErr := runner.Run(pmstages.WithPhaseReporter(ctx, phases), issueNumber, repo, workspace)

			out := prStageResultJSON{
				Stage:      "pr-merge",
				Path:       string(res.Path),
				PRNumber:   res.PRNumber,
				PRState:    res.PRState,
				Reason:     res.Reason,
				DurationMs: res.DurationMs,

				BranchUpdates: res.BranchUpdates,
				Phases:        phases.Transitions(),
			}
			if runErr != nil {
				out.Path = string(pmstages.PathPunt)
				out.Reason = fmt.Sprintf("%s: %v", pmstages.ReasonUnexpected, runErr)
			} else {
				// pr-merge sets the canonical ReasonRateLimited on a rate-limit
				// punt (matched exactly, like the scheduler does).
				out.RateLimited = res.Reason == pmstages.ReasonRateLimited
			}
			return emitPrStageResult(out, outputJSON)
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "Target repository as owner/name (where a BEHIND PR is updated when pr-{N}.json names no PR URL)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Emit JSON instead of human output")
	cmd.Flags().IntVar(&timeoutSec, "timeout", int(config.DefaultPRMergeCIWait.Seconds()), fmt.Sprintf("Overall timeout in seconds (0 = no CLI timeout). When unset, it is derived from config "+
		"(the shown default is not used) and covers every wait one Run may spend: %d CI waits, %d mergeability "+
		"waits, pipeline.merge_queue.wait_timeout and each infrastructure re-enqueue, plus 10m (#2835, #3063, #4362)",
		gh.MergeSettlePasses+gh.MaxBranchUpdates, gh.MergeSettlePasses+gh.MergeabilityWaitsPerUpdate*gh.MaxBranchUpdates+1))
	cmd.Flags().IntVar(&updates, "branch-updates-used", 0,
		"Branch updates this stage run has already made (branch_updates of its previous result)")
	return cmd
}

// newPrStageMergeRunner builds the runner the scheduler would build for cfg, so
// the queue and CI budgets the budget verb reports are the ones the runner uses.
func newPrStageMergeRunner(cfg *config.Config) *pmstages.DeterministicRunner {
	if cfg == nil {
		return newPrStageMergeRunnerFor(nil, "")
	}
	return newPrStageMergeRunnerFor(cfg, cfg.Owner)
}

// newPrStageMergeRunnerFor is newPrStageMergeRunner with the review-filing and
// branch-update client authenticated for owner rather than the config's own owner (#3670).
func newPrStageMergeRunnerFor(cfg *config.Config, owner string) *pmstages.DeterministicRunner {
	runner := pmstages.NewDeterministicRunner()
	var pipeline *config.PipelineConfig
	var pr *config.PRConfig
	if cfg != nil {
		pipeline, pr = cfg.Pipeline, cfg.PR
		var resolver gh.TokenResolver = cfg
		client, err := gh.NewClientFromConfig(resolver, owner, "")
		if err != nil {
			fmt.Fprintf(os.Stderr, "pr-stage merge: no GitHub client, so review findings are not filed and a BEHIND PR is not updated: %v\n", err)
		} else {
			runner.SetReviewFiling(followup.ReviewFiling(client, cfg, nil))
			runner.SetBranchUpdater(gh.NewPRService(client))
		}
	}
	runner.SetMergeQueueWaitTimeout(pipeline.ResolveMergeQueueWaitTimeout())
	runner.SetCIWaitTimeout(pr.ResolveCICheckTimeout())
	return runner
}

// newPrStagePhaseRecorder builds the runner's phase sink.
//
// In --json mode (how the VS Code extension always invokes these verbs) the
// transitions are ALSO streamed to stderr as they happen, sentinel-prefixed, so
// the caller's phase count advances during the run rather than jumping at exit.
// stdout stays exactly one JSON object — that contract is what the extension's
// parser depends on — so the live channel is stderr.
//
// Without --json there is a human at the terminal and no consumer for the
// sentinel lines, so the recorder only accumulates.
func newPrStagePhaseRecorder(cmd *cobra.Command, outputJSON bool) *orchestrator.PhaseRecorder {
	if !outputJSON {
		return orchestrator.NewPhaseRecorder()
	}
	return orchestrator.NewStreamingPhaseRecorder(cmd.ErrOrStderr())
}

// prStageContext derives the runner context, applying a CLI-level timeout
// ceiling when timeoutSec > 0. The pr-merge runner also enforces its own bounded
// CI-wait budget internally; whichever fires first ends the wait.
func prStageContext(cmd *cobra.Command, timeoutSec int) (context.Context, context.CancelFunc) {
	base := cmd.Context()
	if timeoutSec <= 0 {
		return base, func() {}
	}
	return context.WithTimeout(base, time.Duration(timeoutSec)*time.Second)
}

// prStageClientMarginSec is how far the caller's kill sits past the CLI's own
// timeout, so the CLI's context always fires first and returns a structured
// result instead of dying to SIGKILL (#2730).
const prStageClientMarginSec = 60

// prStageBudgetJSON is the wire shape of `pr-stage budget`.
type prStageBudgetJSON struct {
	QueueWaitMs     int64 `json:"queue_wait_ms"`
	CLITimeoutMs    int64 `json:"cli_timeout_ms"`
	ClientTimeoutMs int64 `json:"client_timeout_ms"`
	// RecoveryClientTimeoutMs bounds `pr-stage recover`: one CI wait on the new
	// head plus one merge attempt (#2841).
	RecoveryClientTimeoutMs int64 `json:"recovery_client_timeout_ms"`
}

// prMergeQueueWait is the resolved pipeline.merge_queue.wait_timeout.
func prMergeQueueWait(workspace string) time.Duration {
	var pipeline *config.PipelineConfig
	if cfg, err := config.Load(workspace); err == nil && cfg != nil {
		pipeline = cfg.Pipeline
	}
	return pipeline.ResolveMergeQueueWaitTimeout()
}

// prMergeDefaultTimeoutSec returns the pr-merge verb's default --timeout:
// config.ResolvePRMergeTimeout, the sum of every CI and mergeability wait one
// Run may spend, branch updates included, the merge-queue wait and each
// infrastructure re-enqueue's delay and queue wait, plus ten minutes' margin
// (#2214, #2835, #3198, #3063, #4362).
func prMergeDefaultTimeoutSec(workspace string) int {
	cfg, err := config.Load(workspace)
	if err != nil {
		cfg = nil
	}
	return int(cfg.ResolvePRMergeTimeout().Seconds())
}

// prMergeBudget derives every pr-merge time limit from the one resolved queue
// wait (#2730). The binary owns this: the caller asks instead of holding a
// second constant, which is how a 20-minute client came to kill a 90-minute wait.
func prMergeBudget(workspace string) prStageBudgetJSON {
	cliSec := int64(prMergeDefaultTimeoutSec(workspace))
	return prStageBudgetJSON{
		QueueWaitMs:             prMergeQueueWait(workspace).Milliseconds(),
		CLITimeoutMs:            cliSec * 1000,
		ClientTimeoutMs:         (cliSec + prStageClientMarginSec) * 1000,
		RecoveryClientTimeoutMs: (int64(prRecoverDefaultTimeoutSec(workspace)) + prStageClientMarginSec) * 1000,
	}
}

// prStageBudgetCmd runs `nightgauge pr-stage budget`.
func prStageBudgetCmd() *cobra.Command {
	var workdir string
	var outputJSON bool
	cmd := &cobra.Command{
		Use:          "budget",
		Short:        "Report the pr-merge time budget derived from pipeline.merge_queue.wait_timeout",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			budget := prMergeBudget(workspace)
			if outputJSON {
				data, err := json.Marshal(budget)
				if err != nil {
					return fmt.Errorf("marshal pr-stage budget: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(data))
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "queue wait %s, CLI timeout %s, client timeout %s\n",
				time.Duration(budget.QueueWaitMs)*time.Millisecond,
				time.Duration(budget.CLITimeoutMs)*time.Millisecond,
				time.Duration(budget.ClientTimeoutMs)*time.Millisecond)
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Emit JSON instead of human output")
	return cmd
}

// prStageQueueWaitJSON is the wire shape of `pr-stage queue-wait`.
type prStageQueueWaitJSON struct {
	ExcludedMs int64 `json:"excluded_ms"`
}

// prStageQueueWaitCmd runs `nightgauge pr-stage queue-wait <issue> --since-ms
// <unix-ms>`: the merge-queue wait recorded for issue since the given instant,
// which a wall-clock budget leaves out of pr-merge's elapsed time (#2770). The
// arithmetic lives in internal/queuewait; the editor's enforcer asks here
// instead of re-deriving it. An unreadable record reports 0.
func prStageQueueWaitCmd() *cobra.Command {
	var workdir string
	var sinceMs int64
	var outputJSON bool
	cmd := &cobra.Command{
		Use:          "queue-wait <issue-number>",
		Short:        "Report the merge-queue wait recorded for an issue's pr-merge since an instant",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			if sinceMs <= 0 {
				return fmt.Errorf("--since-ms must be a positive Unix time in milliseconds")
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			excluded := queuewait.ExcludedFor(workspace, issue, time.UnixMilli(sinceMs), time.Now())
			if outputJSON {
				data, err := json.Marshal(prStageQueueWaitJSON{ExcludedMs: excluded.Milliseconds()})
				if err != nil {
					return fmt.Errorf("marshal pr-stage queue-wait: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(data))
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "merge-queue wait since %s: %s\n",
				time.UnixMilli(sinceMs).UTC().Format(time.RFC3339), excluded)
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	cmd.Flags().Int64Var(&sinceMs, "since-ms", 0, "Start of the window, Unix milliseconds (the stage's spawn)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Emit JSON instead of human output")
	return cmd
}

// prStageTitleCmd runs `nightgauge pr-stage title <issue>`: the title
// deterministic pr-create would render, for the paths that open a PR without it
// (#2846). The title is stdout's only content; the fallback note goes to stderr.
func prStageTitleCmd() *cobra.Command {
	var workdir string
	cmd := &cobra.Command{
		Use:          "title <issue-number>",
		Short:        "Print the pipeline PR title, capped at 72 characters, for an issue",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			snap, err := pmstages.ReadTitleSnapshot(workspace, issue)
			if err != nil {
				return err
			}
			if note := pmstages.TitleNote(snap); note != "" {
				fmt.Fprintln(cmd.ErrOrStderr(), note)
			}
			fmt.Fprintln(cmd.OutOrStdout(), pmstages.RenderTitle(snap))
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	return cmd
}

// prStageReviewRoundCmd runs `nightgauge pr-stage review-round begin|end <N>`.
func prStageReviewRoundCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review-round",
		Short: "Open or close a pr-merge review-fix round (capped; #2730)",
	}
	verb := func(use, short string, apply func(workdir string, issue int, now time.Time) (pmstages.ReviewLedger, error)) *cobra.Command {
		var workdir string
		sub := &cobra.Command{
			Use:          use + " <issue-number>",
			Short:        short,
			Args:         cobra.ExactArgs(1),
			SilenceUsage: true,
			RunE: func(cmd *cobra.Command, args []string) error {
				issue, err := parseIssueNumberArg(args[0])
				if err != nil {
					return err
				}
				workspace, err := resolvePrStageWorkspace(workdir)
				if err != nil {
					return err
				}
				ledger, err := apply(workspace, issue, time.Now())
				if err != nil {
					return err
				}
				fmt.Fprintf(cmd.OutOrStdout(), "#%d: review round %d of %d, in progress: %t\n",
					issue, ledger.Rounds, pmstages.MaxReviewFixRounds, ledger.InProgress)
				return nil
			},
		}
		sub.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
		return sub
	}
	cmd.AddCommand(verb("begin", "Open a fix round; refuses past the cap or beside an open round", pmstages.BeginReviewRound))
	cmd.AddCommand(verb("end", "Close the open fix round", pmstages.EndReviewRound))
	return cmd
}

// prStageResumePointCmd runs `nightgauge pr-stage resume-point <N>`: whether a
// re-dispatch can start at feature-validate, restoring preserved work if it can
// (#2730). The decision lives in Go so both runtimes make the same one.
func prStageResumePointCmd() *cobra.Command {
	var workdir string
	cmd := &cobra.Command{
		Use:          "resume-point <issue-number>",
		Short:        "Report whether a re-dispatch can resume at feature-validate from preserved work",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			authenticatePrStageGh(workspace)
			res := pmstages.ResolvePreservedResume(cmd.Context(), workspace, issue, pmstages.ExecIssueBodyReader(workspace))
			data, err := json.Marshal(res)
			if err != nil {
				return fmt.Errorf("marshal resume point: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	return cmd
}

// prStageRefreshBaseJSON is the wire shape `pr-stage refresh-base` prints:
// the refresh result, Skipped when it could not be done, and StopReason
// when the run must stop: on a conflict, or on a half-updated tree
// (ErrHalfUpdated).
type prStageRefreshBaseJSON struct {
	pmstages.BaseRefresh
	// ConflictFiles shadows the embedded omitempty field so the key is
	// always present.
	ConflictFiles []string `json:"conflict_files"`
	Skipped       string   `json:"skipped"`
	StopReason    string   `json:"stop_reason"`
}

func newPrStageRefreshBaseJSON(res pmstages.BaseRefresh, rerr error) prStageRefreshBaseJSON {
	out := prStageRefreshBaseJSON{BaseRefresh: res, ConflictFiles: res.ConflictFiles, StopReason: res.ConflictReason()}
	if out.ConflictFiles == nil {
		out.ConflictFiles = []string{}
	}
	if rerr != nil {
		out.StopReason = pmstages.HalfUpdatedStopReason(rerr)
		if out.StopReason == "" {
			out.Skipped = rerr.Error()
		}
	}
	return out
}

// prStageRefreshBaseCmd runs `nightgauge pr-stage refresh-base <N>`: the
// resumed-worktree base refresh the scheduler applies before a dispatch's
// first stage (#2897), for the extension's HeadlessOrchestrator (#2962).
// Exit 0 whenever it ran; non-zero only for a usage error.
func prStageRefreshBaseCmd() *cobra.Command {
	var workdir string
	cmd := &cobra.Command{
		Use:          "refresh-base <issue-number>",
		Short:        "Refresh a resumed worktree onto origin/<base> before its stages run",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			res, rerr := pmstages.RefreshResumedBase(cmd.Context(), workspace, issue)
			data, err := json.Marshal(newPrStageRefreshBaseJSON(res, rerr))
			if err != nil {
				return fmt.Errorf("marshal base refresh: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	return cmd
}

// recheckRepoPattern is the owner/name shape a --repo must have before it is
// interpolated into a forge API path.
var recheckRepoPattern = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]*/[A-Za-z0-9_-][A-Za-z0-9_.-]*$`)

// prStageRecheckBlockerCmd runs `nightgauge pr-stage recheck-blocker <N>`:
// the closed-named-blocker re-check the scheduler applies to a stage-declared
// blocked outcome (#2897), for the extension's HeadlessOrchestrator (#3618).
// It prints orchestrator.BlockerRecheck as JSON and exits 0 whenever it
// produced a verdict, including ran:false; non-zero for a bad argument, a
// malformed --repo or an unresolvable workspace. With no repository resolvable
// it prints ran:false and says why on stderr.
func prStageRecheckBlockerCmd() *cobra.Command {
	var workdir, repo, detail string
	cmd := &cobra.Command{
		Use:          "recheck-blocker <issue-number>",
		Short:        "Refresh the base once when a blocked outcome names a closed blocker",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			repo = strings.TrimSpace(repo)
			if repo != "" && !recheckRepoPattern.MatchString(repo) {
				return fmt.Errorf("malformed --repo %q: expected owner/name", repo)
			}
			if repo == "" {
				svc, serr := gitpkg.NewService(workspace)
				if serr == nil {
					repo, serr = svc.RemoteRepoSlug()
				}
				if serr != nil || !recheckRepoPattern.MatchString(repo) {
					fmt.Fprintf(cmd.ErrOrStderr(), "recheck-blocker: no repository resolvable from origin (%v); not re-checking\n", serr)
					repo = ""
				}
			}
			verdict := orchestrator.RecheckNamedBlockers(cmd.Context(), strings.TrimSpace(repo), issue, workspace, detail)
			data, err := json.Marshal(verdict)
			if err != nil {
				return fmt.Errorf("marshal blocker re-check: %w", err)
			}
			fmt.Fprintln(cmd.OutOrStdout(), string(data))
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	cmd.Flags().StringVar(&repo, "repo", "", "owner/name of the repository (default: origin remote)")
	cmd.Flags().StringVar(&detail, "detail", "", "The blocked outcome text that names the blockers")
	return cmd
}

// prStageReviewGateCmd runs `nightgauge pr-stage review-gate <N>`: the gate
// DeterministicRunner.Run applies, for the LLM stage to run before it merges.
// Exit 0 with a JSON verdict either way; the caller reads `proceed`.
func prStageReviewGateCmd() *cobra.Command {
	var workdir string
	var outputJSON bool
	cmd := &cobra.Command{
		Use:          "review-gate <issue-number>",
		Short:        "Evaluate the enqueue review gate, filing open findings (#2730)",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issue, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			cfg := authenticatePrStageGh(workspace)
			out := newPrStageMergeRunner(cfg).ReviewGate(cmd.Context(), issue, workspace)
			if outputJSON {
				data, err := json.Marshal(out)
				if err != nil {
					return fmt.Errorf("marshal review gate: %w", err)
				}
				fmt.Fprintln(cmd.OutOrStdout(), string(data))
				return nil
			}
			fmt.Fprintf(cmd.OutOrStdout(), "#%d: %s, proceed=%t %s\n", issue, out.Verdict, out.Proceed, out.Reason)
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace/worktree root (default: cwd)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Emit JSON instead of human output")
	return cmd
}

// prStageNoDiffStopJSON is the wire shape of `pr-stage no-diff-stop`, parsed
// by HeadlessOrchestrator before it dispatches pr-create (#3269).
type prStageNoDiffStopJSON struct {
	Stopped        bool   `json:"stopped"`
	TerminalDetail string `json:"terminal_detail,omitempty"`
}

// prStageNoDiffStopCmd runs orchestrator.StopNoDiffBeforePRCreate, the
// boundary the Go scheduler applies before pr-create (#3269): a branch level
// with its base, with criteria still open, ends the run as a no-op instead of
// reaching pr-create. Exit 0 with {"stopped":false} means continue to
// pr-create; a non-zero exit is a setup error and the caller continues too.
func prStageNoDiffStopCmd() *cobra.Command {
	var (
		repo       string
		workdir    string
		timeoutSec int
	)
	cmd := &cobra.Command{
		Use:          "no-diff-stop <issue-number>",
		Short:        "End a run before pr-create when its branch is level with its base (#3269)",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issueNumber, err := parseIssueNumberArg(args[0])
			if err != nil {
				return err
			}
			if repo == "" {
				return fmt.Errorf("--repo owner/name is required for pr-stage no-diff-stop")
			}
			workspace, err := resolvePrStageWorkspace(workdir)
			if err != nil {
				return err
			}
			cfg := authenticatePrStageGh(workspace)
			var resolver gh.TokenResolver
			owner := ""
			if cfg != nil {
				resolver = cfg
				owner = cfg.Owner
			}
			client, clientErr := gh.NewClientFromConfig(resolver, owner, "")
			if clientErr != nil {
				return fmt.Errorf("build GitHub client: %w", clientErr)
			}
			ctx, cancel := prStageContext(cmd, timeoutSec)
			defer cancel()

			svc := gh.NewIssueService(client)
			repoOwner, repoName := splitRepo("", repo)
			fetch := func(ctx context.Context) (*types.Issue, error) {
				return svc.GetIssueWithRelations(ctx, repoOwner, repoName, issueNumber, gh.NoRelations)
			}
			detail, stopped := orchestrator.StopNoDiffBeforePRCreate(ctx, workspace, issueNumber, fetch, svc)
			return json.NewEncoder(cmd.OutOrStdout()).Encode(prStageNoDiffStopJSON{Stopped: stopped, TerminalDetail: detail})
		},
	}
	cmd.Flags().StringVar(&repo, "repo", "", "owner/name of the repository (required)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Run workspace (worktree) holding the pipeline context")
	cmd.Flags().IntVar(&timeoutSec, "timeout", 60, "Timeout in seconds")
	return cmd
}
