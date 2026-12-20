package selfupdate

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustVersion(t *testing.T, s string) Version {
	t.Helper()
	v, err := ParseVersion(s)
	if err != nil {
		t.Fatalf("ParseVersion(%q): %v", s, err)
	}
	return v
}

func TestVersionOrdering(t *testing.T) {
	order := []string{"0.8.6", "v0.8.7-rc.2", "0.8.7-rc.10", "0.8.7", "0.8.8-rc.1", "0.9.0", "1.0.0"}
	for i := 1; i < len(order); i++ {
		a, b := mustVersion(t, order[i-1]), mustVersion(t, order[i])
		if a.Compare(b) >= 0 || b.Compare(a) <= 0 {
			t.Errorf("%s must order before %s", order[i-1], order[i])
		}
	}
	for _, bad := range []string{"dev", "1.2", "1.2.3-beta.1", "1.2.3-rc.0", "1.2.x"} {
		if _, err := ParseVersion(bad); err == nil {
			t.Errorf("ParseVersion(%q) parsed; want an error", bad)
		}
	}
}

func TestGitHubResolverFollowsTheChannel(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/acme/tool/releases" {
			fmt.Fprint(w, `{"workflow_runs":[]}`) // no staging build
			return
		}
		fmt.Fprint(w, `[
		  {"tag_name":"v0.9.0-rc.3","prerelease":true},
		  {"tag_name":"v0.9.0-rc.9","draft":true},
		  {"tag_name":"v0.8.7","prerelease":false},
		  {"tag_name":"rust-v9.9.9-alpha.1","prerelease":true},
		  {"tag_name":"v0.8.7-rc.21","prerelease":true}
		]`)
	}))
	defer srv.Close()
	r := GitHubResolver{Source: "acme/tool", BaseURL: srv.URL}
	// An RC is never read from a Release: staging publishes none (ADR-012).
	for channel, want := range map[string]string{ChannelStable: "v0.8.7", ChannelRC: "v0.8.7"} {
		b, found, err := r.Newest(context.Background(), channel)
		if err != nil || !found || b.Tag != want {
			t.Errorf("%s: got %q found=%v err=%v, want %s", channel, b.Tag, found, err, want)
		}
	}
}

// --- controller fakes -------------------------------------------------------

type fakeResolver struct {
	mu     sync.Mutex
	builds []string // returned in turn; the last repeats
	calls  int
}

func (r *fakeResolver) Newest(context.Context, string) (Build, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	i := r.calls
	if i >= len(r.builds) {
		i = len(r.builds) - 1
	}
	r.calls++
	v, err := ParseVersion(r.builds[i])
	return Build{Tag: "v" + v.String(), Version: v}, err == nil, err
}

type fakeAdmission struct {
	mu sync.Mutex
	// hold and drain are the two holds, as the scheduler keeps them.
	hold     bool
	drain    bool
	inFlight int
	running  bool
	holds    int
	drains   int
	// quiesced and restored count the restart's quiesce and its undo.
	quiesced int
	restored int
	// holdReleases and drainReleases count each release by its owner.
	holdReleases  int
	drainReleases int
	scope         []string
	// opened is true once a drain's release left admission open.
	opened bool
	// onPoll runs each time InFlight is read, letting a test publish a build
	// or finish a run mid-drain.
	onPoll func(n int)
	polls  int
}

func (a *fakeAdmission) HoldAdmission(string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hold = true
	a.holds++
}

func (a *fakeAdmission) ReleaseHold() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.hold = false
	a.holdReleases++
}

func (a *fakeAdmission) DrainAdmission(string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.drain = true
	a.drains++
}

func (a *fakeAdmission) ReleaseDrain() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.drain = false
	a.opened = a.opened || !a.hold
	a.drainReleases++
}

func (a *fakeAdmission) held() bool { return a.hold || a.drain }

func (a *fakeAdmission) Quiesce(context.Context) (func(), error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.inFlight > 0 {
		return nil, nil
	}
	a.quiesced++
	return func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.restored++
	}, nil
}

func (a *fakeAdmission) InFlight() []string {
	a.mu.Lock()
	a.polls++
	n, hook := a.polls, a.onPoll
	a.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var names []string
	for i := range a.inFlight {
		names = append(names, fmt.Sprintf("octocat/acme#%d", i+1))
	}
	return names
}

func (a *fakeAdmission) ResumeAfterRestart() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running
}

func (a *fakeAdmission) RepoScope() []string { return a.scope }

type fakeInstaller struct {
	installed []string
	err       error
	attempts  int
	// onInstall runs inside Install, letting a test start work mid-install.
	onInstall func()
}

func (in *fakeInstaller) Install(_ context.Context, b Build) (string, error) {
	in.attempts++
	if in.onInstall != nil {
		in.onInstall()
	}
	if in.err != nil {
		return "", in.err
	}
	in.installed = append(in.installed, b.Tag)
	return "/usr/local/bin/nightgauge", nil
}

type fakeVerifier struct {
	err error
	// installed is the one consistent installed build; "" is none.
	installed string
}

func (v fakeVerifier) Verify(context.Context, Pending) error { return v.err }

func (v fakeVerifier) Installed(context.Context) (string, string, error) {
	if v.installed == "" {
		return "", "", errors.New("the installed artifacts are not one build")
	}
	return v.installed, "/usr/local/bin/nightgauge", nil
}

func newController(t *testing.T, r Resolver, a *fakeAdmission, in *fakeInstaller) (*Controller, *[]string, *[]string) {
	t.Helper()
	var restarts, cards []string
	c := &Controller{
		Channel: ChannelRC, Current: "0.8.7-rc.20", Resolver: r, Admission: a, Installer: in,
		Marker:        Marker{Path: filepath.Join(t.TempDir(), "self-update-pending.json")},
		Restart:       func(_ context.Context, p string) error { restarts = append(restarts, p); return nil },
		RaiseMismatch: func(want, detail string) { cards = append(cards, want+": "+detail) },
		DrainPoll:     time.Millisecond,
	}
	return c, &restarts, &cards
}

func TestControllerDrainsBeforeInstalling(t *testing.T) {
	a := &fakeAdmission{inFlight: 2, running: true}
	in := &fakeInstaller{}
	a.onPoll = func(n int) {
		if len(in.installed) > 0 && n <= 3 {
			t.Error("installed while runs were still in flight")
		}
		if n == 3 { // the runs finish on their own; nothing kills them
			a.mu.Lock()
			a.inFlight = 0
			a.mu.Unlock()
		}
	}
	c, restarts, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)

	outcome, err := c.Check(context.Background())
	if err != nil || outcome != OutcomeRestarting {
		t.Fatalf("Check = %s, %v; want restarting", outcome, err)
	}
	if a.drains != 1 || !a.drain {
		t.Error("the drain's hold must last through the restart")
	}
	if len(in.installed) != 1 || len(*restarts) != 1 {
		t.Errorf("installs %v restarts %v, want one of each", in.installed, *restarts)
	}
	p, ok, err := c.Marker.Read()
	if err != nil || !ok || p.Version != "0.8.7-rc.21" || !p.ResumeAutonomous {
		t.Errorf("marker = %+v ok=%v err=%v, want 0.8.7-rc.21 with resume", p, ok, err)
	}
}

func TestControllerInstallsAMidDrainBuildOnce(t *testing.T) {
	// rc.21 is detected; rc.22 is published while a run drains.
	r := &fakeResolver{builds: []string{"0.8.7-rc.21", "0.8.7-rc.22"}}
	a := &fakeAdmission{inFlight: 1}
	a.onPoll = func(int) { a.mu.Lock(); a.inFlight = 0; a.mu.Unlock() }
	in := &fakeInstaller{}
	c, restarts, _ := newController(t, r, a, in)

	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(in.installed) != 1 || in.installed[0] != "v0.8.7-rc.22" {
		t.Fatalf("installed %v, want exactly [v0.8.7-rc.22]", in.installed)
	}
	if len(*restarts) != 1 {
		t.Errorf("restarts = %d, want 1", len(*restarts))
	}
}

func TestControllerCurrentOrOffDoesNothing(t *testing.T) {
	for name, c := range map[string]*Controller{
		"current": {Channel: ChannelRC, Current: "0.8.7-rc.21"},
		"off":     {Channel: "", Current: "0.8.7-rc.1"},
	} {
		a := &fakeAdmission{}
		in := &fakeInstaller{}
		c.Resolver, c.Admission, c.Installer = &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in
		c.Restart = func(context.Context, string) error { t.Error("restarted"); return nil }
		if _, err := c.Check(context.Background()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if a.holds+a.drains != 0 || len(in.installed) != 0 {
			t.Errorf("%s: held %d installed %v, want neither", name, a.holds, in.installed)
		}
	}
}

func TestControllerRefusesADevBuild(t *testing.T) {
	c := &Controller{Channel: ChannelRC, Current: "dev", Resolver: &fakeResolver{builds: []string{"1.0.0"}}, Admission: &fakeAdmission{}}
	if _, err := c.Check(context.Background()); err == nil {
		t.Error("a build with no release version must not self-update")
	}
}

func TestControllerInstallFailureResumesAndChangesNothing(t *testing.T) {
	a := &fakeAdmission{}
	in := &fakeInstaller{err: errors.New("checksum mismatch")}
	c, restarts, cards := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
	if outcome, _ := c.Check(context.Background()); outcome != OutcomeInstallFailed {
		t.Fatalf("outcome = %s, want install_failed", outcome)
	}
	if a.held() || a.drainReleases != 1 || len(*restarts) != 0 || len(*cards) != 0 {
		t.Errorf("held=%v releases=%d restarts=%v cards=%v: a failed install resumes the running build", a.held(), a.drainReleases, *restarts, *cards)
	}
	if _, ok, _ := c.Marker.Read(); ok {
		t.Error("no marker may be written for a build that was not installed")
	}
}

func TestVerifyPendingMismatchRaisesACardAndHoldsAdmission(t *testing.T) {
	a := &fakeAdmission{}
	c, _, cards := newController(t, nil, a, nil)
	started := 0
	c.StartAutonomous = func(context.Context, []string) error { started++; return nil }
	if err := c.Marker.Write(Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21", ResumeAutonomous: true}); err != nil {
		t.Fatal(err)
	}

	ok, err := c.VerifyPending(context.Background(), fakeVerifier{err: errors.New("running 0.8.7-rc.20")})
	if ok || err == nil {
		t.Fatal("a mismatch must not verify")
	}
	if !a.hold || a.holdReleases != 0 || started != 0 || len(*cards) != 1 {
		t.Errorf("held=%v releases=%d started=%d cards=%v: a mismatch raises one card and never resumes", a.hold, a.holdReleases, started, *cards)
	}
	if _, ok, _ := c.Marker.Read(); !ok {
		t.Error("the marker must stay so the next start re-verifies")
	}
}

func TestVerifyPendingMatchResumesAndClears(t *testing.T) {
	a := &fakeAdmission{}
	c, _, cards := newController(t, nil, a, nil)
	started, resolved := 0, ""
	c.StartAutonomous = func(context.Context, []string) error { started++; return nil }
	c.ResolveMismatch = func(ev string) { resolved = ev }
	if err := c.Marker.Write(Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21", ResumeAutonomous: true}); err != nil {
		t.Fatal(err)
	}
	ok, err := c.VerifyPending(context.Background(), fakeVerifier{})
	if !ok || err != nil {
		t.Fatalf("VerifyPending = %v, %v", ok, err)
	}
	if a.held() || started != 1 || len(*cards) != 0 || resolved == "" {
		t.Errorf("held=%v started=%d cards=%v resolved=%q", a.held(), started, *cards, resolved)
	}
	if _, ok, _ := c.Marker.Read(); ok {
		t.Error("a verified marker must be cleared")
	}

	// No marker: nothing happens at all.
	a2 := &fakeAdmission{}
	c2, _, _ := newController(t, nil, a2, nil)
	if ok, err := c2.VerifyPending(context.Background(), fakeVerifier{err: errors.New("unused")}); ok || err != nil || a2.holds+a2.holdReleases != 0 {
		t.Errorf("no marker: ok=%v err=%v holds=%d releases=%d", ok, err, a2.holds, a2.holdReleases)
	}
}

func TestControllerRestartFailureHoldsRaisesOnceAndDoesNotReinstall(t *testing.T) {
	a := &fakeAdmission{}
	in := &fakeInstaller{}
	c, _, cards := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
	c.Restart = func(context.Context, string) error { return errors.New("not supported on windows") }

	if outcome, err := c.Check(context.Background()); outcome != OutcomeRestartFailed || err == nil {
		t.Fatalf("Check = %s, %v; want restart_failed", outcome, err)
	}
	if !a.hold || a.drain || a.holdReleases != 0 || len(*cards) != 1 {
		t.Fatalf("hold=%v drain=%v releases=%d cards=%v: an installed build the daemon cannot run must hold admission and raise one card", a.hold, a.drain, a.holdReleases, *cards)
	}
	if a.opened {
		t.Error("admission opened between the drain and the standing hold")
	}
	// The next poll sees the same build: no second drain, install or card.
	if outcome, _ := c.Check(context.Background()); outcome != OutcomeRestartFailed {
		t.Errorf("second Check = %s, want restart_failed", outcome)
	}
	if len(in.installed) != 1 || a.drains != 1 || a.drain || len(*cards) != 1 {
		t.Errorf("installs %v holds %d cards %v: a stuck build is installed once", in.installed, a.holds, *cards)
	}
}

func TestControllerReDrainsWorkStartedDuringInstall(t *testing.T) {
	a := &fakeAdmission{}
	in := &fakeInstaller{}
	// Background work started before the hold is still running when the
	// install finishes: the restart must wait for it.
	in.onInstall = func() { a.mu.Lock(); a.inFlight = 1; a.mu.Unlock() }
	c, restarts, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
	c.Restart = func(_ context.Context, p string) error {
		if len(a.InFlight()) != 0 {
			t.Error("restarted over work in flight")
		}
		*restarts = append(*restarts, p)
		return nil
	}
	a.onPoll = func(n int) {
		if len(in.installed) > 0 && n > 2 {
			a.mu.Lock()
			a.inFlight = 0
			a.mu.Unlock()
		}
	}
	if outcome, err := c.Check(context.Background()); err != nil || outcome != OutcomeRestarting {
		t.Fatalf("Check = %s, %v", outcome, err)
	}
	if len(*restarts) != 1 {
		t.Errorf("restarts = %v", *restarts)
	}
}

func TestControllerPausedFleetIsNotResumedAfterRestart(t *testing.T) {
	a := &fakeAdmission{running: false}
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, &fakeInstaller{})
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	p, ok, _ := c.Marker.Read()
	if !ok || p.ResumeAutonomous {
		t.Errorf("marker = %+v: a fleet that was not dispatching must not be resumed", p)
	}
}

type preflightInstaller struct {
	fakeInstaller
	preErr error
}

func (p *preflightInstaller) Preflight(context.Context, Build) error { return p.preErr }

func TestControllerInstallFailureBacksOffAndRaisesOneCard(t *testing.T) {
	a := &fakeAdmission{}
	in := &fakeInstaller{err: errors.New("unwritable")}
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
	now := time.Unix(1000, 0)
	c.Now = func() time.Time { return now }
	var raised []string
	resolved := 0
	c.RaiseInstallFailed = func(tag, d string) { raised = append(raised, tag) }
	c.ResolveInstallFailed = func(string) { resolved++ }
	for i := 0; i < 3; i++ {
		if outcome, _ := c.Check(context.Background()); outcome != OutcomeInstallFailed {
			t.Fatalf("poll %d: outcome = %s", i, outcome)
		}
	}
	if in.attempts != 1 || a.drains != 1 || len(raised) != 1 {
		t.Fatalf("attempts=%d drains=%d cards=%v: a failed build is drained and carded once, then backed off", in.attempts, a.drains, raised)
	}
	// After the backoff it is tried again; a success retracts the card.
	now = now.Add(defaultInstallRetry + time.Second)
	in.err = nil
	if outcome, err := c.Check(context.Background()); outcome != OutcomeRestarting || err != nil {
		t.Fatalf("after backoff: %s, %v", outcome, err)
	}
	if resolved != 1 || len(raised) != 1 {
		t.Errorf("resolved=%d raised=%v", resolved, raised)
	}
}

func TestControllerPreflightFailureNeverDrains(t *testing.T) {
	a := &fakeAdmission{inFlight: 3}
	in := &preflightInstaller{preErr: errors.New("no asset for linux/arm64")}
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, nil)
	c.Installer = in
	var raised []string
	c.RaiseInstallFailed = func(tag, d string) { raised = append(raised, d) }
	if outcome, _ := c.Check(context.Background()); outcome != OutcomeInstallFailed {
		t.Fatalf("outcome = %s", outcome)
	}
	if a.drains+a.holds != 0 || in.attempts != 0 || len(raised) != 1 {
		t.Errorf("drains=%d holds=%d attempts=%d cards=%v: a build that cannot install here must not stop the fleet", a.drains, a.holds, in.attempts, raised)
	}
}

func TestControllerPartialInstallHoldsAndRaisesMismatch(t *testing.T) {
	a := &fakeAdmission{}
	in := &fakeInstaller{err: fmt.Errorf("%w: rename failed", ErrPartialInstall)}
	c, restarts, cards := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
	if outcome, _ := c.Check(context.Background()); outcome != OutcomeRestartFailed {
		t.Fatalf("outcome = %s", outcome)
	}
	if !a.hold || a.drain || a.holdReleases != 0 || len(*cards) != 1 || len(*restarts) != 0 {
		t.Errorf("hold=%v releases=%d cards=%v restarts=%v: a partial install holds and raises the mismatch card", a.hold, a.holdReleases, *cards, *restarts)
	}
}

// A failed install lifts only the drain its own Check placed (#3477 Part E).
// Each way a standing hold arises is followed by a later build whose install
// fails: admission stays held, the mismatch card stays open, and only a build
// that verifies clears both.
//
// BEHAVIOURAL RED-PROOF: call ReleaseHold beside ReleaseDrain in Check's
// install-failure branch (the single release this replaced) and every case
// fails.
func TestControllerFailedInstallKeepsAnEarlierHold(t *testing.T) {
	for name, arrange := range map[string]func(t *testing.T, c *Controller, in *fakeInstaller){
		"mismatch after a restart": func(t *testing.T, c *Controller, _ *fakeInstaller) {
			if err := c.Marker.Write(Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21"}); err != nil {
				t.Fatal(err)
			}
			if ok, _ := c.VerifyPending(context.Background(), fakeVerifier{err: errors.New("stale")}); ok {
				t.Fatal("setup: the mismatch verified")
			}
		},
		"unreadable marker": func(t *testing.T, c *Controller, _ *fakeInstaller) {
			if err := os.WriteFile(c.Marker.Path, []byte("{"), 0o600); err != nil {
				t.Fatal(err)
			}
			if ok, _ := c.VerifyPending(context.Background(), fakeVerifier{}); ok {
				t.Fatal("setup: an unreadable marker verified")
			}
		},
		"failed restart": func(t *testing.T, c *Controller, _ *fakeInstaller) {
			c.Restart = func(context.Context, string) error { return errors.New("exec failed") }
			if got, _ := c.Check(context.Background()); got != OutcomeRestartFailed {
				t.Fatalf("setup: outcome = %s", got)
			}
		},
		"partial install": func(t *testing.T, c *Controller, in *fakeInstaller) {
			in.err = fmt.Errorf("%w: rename failed", ErrPartialInstall)
			if got, _ := c.Check(context.Background()); got != OutcomeRestartFailed {
				t.Fatalf("setup: outcome = %s", got)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := &fakeAdmission{}
			in := &fakeInstaller{}
			c, _, cards := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
			resolved := 0
			c.ResolveMismatch = func(string) { resolved++ }
			arrange(t, c, in)
			if !a.hold || len(*cards) != 1 {
				t.Fatalf("setup: hold=%v cards=%v", a.hold, *cards)
			}

			c.Resolver = &fakeResolver{builds: []string{"0.8.7-rc.22"}}
			in.err = errors.New("checksum mismatch")
			if got, _ := c.Check(context.Background()); got != OutcomeInstallFailed {
				t.Fatalf("outcome = %s, want install_failed", got)
			}
			if !a.held() || !a.hold || resolved != 0 {
				t.Fatalf("held=%v resolved=%d: a failed install of a later build lifted a hold whose card is open", a.held(), resolved)
			}
			if a.drain {
				t.Error("the failed install left its own drain in place")
			}

			if err := c.Marker.Write(Pending{Tag: "v0.8.7-rc.23", Version: "0.8.7-rc.23"}); err != nil {
				t.Fatal(err)
			}
			if ok, err := c.VerifyPending(context.Background(), fakeVerifier{}); !ok || err != nil {
				t.Fatalf("VerifyPending = %v, %v", ok, err)
			}
			if a.held() || resolved != 1 {
				t.Errorf("held=%v resolved=%d: a verified build clears the hold and its card", a.held(), resolved)
			}
		})
	}
}

// The log gets one line for an install and one for its verification, and
// nothing for a check that did nothing (#3477 Part E).
func TestControllerNotesInstallAndVerification(t *testing.T) {
	a := &fakeAdmission{}
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.20"}}, a, &fakeInstaller{})
	var notes []string
	c.Note = func(line string) { notes = append(notes, line) }
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.VerifyPending(context.Background(), fakeVerifier{}); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 0 {
		t.Fatalf("notes = %v for a no-op, want none", notes)
	}

	c.Resolver = &fakeResolver{builds: []string{"0.8.7-rc.21"}}
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0] != "installed v0.8.7-rc.21; restarting" {
		t.Fatalf("notes = %v, want the install", notes)
	}
	if ok, err := c.VerifyPending(context.Background(), fakeVerifier{}); !ok || err != nil {
		t.Fatalf("VerifyPending = %v, %v", ok, err)
	}
	if len(notes) != 2 || notes[1] != "restarted into v0.8.7-rc.21 and verified" {
		t.Fatalf("notes = %v, want the verification", notes)
	}
}

// The resume intent is the operator's latest, not the fleet's at detection
// (#3477).
//
// BEHAVIOURAL RED-PROOF: sample the intent before the drain and both cases
// resume.
func TestControllerPauseOrStopDuringTheDrainIsHonoured(t *testing.T) {
	for _, when := range []string{"during the drain", "during the install"} {
		t.Run(when, func(t *testing.T) {
			a := &fakeAdmission{inFlight: 1, running: true}
			in := &fakeInstaller{}
			c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
			halt := func() {
				a.mu.Lock()
				a.running = false
				a.mu.Unlock()
				c.RevokeResume()
			}
			a.onPoll = func(n int) {
				if n == 1 && when == "during the drain" {
					halt()
				}
				a.mu.Lock()
				a.inFlight = 0
				a.mu.Unlock()
			}
			if when == "during the install" {
				in.onInstall = halt
			}
			if got, err := c.Check(context.Background()); got != OutcomeRestarting || err != nil {
				t.Fatalf("Check = %s, %v", got, err)
			}
			if p, ok, _ := c.Marker.Read(); !ok || p.ResumeAutonomous {
				t.Errorf("marker = %+v: an operator's pause or stop must survive the restart", p)
			}
		})
	}
}

// running → mismatch → newer build → verified resumes: the mismatch left the
// loop down, and that is not the operator's choice. A Stop made meanwhile is.
//
// BEHAVIOURAL RED-PROOF: do not carry the marker's intent and the first case
// never resumes.
func TestControllerCarriesTheResumeIntentThroughAMismatch(t *testing.T) {
	for _, tc := range []struct {
		name    string
		stopped bool
		started int
	}{{"left alone", false, 1}, {"stopped while the loop was down", true, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			a := &fakeAdmission{running: true}
			c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, &fakeInstaller{})
			started := 0
			c.StartAutonomous = func(context.Context, []string) error { started++; return nil }
			if _, err := c.Check(ctx); err != nil {
				t.Fatal(err)
			}
			// The restarted process: the loop is down and nothing verifies.
			a.running, a.drain = false, false
			if ok, _ := c.VerifyPending(ctx, fakeVerifier{err: errors.New("stale bundle")}); ok {
				t.Fatal("setup: verified")
			}
			if tc.stopped {
				c.RevokeResume()
			}
			c.Resolver = &fakeResolver{builds: []string{"0.8.7-rc.22"}}
			if _, err := c.Check(ctx); err != nil {
				t.Fatal(err)
			}
			if ok, err := c.VerifyPending(ctx, fakeVerifier{}); !ok || err != nil {
				t.Fatalf("VerifyPending = %v, %v", ok, err)
			}
			if started != tc.started {
				t.Errorf("started = %d, want %d", started, tc.started)
			}
		})
	}
}

// A partial install is written down before it happens, so the restart the
// card asks for comes back held.
//
// BEHAVIOURAL RED-PROOF: write the marker only after a successful install and
// the restarted process admits.
func TestPartialInstallIsStillHeldAfterARestart(t *testing.T) {
	a := &fakeAdmission{}
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, &fakeInstaller{err: ErrPartialInstall})
	if got, _ := c.Check(context.Background()); got != OutcomeRestartFailed {
		t.Fatalf("outcome = %s", got)
	}

	restarted := &fakeAdmission{}
	next, _, cards := newController(t, nil, restarted, nil)
	next.Marker = c.Marker
	if ok, _ := next.VerifyPending(context.Background(), fakeVerifier{err: errors.New("half installed")}); ok {
		t.Fatal("a partial install verified")
	}
	if !restarted.hold || len(*cards) != 1 {
		t.Errorf("hold = %v cards = %v after the restart, want both", restarted.hold, *cards)
	}
}

type versionVerifier struct{ good string }

func (v versionVerifier) Verify(_ context.Context, p Pending) error {
	if p.Version != v.good {
		return fmt.Errorf("%s is not installed", p.Version)
	}
	return nil
}

func (v versionVerifier) Installed(context.Context) (string, string, error) {
	return v.good, "/usr/local/bin/nightgauge", nil
}

func TestInstallingMarkerClearsOnlyOnAConsistentBuild(t *testing.T) {
	for good, held := range map[string]bool{"0.8.7-rc.20": false, "0.8.7-rc.21": false, "0.8.7-rc.19": true} {
		a := &fakeAdmission{}
		c, _, _ := newController(t, nil, a, nil)
		p := Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21", Phase: phaseInstalling, Previous: "0.8.7-rc.20"}
		if err := c.Marker.Write(p); err != nil {
			t.Fatal(err)
		}
		ok, _ := c.VerifyPending(context.Background(), versionVerifier{good: good})
		_, left, _ := c.Marker.Read()
		if ok == held || a.hold != held || left != held {
			t.Errorf("%s installed: verified=%v hold=%v marker left=%v, want held=%v", good, ok, a.hold, left, held)
		}
	}
}

// BEHAVIOURAL RED-PROOF: install before writing the marker and the installer
// is reached.
func TestControllerInstallsNothingWithoutAMarker(t *testing.T) {
	a := &fakeAdmission{}
	in := &fakeInstaller{}
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, in)
	dir := t.TempDir()
	c.Marker.Path = filepath.Join(dir, "pending.json")
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if got, err := c.Check(context.Background()); got != OutcomeInstallFailed || err == nil {
		t.Fatalf("Check = %s, %v", got, err)
	}
	if in.attempts != 0 || a.held() {
		t.Errorf("attempts = %d held = %v: no marker, so nothing installs", in.attempts, a.held())
	}
}

func TestControllerCleanFailureRestoresTheMarkerExactly(t *testing.T) {
	for _, raw := range []string{
		`{"tag":"v0.8.7-rc.19","version":"0.8.7-rc.19","resume_autonomous":true,"written_at":"then"}`,
		`{not json`,
	} {
		c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, &fakeAdmission{}, &fakeInstaller{err: errors.New("offline")})
		if err := os.WriteFile(c.Marker.Path, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		if got, _ := c.Check(context.Background()); got != OutcomeInstallFailed {
			t.Fatalf("outcome = %s", got)
		}
		if got, _ := os.ReadFile(c.Marker.Path); string(got) != raw {
			t.Errorf("marker = %q, want %q", got, raw)
		}
	}
}

// BEHAVIOURAL RED-PROOF: resolve only a remembered failedTag and the card of
// an earlier process is never cleared.
func TestInstallCardClearsAfterAProcessRestart(t *testing.T) {
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, &fakeAdmission{}, &fakeInstaller{})
	resolved := 0
	c.ResolveInstallFailed = func(string) { resolved++ }
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if resolved != 1 {
		t.Fatalf("resolved = %d after an install by a process that remembers no failure", resolved)
	}
	if ok, _ := c.VerifyPending(context.Background(), fakeVerifier{}); !ok || resolved != 2 {
		t.Errorf("verified = %v resolved = %d, want the verification to resolve it too", ok, resolved)
	}
}

func TestVerifyInstalled(t *testing.T) {
	ctx := context.Background()
	setup := func(t *testing.T, v fakeVerifier) (*Controller, *fakeAdmission, chan string, *int) {
		a := &fakeAdmission{}
		c, _, _ := newController(t, nil, a, nil)
		restarted := make(chan string, 1)
		c.Restart = func(_ context.Context, p string) error { restarted <- p; return nil }
		started := new(int)
		c.StartAutonomous = func(context.Context, []string) error { *started++; return nil }
		if err := c.Marker.Write(Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21", ResumeAutonomous: true}); err != nil {
			t.Fatal(err)
		}
		if ok, _ := c.VerifyPending(ctx, fakeVerifier{err: errors.New("stale")}); ok || !a.hold {
			t.Fatal("setup: not held")
		}
		c.verifier = v
		return c, a, restarted, started
	}

	t.Run("the running build verifies", func(t *testing.T) {
		c, a, _, started := setup(t, fakeVerifier{installed: "0.8.7-rc.20"})
		if restarting, err := c.VerifyInstalled(ctx); restarting || err != nil {
			t.Fatalf("VerifyInstalled = %v, %v", restarting, err)
		}
		if _, left, _ := c.Marker.Read(); left || a.hold || *started != 1 {
			t.Errorf("marker left=%v hold=%v started=%d", left, a.hold, *started)
		}
	})
	for name, v := range map[string]fakeVerifier{
		"inconsistent":                  {},
		"running build does not verify": {installed: "0.8.7-rc.20", err: errors.New("pins differ")},
	} {
		t.Run(name, func(t *testing.T) {
			c, a, _, started := setup(t, v)
			if _, err := c.VerifyInstalled(ctx); err == nil {
				t.Fatal("no error")
			}
			if _, left, _ := c.Marker.Read(); !left || !a.hold || a.holdReleases != 0 || *started != 0 {
				t.Errorf("marker left=%v hold=%v: a failed verification changes nothing", left, a.hold)
			}
		})
	}
	for name, version := range map[string]string{"rollback": "0.8.6", "manual forward": "0.8.8"} {
		t.Run(name, func(t *testing.T) {
			c, a, restarted, _ := setup(t, fakeVerifier{installed: version})
			if restarting, err := c.VerifyInstalled(ctx); !restarting || err != nil {
				t.Fatalf("VerifyInstalled = %v, %v", restarting, err)
			}
			if got := <-restarted; got != "/usr/local/bin/nightgauge" {
				t.Errorf("restarted into %q, want the machine-resolved CLI", got)
			}
			c.mu.Lock() // the restart goroutine has finished
			defer c.mu.Unlock()
			p, ok, _ := c.Marker.Read()
			if !ok || p.Version != version || !p.ResumeAutonomous || !a.hold {
				t.Errorf("marker = %+v hold = %v: held until %s verifies at start", p, a.hold, version)
			}
		})
	}
}

func TestControllerQuiescesBeforeTheRestartAndRestoresAfterAFailedOne(t *testing.T) {
	a := &fakeAdmission{}
	c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.21"}}, a, &fakeInstaller{})
	c.Restart = func(context.Context, string) error {
		if a.quiesced != 1 {
			t.Error("exec'd over a loop that was not quiesced")
		}
		return errors.New("exec failed")
	}
	if got, _ := c.Check(context.Background()); got != OutcomeRestartFailed {
		t.Fatalf("outcome = %s", got)
	}
	if a.restored != 1 || !a.hold {
		t.Errorf("restored = %d hold = %v after a failed exec", a.restored, a.hold)
	}
}

type scriptedResolver struct {
	steps []func() (Build, bool, error)
}

func (r *scriptedResolver) Newest(context.Context, string) (Build, bool, error) {
	step := r.steps[0]
	if len(r.steps) > 1 {
		r.steps = r.steps[1:]
	}
	return step()
}

func TestControllerInstallsNothingItCannotReRead(t *testing.T) {
	published := func() (Build, bool, error) {
		return Build{Tag: "v0.8.7-rc.21", Version: mustVersion(t, "0.8.7-rc.21")}, true, nil
	}
	for name, second := range map[string]func() (Build, bool, error){
		"read error":   func() (Build, bool, error) { return Build{}, false, errors.New("502") },
		"build pulled": func() (Build, bool, error) { return Build{}, false, nil },
	} {
		a := &fakeAdmission{}
		in := &fakeInstaller{}
		r := &scriptedResolver{steps: []func() (Build, bool, error){published, second}}
		c, _, _ := newController(t, r, a, in)
		if got, _ := c.Check(context.Background()); got != OutcomeCurrent {
			t.Errorf("%s: outcome = %s", name, got)
		}
		if in.attempts != 0 || a.held() || a.drains != 1 || a.drainReleases != 1 {
			t.Errorf("%s: attempts = %d held = %v drains = %d", name, in.attempts, a.held(), a.drains)
		}
	}
}

func TestControllerARefusedSourceRaisesOneCardWithoutDraining(t *testing.T) {
	a := &fakeAdmission{}
	refused := func() (Build, bool, error) {
		return Build{}, false, &SourceAccessError{Source: "acme/tool", Status: 403}
	}
	c, _, _ := newController(t, &scriptedResolver{steps: []func() (Build, bool, error){refused}}, a, &fakeInstaller{})
	var raised []string
	resolved := 0
	c.RaiseInstallFailed = func(_, detail string) { raised = append(raised, detail) }
	c.ResolveInstallFailed = func(string) { resolved++ }
	_, _ = c.Check(context.Background())
	_, _ = c.Check(context.Background())
	if len(raised) != 1 || !strings.Contains(raised[0], "Actions read") || a.drains != 0 {
		t.Fatalf("cards = %v drains = %d", raised, a.drains)
	}
	c.Resolver = &fakeResolver{builds: []string{"0.8.7-rc.20"}}
	if _, err := c.Check(context.Background()); err != nil || resolved != 1 {
		t.Errorf("resolved = %d err = %v after the channel could be read", resolved, err)
	}
}

// A Stop that lands after the install read the earlier marker's intent still
// revokes it, on a success and on a failure that restores that marker.
//
// BEHAVIOURAL RED-PROOF: do not count revocations and both cases resume.
func TestStopDuringInstallRevokesACarriedIntent(t *testing.T) {
	for name, installErr := range map[string]error{"installed": nil, "install failed": errors.New("offline")} {
		t.Run(name, func(t *testing.T) {
			in := &fakeInstaller{err: installErr}
			c, _, _ := newController(t, &fakeResolver{builds: []string{"0.8.7-rc.22"}}, &fakeAdmission{}, in)
			if err := c.Marker.Write(Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21", ResumeAutonomous: true}); err != nil {
				t.Fatal(err)
			}
			in.onInstall = c.RevokeResume
			_, _ = c.Check(context.Background())
			if p, ok, err := c.Marker.Read(); err != nil || !ok || p.ResumeAutonomous {
				t.Errorf("marker = %+v, %v: the operator's Stop was lost", p, err)
			}
		})
	}
}
