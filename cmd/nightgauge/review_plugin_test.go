package main

import (
	"context"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
)

// Both reviewer commands start a claude reviewer with the plugin of the
// running build, as its stages do (#4571): the user's installed plugin can be
// newer than the binary it calls, and then blocks the reviewer's one write.
func TestReviewersLoadTheRunningBuildsPlugin(t *testing.T) {
	prev := claudePluginDirFor
	t.Cleanup(func() { claudePluginDirFor = prev })
	claudePluginDirFor = func(adapter string) string { return "/bundle/for/" + adapter }

	var mu sync.Mutex
	var dirs []string
	spawn := func(_ context.Context, _ adapters.SkillRunner, o adapters.RunOptions, _ string) error {
		mu.Lock()
		defer mu.Unlock()
		dirs = append(dirs, o.ClaudePluginDir)
		return nil
	}
	check := func(command string, want string) {
		t.Helper()
		if len(dirs) == 0 {
			t.Fatalf("%s started no reviewer", command)
		}
		for _, d := range dirs {
			if d != want {
				t.Errorf("%s: a reviewer loads plugin %q, want %q", command, d, want)
			}
		}
		dirs = nil
	}

	runner := claudeReviewer{fakeReviewer{agentic: true}}
	want := "/bundle/for/" + runner.Name()
	q, _ := qualityFixture(t)
	q.Runner, q.Spawn = runner, spawn
	runQualityReview(context.Background(), q)
	check("review quality", want)

	ctx := context.Background()
	s := reviewRepo(t)
	p, err := prepareReview(ctx, s, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runReview(ctx, s, runner, p, spawn); err != nil {
		t.Fatal(err)
	}
	check("review run", want)
}
