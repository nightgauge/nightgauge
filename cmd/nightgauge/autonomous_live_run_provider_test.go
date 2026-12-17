package main

import "testing"

// The standalone scheduler's registry provider (#3555): no daemon means no
// other process holds runs (known, empty); a daemon's run comes back with its
// issue and run id.
func TestDaemonLiveRunIssues_NoDaemonIsKnownEmpty(t *testing.T) {
	runs, known := daemonLiveRunIssues(daemonWorkspace(t))()
	if !known || len(runs) != 0 {
		t.Fatalf("no daemon: runs=%v known=%v, want none, known", runs, known)
	}
}

func TestDaemonLiveRunIssues_ListsTheDaemonsRun(t *testing.T) {
	workspace := daemonWorkspace(t)
	startStatusDaemon(t, workspace)
	runID := seedRun(t, workspace, 1429)

	runs, known := daemonLiveRunIssues(workspace)()
	if !known {
		t.Fatal("a reachable daemon answered, yet known=false")
	}
	if len(runs) != 1 || runs[0].Number != 1429 || runs[0].Repo != "acme/platform" || runs[0].RunID != runID {
		t.Fatalf("runs = %+v, want acme/platform#1429 run %s", runs, runID)
	}
}
