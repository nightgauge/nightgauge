package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/intelligence/survival"
)

// epicReasonSuffix renders the epic service's discriminator when there is one.
func epicReasonSuffix(epicReason string) string {
	if epicReason == "" {
		return ""
	}
	return fmt.Sprintf(" (%s)", epicReason)
}

// errorSuffix renders the underlying error when there is one.
func errorSuffix(errText string) string {
	if errText == "" {
		return ""
	}
	return fmt.Sprintf(": %s", errText)
}

// raisePostMergeFailureCard puts a failed post-merge rollup in the Action
// Center (#1025).
//
// It lives in the CLI verb rather than in the scheduler's epic check because
// `Scheduler.SetAttention` is only ever called from the autonomous loop, so
// `s.attention` is nil on the extension and hand-merge paths — which are the
// paths AGENTS.md mandates and therefore the paths that actually fail. A rollup
// that fails with no card is how epic #206 sat open with every child closed.
//
// Deliberately event-shaped, not standing: this verb runs once per merge and
// nothing re-observes the condition, so a standing card would never
// auto-retract. Fail-open throughout — the hook is non-blocking, and a card
// that cannot be written must not turn a successful merge into an error.
func raisePostMergeFailureCard(workdir, owner, repo string, issueNumber int, result hooks.PostMergeResult) {
	root := attentionRoot(workdir)
	if root == "" {
		return
	}

	id, err := attention.NewID()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Note: could not mint an attention id for the post-merge failure: %v\n", err)
		return
	}

	title := fmt.Sprintf("Post-merge rollup failed for %s/%s#%d", owner, repo, issueNumber)
	body := fmt.Sprintf(
		"`nightgauge hook post-merge` reported %s%s%s.\n\n"+
			"The hook is non-blocking and exits 0, so nothing else will surface this. "+
			"If an epic was involved (#%d), its rollup did not happen and the board is "+
			"out of date until it is re-run.",
		result.Reason, epicReasonSuffix(result.EpicReason), errorSuffix(result.Error),
		result.EpicNumber)

	req := attention.DecisionRequest{
		ID:             id,
		IdempotencyKey: fmt.Sprintf("post-merge:%s/%s#%d", owner, repo, issueNumber),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityFYI,
		Title:          title,
		Body:           body,
		Producer:       "post-merge-hook",
		Context: attention.Context{
			Repo:  fmt.Sprintf("%s/%s", owner, repo),
			Issue: issueNumber,
		},
		Options: []attention.Option{
			// The only honest button: nothing here can re-run the hook for
			// you, so resolving records that a human saw it and clears the
			// card. Every other producer supplies one, and this card carried
			// none — which is how 27 of them ended up published with
			// `"options":null` and rejected by the platform on arrival
			// (#1405). An empty array would satisfy the contract and still
			// leave an FYI nobody can ever dismiss from a remote surface.
			{ID: "dismiss", Label: "Dismiss — I've seen it", Verb: attention.VerbNoop, Style: attention.StyleDefault},
		},
		DefaultAction: attention.ExpireNoop,
	}

	if _, _, raiseErr := attention.New(root).Raise(req); raiseErr != nil {
		fmt.Fprintf(os.Stderr, "Note: could not raise an attention card for the post-merge failure: %v\n", raiseErr)
	}
}

// attentionRoot resolves the Action Center store root for the hook: the main
// checkout when workdir is a worktree, else workdir itself. Empty when there is
// nowhere to write.
func attentionRoot(workdir string) string {
	root := config.MainCheckoutRoot(workdir)
	if root == "" {
		root = workdir
	}
	return root
}

// reportMainChecks files the #1249 post-merge observation of the base branch in
// the Action Center: a red merge raises the branch's standing
// `merge-commit-checks` card, a green one retracts it, and every other verdict
// says nothing. Lives here for the same reason raisePostMergeFailureCard does —
// this CLI verb is the writer on the extension and hand-merge paths, where the
// scheduler's store is not wired. Fail-open; the hook stays non-blocking.
func reportMainChecks(workdir, owner, repo string, issueNumber, prNumber int, result hooks.PostMergeResult) {
	if result.MainChecks == nil {
		return
	}
	root := attentionRoot(workdir)
	if root == "" {
		return
	}
	if note := hooks.ReportMainChecks(attention.New(root), owner, repo, result.BaseRef, issueNumber, prNumber, *result.MainChecks); note != "" {
		fmt.Fprintf(os.Stderr, "Post-merge: %s\n", note)
	}
}

// finalizeDueSurvival runs the hook's survival sweep and reports its result. It
// returns nothing: the hook is non-blocking, so a failed sweep only warns.
func finalizeDueSurvival(ctx context.Context, stdout, stderr io.Writer, workdir string, outputJSON bool) {
	// Same resolution the daemon uses (pipeline.survival.window_days,
	// nil-Pipeline safe), so a record finalized by hand and one finalized by
	// the loop agree on when its window elapsed.
	window := survival.DefaultWindowDays
	if hookCfg, err := config.Load(workdir); err == nil && hookCfg != nil {
		window = hookCfg.Pipeline.ResolveSurvivalWindowDays()
	}
	res, err := gh.FinalizeDueSurvivalRecords(ctx, workdir, time.Now(), window)
	if err != nil {
		fmt.Fprintf(stderr, "Warning: post-merge survival finalize failed: %v\n", err)
		return
	}
	reportSurvivalSweep(stdout, stderr, outputJSON, res.SweepResult)
}

// reportSurvivalSweep reports the due survival records the hook finalized, and
// warns once per record the sweep could not finalize (#4470).
// With --json the finalized line goes to stderr: stdout stays one document
// because the extension parses it (#2878). Warnings always go to stderr.
func reportSurvivalSweep(stdout, stderr io.Writer, outputJSON bool, res survival.SweepResult) {
	if res.Finalized > 0 {
		out := stdout
		if outputJSON {
			out = stderr
		}
		fmt.Fprintf(out, "Post-merge: finalized %d due survival record(s): %v\n", res.Finalized, res.ByVerdict)
	}
	for _, detail := range res.ErrorDetails {
		fmt.Fprintf(stderr, "Warning: post-merge survival sweep: %s\n", detail)
	}
}
