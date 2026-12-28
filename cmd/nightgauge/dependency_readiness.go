package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
)

// dependencyChecker answers "does a dependency hold this issue back?" (#4501).
// A nil reason means none does. An issue the
// scan does not see at all gets the reason not-on-board. An error means the dependencies could not be
// read, which is never "eligible".
type dependencyChecker interface {
	hold(ctx context.Context, owner, repo string, number int) (*orchestrator.SkipReason, error)
}

// graphDependencyChecker answers from the scheduler's own evaluator over the
// cross-repo graph. The graph is built on first use and once per command; a
// build error is remembered, so it is not retried per issue.
type graphDependencyChecker struct {
	build     func(ctx context.Context) (*orchestrator.DependencyEvaluator, *depgraph.Graph, error)
	built     bool
	evaluator *orchestrator.DependencyEvaluator
	graph     *depgraph.Graph
	err       error
}

func (c *graphDependencyChecker) hold(ctx context.Context, owner, repo string, number int) (*orchestrator.SkipReason, error) {
	if !c.built {
		c.built = true
		c.evaluator, c.graph, c.err = c.build(ctx)
	}
	ref := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	if c.err != nil {
		return nil, fmt.Errorf("read the dependencies of %s: %w", ref, c.err)
	}
	key, ok := graphKeyFold(c.graph, ref)
	if !ok {
		// The boards were read, and this issue is not an open item of any. The
		// placement read also counts closed issues and archived items, which
		// the scan never sees.
		return &orchestrator.SkipReason{
			Code:   orchestrator.SkipNotOnBoard,
			Detail: "not among the open items the scheduler reads from the board; the issue is closed, or its board item is archived",
			Remedy: "reopen the issue, or restore its archived board item",
		}, nil
	}
	if unread, failed := c.evaluator.UnreadBody(key); failed {
		return nil, fmt.Errorf("read the dependencies of %s: the text of %s could not be read", ref, unread)
	}
	if h, held := c.evaluator.Hold(key); held {
		reason := h.SkipReason()
		return &reason, nil
	}
	return nil, nil
}

// graphKeyFold returns the graph's own spelling of a node key: --repo is typed
// by a person, and GitHub names are case-insensitive.
func graphKeyFold(g *depgraph.Graph, ref string) (string, bool) {
	if _, ok := g.Nodes[ref]; ok {
		return ref, true
	}
	for key := range g.Nodes {
		if strings.EqualFold(key, ref) {
			return key, true
		}
	}
	return "", false
}

// newGraphDependencyChecker wires the checker to GitHub: the repositories
// `autonomous run` scans plus target, with the scheduler's own resolvers. markers is the gate the
// validation marker is read through. numbers are the only issues of target that
// will be asked about, which keeps the lookups to their dependencies; empty
// means any issue.
func newGraphDependencyChecker(client *gh.Client, markers orchestrator.TrustedCommentReader, cfg *config.Config, target depgraph.RepoConfig, numbers []int) *graphDependencyChecker {
	return &graphDependencyChecker{build: func(ctx context.Context) (*orchestrator.DependencyEvaluator, *depgraph.Graph, error) {
		workdir, err := os.Getwd()
		if err != nil {
			return nil, nil, err
		}
		repos := eligibilityGraphRepos(cfg, target)
		if len(repos) == 0 {
			return nil, nil, errors.New("no repository with a project board to read")
		}
		graph, err := depgraph.BuildGraph(ctx, client, repos, workspaceRepoAliases(workdir, repos))
		if err != nil {
			return nil, nil, fmt.Errorf("build graph: %w", err)
		}
		var scope []string
		for _, n := range numbers {
			ref := depgraph.NodeID{Repo: target.FullName(), Number: n}.String()
			if key, ok := graphKeyFold(graph, ref); ok {
				ref = key
			}
			scope = append(scope, ref)
		}
		issueSvc := gh.NewIssueService(client)
		evaluator := orchestrator.NewDependencyEvaluator(ctx, graph,
			func(ctx context.Context, keys []string) map[string]string {
				return orchestrator.ResolveIssueStatesByKey(ctx, issueSvc, keys)
			},
			func(ctx context.Context, known map[string][]string, unknown []string) map[string]orchestrator.ValidationState {
				return orchestrator.ResolveValidationByKey(ctx, issueSvc, markers, issueSvc, known, unknown)
			},
			buildAutonomousConfig(cfg, autonomousConfigOverrides{}).DisableEpicBlockedByCascade, scope...)
		return evaluator, graph, nil
	}}
}

// eligibilityGraphRepos is the repository set `autonomous run` scans, plus
// target when it is not in it. A repository without a board has no items.
func eligibilityGraphRepos(cfg *config.Config, target depgraph.RepoConfig) []depgraph.RepoConfig {
	var detected []depgraph.RepoConfig
	if cfg != nil && cfg.Owner != "" {
		detected = autoDetectRepos(cfg, cfg.Owner, cfg.ProjectNumber)
	}
	if len(detected) == 0 {
		fmt.Fprintf(os.Stderr, "note: found no repositories beside this checkout, so only the board of %s is read; "+
			"a dependency of an epic on another board is not seen\n", target.FullName())
	}
	return withTargetRepo(detected, target)
}

func withTargetRepo(detected []depgraph.RepoConfig, target depgraph.RepoConfig) []depgraph.RepoConfig {
	var repos []depgraph.RepoConfig
	found := false
	for _, rc := range detected {
		if rc.Project == 0 {
			continue
		}
		found = found || strings.EqualFold(rc.FullName(), target.FullName())
		repos = append(repos, rc)
	}
	if !found && target.Project != 0 {
		repos = append(repos, target)
	}
	return repos
}
