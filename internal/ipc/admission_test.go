package ipc

// The admission gate through the daemon's own handlers (#3477): every route
// that starts a run refuses under either hold, and every run those routes
// started holds a self-update's restart back until it is done.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/selfupdate"
	"github.com/nightgauge/nightgauge/internal/state"
)

const admissionWait = 10 * time.Second

type admissionFixture struct {
	server *Server
	sched  *orchestrator.Scheduler
	as     *orchestrator.AutonomousScheduler
	root   string
	// finish lets every forge read and license check the fixture blocked end.
	finish func()
}

type blockingLicense struct{ done chan struct{} }

func (b blockingLicense) CheckLicense(ctx context.Context, _ int) (*orchestrator.LicenseCheckResult, error) {
	select {
	case <-b.done:
	case <-ctx.Done():
	}
	return &orchestrator.LicenseCheckResult{Allowed: false, Reason: "test run ends here"}, nil
}

func newAdmissionFixture(t *testing.T) *admissionFixture {
	t.Helper()
	done := make(chan struct{})
	forge := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-done:
		case <-r.Context().Done():
		}
		http.Error(w, "the forge is down", http.StatusNotFound)
	}))
	f := &admissionFixture{root: layouttest.Repo(t)}
	var once sync.Once
	f.finish = func() { once.Do(func() { close(done) }) }

	client := gh.NewClientWithURL("test-token", forge.URL)
	f.sched = orchestrator.NewScheduler(client, orchestrator.SchedulerConfig{
		Owner: "acme", ProjectNumber: 1, WorkspaceRoot: f.root,
	})
	f.sched.SetTrustGate(permissiveGate())
	f.as = orchestrator.NewAutonomousScheduler(f.sched, client, nil, nil, orchestrator.DefaultAutonomousConfig(), f.root)
	f.server = NewServer(nil, WithScheduler(f.sched), WithAutonomousScheduler(f.as))
	f.server.writer = &bytes.Buffer{}
	// After NewServer, which installs the checker that waits on the extension.
	f.sched.WithLicenseChecker(blockingLicense{done})
	t.Cleanup(func() {
		f.finish()
		deadline := time.Now().Add(admissionWait)
		for len(f.as.InFlight()) > 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		forge.Close()
	})
	return f
}

func (f *admissionFixture) call(ctx context.Context, method string, params any) (any, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	return f.server.methods[method](ctx, raw)
}

type oneBuild struct{}

func (oneBuild) Newest(context.Context, string) (selfupdate.Build, bool, error) {
	v, err := selfupdate.ParseVersion("0.8.8")
	return selfupdate.Build{Tag: "v0.8.8", Version: v}, err == nil, err
}

func (oneBuild) Install(context.Context, selfupdate.Build) (string, error) {
	return "/opt/nightgauge", nil
}

// Each kind of run the daemon serves holds a fake restart back until it ends.
//
// BEHAVIOURAL RED-PROOF: count only state.Running and tracked goroutines in
// InFlight and every case restarts over the run.
func TestEveryRunTheDaemonServesBlocksTheRestart(t *testing.T) {
	for name, start := range map[string]func(t *testing.T, f *admissionFixture) (end func()){
		"manual pipeline.run": func(t *testing.T, f *admissionFixture) func() {
			if _, err := f.call(context.Background(), "pipeline.run", PipelineRunParams{Owner: "acme", Repo: "web", IssueNumber: 7}); err != nil {
				t.Fatal(err)
			}
			return f.finish
		},
		"pipeline.runItem": func(t *testing.T, f *admissionFixture) func() {
			params := map[string]any{"owner": "acme", "repo": "web", "issueNumber": 8, "title": "x", "id": "item"}
			if _, err := f.call(context.Background(), "pipeline.runItem", params); err != nil {
				t.Fatal(err)
			}
			return f.finish
		},
		"dequeued extension run": func(t *testing.T, f *admissionFixture) func() {
			f.sched.QueueAddItem(orchestrator.QueueItem{Repo: "acme/web", IssueNumber: 9, Title: "x"})
			f.finish() // only the queue holds this one
			if got := f.sched.DequeueIndependentFor(context.Background(), "d-1", 1, nil); len(got) != 1 {
				t.Fatalf("setup: dequeued %v", got)
			}
			return func() { f.sched.CompleteQueueItem("acme/web", 9) }
		},
		"registered extension run": func(_ *testing.T, f *admissionFixture) func() {
			f.server.runtimesMu.Lock()
			f.server.activeRuntimes[testRunID] = &runEntry{
				rs: &state.RuntimeState{Repo: "acme/web", IssueNumber: 11}, repo: "acme/web", issue: 11, lastSeen: time.Now(),
			}
			f.server.runtimesMu.Unlock()
			return func() {
				f.server.runtimesMu.Lock()
				f.server.activeRuntimes[testRunID].terminal = true
				f.server.runtimesMu.Unlock()
			}
		},
		"bridged stage": func(_ *testing.T, f *admissionFixture) func() {
			runner := NewIpcStageRunner(f.server, nil)
			f.server.ipcRunner = runner
			ctx, cancel := context.WithCancel(context.Background())
			returned := make(chan struct{})
			go func() {
				defer close(returned)
				_, _ = runner.RunStage(ctx, orchestrator.StageRunParams{
					Stage: "feature-dev", IssueNumber: 10, Repo: "acme/web", RunID: testRunID,
				})
			}()
			deadline := time.Now().Add(admissionWait)
			for len(runner.pendingRuns()) == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			return func() { cancel(); <-returned }
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			end := start(t, f)
			if len(f.as.InFlight()) == 0 {
				t.Fatal("the run is not in flight")
			}

			waiting := make(chan string, 1)
			restarted := make(chan struct{})
			c := &selfupdate.Controller{
				Channel: selfupdate.ChannelRC, Current: "0.8.7",
				Resolver: oneBuild{}, Admission: f.as, Installer: oneBuild{},
				Marker:    selfupdate.Marker{Path: filepath.Join(t.TempDir(), "pending.json")},
				Restart:   func(context.Context, string) error { close(restarted); return nil },
				DrainPoll: 2 * time.Millisecond,
				Logf: func(format string, args ...any) {
					if line := fmt.Sprintf(format, args...); strings.Contains(line, "in flight") {
						select {
						case waiting <- line:
						default:
						}
					}
				},
			}
			ctx, cancel := context.WithTimeout(context.Background(), admissionWait)
			defer cancel()
			checked := make(chan error, 1)
			go func() { _, err := c.Check(ctx); checked <- err }()

			select {
			case line := <-waiting:
				if !strings.Contains(line, "web#") {
					t.Errorf("drain log %q does not name the run", line)
				}
			case <-restarted:
				t.Fatal("restarted over a run in flight")
			case <-ctx.Done():
				t.Fatal("the drain never saw the run")
			}
			select {
			case <-restarted:
				t.Fatal("restarted over a run in flight")
			case <-time.After(30 * time.Millisecond):
			}
			end()
			if err := <-checked; err != nil {
				t.Fatalf("Check: %v (still in flight: %v)", err, f.as.InFlight())
			}
		})
	}
}

// BEHAVIOURAL RED-PROOF: drop the gate from any one handler and its case
// starts a run under a hold.
func TestEveryEntryRefusesUnderEitherHold(t *testing.T) {
	for name, hold := range map[string]func(as *orchestrator.AutonomousScheduler){
		"drain":         func(as *orchestrator.AutonomousScheduler) { as.DrainAdmission("draining for v0.8.8") },
		"standing hold": func(as *orchestrator.AutonomousScheduler) { as.HoldAdmission("v0.8.8 did not verify") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			f.finish()
			hold(f.as)
			ctx := context.Background()

			if _, err := f.call(ctx, "pipeline.run", PipelineRunParams{Owner: "acme", Repo: "web", IssueNumber: 1}); err == nil ||
				!strings.Contains(err.Error(), "v0.8.8") {
				t.Errorf("pipeline.run = %v, want the hold's reason", err)
			}
			if f.sched.QueueHas("acme/web", 1) {
				t.Error("pipeline.run queued before it asked")
			}
			item := map[string]any{"owner": "acme", "repo": "web", "issueNumber": 2, "title": "x", "id": "i"}
			if _, err := f.call(ctx, "pipeline.runItem", item); err == nil {
				t.Error("pipeline.runItem started a run")
			}
			got, err := f.call(ctx, "pipeline.admit", PipelineAdmitParams{IssueNumber: 3, Repo: "acme/web"})
			if r, ok := got.(PipelineAdmitResult); err != nil || !ok || r.Admitted || r.Reason == "" {
				t.Errorf("pipeline.admit = %+v, %v, want a refusal with its reason", got, err)
			}

			f.sched.QueueAddItem(orchestrator.QueueItem{Repo: "acme/web", IssueNumber: 4, Title: "x"})
			if got := f.sched.DequeueIndependentFor(ctx, "d", 5, nil); len(got) != 0 {
				t.Errorf("dequeued %v", got)
			}
			pending := f.sched.QueuePendingItems()
			if !slices.ContainsFunc(pending, func(q orchestrator.QueueItem) bool { return q.IssueNumber == 4 }) {
				t.Errorf("pending = %+v: a refused item keeps waiting", pending)
			}
			if busy := f.as.InFlight(); len(busy) != 0 {
				t.Errorf("a refused start counts as in flight: %v", busy)
			}
		})
	}
}

func TestPipelineAdmitReservesUntilTheRunRegisters(t *testing.T) {
	f := newAdmissionFixture(t)
	f.finish()
	got, err := f.call(context.Background(), "pipeline.admit", PipelineAdmitParams{IssueNumber: 5, Repo: "acme/web"})
	if r, ok := got.(PipelineAdmitResult); err != nil || !ok || !r.Admitted {
		t.Fatalf("pipeline.admit = %+v, %v", got, err)
	}
	if busy := f.as.InFlight(); len(busy) != 1 {
		t.Fatalf("InFlight = %v, want the reservation", busy)
	}

	entry := &runEntry{rs: &state.RuntimeState{Repo: "acme/web", IssueNumber: 5}, repo: "acme/web", issue: 5, lastSeen: time.Now()}
	f.server.runtimesMu.Lock()
	f.server.activeRuntimes[testRunID] = entry
	f.server.runtimesMu.Unlock()
	if busy := f.as.InFlight(); len(busy) != 1 {
		t.Fatalf("InFlight = %v, want the registered run counted once", busy)
	}
	f.server.runtimesMu.Lock()
	entry.terminal = true
	f.server.runtimesMu.Unlock()
	if busy := f.as.InFlight(); len(busy) != 0 {
		t.Errorf("InFlight = %v: the reservation ends when the run registers", busy)
	}
}

// BEHAVIOURAL RED-PROOF: count every registry entry and the orphan wedges the
// drain.
func TestAStaleLeaseIsNotInFlight(t *testing.T) {
	f := newAdmissionFixture(t)
	f.finish()
	f.server.runtimesMu.Lock()
	f.server.activeRuntimes[testRunID] = &runEntry{
		rs:   &state.RuntimeState{Repo: "acme/web", IssueNumber: 6},
		repo: "acme/web", issue: 6, lastSeen: time.Now().Add(-2 * livenessWindow),
	}
	f.server.runtimesMu.Unlock()
	if busy := f.as.InFlight(); len(busy) != 0 {
		t.Errorf("InFlight = %v for an orphan", busy)
	}
}

func TestPipelineAdmitValidatesItsParams(t *testing.T) {
	f := newAdmissionFixture(t)
	f.finish()
	for _, p := range []PipelineAdmitParams{{IssueNumber: 0}, {IssueNumber: 1, Repo: "acme/web\nforged log line"}} {
		if _, err := f.call(context.Background(), "pipeline.admit", p); err == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}

// autonomous.start, autonomous.resume and another card's resume verb all
// leave a failed verification held.
//
// BEHAVIOURAL RED-PROOF: clear the standing hold in Resume and each case
// admits.
func TestStartAndResumeLeaveAFailedVerificationHeld(t *testing.T) {
	for name, act := range map[string]func(ctx context.Context, f *admissionFixture) error{
		"autonomous.start": func(ctx context.Context, f *admissionFixture) error {
			_, err := f.server.methods["autonomous.start"](ctx, nil)
			return err
		},
		"autonomous.resume": func(ctx context.Context, f *admissionFixture) error {
			_, err := f.server.methods["autonomous.resume"](ctx, nil)
			return err
		},
		"another card's resume": func(ctx context.Context, f *admissionFixture) error {
			return f.server.ExecuteVerb(ctx, &attention.DecisionRequest{Producer: "cascade-breaker"},
				attention.Option{ID: "resume", Verb: attention.VerbAutonomousResume})
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			f.finish()
			c := &selfupdate.Controller{
				Admission: f.as, Marker: selfupdate.Marker{Path: filepath.Join(t.TempDir(), "pending.json")},
			}
			if err := c.Marker.Write(selfupdate.Pending{Tag: "v0.8.8", Version: "0.8.8"}); err != nil {
				t.Fatal(err)
			}
			if ok, _ := c.VerifyPending(context.Background(), selfupdate.RunningVerifier{Running: "0.8.7"}); ok {
				t.Fatal("setup: verified")
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer func() {
				cancel()
				stopAndJoinLoop(t, f.as, admissionWait)
			}()
			if err := act(ctx, f); err != nil {
				t.Fatal(err)
			}
			release, err := f.as.AdmitRun("acme/web", 1)
			if err == nil {
				release()
				t.Fatal("admission opened on a build that failed verification")
			}
			if !errors.Is(err, orchestrator.ErrAdmissionHeld) || !strings.Contains(err.Error(), "v0.8.8") {
				t.Fatalf("refused by %v, want the standing hold of v0.8.8", err)
			}
		})
	}
}

func TestVerifyInstalledVerbIsBoundToItsCard(t *testing.T) {
	f := newAdmissionFixture(t)
	f.finish()
	opt := attention.Option{ID: "verify-installed", Verb: attention.VerbSelfUpdateVerifyInstalled}
	if err := f.server.ExecuteVerb(context.Background(), &attention.DecisionRequest{Producer: "cascade-breaker"}, opt); err == nil ||
		!strings.Contains(err.Error(), "accepted only") {
		t.Errorf("another card's verify-installed = %v, want a refusal", err)
	}
	if !f.server.acceptQueuedVerb(context.Background(), &attention.VerbAcceptedError{Detail: "restarting"}, "dr", "verify-installed", "operator") {
		t.Error("an accepted verify was reported as a failure")
	}
	withArgs := opt
	withArgs.Args = map[string]any{"version": "9.9.9"}
	card := &attention.DecisionRequest{Producer: attention.ProducerSelfUpdateMismatch}
	if err := f.server.ExecuteVerb(context.Background(), card, withArgs); err == nil {
		t.Error("the verb took an argument from the resolving surface")
	}
}
