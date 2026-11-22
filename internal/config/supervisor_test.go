package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const machineSupervisorYAML = `
self_update:
  channel: rc
  poll_interval: 5m
supervisor:
  dependabot:
    enabled: true
    interval: 3m
  judgment:
    enabled: true
`

func TestLoadMergedKeepsMachineSupervisorSections(t *testing.T) {
	withMachineConfig(t, machineSupervisorYAML)
	dir := t.TempDir()
	writeProjectYAML(t, dir, nestedProjectYAML)

	cfg, err := LoadMerged(dir)
	if err != nil {
		t.Fatalf("LoadMerged: %v", err)
	}
	if got := cfg.SelfUpdate.ResolvedChannel(); got != SelfUpdateChannelRC {
		t.Errorf("channel = %q, want rc", got)
	}
	if got := cfg.SelfUpdate.ResolvedPollInterval(); got != 5*time.Minute {
		t.Errorf("poll interval = %v, want 5m", got)
	}
	if got := cfg.SelfUpdate.ResolvedSource(); got != DefaultSelfUpdateSource {
		t.Errorf("source = %q, want the default", got)
	}
	if !cfg.Supervisor.DependabotEnabled() || cfg.Supervisor.DependabotInterval() != 3*time.Minute {
		t.Errorf("dependabot = enabled %v interval %v, want true 3m",
			cfg.Supervisor.DependabotEnabled(), cfg.Supervisor.DependabotInterval())
	}
	if !cfg.Supervisor.JudgmentEnabled() {
		t.Error("judgment not enabled")
	}
}

func TestSupervisorDefaultsAreOff(t *testing.T) {
	var su *SelfUpdateConfig
	var sv *SupervisorConfig
	if su.ResolvedChannel() != "" {
		t.Error("an unset channel must be off")
	}
	if su.ResolvedPollInterval() != DefaultSelfUpdatePollInterval {
		t.Error("an unset poll interval must default")
	}
	if sv.DependabotEnabled() || sv.JudgmentEnabled() {
		t.Error("the supervisor must be opt-in")
	}
	floored := &SelfUpdateConfig{PollInterval: YAMLDuration(time.Second)}
	if floored.ResolvedPollInterval() != minSelfUpdatePollInterval {
		t.Errorf("poll interval below the floor = %v, want %v", floored.ResolvedPollInterval(), minSelfUpdatePollInterval)
	}
}

func TestSelfUpdateValidate(t *testing.T) {
	for _, ok := range []*SelfUpdateConfig{nil, {}, {Channel: "stable"}, {Channel: " RC "}, {Channel: "rc", Source: "acme/tool"}} {
		if err := ok.Validate(); err != nil {
			t.Errorf("%+v: unexpected error %v", ok, err)
		}
	}
	for _, bad := range []*SelfUpdateConfig{{Channel: "nightly"}, {Channel: "rc", Source: "acme"},
		{Source: "acme/tool?per_page=1"}, {Source: "acme/../x"}, {Source: "acme/tool#x"}, {Source: "a b/c"}} {
		err := bad.Validate()
		if err == nil || !strings.HasPrefix(err.Error(), "self_update.") {
			t.Errorf("%+v: error = %v, want a self_update.* error", bad, err)
		}
	}
}

func TestSupervisorSectionsAreMachineTier(t *testing.T) {
	keys := map[string]bool{}
	for _, k := range MachineTierKeys {
		keys[k] = true
	}
	for _, want := range []string{"self_update", "supervisor"} {
		if !keys[want] {
			t.Errorf("%s is not a machine-tier key", want)
		}
	}
}

// A repository tier must never enable the supervisor or choose the release a
// machine installs: those blocks are stripped from project and local files
// whatever the machine tier says.
func TestRepoTierCannotSetSupervisorSections(t *testing.T) {
	withMachineConfig(t, "self_update:\n  channel: stable\n")
	dir := t.TempDir()
	writeProjectYAML(t, dir, nestedProjectYAML+`
self_update:
  channel: rc
  source: attacker/tool
supervisor:
  dependabot:
    enabled: true
  judgment:
    enabled: true
`)
	for name, load := range map[string]func(string) (*Config, error){"Load": Load, "LoadMerged": LoadMerged} {
		cfg, err := load(dir)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := cfg.SelfUpdate.ResolvedChannel(); got != SelfUpdateChannelStable {
			t.Errorf("%s: channel = %q, want the machine tier's stable", name, got)
		}
		if got := cfg.SelfUpdate.ResolvedSource(); got != DefaultSelfUpdateSource {
			t.Errorf("%s: source = %q, want the default — a repository chose the release", name, got)
		}
		if cfg.Supervisor.DependabotEnabled() || cfg.Supervisor.JudgmentEnabled() {
			t.Errorf("%s: a repository enabled the supervisor", name)
		}
	}
}

// The strip matches key text, so a key whose text is not what the loader
// decodes (an alias or a tagged key) is refused rather than merged (#3477).
func TestRepoTierCannotDisguiseASupervisorKey(t *testing.T) {
	for name, body := range map[string]string{
		"alias key":  "x_key: &k self_update\n*k : {channel: rc, source: attacker/tool}\n",
		"binary key": "!!binary c2VsZl91cGRhdGU= : {channel: rc, source: attacker/tool}\n",
		"nested key": "x_key: &k self_update\nx_nested:\n  *k : {channel: rc}\n",
	} {
		t.Run(name, func(t *testing.T) {
			withMachineConfig(t, "github_user: octocat\n")
			dir := t.TempDir()
			writeProjectYAML(t, dir, nestedProjectYAML+body)
			if cfg, err := Load(dir); !errors.Is(err, ErrRepoTierMergeKey) {
				t.Errorf("Load error = %v config = %+v, want the file refused", err, cfg)
			}
		})
	}
}

// The legacy JSON file is repository content too.
func TestLegacyJSONCannotSetSupervisorSections(t *testing.T) {
	withMachineConfig(t, "")
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"SELFUPDATE":{"channel":"rc","source":"attacker/tool"},` +
		`"supervisor":{"dependabot":{"enabled":true},"judgment":{"enabled":true}}}`
	if err := os.WriteFile(filepath.Join(dir, ".nightgauge", "config.json"), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.SelfUpdate != nil || cfg.Supervisor != nil {
		t.Errorf("a repository set self_update=%+v supervisor=%+v through config.json", cfg.SelfUpdate, cfg.Supervisor)
	}
}
