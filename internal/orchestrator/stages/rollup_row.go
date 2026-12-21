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

// These are package functions, not exported methods, on purpose: the CLI links
// text/template, so the linker keeps every exported method of a reachable type
// whether or not it is called, and five of them on RollupRow (with the promoted
// wrappers on every struct embedding it) pushed the linux/amd64 release binary
// over its 30 MiB stripped-size limit (docs/RELEASE_BINARIES.md).

// isStatusContext reports whether the row is a commit status. A row without
// __typename that has a state but no conclusion is treated as one.
func (r RollupRow) isStatusContext() bool {
	if r.TypeName != "" {
		return r.TypeName == "StatusContext"
	}
	return r.State != "" && r.Conclusion == ""
}

// RollupRowLabel names the row for messages: a check run's name, else a
// status's context.
func RollupRowLabel(r RollupRow) string {
	if r.Name != "" {
		return r.Name
	}
	if r.Context != "" {
		return r.Context
	}
	return "<unnamed>"
}

// RollupRowVerdict classifies one row: a commit status by its state, a check
// run by its conclusion.
func RollupRowVerdict(r RollupRow) RollupVerdict {
	if r.isStatusContext() {
		switch strings.ToUpper(r.State) {
		case "SUCCESS":
			return RollupGreen
		case "FAILURE", "ERROR":
			return RollupFailed
		default:
			// PENDING / EXPECTED / empty — not reported yet.
			return RollupPending
		}
	}
	switch strings.ToUpper(r.Conclusion) {
	case "FAILURE", "ERROR", "CANCELLED", "TIMED_OUT", "STARTUP_FAILURE", "ACTION_REQUIRED":
		return RollupFailed
	case "SUCCESS", "NEUTRAL", "SKIPPED":
		return RollupGreen
	default:
		// "" / PENDING / QUEUED / IN_PROGRESS / EXPECTED / WAITING — in flight.
		return RollupPending
	}
}

// RollupRowFailing is the narrow failing predicate: FAILURE/ERROR, read from
// state for a commit status, conclusion otherwise.
func RollupRowFailing(r RollupRow) bool {
	v := r.Conclusion
	if r.isStatusContext() {
		v = r.State
	}
	v = strings.ToUpper(v)
	return v == "FAILURE" || v == "ERROR"
}

// projected maps the row onto PRStatusCheckRow. A CheckRun passes through
// unchanged. A StatusContext carries its context as Name and its upper-cased
// state as Conclusion, with PENDING/EXPECTED/empty mapped to "" (in flight).
func (r RollupRow) projected() PRStatusCheckRow {
	if !r.isStatusContext() {
		return PRStatusCheckRow{Name: r.Name, Conclusion: r.Conclusion}
	}
	state := strings.ToUpper(r.State)
	switch state {
	case "PENDING", "EXPECTED":
		state = ""
	}
	return PRStatusCheckRow{Name: r.Context, Conclusion: state}
}
