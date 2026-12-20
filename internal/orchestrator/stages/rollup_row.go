package stages

import "strings"

// RollupRow is one decoded statusCheckRollup entry. The rollup is a union: a
// CheckRun carries name/conclusion, while a StatusContext (a commit status
// such as `cla`) carries context/state and no conclusion (#3026, #4272). Both
// the merge stage's decoder and the recovery package classify rows through
// this one type.
type RollupRow struct {
	TypeName   string `json:"__typename"`
	Name       string `json:"name"`
	Conclusion string `json:"conclusion"`
	Context    string `json:"context"`
	State      string `json:"state"`
}

// RollupVerdict classifies one rollup row, or the aggregate of a rollup.
type RollupVerdict int

const (
	// RollupPending means the row has not reported yet.
	RollupPending RollupVerdict = iota
	// RollupGreen means the row passed (or was neutral/skipped).
	RollupGreen
	// RollupFailed means the row failed.
	RollupFailed
)

// IsStatusContext reports whether the row is a commit status. A row without
// __typename that has a state but no conclusion is treated as one.
func (r RollupRow) IsStatusContext() bool {
	if r.TypeName != "" {
		return r.TypeName == "StatusContext"
	}
	return r.State != "" && r.Conclusion == ""
}

// Label names the row for messages: a check run's name, else a status's context.
func (r RollupRow) Label() string {
	if r.Name != "" {
		return r.Name
	}
	if r.Context != "" {
		return r.Context
	}
	return "<unnamed>"
}

// Verdict classifies one row: a commit status by its state, a check run by
// its conclusion.
func (r RollupRow) Verdict() RollupVerdict {
	if r.IsStatusContext() {
		switch norm(r.State) {
		case "SUCCESS":
			return RollupGreen
		case "FAILURE", "ERROR":
			return RollupFailed
		default:
			// PENDING / EXPECTED / empty — not reported yet.
			return RollupPending
		}
	}
	switch norm(r.Conclusion) {
	case "FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "STARTUP_FAILURE", "ACTION_REQUIRED":
		return RollupFailed
	case "SUCCESS", "NEUTRAL", "SKIPPED":
		return RollupGreen
	default:
		// "" / PENDING / QUEUED / IN_PROGRESS / EXPECTED / WAITING — in flight.
		return RollupPending
	}
}

// IsFailing is the narrow failing predicate: FAILURE/ERROR, read from state
// for a commit status, conclusion otherwise.
func (r RollupRow) IsFailing() bool {
	v := r.Conclusion
	if r.IsStatusContext() {
		v = r.State
	}
	v = norm(v)
	return v == "FAILURE" || v == "ERROR"
}

// Projected maps the row onto PRStatusCheckRow. A CheckRun passes through
// unchanged. A StatusContext carries its context as Name and its upper-cased
// state as Conclusion, with PENDING/EXPECTED/empty mapped to "" (in flight).
func (r RollupRow) Projected() PRStatusCheckRow {
	if !r.IsStatusContext() {
		return PRStatusCheckRow{Name: r.Name, Conclusion: r.Conclusion}
	}
	state := norm(r.State)
	switch state {
	case "PENDING", "EXPECTED":
		state = ""
	}
	return PRStatusCheckRow{Name: r.Context, Conclusion: state}
}

// norm normalizes a rollup state or conclusion for comparison.
func norm(v string) string { return strings.ToUpper(strings.TrimSpace(v)) }
