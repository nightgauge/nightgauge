package selfupdate

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/flock"
)

// BEHAVIOURAL RED-PROOF: drop the deadline and this runs for a minute.
func TestRunBoundedEndsAHungCommand(t *testing.T) {
	sleep, err := exec.LookPath("sleep")
	if err != nil {
		t.Skip("no sleep command on this platform")
	}
	start := time.Now()
	_, err = runBounded(context.Background(), 100*time.Millisecond, sleep, "60")
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 20*time.Second {
		t.Fatalf("err = %v after %s, want the deadline", err, time.Since(start))
	}
}

// BEHAVIOURAL RED-PROOF: install without the lock and the CLI is swapped
// under the other daemon's install.
func TestInstallWaitsForAnotherDaemonsInstall(t *testing.T) {
	if !flock.Supported {
		t.Skip("no advisory file lock on this platform")
	}
	f := newInstallFixture(t, "0.8.7-rc.21", false)
	release, err := lockInstall(context.Background(), f.cliPath)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	if _, err := f.installer.Install(ctx, f.build); !errors.Is(err, context.DeadlineExceeded) || len(*f.calls) != 0 {
		t.Fatalf("err = %v calls = %v, want nothing run while the lock is held", err, *f.calls)
	}
}

func TestInstallNeverReplacesANewerBuildAnotherDaemonInstalled(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", false)
	f.installer.Run = func(context.Context, string, ...string) ([]byte, error) {
		return []byte("nightgauge 0.8.7-rc.22\n"), nil
	}
	if _, err := f.installer.Install(context.Background(), f.build); !errors.Is(err, ErrPartialInstall) {
		t.Fatalf("err = %v, want ErrPartialInstall", err)
	}
	if got, _ := os.ReadFile(f.cliPath); string(got) != "#!old-binary" {
		t.Fatalf("the newer CLI was replaced: %q", got)
	}
}

func TestInstallLeavesAnotherInstallsBackupAlone(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", false)
	other := f.cliPath + ".nightgauge-previous"
	if err := os.WriteFile(other, []byte("theirs"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := f.installer.Install(context.Background(), f.build); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(other); err != nil || string(got) != "theirs" {
		t.Fatalf("%s = %q, %v", filepath.Base(other), got, err)
	}
}

func TestATimedOutExtensionInstallIsUndoneAndHolds(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", false)
	run := f.installer.Run
	f.installer.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "code" {
			return nil, context.DeadlineExceeded
		}
		return run(ctx, name, args...)
	}
	if _, err := f.installer.Install(context.Background(), f.build); !errors.Is(err, ErrPartialInstall) {
		t.Fatalf("err = %v, want ErrPartialInstall", err)
	}
	if got, _ := os.ReadFile(f.cliPath); string(got) != "#!old-binary" {
		t.Fatalf("CLI = %q, want it restored", got)
	}
}

// BEHAVIOURAL RED-PROOF: leave the scope out of the marker and the restarted
// fleet serves the whole manifest.
func TestTheMarkerCarriesTheRepositoryScope(t *testing.T) {
	a := &fakeAdmission{running: true, scope: []string{"octocat/acme"}}
	c := &Controller{Admission: a, Marker: Marker{Path: filepath.Join(t.TempDir(), "pending.json")}}
	p := Pending{Tag: "v0.8.8", Version: "0.8.8"}
	if err := c.writeMarker(p, resumeCarry{}); err != nil {
		t.Fatal(err)
	}
	_, _, carry, err := c.readMarker()
	if err != nil || !slices.Equal(carry.repos, a.scope) {
		t.Fatalf("repos = %v, %v", carry.repos, err)
	}

	// A mismatch left the loop down: the saved scope is carried on.
	a.running, a.scope = false, nil
	if err := c.writeMarker(p, carry); err != nil {
		t.Fatal(err)
	}
	if got, _, err := c.Marker.Read(); err != nil || !slices.Equal(got.Repos, []string{"octocat/acme"}) {
		t.Fatalf("carried repos = %v, %v", got.Repos, err)
	}
}
