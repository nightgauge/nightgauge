package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/qualityreview"
	"github.com/spf13/cobra"
)

// qualityReviewTimeout keeps the whole fan-out under the 10-minute ceiling of
// the Phase 5 shell call that runs it, so the call is never cut off mid-write.
const qualityReviewTimeout = 9 * time.Minute

// qualityReviewSkill is the stage whose orchestration block is read.
const qualityReviewSkill = "feature-dev"

// qualityRun is one Phase 5 review: everything runQualityReview needs.
type qualityRun struct {
	Root     string
	Issue    int
	Base     string
	Runner   adapters.SkillRunner // nil when the adapter did not resolve
	Adapter  string
	Resolve  error // why no reviewer can run: no adapter, or an unreadable endpoint bound
	Skill    []byte
	SkillErr error
	// Model is passed to every reviewer. It is set only for an adapter with
	// the PrepareRunRoot hook; the others run on their own default.
	Model string
	// MaxParallel bounds the reviewers running at once; 0 means no bound.
	MaxParallel int
	Spawn       reviewSpawn
	Stderr      io.Writer
}

// runQualityReview fans the declared units out through the stage's adapter, at
// most MaxParallel at once, and merges their findings. A unit still waiting when
// the review ends is never started. An adapter without a tool loop,
// or a skill without a usable orchestration block, spawns nothing and ends
// skipped with the reason on stderr.
func runQualityReview(ctx context.Context, q qualityRun) qualityreview.Report {
	skip := func(reason string) qualityreview.Report {
		fmt.Fprintln(q.Stderr, "[quality-review] skipped:", reason)
		return qualityreview.Skipped(q.Adapter, reason)
	}
	if q.Resolve != nil {
		return skip(q.Resolve.Error())
	}
	if !q.Runner.Agentic() {
		return skip("adapter " + q.Runner.Name() + " has no tool loop")
	}
	if q.SkillErr != nil {
		return skip("the skill could not be read: " + q.SkillErr.Error())
	}
	spec, err := qualityreview.ParseSpec(q.Skill)
	if err != nil {
		return skip(err.Error())
	}
	b, err := qualityreview.BuildBundle(ctx, q.Root, q.Issue, q.Base)
	if err != nil {
		return skip("the bundle could not be built: " + err.Error())
	}
	logs, err := layout.CloneLogsDir(q.Root)
	if err == nil {
		err = os.MkdirAll(logs, 0o700)
	}
	if err != nil {
		return skip("the log directory is unavailable: " + err.Error())
	}
	stamp := time.Now().Unix()
	units := make([]qualityreview.UnitResult, len(spec.Units))
	notStarted := make([]bool, len(spec.Units))
	var slots chan struct{}
	if q.MaxParallel > 0 {
		slots = make(chan struct{}, q.MaxParallel)
	}
	var wg sync.WaitGroup
	for i, u := range spec.Units {
		if !u.Applies(b.Files) {
			units[i] = qualityreview.PathSkipped(u)
			continue
		}
		if err := b.PrepareUnit(u.ID); err != nil {
			units[i] = qualityreview.UnitResult{ID: u.ID, Status: qualityreview.StatusUnfinished,
				Findings: []qualityreview.Finding{}, Reason: "unit directory unavailable: " + err.Error()}
			continue
		}
		wg.Add(1)
		go func(i int, u qualityreview.Unit) {
			defer wg.Done()
			if slots != nil {
				select {
				case slots <- struct{}{}:
					defer func() { <-slots }()
				case <-ctx.Done():
				}
			}
			if ctx.Err() != nil {
				units[i] = qualityreview.UnitResult{ID: u.ID, Status: qualityreview.StatusUnfinished,
					Findings: []qualityreview.Finding{},
					Reason:   (&notStartedError{fmt.Errorf("the review ended first: %w", ctx.Err())}).Error()}
				notStarted[i] = true
				return
			}
			logPath := filepath.Join(logs, fmt.Sprintf("quality-review-%d-%s-%d.log", q.Issue, u.ID, stamp))
			opts := adapters.RunOptions{
				WorktreeDir:  q.Root,
				IssueNumber:  q.Issue,
				Stage:        qualityreview.Stage,
				AllowedTools: reviewTools,
				Prompt:       qualityreview.Prompt(q.Root, b, u),
				MaxTurns:     qualityreview.MaxTurns,
				Model:        q.Model,
				// The plugin of the running build, as its stages load (#4571).
				ClaudePluginDir: claudePluginDirFor(q.Runner.Name()),
			}
			spawned := time.Now()
			err := q.Spawn(ctx, q.Runner, opts, logPath)
			recordReviewUsage(qualityReviewSkill, u.ID, q.Runner, opts, logPath, spawned, err)
			units[i] = qualityreview.ReadUnit(b, u.ID)
			if err != nil && units[i].Status == qualityreview.StatusUnfinished {
				units[i].Reason = spawnFailure(err, logPath)
				notStarted[i] = errors.As(err, new(*notStartedError))
			}
		}(i, u)
	}
	wg.Wait()
	report := qualityreview.Merge(spec, q.Runner.Name(), units)
	if i := slices.Index(notStarted, true); i >= 0 && report.Result == qualityreview.ResultSkipped {
		report.Reason += "; " + units[i].Reason
	}
	return report
}

// applyDispatch sets the reviewers' model and parallel bound on an adapter with
// the PrepareRunRoot hook. On any other adapter it changes nothing. A bound that
// cannot be read ends the whole review skipped.
func (q *qualityRun) applyDispatch(cfg *config.Config) {
	if _, ok := q.Runner.(adapters.RunRootPreparer); !ok {
		return
	}
	q.Model = config.ResolveReviewModel(cfg, qualityReviewSkill, os.Getenv)
	if e, ok := q.Runner.(interface {
		EndpointConcurrency(adapters.RunOptions) (int, error)
	}); ok {
		n, err := e.EndpointConcurrency(adapters.RunOptions{WorktreeDir: q.Root, Model: q.Model})
		if err != nil {
			q.Resolve = fmt.Errorf("the endpoint's max_concurrency could not be read: %w", err)
		}
		q.MaxParallel = n
	}
}

// trustedQualitySkill returns the SKILL.md the units are read from: --skill
// when given, else the dispatched stage's exported NIGHTGAUGE_SKILL_DIR. The
// change under review can edit anything in the worktree, its own reviewer
// matrix included, so a copy that resolves inside root is refused and the
// review is skipped. There is no fallback to the worktree's source copy.
func trustedQualitySkill(root, flag string) (string, error) {
	p := flag
	if p == "" {
		dir := os.Getenv("NIGHTGAUGE_SKILL_DIR")
		if dir == "" {
			return "", errors.New("no trusted skill copy: NIGHTGAUGE_SKILL_DIR is unset")
		}
		p = filepath.Join(dir, "SKILL.md")
	}
	resolved, err := filepath.EvalSymlinks(p)
	if err != nil {
		return "", fmt.Errorf("no trusted skill copy: %w", err)
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", fmt.Errorf("no trusted skill copy: %w", err)
	}
	if rel, err := filepath.Rel(realRoot, resolved); err == nil &&
		rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("no trusted skill copy: %s is inside the worktree under review", p)
	}
	return resolved, nil
}

func reviewQualityCmd() *cobra.Command {
	var (
		issue                int
		workdir, base, skill string
	)
	cmd := &cobra.Command{
		Use:   "quality",
		Short: "Fan feature-dev's Phase 5 reviewer units out through the stage's adapter (#2850)",
		Long: `Reads the units and judge from feature-dev's orchestration frontmatter in a
trusted copy outside the worktree (--skill, else $NIGHTGAUGE_SKILL_DIR/SKILL.md),
spawns one read-only reviewer per unit concurrently (at most the endpoint's
max_concurrency on opencode), merges their findings and writes
quality-review-{N}.json. A unit whose paths: match no changed file is skipped.
With no trusted copy, or on an adapter without a tool loop, nothing is spawned
and the result is skipped. See docs/WORKFLOW_ORCHESTRATION.md.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx, cancel := reviewContext(cmd.Context(), qualityReviewTimeout)
			defer cancel()
			root, err := gateWorkdir(workdir)
			if err != nil {
				return err
			}
			cfg, err := config.Load(root)
			if err != nil {
				return err
			}
			q := qualityRun{Root: root, Issue: issue, Base: base, Spawn: spawnReview, Stderr: os.Stderr}
			q.Adapter = config.ResolveStageAdapter(cfg, qualityReviewSkill, os.Getenv).Adapter
			q.Runner, q.Resolve = adapters.NewRegistry().Resolve("", q.Adapter)
			q.applyDispatch(cfg)
			if path, err := trustedQualitySkill(root, skill); err != nil {
				q.SkillErr = err
			} else {
				q.Skill, q.SkillErr = os.ReadFile(path)
			}
			report := runQualityReview(ctx, q)
			report.CreatedAt = time.Now().UTC().Format(time.RFC3339)
			data, err := json.MarshalIndent(report, "", "  ")
			if err != nil {
				return err
			}
			name := fmt.Sprintf("quality-review-%d.json", issue)
			if _, err := layout.WriteClassFile(root, layout.ClassPipeline, name, bytes.NewReader(data)); err != nil {
				return err
			}
			return printJSON(report)
		},
	}
	cmd.Flags().IntVar(&issue, "issue", 0, "Issue number (required)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	cmd.Flags().StringVar(&base, "base", "main", "Base branch the diff is taken against (origin/<base>)")
	cmd.Flags().StringVar(&skill, "skill", "", "SKILL.md to read units from; must be outside the worktree (default: $NIGHTGAUGE_SKILL_DIR/SKILL.md)")
	_ = cmd.MarkFlagRequired("issue")
	return cmd
}
