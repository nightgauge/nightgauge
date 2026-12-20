package stages

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// fakeGhView puts a gh on PATH that prints body for any invocation.
func fakeGhView(t *testing.T, body string) {
	t.Helper()
	bin := t.TempDir()
	data := filepath.Join(bin, "view.json")
	if err := os.WriteFile(data, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\ncat \"" + data + "\"\n"
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// TestExecGhClientView_DecodesStatusContextRows is #4262: a commit status is
// decoded by context/state, so a required failing status reads as failing.
func TestExecGhClientView_DecodesStatusContextRows(t *testing.T) {
	fakeGhView(t, `{"state":"MERGED","statusCheckRollup":[`+
		`{"__typename":"CheckRun","name":"build","conclusion":"SUCCESS"},`+
		`{"__typename":"StatusContext","context":"cla","state":"FAILURE"}]}`)
	c := &execGhClient{workdir: t.TempDir()}
	snap, err := c.View(context.Background(), 42)
	if err != nil {
		t.Fatal(err)
	}
	want := []PRStatusCheckRow{{"build", "SUCCESS"}, {"cla", "FAILURE"}}
	if !reflect.DeepEqual(snap.StatusCheckRollup, want) {
		t.Fatalf("rollup = %v, want %v", snap.StatusCheckRollup, want)
	}
	snap.RequiredChecks = []string{"build", "cla"}
	absent, skipped, failing := RequiredCheckGaps(snap)
	if absent != nil || skipped != nil || !reflect.DeepEqual(failing, []string{"cla"}) {
		t.Errorf("gaps = absent %v skipped %v failing %v, want failing [cla]", absent, skipped, failing)
	}
}

// TestExecGhClientView_PendingStatusContextIsInFlight is #4262: PENDING and
// EXPECTED statuses are in flight — present, not failing, and worth waiting on.
func TestExecGhClientView_PendingStatusContextIsInFlight(t *testing.T) {
	for _, state := range []string{"PENDING", "EXPECTED"} {
		t.Run(state, func(t *testing.T) {
			fakeGhView(t, `{"state":"MERGED","statusCheckRollup":[`+
				`{"__typename":"StatusContext","context":"deploy","state":"`+state+`"}]}`)
			snap, err := (&execGhClient{workdir: t.TempDir()}).View(context.Background(), 7)
			if err != nil {
				t.Fatal(err)
			}
			if want := []PRStatusCheckRow{{"deploy", ""}}; !reflect.DeepEqual(snap.StatusCheckRollup, want) {
				t.Fatalf("rollup = %v, want %v", snap.StatusCheckRollup, want)
			}
			snap.RequiredChecks = []string{"deploy"}
			if absent, _, failing := RequiredCheckGaps(snap); absent != nil || failing != nil {
				t.Errorf("absent %v failing %v, want neither", absent, failing)
			}
			snap.State, snap.Mergeable, snap.MergeStateStatus = "OPEN", "MERGEABLE", "BLOCKED"
			if !MergeBlockedByPendingCI(snap) {
				t.Error("MergeBlockedByPendingCI = false, want true for a pending status")
			}
		})
	}
}

func TestStatusCheckRowOf(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		typename, nm, concl, context, state string
		want                                PRStatusCheckRow
	}{
		{"check run", "CheckRun", "build", "SUCCESS", "", "", PRStatusCheckRow{"build", "SUCCESS"}},
		{"check run in flight", "CheckRun", "build", "", "", "", PRStatusCheckRow{"build", ""}},
		{"status success lower", "StatusContext", "", "", "cla", "success", PRStatusCheckRow{"cla", "SUCCESS"}},
		{"status error", "StatusContext", "", "", "ci/x", "ERROR", PRStatusCheckRow{"ci/x", "ERROR"}},
		{"typename-less status", "", "", "", "cla", "FAILURE", PRStatusCheckRow{"cla", "FAILURE"}},
		{"typename-less check run", "", "lint", "FAILURE", "", "", PRStatusCheckRow{"lint", "FAILURE"}},
		{"typename-less pending status", "", "", "", "cla", "PENDING", PRStatusCheckRow{"cla", ""}},
		{"typename-less expected status", "", "", "", "cla", "EXPECTED", PRStatusCheckRow{"cla", ""}},
		{"padded lower pending", "StatusContext", "", "", "cla", " pending ", PRStatusCheckRow{"cla", ""}},
		{"state and conclusion set", "", "lint", "SUCCESS", "", "FAILURE", PRStatusCheckRow{"lint", "SUCCESS"}},
		{"all empty", "", "", "", "", "", PRStatusCheckRow{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := statusCheckRowOf(tc.typename, tc.nm, tc.concl, tc.context, tc.state); got != tc.want {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
