package main

// The judgment stage's defect filer (#3477 Part D): it runs the existing
// follow-up materializer (`nightgauge followup materialize`) for the one
// record a file_defect wrote, under the same gate, trust check and dedupe.

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/filing"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout"
)

// judgmentDefectFiler implements orchestrator.DefectFiler.
type judgmentDefectFiler struct {
	client clientResolver
	// forge builds the materializer's forge and answers whether the issue's
	// author is trusted; nil uses GitHub.
	forge func(ctx context.Context, root, owner, name string, issue int, gate filing.Gate) (followup.Filer, bool, error)
}

// FileDefect files the one record and returns the issue it became: created,
// folded into or already open. Every other outcome is an error, so the
// decision becomes an owner card and is never reported as acted. The record is
// consumed as the materializer consumes it.
func (f judgmentDefectFiler) FileDefect(ctx context.Context, root, repo string, issue int, id string) (int, error) {
	owner, name := splitRepo("", repo)
	if owner == "" || name == "" {
		return 0, fmt.Errorf("%q is not an owner/name repository", repo)
	}
	dir, err := layout.PipelineStateDir(root)
	if err != nil {
		return 0, err
	}
	capture, err := discoveredwork.Load(dir, issue)
	if err != nil {
		return 0, err
	}
	if capture == nil {
		return 0, fmt.Errorf("no discovered-work capture for #%d", issue)
	}
	i := slices.IndexFunc(capture.Records, func(r discoveredwork.Record) bool { return r.ID == id })
	if i < 0 {
		return 0, fmt.Errorf("no discovered-work record %s for #%d", id, issue)
	}
	only := *capture
	only.Records = []discoveredwork.Record{capture.Records[i]}

	gate := filing.ResolveGate(root)
	build := f.forge
	if build == nil {
		build = f.githubForge
	}
	var filer followup.Filer
	var trusted bool
	if gate.Files() {
		if filer, trusted, err = build(ctx, root, owner, name, issue, gate); err != nil {
			return 0, err
		}
	}
	res, matErr := followup.Materialize(ctx, &only, gate, trusted, followup.LoadTracking(dir, issue), filer)
	if res != nil {
		consumeErr := discoveredwork.Consume(dir, issue, func(r discoveredwork.Record) bool {
			return r.ID != id || !res.Consumed(id)
		})
		if consumeErr != nil {
			// The marker makes a second materialization idempotent, so this
			// does not undo a filing.
			matErr = errors.Join(matErr, fmt.Errorf("consume %s: %w", id, consumeErr))
		}
	}
	if res != nil {
		for _, it := range res.Items {
			if it.ID != id {
				continue
			}
			switch it.Outcome {
			case followup.OutcomeFiled, followup.OutcomeFolded, followup.OutcomeDeduped:
				if it.IssueNumber > 0 {
					return it.IssueNumber, nil
				}
			case followup.OutcomeAlreadyExists:
				// A marker on a closed issue, or in the parent itself, tracks nothing new.
				if it.IssueNumber > 0 && it.IssueNumber != issue && it.Detail == "" {
					return it.IssueNumber, nil
				}
			}
			if matErr != nil {
				return 0, matErr
			}
			why := it.Detail
			if it.Outcome == followup.OutcomeWouldFile {
				why = res.Reason
			}
			if why == "" {
				why = "no issue was created"
			}
			return 0, fmt.Errorf("not filed (%s): %s", it.Outcome, why)
		}
	}
	if matErr != nil {
		return 0, matErr
	}
	return 0, errors.New("not filed: the materializer decided nothing")
}

func (f judgmentDefectFiler) githubForge(ctx context.Context, root, owner, name string, issue int, _ filing.Gate) (followup.Filer, bool, error) {
	if f.client == nil {
		return nil, false, errors.New("no GitHub client resolver")
	}
	client, err := f.client(ctx, owner, name)
	if err != nil {
		return nil, false, fmt.Errorf("create GitHub client: %w", err)
	}
	cfg, err := config.Load(root)
	if err != nil {
		return nil, false, fmt.Errorf("load the configuration of %s/%s: %w", owner, name, err)
	}
	// The repository's own board: never a sibling's by default (#3232).
	project, err := resolveProjectNumber(cfg, false, cfg.ProjectNumber, owner, name, root)
	if err != nil {
		return nil, false, fmt.Errorf("resolve the board of %s/%s: %w", owner, name, err)
	}
	filer := followup.NewGitHubFiler(client, owner, name, project, gh.ParseOwnerType(cfg.OwnerType))
	return filer, followup.AuthorTrusted(ctx, client, root, owner, name, issue), nil
}
