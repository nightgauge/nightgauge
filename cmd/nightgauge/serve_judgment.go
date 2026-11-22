package main

// The judgment stage's model call (#3477 Part D). internal/judgment builds the
// bounded context and validates the answer; this provider is the one place a
// model is called, through the same adapter spawn the quality review uses.

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/judgment"
	"github.com/nightgauge/nightgauge/internal/layout"
)

// judgmentStageName resolves the adapter (pipeline.stage_adapters.judgment,
// else the global default) and names the run in logs.
const judgmentStageName = "judgment"

// judgmentTimeout bounds one judgment call.
const judgmentTimeout = 5 * time.Minute

// judgmentMaxTurns is enough to write one file; the context is in the prompt.
const judgmentMaxTurns = 3

// spawnJudgmentProvider makes one fresh adapter run per event: no session is
// reused, so no history can accumulate between events.
type spawnJudgmentProvider struct {
	root   string
	runner adapters.SkillRunner
	spawn  reviewSpawn
}

// Decide implements judgment.Provider. The run's working directory is a fresh
// temporary directory holding nothing but where the answer goes, so the one
// tool it has (Write) has nothing of the workspace's in reach, and no earlier
// event's answer can be read as this one's.
func (p spawnJudgmentProvider) Decide(ctx context.Context, key, bounded string) ([]byte, error) {
	dir, err := os.MkdirTemp("", "nightgauge-judgment-")
	if err != nil {
		return nil, fmt.Errorf("judgment work directory: %w", err)
	}
	defer os.RemoveAll(dir)
	out := filepath.Join(dir, "answer.json")
	logDir, err := layout.CloneLogsDir(p.root)
	if err == nil {
		err = os.MkdirAll(logDir, 0o700)
	}
	if err != nil {
		// A workspace root that is not a checkout has no clone log directory.
		logDir = os.TempDir()
	}
	logPath := filepath.Join(logDir, fmt.Sprintf("judgment-%s.log", key))
	ctx, cancel := context.WithTimeout(ctx, judgmentTimeout)
	defer cancel()
	spawnErr := p.spawn(ctx, p.runner, adapters.RunOptions{
		WorktreeDir:  dir,
		Stage:        judgmentStageName,
		AllowedTools: []string{"Write"},
		Prompt:       judgment.Prompt(bounded, out),
		MaxTurns:     judgmentMaxTurns,
	}, logPath)
	data, err := os.ReadFile(out)
	if err != nil {
		return nil, fmt.Errorf("no answer written (spawn: %v, see %s): %w", spawnErr, logPath, err)
	}
	if spawnErr != nil {
		return nil, fmt.Errorf("the judgment run failed after writing an answer, which is not trusted (see %s): %w", logPath, spawnErr)
	}
	return data, nil
}

// newJudgmentProvider resolves the adapter for the judgment stage. It returns
// nil when the adapter does not resolve or has no tool loop, and the reason.
func newJudgmentProvider(cfg *config.Config, root string) (judgment.Provider, error) {
	name := config.ResolveStageAdapter(cfg, judgmentStageName, os.Getenv).Adapter
	runner, err := adapters.NewRegistry().Resolve("", name)
	if err != nil {
		return nil, err
	}
	if !runner.Agentic() {
		return nil, fmt.Errorf("adapter %s has no tool loop to write the decision", runner.Name())
	}
	return spawnJudgmentProvider{root: root, runner: runner, spawn: spawnReview}, nil
}
