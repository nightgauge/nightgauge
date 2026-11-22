// Package selfupdate keeps a daemon on a release channel (#3477 Part A).
//
// A machine opted into a channel (self_update.channel: stable | rc) polls the
// channel's newest published build. When one is newer than the running
// binary, the Controller:
//
//  1. stops admitting new work and waits until nothing is in flight — a
//     running stage is never killed;
//  2. resolves the newest build AGAIN, so a build published during the drain
//     is the one installed and the machine installs once, not twice;
//  3. installs the CLI and the editor extension (an install that fails
//     changes nothing on disk, and the drain's hold is lifted);
//  4. writes a pending-verify marker and restarts into the new binary.
//
// The restarted process reads the marker and verifies that what runs is what
// was installed before it admits anything. A mismatch raises a card and keeps
// admission stopped; only a verified build resumes.
//
// Admission has two holds with separate owners. The drain's belongs to the
// Check that placed it and ends with that Check. The standing hold belongs to
// the mismatch card: a failed install of a later build never lifts it.
//
// Every effect goes through an injected seam, so the state machine is tested
// without a network, an installer or a restart.
package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/nightgauge/nightgauge/internal/atomicfile"
	"github.com/nightgauge/nightgauge/internal/config"
)

// Channels: the config's names, so the two cannot drift.
const (
	ChannelStable = config.SelfUpdateChannelStable
	ChannelRC     = config.SelfUpdateChannelRC
)

// GitHub release reads.
const (
	defaultAPIBase     = "https://api.github.com"
	releasesPerPage    = 50
	releasesTimeout    = 20 * time.Second
	releasesErrBodyCap = 512
	releasesBodyCap    = 8 << 20
)

// Version is a parsed release version: MAJOR.MINOR.PATCH with an optional
// -rc.N prerelease. Any other prerelease form does not parse, so a channel
// never follows a build it cannot order.
type Version struct {
	Core [3]int
	// RC is the -rc.N number, 0 for a release.
	RC int
}

// ParseVersion parses "v0.8.7", "0.8.7" or "v0.8.7-rc.21".
func ParseVersion(s string) (Version, error) {
	raw := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSpace(s), "v"), "V")
	var v Version
	core, pre, hasPre := strings.Cut(raw, "-")
	parts := strings.Split(core, ".")
	if len(parts) != 3 {
		return v, fmt.Errorf("version %q: want MAJOR.MINOR.PATCH", s)
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, fmt.Errorf("version %q: component %q is not a number", s, p)
		}
		v.Core[i] = n
	}
	if hasPre {
		num, ok := strings.CutPrefix(pre, "rc.")
		n, err := strconv.Atoi(num)
		if !ok || err != nil || n <= 0 {
			return v, fmt.Errorf("version %q: only -rc.N prereleases are ordered", s)
		}
		v.RC = n
	}
	return v, nil
}

// String renders the version without a leading v.
func (v Version) String() string {
	s := fmt.Sprintf("%d.%d.%d", v.Core[0], v.Core[1], v.Core[2])
	if v.RC > 0 {
		s += fmt.Sprintf("-rc.%d", v.RC)
	}
	return s
}

// Compare returns -1, 0 or 1. A release orders after every rc of the same core.
func (v Version) Compare(o Version) int {
	for i := range v.Core {
		if v.Core[i] != o.Core[i] {
			if v.Core[i] < o.Core[i] {
				return -1
			}
			return 1
		}
	}
	switch {
	case v.RC == o.RC:
		return 0
	case v.RC == 0:
		return 1
	case o.RC == 0:
		return -1
	case v.RC < o.RC:
		return -1
	default:
		return 1
	}
}

// Asset is one downloadable file of a release.
type Asset struct {
	Name string `json:"name"`
	URL  string `json:"browser_download_url"`
}

// Build is one published release.
type Build struct {
	Tag     string  `json:"tag"`
	Version Version `json:"-"`
	Assets  []Asset `json:"assets,omitempty"`
}

// VersionString is the build's version without a leading v.
func (b Build) VersionString() string { return b.Version.String() }

// Resolver returns the newest build on a channel. found is false when the
// channel has no orderable build.
type Resolver interface {
	Newest(ctx context.Context, channel string) (b Build, found bool, err error)
}

// GitHubResolver reads a repository's releases.
type GitHubResolver struct {
	Source  string // owner/repo
	Token   string // optional
	BaseURL string // tests; default https://api.github.com
	HTTP    *http.Client
}

// Newest implements Resolver over GET /repos/{source}/releases.
func (r GitHubResolver) Newest(ctx context.Context, channel string) (Build, bool, error) {
	base := strings.TrimRight(r.BaseURL, "/")
	if base == "" {
		base = defaultAPIBase
	}
	client := r.HTTP
	if client == nil {
		client = &http.Client{Timeout: releasesTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		fmt.Sprintf("%s/repos/%s/releases?per_page=%d", base, r.Source, releasesPerPage), nil)
	if err != nil {
		return Build{}, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if r.Token != "" {
		req.Header.Set("Authorization", "Bearer "+r.Token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return Build{}, false, fmt.Errorf("list releases of %s: %w", r.Source, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, releasesErrBodyCap))
		return Build{}, false, fmt.Errorf("list releases of %s: HTTP %d: %s", r.Source, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var raw []struct {
		TagName    string  `json:"tag_name"`
		Draft      bool    `json:"draft"`
		Prerelease bool    `json:"prerelease"`
		Assets     []Asset `json:"assets"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, releasesBodyCap)).Decode(&raw); err != nil {
		return Build{}, false, fmt.Errorf("decode releases of %s: %w", r.Source, err)
	}
	var best Build
	found := false
	for _, rel := range raw {
		if rel.Draft {
			continue
		}
		v, err := ParseVersion(rel.TagName)
		if err != nil {
			continue
		}
		if !OnChannel(channel, v, rel.Prerelease) {
			continue
		}
		if !found || v.Compare(best.Version) > 0 {
			best = Build{Tag: rel.TagName, Version: v, Assets: rel.Assets}
			found = true
		}
	}
	return best, found, nil
}

// OnChannel reports whether a build belongs to a channel: stable takes only
// releases, rc takes releases and -rc.N prereleases.
func OnChannel(channel string, v Version, prerelease bool) bool {
	switch channel {
	case ChannelStable:
		return v.RC == 0 && !prerelease
	case ChannelRC:
		return true
	default:
		return false
	}
}

// Pending is the pending-verify marker written before a restart.
type Pending struct {
	Tag string `json:"tag"`
	// Version is the installed version, without a leading v.
	Version string `json:"version"`
	// ResumeAutonomous records that the fleet was dispatching (loop up,
	// Status "running") before the restart, so the verified process starts it
	// again: nothing else will, because the editor that started it does not
	// know a restart happened. A paused or halted fleet records false and
	// comes back stopped.
	ResumeAutonomous bool   `json:"resume_autonomous"`
	WrittenAt        string `json:"written_at"`
}

// Marker persists Pending at Path.
type Marker struct{ Path string }

// Write records p.
func (m Marker) Write(p Pending) error {
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.Path), 0o700); err != nil {
		return err
	}
	return atomicfile.Write(m.Path, data, 0o600)
}

// Read returns the marker; ok is false when there is none.
func (m Marker) Read() (p Pending, ok bool, err error) {
	data, err := os.ReadFile(m.Path)
	if errors.Is(err, os.ErrNotExist) {
		return p, false, nil
	}
	if err != nil {
		return p, false, err
	}
	if err := json.Unmarshal(data, &p); err != nil {
		return p, false, fmt.Errorf("self-update marker %s: %w", m.Path, err)
	}
	return p, true, nil
}

// Clear removes the marker.
func (m Marker) Clear() error {
	if err := os.Remove(m.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Admission is the scheduler's admission control. It keeps two holds, each
// with one owner and its own release; admission is stopped while either is
// set, and neither release touches the other hold.
type Admission interface {
	// HoldAdmission places the standing hold of a build that did not verify,
	// could not be restarted into or half installed: the hold the mismatch
	// card reports. Work in flight runs on. The operator's Resume lifts it.
	HoldAdmission(reason string)
	// ReleaseHold lifts the standing hold, and only it.
	ReleaseHold()
	// DrainAdmission places the hold of one Check's drain. Resume does not
	// lift it, so nothing is admitted between the drain ending and the restart.
	DrainAdmission(reason string)
	// ReleaseDrain lifts the drain's hold, and only it.
	ReleaseDrain()
	// InFlight counts what a restart would cut off: runs and tracked
	// background work that have not finished.
	InFlight() int
	// ResumeAfterRestart reports whether the fleet is dispatching now, so the
	// restarted process should start the loop again.
	ResumeAfterRestart() bool
}

// Installer installs a build and returns the path of the installed CLI.
type Installer interface {
	Install(ctx context.Context, b Build) (cliPath string, err error)
}

// Preflighter is an Installer that can say, before any drain, that a build
// cannot be installed here (no asset for this platform, an unwritable CLI
// directory), so a doomed install never stops the fleet.
type Preflighter interface {
	Preflight(b Build) error
}

// ErrPartialInstall marks an install that changed something on disk and could
// not undo it: what runs is no longer what is installed, so admission stays
// held and the mismatch card goes up.
var ErrPartialInstall = errors.New("partial install")

// defaultInstallRetry is how long a build whose install failed is left alone
// before it is tried again. A newer build is tried at once.
const defaultInstallRetry = 6 * time.Hour

// defaultDrainPoll is how often a drain re-counts what is in flight.
const defaultDrainPoll = 15 * time.Second

// Verifier checks that what runs is what was installed.
type Verifier interface {
	Verify(ctx context.Context, p Pending) error
}

// Outcome is what one Check did.
type Outcome string

const (
	OutcomeOff           Outcome = "off"
	OutcomeCurrent       Outcome = "current"
	OutcomeInstallFailed Outcome = "install_failed"
	OutcomeRestartFailed Outcome = "restart_failed"
	OutcomeRestarting    Outcome = "restarting"
)

// Controller runs the drain → install → restart state machine.
type Controller struct {
	Channel   string
	Current   string // the running binary's version
	Resolver  Resolver
	Admission Admission
	Installer Installer
	Marker    Marker
	// Restart replaces the process with cliPath. In production it returns
	// only on failure.
	Restart func(ctx context.Context, cliPath string) error
	// RaiseMismatch raises the blocking card for a build that did not verify
	// or could not start.
	RaiseMismatch func(want, detail string)
	// ResolveMismatch retracts that card once a build verifies.
	ResolveMismatch func(evidence string)
	// RaiseInstallFailed raises the card for a build that could not be
	// installed; ResolveInstallFailed retracts it once an install succeeds.
	RaiseInstallFailed   func(tag, detail string)
	ResolveInstallFailed func(evidence string)
	// StartAutonomous starts the autonomous loop after a verified restart.
	StartAutonomous func(ctx context.Context) error
	DrainPoll       time.Duration
	// InstallRetry is how long a failed build is left alone; 0 means
	// defaultInstallRetry.
	InstallRetry time.Duration
	Logf         func(format string, args ...any)
	// Note appends one line to the supervisor log; nil drops it.
	Note func(line string)
	// Now is the clock; nil means time.Now.
	Now func() time.Time

	mu sync.Mutex
	// stuckTag is a build this process installed but could not restart
	// into. It is not re-installed every poll: the card is up, admission is
	// held, and the operator restarts the daemon.
	stuckTag string
	// failedTag is the last build whose install failed, at failedAt. It is
	// not re-drained every poll: the card names the failure.
	failedTag string
	failedAt  time.Time
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Controller) installRetry() time.Duration {
	if c.InstallRetry > 0 {
		return c.InstallRetry
	}
	return defaultInstallRetry
}

// preflight asks the installer, when it can, whether b installs here.
func (c *Controller) preflight(b Build) error {
	if p, ok := c.Installer.(Preflighter); ok {
		return p.Preflight(b)
	}
	return nil
}

// installFailed remembers tag and raises the card once per tag.
func (c *Controller) installFailed(tag string, err error) {
	first := c.failedTag != tag
	c.failedTag, c.failedAt = tag, c.now()
	c.logf("self-update: %s cannot be installed, nothing changed; retrying in %s or on a newer build: %v", tag, c.installRetry(), err)
	if first && c.RaiseInstallFailed != nil {
		c.RaiseInstallFailed(tag, err.Error())
	}
}

// installSucceeded clears a remembered failure and its card.
func (c *Controller) installSucceeded(tag string) {
	if c.failedTag == "" {
		return
	}
	c.failedTag, c.failedAt = "", time.Time{}
	if c.ResolveInstallFailed != nil {
		c.ResolveInstallFailed(fmt.Sprintf("%s installed", tag))
	}
}

func (c *Controller) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c *Controller) note(line string) {
	if c.Note != nil {
		c.Note(line)
	}
}

// Check polls the channel once and, when a newer build is published, drains,
// installs and restarts. It is serialized: a second Check waits for the first.
func (c *Controller) Check(ctx context.Context) (Outcome, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.Channel == "" {
		return OutcomeOff, nil
	}
	current, err := ParseVersion(c.Current)
	if err != nil {
		return OutcomeOff, fmt.Errorf("self-update: the running build %q has no release version: %w", c.Current, err)
	}
	detected, found, err := c.Resolver.Newest(ctx, c.Channel)
	if err != nil {
		return OutcomeCurrent, err
	}
	if !found || detected.Version.Compare(current) <= 0 {
		return OutcomeCurrent, nil
	}
	if detected.Tag == c.stuckTag {
		return OutcomeRestartFailed, nil
	}

	if detected.Tag == c.failedTag && c.now().Sub(c.failedAt) < c.installRetry() {
		return OutcomeInstallFailed, nil
	}
	// What can be checked without stopping the fleet is checked first, so a
	// build that cannot install here never drains it.
	if err := c.preflight(detected); err != nil {
		c.installFailed(detected.Tag, err)
		return OutcomeInstallFailed, err
	}

	c.logf("self-update: %s is newer than %s on %s — draining admission", detected.Tag, c.Current, c.Channel)
	resume := c.Admission.ResumeAfterRestart()
	c.Admission.DrainAdmission("self-update: draining for " + detected.Tag)
	if err := c.drain(ctx); err != nil {
		// Shutting down mid-drain: the hold dies with the process.
		return OutcomeCurrent, err
	}

	// Re-resolve: a build published during the drain is the one to install.
	target := detected
	if newest, ok, err := c.Resolver.Newest(ctx, c.Channel); err != nil {
		c.logf("self-update: re-resolve after the drain failed (%v); installing %s", err, detected.Tag)
	} else if ok && newest.Version.Compare(detected.Version) > 0 {
		if err := c.preflight(newest); err != nil {
			c.logf("self-update: %s was published during the drain but does not install here (%v); installing %s", newest.Tag, err, detected.Tag)
		} else {
			c.logf("self-update: %s was published during the drain — installing it instead of %s", newest.Tag, detected.Tag)
			target = newest
		}
	}

	cliPath, err := c.Installer.Install(ctx, target)
	if errors.Is(err, ErrPartialInstall) {
		c.stuckTag = target.Tag
		c.hold(target.Tag, fmt.Sprintf("installing %s changed the machine and could not be undone: %v", target.Tag, err))
		return OutcomeRestartFailed, err
	}
	if err != nil {
		// The installer changes nothing until every part is in place, so the
		// running build is still the installed one: end this drain and back
		// off. A hold an earlier mismatch or failed restart left is not this
		// drain's to lift: it stays until that card's condition clears.
		c.installFailed(target.Tag, err)
		c.Admission.ReleaseDrain()
		return OutcomeInstallFailed, err
	}
	c.installSucceeded(target.Tag)
	if err := c.Marker.Write(Pending{
		Tag: target.Tag, Version: target.VersionString(), ResumeAutonomous: resume,
		WrittenAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		c.stuckTag = target.Tag
		c.hold(target.Tag, fmt.Sprintf("%s is installed but the pending-verify marker could not be written: %v", target.Tag, err))
		return OutcomeRestartFailed, err
	}
	// Nothing is admitted under the drain's hold, but tracked background work
	// started before it may still be running: never restart over it.
	if err := c.drain(ctx); err != nil {
		return OutcomeCurrent, err
	}
	c.logf("self-update: %s installed at %s — restarting", target.Tag, cliPath)
	c.note(fmt.Sprintf("installed %s; restarting", target.Tag))
	if err := c.Restart(ctx, cliPath); err != nil {
		c.stuckTag = target.Tag
		c.hold(target.Tag, fmt.Sprintf("%s is installed at %s but the daemon could not restart into it: %v", target.Tag, cliPath, err))
		return OutcomeRestartFailed, err
	}
	return OutcomeRestarting, nil
}

// hold places the standing hold, ends the drain and raises the mismatch
// card: what is installed is not what runs. The standing hold is placed
// first, so admission is never open between the two.
func (c *Controller) hold(want, detail string) {
	c.Admission.HoldAdmission("self-update: " + detail)
	c.Admission.ReleaseDrain()
	c.raise(want, detail)
}

// drain waits until nothing is in flight.
func (c *Controller) drain(ctx context.Context) error {
	poll := c.DrainPoll
	if poll <= 0 {
		poll = defaultDrainPoll
	}
	for {
		n := c.Admission.InFlight()
		if n == 0 {
			return nil
		}
		c.logf("self-update: waiting for %d run(s) in flight", n)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(poll):
		}
	}
}

func (c *Controller) raise(want, detail string) {
	c.logf("self-update: %s", detail)
	if c.RaiseMismatch != nil {
		c.RaiseMismatch(want, detail)
	}
}

// VerifyPending runs at startup. With no marker it does nothing. With one, it
// verifies the running build: a match clears the marker and starts the
// autonomous loop when it was running before the restart; a mismatch holds
// admission and raises the card. The marker stays until a build verifies, so
// every restart re-checks.
func (c *Controller) VerifyPending(ctx context.Context, v Verifier) (verified bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	p, ok, err := c.Marker.Read()
	if err != nil {
		c.Admission.HoldAdmission("self-update: unreadable pending-verify marker")
		c.raise("the pending build", err.Error())
		return false, err
	}
	if !ok {
		return false, nil
	}
	if err := v.Verify(ctx, p); err != nil {
		c.Admission.HoldAdmission("self-update: " + p.Tag + " did not verify")
		c.raise(p.Tag, fmt.Sprintf("%s was installed but does not verify: %v", p.Tag, err))
		return false, err
	}
	if err := c.Marker.Clear(); err != nil {
		c.logf("self-update: could not clear the marker (it will be re-verified next start): %v", err)
	}
	c.Admission.ReleaseHold()
	if c.ResolveMismatch != nil {
		c.ResolveMismatch(fmt.Sprintf("the daemon restarted into %s and it verified", p.Tag))
	}
	c.logf("self-update: %s verified", p.Tag)
	c.note(fmt.Sprintf("restarted into %s and verified", p.Tag))
	if p.ResumeAutonomous && c.StartAutonomous != nil {
		if err := c.StartAutonomous(ctx); err != nil {
			c.logf("self-update: %s verified but the autonomous loop did not start: %v", p.Tag, err)
		}
	}
	return true, nil
}

// Run polls every interval until ctx ends.
func (c *Controller) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if outcome, err := c.Check(ctx); err != nil {
			c.logf("self-update: %s: %v", outcome, err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
