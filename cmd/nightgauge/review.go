package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/execution/opencodeplugin"
	"github.com/nightgauge/nightgauge/internal/execution/procgroup"
	"github.com/nightgauge/nightgauge/internal/hooks"
	"github.com/nightgauge/nightgauge/internal/review"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/spf13/cobra"
)

// reviewTimeout bounds one headless review.
const reviewTimeout = 30 * time.Minute

// reviewTools is what a headless reviewer may use: no shell, no forge.
var reviewTools = []string{"Read", "Glob", "Grep", "Write"}

// reviewCmd implements `nightgauge review`, the deterministic half of
// feature-validate's independent code review (#2839).
func reviewCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "review",
		Short: "Run one independent code review per tree (#2839)",
		Long: `prepare consults the gate ledger and builds the bundle a fresh context reads,
run spawns that context as one headless process, and record validates its
findings and writes the verdict. See docs/PR_REVIEW_PASSES.md.`,
	}
	cmd.AddCommand(reviewPrepareCmd(), reviewRunCmd(), reviewRecordCmd(), reviewQualityCmd())
	return cmd
}

// reviewSession loads the workspace config once, for prepare, run and record
// alike, so every row a subcommand writes names the same cap and model (#3683).
// A config that does not load is an error: an out-of-range review.max_rounds
// must never run under the default.
func reviewSession(ctx context.Context, workdir string, issue int, tree string) (review.Session, *config.Config, error) {
	root, err := gateWorkdir(workdir)
	if err != nil {
		return review.Session{}, nil, err
	}
	cfg, err := config.Load(root)
	if err != nil {
		return review.Session{}, nil, err
	}
	s := review.Session{
		Root: root, Issue: issue, Tree: tree, Now: time.Now(),
		PipelineRun: os.Getenv(adapters.RunIDEnvVar),
	}
	s.MaxRounds = cfg.ResolveReviewMaxRounds()
	s.Model = config.ResolveReviewModel(cfg, review.Stage, os.Getenv)
	if s.Tree == "" {
		if s.Tree, err = hooks.TreeFingerprint(ctx, &hooks.ExecCmdRunner{}, root); err != nil {
			return s, cfg, fmt.Errorf("the tree could not be fingerprinted: %w", err)
		}
	}
	return s, cfg, nil
}

func prepareReview(ctx context.Context, s review.Session, enabled bool) (review.Prepared, error) {
	if !enabled {
		return review.Prepared{Disabled: true, Reason: "pipeline.adversarial_review.enabled is false"}, nil
	}
	p, err := review.Consult(s)
	if err != nil || p.Reusable || p.CapReached {
		return p, err
	}
	p.StartedAt = s.Now.UTC().Format(time.RFC3339Nano)
	p.Bundle, err = review.BuildBundle(ctx, s)
	return p, err
}

func reviewPrepareCmd() *cobra.Command {
	var (
		issue   int
		workdir string
		asJSON  bool
	)
	cmd := &cobra.Command{
		Use:          "prepare",
		Short:        "Reuse this tree's verdict, or build the bundle for a new review",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, cfg, err := reviewSession(cmd.Context(), workdir, issue, "")
			if err != nil {
				return err
			}
			p, err := prepareReview(cmd.Context(), s, cfg.Pipeline.ResolveAdversarialReviewEnabled())
			if err != nil {
				return err
			}
			if asJSON {
				return printJSON(p)
			}
			fmt.Println(p.Reason)
			return nil
		},
	}
	cmd.Flags().IntVar(&issue, "issue", 0, "Issue number (required)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Output result as JSON")
	_ = cmd.MarkFlagRequired("issue")
	return cmd
}

// claudePluginDirFor is the plugin a reviewer loads. A variable so a test can
// stand in a bundle.
var claudePluginDirFor = execution.ClaudePluginDirFor

// reviewSpawn runs one reviewer process, its output in logPath.
type reviewSpawn func(ctx context.Context, runner adapters.SkillRunner, opts adapters.RunOptions, logPath string) error

// notStartedError is a reviewer that was refused before any process started.
// Its reason goes into the review's result, because there is no log to read.
type notStartedError struct{ reason error }

func (e *notStartedError) Error() string { return "the reviewer was not started: " + e.reason.Error() }
func (e *notStartedError) Unwrap() error { return e.reason }

// spawnFailure is the reason a result gives for a failed spawn.
func spawnFailure(err error, logPath string) string {
	var ns *notStartedError
	if errors.As(err, &ns) {
		return err.Error()
	}
	return "spawn failed, see " + logPath + ": " + err.Error()
}

// prepareReviewer gives a reviewer on an adapter with the PrepareRunRoot hook
// a run root of its own (ADR-022, #4537) and returns what deletes it.
//
// The model and its credentials are checked first, because without -m OpenCode
// picks a model itself. The rest of PreDispatch is not repeated: the stage the
// review runs in passed it, and the experimental switch it reads is withheld
// from a stage's tools.
//
// The root is named by a minted id and never by the inherited run identity,
// which names the running stage's root. No workspace root is passed, as
// `nightgauge opencode config` passes none: the reviewed worktree must not
// choose the forge identity.
func prepareReviewer(ctx context.Context, runner adapters.SkillRunner, opts *adapters.RunOptions) (func(), error) {
	if v, ok := runner.(interface{ ValidateModel(string) error }); ok {
		if err := v.ValidateModel(opts.Model); err != nil {
			return nil, err
		}
	}
	if r, ok := runner.(interface {
		ReviewerCredentialRefusal(adapters.RunOptions, string, func(string) (string, bool)) error
	}); ok {
		if err := r.ReviewerCredentialRefusal(*opts, os.Getenv("NIGHTGAUGE_DISPATCH_MODEL"), os.LookupEnv); err != nil {
			return nil, err
		}
	}
	opts.RunID, opts.OutputFile = "", ""
	prepared, err := execution.PrepareRunRoot(ctx, runner, *opts, "")
	if err != nil {
		return nil, err
	}
	opts.RunRoot = prepared.Root
	return func() {
		if err := execution.RemoveRunRoot(prepared.ID); err != nil {
			fmt.Fprintf(os.Stderr, "[review] could not delete the reviewer's run root: %v\n", err)
		}
	}, nil
}

// spawnReview starts every reviewer, so the limit to its own tools is set here
// and no caller can leave it out.
func spawnReview(ctx context.Context, runner adapters.SkillRunner, opts adapters.RunOptions, logPath string) error {
	opts.OnlyAllowedTools = true
	_, rooted := runner.(adapters.RunRootPreparer)
	if rooted {
		cleanup, err := prepareReviewer(ctx, runner, &opts)
		if err != nil {
			return &notStartedError{err}
		}
		defer cleanup()
	}
	name, args, env := runner.BuildCommand(opts)
	log, err := os.OpenFile(logPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer log.Close()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = opts.WorktreeDir
	cmd.Stdout, cmd.Stderr = log, log
	// The reviewer is an agent harness like a stage: it gets only the
	// credentials its adapter declares (ADR-023 Decision 7).
	withhold := adapters.StageEnvWithhold(runner, opts)
	cmd.Env = []string{} // never nil: a nil Env inherits everything
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		// The OpenCode plugin appends session events to a file beside the
		// stage's output file, so a reviewer that inherited it would write into
		// the running stage's record.
		if withhold(k) || (rooted && k == opencodeplugin.RunOutputFileEnvVar) {
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	if runner.UsesStdin() {
		cmd.Stdin = strings.NewReader(opts.Prompt)
	}
	if rooted {
		// OpenCode leaves a server running after its client exits. The group is
		// killed before the root it writes to is deleted (#3303).
		procgroup.Prepare(cmd)
		// The declared endpoint's address and the credentials are redacted
		// from the log, as they are from a stage's output (ADR-022 § 22).
		out := execution.NewRedactedLog(log, runner, opts, cmd.Env)
		cmd.Stdout, cmd.Stderr = out, out
		err := procgroup.Run(cmd)
		return errors.Join(err, out.Flush())
	}
	return cmd.Run()
}

// independentReviewer names feature-validate's reviewer in the usage ledger. A
// quality reviewer is named by its unit.
const independentReviewer = "independent"

// recordReviewUsage books what a reviewer process of stage spent, read from its
// log, so the run's record can show it: it is in no stage's own figures. A
// failure here costs the run that figure, never the review.
func recordReviewUsage(stage, reviewer string, runner adapters.SkillRunner, opts adapters.RunOptions, logPath string, started time.Time, spawnErr error) {
	if errors.As(spawnErr, new(*notStartedError)) {
		return
	}
	if info, err := os.Stat(logPath); err != nil || info.Size() == 0 {
		return // it never started: the first thing a process writes is its opening event
	}
	usage, readErr := execution.ReadProcessUsage(runner.Name(), opts.Model, logPath)
	writeErr := state.AppendReviewUsage(opts.WorktreeDir, state.ReviewUsage{
		RunID:         os.Getenv(adapters.RunIDEnvVar),
		Issue:         opts.IssueNumber,
		Stage:         stage,
		Reviewer:      reviewer,
		Adapter:       runner.Name(),
		Model:         usage.Model,
		Input:         usage.Tokens.Input,
		Output:        usage.Tokens.Output,
		CacheRead:     usage.Tokens.CacheRead,
		CacheCreation: usage.Tokens.CacheCreation5m + usage.Tokens.CacheCreation1h,
		CostUSD:       usage.CostUSD,
		CostSource:    usage.CostSource,
		DurationMs:    time.Since(started).Milliseconds(),
		Failed:        spawnErr != nil,
	})
	if err := errors.Join(readErr, writeErr); err != nil {
		fmt.Fprintf(os.Stderr, "[review] the %s reviewer's cost is not fully recorded: %v\n", reviewer, err)
	}
}

// reviewContext bounds a review and ends it on SIGINT and SIGTERM, so a
// command its caller stops still deletes its reviewers' run roots.
func reviewContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	if parent == nil {
		parent = context.Background()
	}
	ctx, stop := signal.NotifyContext(parent, os.Interrupt, syscall.SIGTERM)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	return ctx, func() { cancel(); stop() }
}

// runReview spawns the reviewer and records its result. Every way the review
// can fail to finish ends as a recorded catch, not as an error.
func runReview(ctx context.Context, s review.Session, runner adapters.SkillRunner, p review.Prepared, spawn reviewSpawn) (review.Outcome, error) {
	started, _ := time.Parse(time.RFC3339Nano, p.StartedAt)
	prompt, err := os.ReadFile(p.PromptPath)
	if err != nil {
		return review.Unfinished(s, started, "the bundle has no prompt")
	}
	if !runner.Agentic() {
		return review.Unfinished(s, started, "adapter "+runner.Name()+" has no tool loop")
	}
	opts := adapters.RunOptions{
		WorktreeDir:  s.Root,
		IssueNumber:  s.Issue,
		Stage:        review.Stage,
		AllowedTools: reviewTools,
		Prompt:       string(prompt),
		MaxTurns:     review.MaxTurns,
		Model:        s.Model,
		// The plugin of the running build, as its stages load (#4571).
		ClaudePluginDir: claudePluginDirFor(runner.Name()),
	}
	spawned := time.Now()
	err = spawn(ctx, runner, opts, p.LogPath)
	recordReviewUsage(review.Stage, independentReviewer, runner, opts, p.LogPath, spawned, err)
	s.Now = time.Now()
	if err != nil {
		return review.Unfinished(s, started, spawnFailure(err, p.LogPath))
	}
	return review.Record(ctx, s, recordTree(ctx, s), p.FindingsPath, started)
}

// recordTree is the tree now. An empty answer can never equal the reviewed tree.
func recordTree(ctx context.Context, s review.Session) string {
	tree, err := hooks.TreeFingerprint(ctx, &hooks.ExecCmdRunner{}, s.Root)
	if err != nil {
		return ""
	}
	return tree
}

func reviewRunCmd() *cobra.Command {
	var (
		issue   int
		workdir string
	)
	cmd := &cobra.Command{
		Use:          "run",
		Short:        "Review this tree in one headless process, through the stage's adapter",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := reviewContext(cmd.Context(), reviewTimeout)
			defer cancel()
			s, cfg, err := reviewSession(ctx, workdir, issue, "")
			if err != nil {
				return err
			}
			p, err := prepareReview(ctx, s, cfg.Pipeline.ResolveAdversarialReviewEnabled())
			if err != nil {
				return err
			}
			if p.Disabled || p.Reusable || p.CapReached {
				return printJSON(p)
			}
			adapter := config.ResolveStageAdapter(cfg, review.Stage, os.Getenv).Adapter
			runner, err := adapters.NewRegistry().Resolve("", adapter)
			if err != nil {
				out, recErr := review.Unfinished(s, time.Time{}, err.Error())
				if recErr != nil {
					return recErr
				}
				return printJSON(out)
			}
			out, err := runReview(ctx, s, runner, p, spawnReview)
			if err != nil {
				return err
			}
			fmt.Fprintln(os.Stderr, "review log:", p.LogPath)
			return printJSON(out)
		},
	}
	cmd.Flags().IntVar(&issue, "issue", 0, "Issue number (required)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	_ = cmd.MarkFlagRequired("issue")
	return cmd
}

func reviewRecordCmd() *cobra.Command {
	var (
		findings, tree, startedAt, workdir string
		issueNumber                        int
	)
	cmd := &cobra.Command{
		Use:          "record",
		Short:        "Validate a findings file and write the verdict for the reviewed tree",
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			s, _, err := reviewSession(cmd.Context(), workdir, issueNumber, tree)
			if err != nil {
				return err
			}
			started, _ := time.Parse(time.RFC3339Nano, startedAt)
			out, err := review.Record(cmd.Context(), s, recordTree(cmd.Context(), s), findings, started)
			if err != nil {
				return err
			}
			return printJSON(out)
		},
	}
	cmd.Flags().IntVar(&issueNumber, "issue", 0, "Issue number (required)")
	cmd.Flags().StringVar(&findings, "findings", "", "Findings file from prepare (required)")
	cmd.Flags().StringVar(&tree, "tree", "", "Tree the review read, from prepare (required)")
	cmd.Flags().StringVar(&startedAt, "started-at", "", "started_at from prepare")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	for _, name := range []string{"issue", "findings", "tree"} {
		_ = cmd.MarkFlagRequired(name)
	}
	return cmd
}
