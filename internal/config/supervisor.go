package config

// Dogfood supervisor configuration (#3477): the self_update and supervisor
// sections. Both are machine-tier keys (MachineTierKeys): whether a box
// follows a release channel, merges dependency PRs or spends model calls on
// judgment is a property of the box and is never committed to a repository.
//
//	self_update:
//	  channel: rc            # "" (off) | stable | rc
//	  poll_interval: 15m
//	  source: nightgauge/nightgauge
//	supervisor:
//	  dependabot:
//	    enabled: true
//	    interval: 10m
//	  judgment:
//	    enabled: true

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// selfUpdateSourceRe is GitHub's owner/repo alphabet. The source is placed in
// a URL path, so nothing outside it is accepted.
var selfUpdateSourceRe = regexp.MustCompile(`^[A-Za-z0-9-]+/[A-Za-z0-9._-]+$`)

// Self-update channels.
const (
	// SelfUpdateChannelStable follows the newest non-prerelease build.
	SelfUpdateChannelStable = "stable"
	// SelfUpdateChannelRC follows the newer of the newest stable Release and
	// the newest staging build of an -rc.N tag.
	SelfUpdateChannelRC = "rc"
)

// DefaultSelfUpdatePollInterval is how often a machine on a channel checks for
// a newer build when poll_interval is unset.
const DefaultSelfUpdatePollInterval = 15 * time.Minute

// minSelfUpdatePollInterval floors poll_interval so a typo cannot spend the
// unauthenticated GitHub quota in a loop.
const minSelfUpdatePollInterval = time.Minute

// DefaultSelfUpdateSource is the repository whose Releases and staging runs
// a channel follows.
const DefaultSelfUpdateSource = "nightgauge/nightgauge"

// SelfUpdateConfig is the self_update: section.
type SelfUpdateConfig struct {
	// Channel is "", "stable" or "rc". Empty means the machine does not
	// follow a channel and never installs a build on its own.
	Channel string `yaml:"channel,omitempty" json:"channel,omitempty"`
	// PollInterval is how often the channel is checked. 0 → default.
	PollInterval YAMLDuration `yaml:"poll_interval,omitempty" json:"pollInterval,omitempty"`
	// Source is the owner/repo whose releases are followed. Empty → default.
	Source string `yaml:"source,omitempty" json:"source,omitempty"`
}

// ResolvedChannel returns the normalised channel, "" when off. Safe on nil.
func (c *SelfUpdateConfig) ResolvedChannel() string {
	if c == nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(c.Channel))
}

// ResolvedPollInterval returns the poll interval, defaulted and floored.
func (c *SelfUpdateConfig) ResolvedPollInterval() time.Duration {
	if c == nil || c.PollInterval.Duration() <= 0 {
		return DefaultSelfUpdatePollInterval
	}
	if d := c.PollInterval.Duration(); d > minSelfUpdatePollInterval {
		return d
	}
	return minSelfUpdatePollInterval
}

// ResolvedSource returns the followed repository.
func (c *SelfUpdateConfig) ResolvedSource() string {
	if c == nil || strings.TrimSpace(c.Source) == "" {
		return DefaultSelfUpdateSource
	}
	return strings.TrimSpace(c.Source)
}

// Validate rejects an unknown channel or a malformed source.
func (c *SelfUpdateConfig) Validate() error {
	if c == nil {
		return nil
	}
	switch c.ResolvedChannel() {
	case "", SelfUpdateChannelStable, SelfUpdateChannelRC:
	default:
		return fmt.Errorf("self_update.channel: %q is not a channel (allowed: stable, rc, or empty for off)", c.Channel)
	}
	if s := strings.TrimSpace(c.Source); s != "" && (!selfUpdateSourceRe.MatchString(s) || strings.Contains(s, "..")) {
		return fmt.Errorf("self_update.source: must be owner/repo (got %q)", c.Source)
	}
	return nil
}

// DefaultDependabotSupervisorInterval is how often open Dependabot PRs are
// evaluated when supervisor.dependabot.interval is unset.
const DefaultDependabotSupervisorInterval = 10 * time.Minute

// SupervisorConfig is the supervisor: section.
type SupervisorConfig struct {
	Dependabot *DependabotSupervisorConfig `yaml:"dependabot,omitempty" json:"dependabot,omitempty"`
	Judgment   *JudgmentConfig             `yaml:"judgment,omitempty" json:"judgment,omitempty"`
}

// DependabotSupervisorConfig is supervisor.dependabot.
type DependabotSupervisorConfig struct {
	// Enabled opts the machine's daemon into merging green Dependabot PRs.
	// Unset → off.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// Interval between evaluations. 0 → default.
	Interval YAMLDuration `yaml:"interval,omitempty" json:"interval,omitempty"`
}

// JudgmentConfig is supervisor.judgment.
type JudgmentConfig struct {
	// Enabled opts the daemon into one bounded model call per judgment event.
	// Unset → off: no model is called and the events stay with the cards that
	// already name them.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
}

// DependabotEnabled reports whether the Dependabot supervisor runs. Safe on nil.
func (c *SupervisorConfig) DependabotEnabled() bool {
	return c != nil && c.Dependabot != nil && c.Dependabot.Enabled != nil && *c.Dependabot.Enabled
}

// DependabotInterval returns the evaluation interval, defaulted.
func (c *SupervisorConfig) DependabotInterval() time.Duration {
	if c == nil || c.Dependabot == nil || c.Dependabot.Interval.Duration() <= 0 {
		return DefaultDependabotSupervisorInterval
	}
	return c.Dependabot.Interval.Duration()
}

// JudgmentEnabled reports whether judgment events start a model stage.
func (c *SupervisorConfig) JudgmentEnabled() bool {
	return c != nil && c.Judgment != nil && c.Judgment.Enabled != nil && *c.Judgment.Enabled
}
