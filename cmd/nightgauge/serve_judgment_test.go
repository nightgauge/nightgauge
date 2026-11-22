package main

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

func TestJudgmentProviderReadsTheAnswerTheRunWrote(t *testing.T) {
	root := layouttest.Repo(t)
	var got adapters.RunOptions
	p := spawnJudgmentProvider{root: root, spawn: func(_ context.Context, _ adapters.SkillRunner, opts adapters.RunOptions, _ string) error {
		got = opts
		// The prompt names the file; the run writes its answer there.
		i := strings.LastIndex(opts.Prompt, "Write the JSON object to ")
		path := strings.TrimSpace(opts.Prompt[i+len("Write the JSON object to "):])
		return os.WriteFile(path, []byte(`{"decision":"leave_for_owner"}`), 0o600)
	}}
	data, err := p.Decide(context.Background(), "unclassified_failure-octocat-acme-1", "## Event\n\n{}")
	if err != nil || !strings.Contains(string(data), "leave_for_owner") {
		t.Fatalf("Decide = %q, %v", data, err)
	}
	if len(got.AllowedTools) != 1 || got.AllowedTools[0] != "Write" || got.MaxTurns != judgmentMaxTurns {
		t.Errorf("run options = tools %v turns %d, want only Write and a bounded turn count", got.AllowedTools, got.MaxTurns)
	}
	if got.WorktreeDir == root || strings.HasPrefix(got.WorktreeDir, root) {
		t.Errorf("the run's working directory %s is inside the workspace", got.WorktreeDir)
	}
	if _, err := os.Stat(got.WorktreeDir); !os.IsNotExist(err) {
		t.Errorf("the run's temporary directory was left behind (%v)", err)
	}
}

func TestJudgmentProviderDistrustsAnAnswerFromAFailedRun(t *testing.T) {
	p := spawnJudgmentProvider{root: layouttest.Repo(t), spawn: func(_ context.Context, _ adapters.SkillRunner, opts adapters.RunOptions, _ string) error {
		i := strings.LastIndex(opts.Prompt, "Write the JSON object to ")
		path := strings.TrimSpace(opts.Prompt[i+len("Write the JSON object to "):])
		_ = os.WriteFile(path, []byte(`{"decision":"release_with_steer"`), 0o600)
		return errors.New("timed out")
	}}
	if _, err := p.Decide(context.Background(), "k", "ctx"); err == nil {
		t.Error("an answer written by a run that then failed must not be used")
	}
}

func TestJudgmentProviderWithNoAnswerIsAnError(t *testing.T) {
	p := spawnJudgmentProvider{root: layouttest.Repo(t), spawn: func(context.Context, adapters.SkillRunner, adapters.RunOptions, string) error {
		return errors.New("adapter exited 1")
	}}
	if _, err := p.Decide(context.Background(), "k", "ctx"); err == nil || !strings.Contains(err.Error(), "adapter exited 1") {
		t.Errorf("err = %v, want the spawn failure named", err)
	}
}
