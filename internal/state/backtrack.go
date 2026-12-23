package state

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"
)

// BacktrackEvent is one backward stage transition a run took (#3081). It
// lives on RuntimeState and is copied to V2RunRecord.Backtracks, so retry
// analysis reads it from durable history instead of the extension's
// PipelineState, which is rebuilt from Go snapshots and dropped it.
type BacktrackEvent struct {
	FromStage  string `json:"from_stage"`
	ToStage    string `json:"to_stage"`
	SignalType string `json:"signal_type,omitempty"`
	Reason     string `json:"reason,omitempty"`
	At         string `json:"at"`
}

// Bounds on what a run's backtrack list may hold (#3081). The list reaches
// the durable run record, and pipeline.recordBacktrack lets a local process
// append to it, so it is capped: a run past MaxBacktracks has looped far
// beyond any backtrack limit, and the first entries already say so.
const (
	MaxBacktracks          = 64
	maxBacktrackSignalLen  = 128
	maxBacktrackReasonRune = 1024
)

// RecordBacktrack appends one backtrack to the run and un-books the stages the
// rewind will repeat. A blank from or to stage records nothing: a backtrack
// names both ends. The signal type and reason are clipped, and nothing is
// appended past MaxBacktracks.
//
// Every completed stage from to up to and including from moves to
// SupersededStages (#2844), so a snapshot saved before those stages start
// again does not claim their work is done. StageErrors is untouched: a failed
// stage stays failed until an attempt of it succeeds (#407). PhaseHistory is
// untouched too: BeginStage displaces it if the stage really starts again.
func (rs *RuntimeState) RecordBacktrack(from, to, signalType, reason string, at time.Time) {
	if from == "" || to == "" {
		return
	}
	rs.mu.Lock()
	defer rs.mu.Unlock()
	// Ahead of the cap: a full event list must not leave stages complete.
	rs.supersedeRewoundLocked(from, to)
	if len(rs.Backtracks) >= MaxBacktracks {
		return
	}
	rs.Backtracks = append(rs.Backtracks, BacktrackEvent{
		FromStage:  from,
		ToStage:    to,
		SignalType: clipHistoryRunes(signalType, maxBacktrackSignalLen),
		Reason:     clipHistoryRunes(reason, maxBacktrackReasonRune),
		At:         at.UTC().Format(time.RFC3339),
	})
}

// supersedeRewoundLocked un-books every completed stage in [to..from] of
// AllPipelineStages. A target after the origin is a fast-forward, which repeats
// nothing, and an unknown stage name has no range; both un-book nothing. The
// caller holds rs.mu.
func (rs *RuntimeState) supersedeRewoundLocked(from, to string) {
	fromIdx := slices.Index(AllPipelineStages, PipelineStage(from))
	toIdx := slices.Index(AllPipelineStages, PipelineStage(to))
	if fromIdx < 0 || toIdx < 0 || toIdx > fromIdx {
		return
	}
	rewound := AllPipelineStages[toIdx : fromIdx+1]
	rs.supersedeCompletedLocked(func(s PipelineStage) bool { return slices.Contains(rewound, s) })
}

// IsPipelineStage reports whether s names one of AllPipelineStages.
func IsPipelineStage(s string) bool {
	for _, st := range AllPipelineStages {
		if string(st) == s {
			return true
		}
	}
	return false
}

// readPlannedFiles returns planning-<N>.json's files_to_create and
// files_to_modify, in that order, or nil when the file is absent, unreadable
// or names neither list (#3081). The run record carries the list, because the
// planning context is pruned per clone and plan fidelity was lost with it.
func readPlannedFiles(repoRoot string, issue int) []string {
	if repoRoot == "" || issue <= 0 {
		return nil
	}
	dir, err := PipelineStateDir(repoRoot)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(filepath.Join(dir, "planning-"+strconv.Itoa(issue)+".json"))
	if err != nil {
		return nil
	}
	var ctx struct {
		FilesToCreate []string `json:"files_to_create"`
		FilesToModify []string `json:"files_to_modify"`
	}
	if json.Unmarshal(data, &ctx) != nil {
		return nil
	}
	files := make([]string, 0, len(ctx.FilesToCreate)+len(ctx.FilesToModify))
	files = append(files, ctx.FilesToCreate...)
	files = append(files, ctx.FilesToModify...)
	if len(files) == 0 {
		return nil
	}
	return files
}
