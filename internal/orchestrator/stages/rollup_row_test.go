package stages

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRollupRow_Verdict(t *testing.T) {
	cases := []struct {
		row     RollupRow
		want    RollupVerdict
		failing bool
	}{
		{RollupRow{Name: "a", Conclusion: "FAILURE"}, RollupFailed, true},
		{RollupRow{Name: "a", Conclusion: "ERROR"}, RollupFailed, true},
		{RollupRow{Name: "a", Conclusion: "CANCELLED"}, RollupFailed, false},
		{RollupRow{Name: "a", Conclusion: "TIMED_OUT"}, RollupFailed, false},
		{RollupRow{Name: "a", Conclusion: "STARTUP_FAILURE"}, RollupFailed, false},
		{RollupRow{Name: "a", Conclusion: "ACTION_REQUIRED"}, RollupFailed, false},
		{RollupRow{Name: "a", Conclusion: "SUCCESS"}, RollupGreen, false},
		{RollupRow{Name: "a", Conclusion: "success"}, RollupGreen, false},
		{RollupRow{Name: "a", Conclusion: "NEUTRAL"}, RollupGreen, false},
		{RollupRow{Name: "a", Conclusion: "SKIPPED"}, RollupGreen, false},
		{RollupRow{Name: "a", Conclusion: ""}, RollupPending, false},
		{RollupRow{Name: "a", Conclusion: "IN_PROGRESS"}, RollupPending, false},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "SUCCESS"}, RollupGreen, false},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "FAILURE"}, RollupFailed, true},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "ERROR"}, RollupFailed, true},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "PENDING"}, RollupPending, false},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "EXPECTED"}, RollupPending, false},
		{RollupRow{TypeName: "StatusContext", Context: "cla"}, RollupPending, false},
		{RollupRow{Context: "cla", State: "FAILURE"}, RollupFailed, true},
		{RollupRow{Context: "cla", State: "success"}, RollupGreen, false},
		{RollupRow{Context: "cla", State: " FAILURE "}, RollupFailed, true},
		// __typename wins over the state/conclusion fallback.
		{RollupRow{TypeName: "CheckRun", Name: "x", State: "FAILURE"}, RollupPending, false},
		// No typename, both state and conclusion: judged as a check run.
		{RollupRow{Name: "x", State: "FAILURE", Conclusion: "SUCCESS"}, RollupGreen, false},
	}
	for _, c := range cases {
		if got := c.row.Verdict(); got != c.want {
			t.Errorf("%+v: Verdict=%v want %v", c.row, got, c.want)
		}
		if got := c.row.IsFailing(); got != c.failing {
			t.Errorf("%+v: IsFailing=%v want %v", c.row, got, c.failing)
		}
	}
}

func TestRollupRow_Projected(t *testing.T) {
	cases := []struct {
		row  RollupRow
		want PRStatusCheckRow
	}{
		{RollupRow{Name: "ci", Conclusion: "FAILURE"}, PRStatusCheckRow{"ci", "FAILURE"}},
		{RollupRow{Name: "ci", Conclusion: "success"}, PRStatusCheckRow{"ci", "success"}},
		{RollupRow{Name: "ci"}, PRStatusCheckRow{"ci", ""}},
		{RollupRow{TypeName: "CheckRun", Name: " ci ", Conclusion: " SUCCESS"}, PRStatusCheckRow{" ci ", " SUCCESS"}},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "failure"}, PRStatusCheckRow{"cla", "FAILURE"}},
		{RollupRow{Context: "cla", State: " SUCCESS "}, PRStatusCheckRow{"cla", "SUCCESS"}},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "PENDING"}, PRStatusCheckRow{"cla", ""}},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "EXPECTED"}, PRStatusCheckRow{"cla", ""}},
		{RollupRow{TypeName: "StatusContext", Context: "cla", State: "ERROR"}, PRStatusCheckRow{"cla", "ERROR"}},
		{RollupRow{TypeName: "StatusContext", Context: "cla"}, PRStatusCheckRow{"cla", ""}},
		{RollupRow{TypeName: "CheckRun", Name: "x", State: "FAILURE"}, PRStatusCheckRow{"x", ""}},
	}
	for _, c := range cases {
		if got := c.row.Projected(); got != c.want {
			t.Errorf("%+v: Projected=%+v want %+v", c.row, got, c.want)
		}
	}
}

func TestRollupRow_Label(t *testing.T) {
	for row, want := range map[RollupRow]string{
		{Name: "ci", Context: "cla"}: "ci",
		{Context: "cla"}:             "cla",
		{}:                           "<unnamed>",
	} {
		if got := row.Label(); got != want {
			t.Errorf("%+v: Label=%q want %q", row, got, want)
		}
	}
}

// A failing commit status must reach the merge predicates named, not as an
// unnamed in-flight row (#4272).
func viewWithClaState(t *testing.T, state string) PRViewSnapshot {
	t.Helper()
	shim := t.TempDir()
	payload := `{"state":"OPEN","mergeable":"MERGEABLE","mergeStateStatus":"CLEAN",` +
		`"reviewDecision":"","headRefName":"feat","baseRefName":"main","statusCheckRollup":[` +
		`{"__typename":"CheckRun","name":"build","conclusion":"SUCCESS"},` +
		`{"__typename":"StatusContext","context":"cla","state":"` + state + `"}]}`
	script := "#!/bin/sh\ncat <<'JSON'\n" + payload + "\nJSON\n"
	if err := os.WriteFile(filepath.Join(shim, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", shim+string(os.PathListSeparator)+os.Getenv("PATH"))
	snap, err := (&execGhClient{workdir: t.TempDir()}).View(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

func TestExecGhView_StatusContextFailure_PuntsAndGaps(t *testing.T) {
	snap := viewWithClaState(t, "FAILURE")
	want := []PRStatusCheckRow{{"build", "SUCCESS"}, {"cla", "FAILURE"}}
	if len(snap.StatusCheckRollup) != 2 || snap.StatusCheckRollup[0] != want[0] || snap.StatusCheckRollup[1] != want[1] {
		t.Fatalf("rollup=%+v want %+v", snap.StatusCheckRollup, want)
	}
	d := Decide(snap)
	if !d.Punt || d.Reason != ReasonFailedChecks+": cla" {
		t.Errorf("Decide=%+v, want punt on cla", d)
	}
	snap.RequiredChecks = []string{"cla"}
	_, _, failing := RequiredCheckGaps(snap)
	if len(failing) != 1 || !strings.EqualFold(failing[0], "cla") {
		t.Errorf("failing=%v, want [cla]", failing)
	}
}

// A pending required commit status is present and in flight, not absent.
func TestExecGhView_StatusContextPending_NotAbsent(t *testing.T) {
	for _, state := range []string{"PENDING", "EXPECTED"} {
		snap := viewWithClaState(t, state)
		if got := snap.StatusCheckRollup[1]; got != (PRStatusCheckRow{"cla", ""}) {
			t.Errorf("%s: row=%+v", state, got)
		}
		snap.RequiredChecks = []string{"cla"}
		absent, _, failing := RequiredCheckGaps(snap)
		if len(absent) != 0 || len(failing) != 0 {
			t.Errorf("%s: absent=%v failing=%v, want neither", state, absent, failing)
		}
	}
}
