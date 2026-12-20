package ipc

// The admission gate's IPC side (#3477 Part A): pipeline.admit for the starts
// the extension performs itself, the gate check of the starts this server
// performs, and the runs this server knows are live.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"time"

	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/runstate"
)

// admitRepoSlug is an owner/name slug.
var admitRepoSlug = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$`)

// handlePipelineAdmit admits and reserves one top-level start in the
// extension. A refusal is an answer with a reason; an error blocks the start
// as well. A start that passed queue.dequeueIndependent does not ask again.
func (s *Server) handlePipelineAdmit(_ context.Context, params json.RawMessage) (interface{}, error) {
	var p PipelineAdmitParams
	if err := json.Unmarshal(params, &p); err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	if p.IssueNumber <= 0 {
		return nil, errors.New("pipeline.admit: issueNumber must be positive")
	}
	if p.Repo != "" && !admitRepoSlug.MatchString(p.Repo) {
		return nil, errors.New("pipeline.admit: repo must be an owner/name slug")
	}
	// Without an autonomous scheduler this daemon has no self-update, so it
	// has no hold to enforce.
	if s.autonomousScheduler == nil {
		return PipelineAdmitResult{Admitted: true}, nil
	}
	err := s.autonomousScheduler.ReserveRun(p.Repo, p.IssueNumber)
	if errors.Is(err, orchestrator.ErrAdmissionHeld) {
		return PipelineAdmitResult{Reason: err.Error()}, nil
	}
	if err != nil {
		return nil, err
	}
	return PipelineAdmitResult{Admitted: true}, nil
}

// admitRun reserves a start this server performs.
func (s *Server) admitRun(repo string, issue int) (release func(), err error) {
	if s.autonomousScheduler == nil {
		return func() {}, nil
	}
	return s.autonomousScheduler.AdmitRun(repo, issue)
}

// liveRuns lists the runs this server knows are live: registry entries that
// RunningPipelinesSnapshot would not call stale, entries whose stage child is
// still alive (an interactive stage is silent for longer than a lease), and
// stages waiting on the bridge. An orphan is neither, so it wedges no drain.
func (s *Server) liveRuns() []orchestrator.RunRef {
	type row struct {
		entry *runEntry
		run   orchestrator.RunRef
		fresh bool
	}
	now := time.Now()
	s.runtimesMu.Lock()
	rows := make([]row, 0, len(s.activeRuntimes))
	for _, e := range s.activeRuntimes {
		if e == nil || e.terminal || e.abandoned {
			continue
		}
		rows = append(rows, row{
			entry: e,
			run:   orchestrator.RunRef{Repo: e.repo, Issue: e.issue},
			fresh: !e.lastSeen.IsZero() && now.Sub(e.lastSeen) < livenessWindow,
		})
	}
	s.runtimesMu.Unlock()

	var out []orchestrator.RunRef
	for _, r := range rows {
		rs := r.entry.rs
		if rs == nil {
			if r.fresh {
				out = append(out, r.run)
			}
			continue
		}
		if !r.fresh && !runstate.ProcessAlive(rs.StageChildPID()) {
			continue
		}
		if r.run.Repo == "" {
			r.run.Repo = rs.TargetRepo()
		}
		out = append(out, r.run)
	}
	if s.ipcRunner != nil {
		out = append(out, s.ipcRunner.pendingRuns()...)
	}
	return out
}
