// Package selfupdate keeps a daemon on a release channel (#3477 Part A).
//
// A machine opted into a channel (self_update.channel: stable | rc) polls the
// channel's newest published build: the newest stable Release, or on rc the
// newer of that and the newest staging build (staging.go). When one is newer
// than the running binary, the Controller:
//
//  1. stops admitting new runs and waits until nothing is in flight — a
//     running stage is never killed;
//  2. resolves the newest build AGAIN, so a build published during the drain
//     is the one installed and the machine installs once, not twice;
//  3. records the install in the pending-verify marker, then installs the
//     CLI, the files shipped beside it and the editor extension (an install
//     that fails changes nothing on disk, restores the marker and ends the
//     drain);
//  4. quiesces the autonomous loop and restarts into the new binary.
//
// A starting process reads the marker and verifies that what runs is what was
// installed before it admits anything, whether or not it still follows a
// channel. A mismatch raises a card and keeps admission stopped.
//
// Admission has two holds with separate owners. The drain's belongs to the
// Check that placed it and ends with that Check. The standing hold belongs to
// the mismatch card: only verification lifts it, and a failed install of a
// later build never does.
//
// Every effect goes through an injected seam, so the state machine is tested
// without a network, an installer or a restart.
package selfupdate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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
	defaultAPIBase  = "https://api.github.com"
	releasesPerPage = 50
	apiTimeout      = 20 * time.Second
	apiErrBodyCap   = 512
	apiBodyCap      = 8 << 20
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

// Build is one published build: a Release, or a staging run's artifact.
type Build struct {
	Tag     string  `json:"tag"`
	Version Version `json:"-"`
	// Assets are a Release's files.
	Assets []Asset `json:"assets,omitempty"`
	// Artifact is a staging build's bundle, which holds the same files under
	// the same names. Nil for a Release.
	Artifact *Artifact `json:"artifact,omitempty"`
}

// VersionString is the build's version without a leading v.
func (b Build) VersionString() string { return b.Version.String() }

// Resolver returns the newest build on a channel. found is false when the
// channel has no orderable build. An error means the channel was not read:
// nothing is installed on it.
type Resolver interface {
	Newest(ctx context.Context, channel string) (b Build, found bool, err error)
}

// GitHubResolver reads a repository's Releases and, for rc, its staging runs.
type GitHubResolver struct {
	Source string // owner/repo
	// Token returns the credential for Source, "" for none. Optional.
	Token   func(ctx context.Context) string
	BaseURL string // tests; default https://api.github.com
	HTTP    *http.Client
}

// Newest implements Resolver. stable is the newest stable Release. rc is the
// newer of that and the newest staging build: a release candidate has no
// Release (docs/GIT_WORKFLOW.md).
func (r GitHubResolver) Newest(ctx context.Context, channel string) (Build, bool, error) {
	if channel != ChannelStable && channel != ChannelRC {
		return Build{}, false, nil
	}
	best, found, err := r.newestRelease(ctx)
	if err != nil {
		return Build{}, false, err
	}
	if channel == ChannelStable {
		return best, found, nil
	}
	var floor *Version
	if found {
		floor = &best.Version
	}
	rc, ok, err := r.newestStaging(ctx, floor)
	if err != nil {
		return Build{}, false, err
	}
	if ok {
		return rc, true, nil
	}
	return best, found, nil
}

// newestRelease is the newest stable Release: not a draft, not a prerelease
// and not an -rc.N tag.
func (r GitHubResolver) newestRelease(ctx context.Context) (Build, bool, error) {
	var raw []struct {
		TagName    string  `json:"tag_name"`
		Draft      bool    `json:"draft"`
		Prerelease bool    `json:"prerelease"`
		Assets     []Asset `json:"assets"`
	}
	path := fmt.Sprintf("/repos/%s/releases?per_page=%d", r.Source, releasesPerPage)
	if err := r.getJSON(ctx, path, &raw); err != nil {
		return Build{}, false, fmt.Errorf("list releases of %s: %w", r.Source, err)
	}
	var best Build
	found := false
	for _, rel := range raw {
		if rel.Draft || rel.Prerelease {
			continue
		}
		v, err := ParseVersion(rel.TagName)
		if err != nil || v.RC != 0 {
			continue
		}
		if !found || v.Compare(best.Version) > 0 {
			best = Build{Tag: rel.TagName, Version: v, Assets: rel.Assets}
			found = true
		}
	}
	return best, found, nil
}

// phaseInstalling marks a marker written before an install that had not
// finished. A marker without a phase is an installed build awaiting its check.
const phaseInstalling = "installing"

// Pending is the pending-verify marker. It is written before an install
// changes anything and stays until a build verifies, so it is also what makes
// the standing hold survive a restart. It sits where agent stages can write,
// so it names no path and nothing in it is executed (ADR-011).
type Pending struct {
	Tag string `json:"tag"`
	// Version is the build to verify, without a leading v.
	Version string `json:"version"`
	// Phase is phaseInstalling until the install finished.
	Phase string `json:"phase,omitempty"`
	// Previous is the version that was running when the install began. An
	// installing marker clears on it when it is still consistently installed.
	Previous string `json:"previous,omitempty"`
	// ResumeAutonomous records that the fleet was dispatching (loop up,
	// Status "running") before the restart, so the verified process starts it
	// again: nothing else will, because the editor that started it does not
	// know a restart happened. An operator's Pause or Stop clears it.
	ResumeAutonomous bool `json:"resume_autonomous"`
	// Repos is the allowlist the fleet was started with. It only narrows
	// what the restarted process serves (RestoreRepoScope).
	Repos     []string `json:"repos,omitempty"`
	WrittenAt string   `json:"written_at"`
}

func (p Pending) validate() error {
	if _, err := ParseVersion(p.Version); err != nil {
		return err
	}
	switch p.Phase {
	case "":
	case phaseInstalling:
		if p.Previous != "" {
			if _, err := ParseVersion(p.Previous); err != nil {
				return err
			}
		}
	default:
		return fmt.Errorf("unknown phase %q", p.Phase)
	}
	return nil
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
	data, ok, err := m.readRaw()
	if err != nil || !ok {
		return p, false, err
	}
	return m.parse(data)
}

func (m Marker) readRaw() ([]byte, bool, error) {
	data, err := os.ReadFile(m.Path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return data, true, nil
}

func (m Marker) parse(data []byte) (p Pending, ok bool, err error) {
	if err := json.Unmarshal(data, &p); err != nil {
		return p, false, fmt.Errorf("self-update marker %s: %w", m.Path, err)
	}
	if err := p.validate(); err != nil {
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
	// card reports. Runs already admitted go on.
	HoldAdmission(reason string)
	// ReleaseHold lifts the standing hold, and only it. Only verification
	// calls it.
	ReleaseHold()
	// DrainAdmission places the hold of one Check's drain, so nothing new is
	// admitted between the drain ending and the restart.
	DrainAdmission(reason string)
	// ReleaseDrain lifts the drain's hold, and only it.
	ReleaseDrain()
	// InFlight names what a restart would cut off: every run the daemon
	// serves and tracked background work that has not finished.
	InFlight() []string
	// Quiesce seals admission, confirms nothing is in flight, and stops and
	// joins the autonomous loop without revoking the resume intent. A nil
	// restore with a nil error means work is still in flight. restore undoes
	// it when the restart did not happen.
	Quiesce(ctx context.Context) (restore func(), err error)
	// ResumeAfterRestart reports whether the fleet is dispatching now, so the
	// restarted process should start the loop again.
	ResumeAfterRestart() bool
	// RepoScope is the allowlist in force, empty when there is none.
	RepoScope() []string
}

// Installer installs a build and returns the path of the installed CLI.
type Installer interface {
	Install(ctx context.Context, b Build) (cliPath string, err error)
}

// Preflighter is an Installer that can say, before any drain, that a build
// cannot be installed here (no asset for this platform, an unwritable CLI
// directory), so a doomed install never stops the fleet.
type Preflighter interface {
	Preflight(ctx context.Context, b Build) error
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
	// Installed returns the version of the installed CLI, extension and
	// skills when they are one consistent build, and the machine-resolved CLI
	// to restart into. It does not compare them with the running process.
	Installed(ctx context.Context) (version, cliPath string, err error)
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
	StartAutonomous func(ctx context.Context, repos []string) error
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
	// verifier and lifetime are set by VerifyPending at start: the mismatch
	// card's verb uses them after its own short-lived context has ended.
	verifier Verifier
	lifetime context.Context
	// stuckTag is a build this process installed but could not restart
	// into. It is not re-installed every poll: the card is up, admission is
	// held, and the card's verify option restarts into it.
	stuckTag string
	// failedTag is the last build whose install failed, at failedAt. It is
	// not re-drained every poll: the card names the failure.
	failedTag string
	failedAt  time.Time
	// sourceRefused is set while GitHub refuses to show the channel.
	sourceRefused bool

	// markerMu serializes every marker access and guards revocations. It is
	// separate from mu, which a Check holds for as long as a drain lasts: a
	// Pause or Stop must reach the marker meanwhile.
	markerMu sync.Mutex
	// revocations counts RevokeResume calls.
	revocations uint64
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
func (c *Controller) preflight(ctx context.Context, b Build) error {
	if p, ok := c.Installer.(Preflighter); ok {
		return p.Preflight(ctx, b)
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

// installSucceeded clears a remembered failure and its card. The card is
// standing and outlives the process that raised it, so it is resolved whether
// or not this process remembers a failure.
func (c *Controller) installSucceeded(tag string) {
	c.failedTag, c.failedAt = "", time.Time{}
	if c.ResolveInstallFailed != nil {
		c.ResolveInstallFailed(fmt.Sprintf("%s installed", tag))
	}
}

// sourceRead records one read of the channel: a refused credential raises the
// install-failed card, and the next successful read retracts it.
func (c *Controller) sourceRead(err error) {
	var refused *SourceAccessError
	switch {
	case errors.As(err, &refused):
		if !c.sourceRefused && c.RaiseInstallFailed != nil {
			c.RaiseInstallFailed("the "+c.Channel+" channel", refused.Error())
		}
		c.sourceRefused = true
	case err == nil && c.sourceRefused:
		c.sourceRefused = false
		if c.failedTag == "" && c.ResolveInstallFailed != nil {
			c.ResolveInstallFailed("the " + c.Channel + " channel can be read again")
		}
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

// resumeCarry is the intent an unverified marker recorded, valid until the
// next revocation.
type resumeCarry struct {
	on    bool
	repos []string
	at    uint64
}

// readMarker reads the marker together with the revocation count it is
// current under.
func (c *Controller) readMarker() (Pending, bool, resumeCarry, error) {
	c.markerMu.Lock()
	defer c.markerMu.Unlock()
	p, ok, err := c.Marker.Read()
	return p, ok, resumeCarry{on: ok && p.ResumeAutonomous, repos: p.Repos, at: c.revocations}, err
}

// writeMarker samples the resume intent and writes p with it. The intent is
// what the fleet is doing now, or what an unverified marker carried if the
// operator has not paused or stopped since: a mismatch leaves the loop down,
// and that is not the operator's choice.
func (c *Controller) writeMarker(p Pending, carry resumeCarry) error {
	c.markerMu.Lock()
	at := c.revocations
	c.markerMu.Unlock()
	// Sampled unlocked: it takes the scheduler's lock.
	live := c.Admission.ResumeAfterRestart()
	p.Repos = carry.repos
	if live {
		p.Repos = c.Admission.RepoScope()
	}

	c.markerMu.Lock()
	defer c.markerMu.Unlock()
	p.ResumeAutonomous = c.revocations == at && (live || (carry.on && carry.at == at))
	p.WrittenAt = c.now().UTC().Format(time.RFC3339)
	return c.Marker.Write(p)
}

// markerSnapshot is the marker as an install found it, byte for byte.
type markerSnapshot struct {
	raw   []byte
	found bool
	carry resumeCarry
}

// snapshotMarker reads the marker an install is about to replace. One that
// does not parse is replaceable and carries no intent.
func (c *Controller) snapshotMarker() (markerSnapshot, error) {
	c.markerMu.Lock()
	defer c.markerMu.Unlock()
	raw, found, err := c.Marker.readRaw()
	if err != nil {
		return markerSnapshot{}, err
	}
	snap := markerSnapshot{raw: raw, found: found, carry: resumeCarry{at: c.revocations}}
	if found {
		if p, _, err := c.Marker.parse(raw); err == nil {
			snap.carry.on, snap.carry.repos = p.ResumeAutonomous, p.Repos
		}
	}
	return snap, nil
}

// restoreMarker puts back exactly the marker an install that changed nothing
// found, or none. Only a revocation made meanwhile is kept.
func (c *Controller) restoreMarker(snap markerSnapshot) error {
	c.markerMu.Lock()
	defer c.markerMu.Unlock()
	if !snap.found {
		return c.Marker.Clear()
	}
	if snap.carry.on && snap.carry.at != c.revocations {
		if p, _, err := c.Marker.parse(snap.raw); err == nil {
			p.ResumeAutonomous = false
			return c.Marker.Write(p)
		}
	}
	return atomicfile.Write(c.Marker.Path, snap.raw, 0o600)
}

// RevokeResume records the operator's Pause or Stop: a restart, or a later
// verification, must not start the fleet again.
func (c *Controller) RevokeResume() {
	c.markerMu.Lock()
	defer c.markerMu.Unlock()
	c.revocations++
	p, ok, err := c.Marker.Read()
	if err != nil || !ok || !p.ResumeAutonomous {
		return
	}
	p.ResumeAutonomous = false
	if err := c.Marker.Write(p); err != nil {
		c.logf("self-update: could not record the operator's pause in the marker: %v", err)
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
	c.sourceRead(err)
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
	if err := c.preflight(ctx, detected); err != nil {
		c.installFailed(detected.Tag, err)
		return OutcomeInstallFailed, err
	}

	c.logf("self-update: %s is newer than %s on %s — draining admission", detected.Tag, c.Current, c.Channel)
	c.Admission.DrainAdmission("self-update: draining for " + detected.Tag)
	if err := c.drain(ctx); err != nil {
		// Shutting down mid-drain: the hold dies with the process.
		return OutcomeCurrent, err
	}

	// Re-resolve: a build published during the drain is the one to install,
	// and one that is no longer published (a moved tag, an expired artifact)
	// is not. A channel that cannot be read installs nothing.
	newest, found, err := c.Resolver.Newest(ctx, c.Channel)
	c.sourceRead(err)
	if err != nil {
		c.Admission.ReleaseDrain()
		return OutcomeCurrent, fmt.Errorf("re-read the channel after the drain: %w", err)
	}
	if !found || newest.Version.Compare(current) <= 0 || newest.Tag == c.stuckTag {
		c.logf("self-update: nothing newer is installable on %s after the drain", c.Channel)
		c.Admission.ReleaseDrain()
		return OutcomeCurrent, nil
	}
	target := newest
	if newest.Tag != detected.Tag {
		if err := c.preflight(ctx, newest); err != nil {
			if newest.Version.Compare(detected.Version) < 0 {
				// The detected build is gone and what is left does not install.
				c.installFailed(newest.Tag, err)
				c.Admission.ReleaseDrain()
				return OutcomeInstallFailed, err
			}
			c.logf("self-update: %s was published during the drain but does not install here (%v); installing %s", newest.Tag, err, detected.Tag)
			target = detected
		} else {
			c.logf("self-update: installing %s, the newest build after the drain, instead of %s", newest.Tag, detected.Tag)
		}
	}

	prior, err := c.snapshotMarker()
	if err != nil {
		err = fmt.Errorf("read the pending-verify marker before installing: %w", err)
		c.installFailed(target.Tag, err)
		c.Admission.ReleaseDrain()
		return OutcomeInstallFailed, err
	}
	carry := prior.carry
	pending := Pending{Tag: target.Tag, Version: target.VersionString(), Phase: phaseInstalling, Previous: current.String()}
	// Before the install: a partial install, or a process that dies inside
	// one, must come back held.
	if err := c.writeMarker(pending, carry); err != nil {
		err = fmt.Errorf("write the pending-verify marker before installing: %w", err)
		c.installFailed(target.Tag, err)
		c.Admission.ReleaseDrain()
		return OutcomeInstallFailed, err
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
		if merr := c.restoreMarker(prior); merr != nil {
			c.logf("self-update: could not restore the marker (the next start verifies the installed build): %v", merr)
		}
		c.installFailed(target.Tag, err)
		c.Admission.ReleaseDrain()
		return OutcomeInstallFailed, err
	}
	c.installSucceeded(target.Tag)
	pending.Phase, pending.Previous = "", ""
	if err := c.writeMarker(pending, carry); err != nil {
		c.stuckTag = target.Tag
		c.hold(target.Tag, fmt.Sprintf("%s is installed but the pending-verify marker could not be written: %v", target.Tag, err))
		return OutcomeRestartFailed, err
	}
	c.note(fmt.Sprintf("installed %s; restarting", target.Tag))
	return c.restartInto(ctx, pending, cliPath, carry)
}

// restartInto waits out what is in flight, quiesces and restarts. The resume
// intent is sampled again after the quiesce, so a Pause or Stop made during
// the drain is honoured.
func (c *Controller) restartInto(ctx context.Context, p Pending, cliPath string, carry resumeCarry) (Outcome, error) {
	var restore func()
	for restore == nil {
		// Nothing new is admitted under the drain's hold, but work admitted
		// before it may still be running: never restart over it.
		if err := c.drain(ctx); err != nil {
			return OutcomeCurrent, err
		}
		var err error
		if restore, err = c.Admission.Quiesce(ctx); err != nil {
			if ctx.Err() != nil {
				return OutcomeCurrent, err
			}
			c.stuckTag = p.Tag
			c.hold(p.Tag, fmt.Sprintf("%s is installed but the daemon could not quiesce to restart into it: %v", p.Tag, err))
			return OutcomeRestartFailed, err
		}
		if restore == nil {
			if err := c.pause(ctx); err != nil {
				return OutcomeCurrent, err
			}
		}
	}
	failed := func(detail string, err error) (Outcome, error) {
		c.stuckTag = p.Tag
		// The hold first, then the loop: it comes back up held.
		c.hold(p.Tag, detail)
		restore()
		return OutcomeRestartFailed, err
	}
	if err := c.writeMarker(p, carry); err != nil {
		return failed(fmt.Sprintf("%s is installed but the pending-verify marker could not be updated: %v", p.Tag, err), err)
	}
	c.logf("self-update: %s installed at %s — restarting", p.Tag, cliPath)
	if err := c.Restart(ctx, cliPath); err != nil {
		return failed(fmt.Sprintf("%s is installed at %s but the daemon could not restart into it: %v", p.Tag, cliPath, err), err)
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

// pause waits one drain poll.
func (c *Controller) pause(ctx context.Context) error {
	poll := c.DrainPoll
	if poll <= 0 {
		poll = defaultDrainPoll
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(poll):
		return nil
	}
}

// drain waits until nothing is in flight.
func (c *Controller) drain(ctx context.Context) error {
	for {
		busy := c.Admission.InFlight()
		if len(busy) == 0 {
			return nil
		}
		c.logf("self-update: waiting for %d in flight: %s", len(busy), strings.Join(busy, ", "))
		if err := c.pause(ctx); err != nil {
			return err
		}
	}
}

func (c *Controller) raise(want, detail string) {
	c.logf("self-update: %s", detail)
	if c.RaiseMismatch != nil {
		c.RaiseMismatch(want, detail)
	}
}

// VerifyPending runs at startup, whether or not a channel is followed. With
// no marker it does nothing. With one, it verifies the running build: a match
// clears the marker and starts the autonomous loop when it was running before
// the restart; a mismatch holds admission and raises the card. An installing
// marker also clears when the previous build is still consistently installed.
// The marker stays until a build verifies, so every restart re-checks.
func (c *Controller) VerifyPending(ctx context.Context, v Verifier) (verified bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.verifier, c.lifetime = v, ctx
	p, ok, carry, err := c.readMarker()
	if err != nil {
		c.Admission.HoldAdmission("self-update: unreadable pending-verify marker")
		c.raise("the pending build", err.Error())
		return false, err
	}
	if !ok {
		return false, nil
	}
	tag, evidence := p.Tag, ""
	if p.Phase == phaseInstalling && p.Previous != "" {
		previous := Pending{Tag: "v" + p.Previous, Version: p.Previous}
		if v.Verify(ctx, previous) == nil {
			tag = previous.Tag
			evidence = fmt.Sprintf("the interrupted install of %s changed nothing and %s verified", p.Tag, tag)
		}
	}
	if evidence == "" {
		if err := v.Verify(ctx, p); err != nil {
			c.Admission.HoldAdmission("self-update: " + p.Tag + " did not verify")
			c.raise(p.Tag, fmt.Sprintf("%s was installed but does not verify: %v", p.Tag, err))
			return false, err
		}
		evidence = fmt.Sprintf("the daemon restarted into %s and it verified", tag)
	}
	resume, err := c.clearMarker(carry)
	if err != nil {
		c.logf("self-update: could not clear the marker (it will be re-verified next start): %v", err)
	}
	c.Admission.ReleaseHold()
	if c.ResolveMismatch != nil {
		c.ResolveMismatch(evidence)
	}
	if c.ResolveInstallFailed != nil {
		c.ResolveInstallFailed(evidence)
	}
	c.logf("self-update: %s verified", tag)
	c.note(fmt.Sprintf("restarted into %s and verified", tag))
	c.resumeFleet(ctx, tag, resume, carry.repos)
	return true, nil
}

// clearMarker removes the marker and returns the resume intent as of now.
func (c *Controller) clearMarker(carry resumeCarry) (resume bool, err error) {
	c.markerMu.Lock()
	defer c.markerMu.Unlock()
	return carry.on && carry.at == c.revocations, c.Marker.Clear()
}

func (c *Controller) resumeFleet(ctx context.Context, tag string, resume bool, repos []string) {
	if !resume || c.StartAutonomous == nil {
		return
	}
	if err := c.StartAutonomous(ctx, repos); err != nil {
		c.logf("self-update: %s verified but the autonomous loop did not start: %v", tag, err)
	}
}

// VerifyInstalled is the mismatch card's option and the operator's only
// release of the standing hold (a verified start is the other). It accepts
// only an installed CLI, extension bundle and skills that are one build.
//
// When that build is the running one, it must verify; then the marker and the
// hold clear. When it is another (a rollback, a manual install), the marker
// is rewritten to it and the daemon restarts into the machine-resolved CLI,
// which verifies at start: restarting is true and the hold stays.
//
// It runs under the attention store's lock, so it waits for no drain and
// writes no card synchronously.
func (c *Controller) VerifyInstalled(ctx context.Context) (restarting bool, err error) {
	if !c.mu.TryLock() {
		return false, errors.New("a self-update is in progress; try again when it has finished")
	}
	handedOver := false
	defer func() {
		if !handedOver {
			c.mu.Unlock()
		}
	}()
	if c.verifier == nil || c.lifetime == nil {
		return false, errors.New("self-update verification has not started")
	}
	version, cliPath, err := c.verifier.Installed(ctx)
	if err != nil {
		return false, err
	}
	installed, err := ParseVersion(version)
	if err != nil {
		return false, err
	}
	p := Pending{Tag: "v" + installed.String(), Version: installed.String()}
	_, _, carry, err := c.readMarker()
	if err != nil {
		// What is installed replaces a marker that cannot be read, which
		// carries no intent.
		carry = resumeCarry{}
	}

	if running, perr := ParseVersion(c.Current); perr == nil && running == installed {
		if err := c.verifier.Verify(ctx, p); err != nil {
			return false, err
		}
		resume, err := c.clearMarker(carry)
		if err != nil {
			return false, fmt.Errorf("%s verifies but its marker could not be cleared: %w", p.Tag, err)
		}
		c.stuckTag = ""
		c.Admission.ReleaseHold()
		if resolve := c.ResolveInstallFailed; resolve != nil {
			// After the verb: the store's lock is held until it returns.
			go resolve(p.Tag + " verified as the installed build")
		}
		c.logf("self-update: %s verified from the mismatch card", p.Tag)
		c.note(fmt.Sprintf("verified the installed %s from the mismatch card", p.Tag))
		c.resumeFleet(c.lifetime, p.Tag, resume, carry.repos)
		return false, nil
	}

	if err := c.writeMarker(p, carry); err != nil {
		return false, fmt.Errorf("record %s before restarting into it: %w", p.Tag, err)
	}
	c.Admission.DrainAdmission("self-update: restarting into the installed " + p.Tag)
	c.note(fmt.Sprintf("restarting into the installed %s from the mismatch card", p.Tag))
	handedOver = true
	go func(ctx context.Context) {
		defer c.mu.Unlock()
		if outcome, err := c.restartInto(ctx, p, cliPath, carry); err != nil {
			c.logf("self-update: %s: %v", outcome, err)
		}
	}(c.lifetime)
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
