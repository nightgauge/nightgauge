package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/state"
)

const usageRunID = "01890a5d-ac96-774b-bcce-b302099a8059"

// claudeReviewer is fakeReviewer under a claude adapter's name, whose output is
// a claude stream.
type claudeReviewer struct{ fakeReviewer }

func (claudeReviewer) Name() string { return "claude" }

func claudeStream(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../internal/execution/testdata/claude_stream_real_capture.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func usageRows(t *testing.T, root string) []state.ReviewUsage {
	t.Helper()
	rows, err := state.ReviewUsageForRun(root, usageRunID)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

// The independent reviewer's cost is booked to the run however it ended, and
// not at all when no process ran.
func TestRunReviewRecordsWhatTheReviewerCost(t *testing.T) {
	stream := claudeStream(t)
	for name, tc := range map[string]struct {
		output     []byte
		err        error
		want       bool
		wantFailed bool
	}{
		"finished":            {stream, nil, true, false},
		"ended with an error": {stream, errors.New("exit status 1"), true, true},
		"refused":             {nil, &notStartedError{errors.New("no model")}, false, false},
		"never started":       {[]byte{}, errors.New("executable file not found"), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(adapters.RunIDEnvVar, usageRunID)
			s := reviewRepo(t)
			ctx := context.Background()
			p, err := prepareReview(ctx, s, true)
			if err != nil {
				t.Fatal(err)
			}
			spawn := func(_ context.Context, _ adapters.SkillRunner, _ adapters.RunOptions, logPath string) error {
				if tc.output != nil {
					if err := os.WriteFile(logPath, tc.output, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				return tc.err
			}
			if _, err := runReview(ctx, s, claudeReviewer{fakeReviewer{agentic: true}}, p, spawn); err != nil {
				t.Fatal(err)
			}
			rows := usageRows(t, s.Root)
			if !tc.want {
				if len(rows) != 0 {
					t.Fatalf("rows = %+v, want none", rows)
				}
				return
			}
			if len(rows) != 1 {
				t.Fatalf("rows = %+v, want one", rows)
			}
			r := rows[0]
			if r.Reviewer != "independent" || r.Stage != "feature-validate" || r.Issue != 7 || r.Adapter != "claude" ||
				r.CostUSD != 0.0107762 || r.CostSource != state.CostSourceNative || r.Failed != tc.wantFailed {
				t.Errorf("row = %+v", r)
			}
			if r.Model == "" || r.Input == 0 || r.Output == 0 || r.CacheRead == 0 || r.CacheCreation == 0 {
				t.Errorf("a pool or the model is missing: %+v", r)
			}
		})
	}
}

// Every quality reviewer is booked under its unit's name.
func TestQualityReviewRecordsWhatEachUnitCost(t *testing.T) {
	t.Setenv(adapters.RunIDEnvVar, usageRunID)
	stream := claudeStream(t)
	q, _ := qualityFixture(t)
	q.Runner = claudeReviewer{fakeReviewer{agentic: true}}
	q.Stderr = &bytes.Buffer{}
	q.Spawn = func(_ context.Context, _ adapters.SkillRunner, _ adapters.RunOptions, logPath string) error {
		return os.WriteFile(logPath, stream, 0o600)
	}
	report := runQualityReview(context.Background(), q)

	var units, booked []string
	for _, u := range report.Units {
		units = append(units, u.ID)
	}
	for _, r := range usageRows(t, q.Root) {
		booked = append(booked, r.Reviewer)
		if r.Stage != "feature-dev" || r.CostUSD != 0.0107762 {
			t.Errorf("row = %+v", r)
		}
	}
	slices.Sort(units)
	slices.Sort(booked)
	if len(units) != 6 || !slices.Equal(units, booked) {
		t.Errorf("booked %v, want one row per unit %v", booked, units)
	}
}
