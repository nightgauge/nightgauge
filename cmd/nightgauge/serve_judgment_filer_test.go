package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/cmd/discoveredwork"
	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	"github.com/nightgauge/nightgauge/internal/filing"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

type defectForge struct {
	open      int
	folded    int
	created   int
	createErr error
}

func (f *defectForge) FindByMarker(context.Context, string) (followup.Found, error) {
	return followup.Found{}, nil
}
func (f *defectForge) ParentCriteria(context.Context, int) ([]string, error) { return nil, nil }
func (f *defectForge) FindOpenByTitle(context.Context, string) (int, string, error) {
	return f.open, "", nil
}
func (f *defectForge) HasComment(context.Context, int, string) (bool, error) { return true, nil }
func (f *defectForge) AddComment(context.Context, int, string) error         { return nil }
func (f *defectForge) FindOpenInSubsystem(context.Context, int, []string, string) (int, string, error) {
	return f.folded, "", nil
}
func (f *defectForge) AppendPart(context.Context, int, discoveredwork.Record) (string, error) {
	return "B", nil
}
func (f *defectForge) CreateIssue(context.Context, string, string, string, string, string) (int, string, error) {
	return f.created, "", f.createErr
}

// Acted only with an issue number; every refusal is an error, which becomes
// the owner card.
//
// BEHAVIOURAL RED-PROOF: return success for would-file and the closed-gate
// case reports a filing.
func TestJudgmentDefectFiler(t *testing.T) {
	fileMode := "follow_up_filing:\n  enabled: true\n  mode: file\n"
	for name, c := range map[string]struct {
		config  string
		forge   *defectForge
		trusted bool
		setup   error
		want    int
		kept    bool
	}{
		"created":          {fileMode, &defectForge{created: 90}, true, nil, 90, false},
		"folded":           {fileMode, &defectForge{folded: 91}, true, nil, 91, false},
		"already open":     {fileMode, &defectForge{open: 92}, true, nil, 92, false},
		"gate closed":      {"", &defectForge{created: 90}, true, nil, 0, false},
		"untrusted author": {fileMode, &defectForge{created: 90}, false, nil, 0, false},
		"create failed":    {fileMode, &defectForge{createErr: errors.New("HTTP 502")}, true, nil, 0, true},
		"no client":        {fileMode, nil, true, errors.New("no identity"), 0, true},
	} {
		t.Run(name, func(t *testing.T) {
			root := layouttest.Repo(t)
			if c.config != "" {
				path := filing.ConfigPath(root)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(c.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			dir, err := layout.PipelineStateDir(root)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			add := func(summary string) discoveredwork.Record {
				rec, _, err := discoveredwork.Append(dir, discoveredwork.Record{
					Summary: summary, Evidence: []string{"seen"}, SourceStage: "producer:judgment", IssueNumber: 7,
					SuggestedType: "bug", SuggestedPriority: "high", SuggestedSize: "S",
				}, time.Now())
				if err != nil {
					t.Fatal(err)
				}
				return rec
			}
			other := add("an unrelated record of the same issue")
			rec := add("gate flakes on a cold cache")

			f := judgmentDefectFiler{forge: func(context.Context, string, string, string, int, filing.Gate) (followup.Filer, bool, error) {
				if c.setup != nil {
					return nil, false, c.setup
				}
				return c.forge, c.trusted, nil
			}}
			got, err := f.FileDefect(context.Background(), root, "octocat/acme", 7, rec.ID)
			if got != c.want || (err == nil) != (c.want > 0) {
				t.Fatalf("FileDefect = %d, %v; want %d", got, err, c.want)
			}

			capture, err := discoveredwork.Load(dir, 7)
			if err != nil {
				t.Fatal(err)
			}
			left := map[string]bool{}
			if capture != nil {
				for _, r := range capture.Records {
					left[r.ID] = true
				}
			}
			if !left[other.ID] || left[rec.ID] != c.kept {
				t.Errorf("left %v, want the other record and kept=%v for this one", left, c.kept)
			}
		})
	}
}
