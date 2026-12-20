package selfupdate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/skillrender"
)

const verifyTarget = "0.8.7-rc.21"

// verifyFixture is a machine on which all three artifacts match.
type verifyFixture struct {
	v        RunningVerifier
	p        Pending
	bundle   string
	versions map[string]string // path → reported version
	listed   string
}

func newVerifyFixture(t *testing.T) *verifyFixture {
	t.Helper()
	dir := t.TempDir()
	cli := filepath.Join(dir, "nightgauge")
	f := &verifyFixture{
		bundle: filepath.Join(dir, "nightgauge.nightgauge-"+verifyTarget),
		p:      Pending{Tag: "v" + verifyTarget, Version: verifyTarget},
		listed: "ms-python.python@1.0.0\nnightgauge.nightgauge@" + verifyTarget + "\n",
	}
	f.versions = map[string]string{cli: verifyTarget, filepath.Join(f.bundle, bundleBinaryRel): verifyTarget}
	for _, skill := range skillrender.StageSkillDirs {
		writeVerifyFile(t, filepath.Join(f.bundle, BundleSkillsRel, skill, "SKILL.md"), "# skill")
	}
	writeVerifyFile(t, filepath.Join(f.bundle, bundleBuildInfoRel), `{"version":"`+verifyTarget+`"}`)
	f.v = RunningVerifier{
		Running:        "v" + verifyTarget,
		CLIPath:        cli,
		EditorCLI:      "code",
		RecordedBundle: func() (string, error) { return f.bundle, nil },
		ShippedFiles:   func() error { return nil },
		Run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == "code" {
				return []byte(f.listed), nil
			}
			v, ok := f.versions[name]
			if !ok {
				return nil, errors.New("no such file")
			}
			return []byte("nightgauge " + v + "\n"), nil
		},
	}
	return f
}

func writeVerifyFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRunningVerifierPassesWhenAllThreeMatch(t *testing.T) {
	f := newVerifyFixture(t)
	if err := f.v.Verify(context.Background(), f.p); err != nil {
		t.Fatalf("Verify = %v", err)
	}
	f.v.SkillsOverride = filepath.Join(f.bundle, BundleSkillsRel)
	if err := f.v.Verify(context.Background(), f.p); err != nil {
		t.Fatalf("Verify with the override on the bundle = %v", err)
	}
}

func TestRunningVerifierFailsEachArtifactByName(t *testing.T) {
	const (
		cli    = "installed CLI:"
		binary = "extension's bundled binary:"
		skills = "installed skills:"
	)
	for _, c := range []struct {
		name  string
		part  string
		spoil func(t *testing.T, f *verifyFixture)
	}{
		{"old binary running", cli, func(_ *testing.T, f *verifyFixture) { f.v.Running = "0.8.7-rc.20" }},
		{"installed CLI stale", cli, func(_ *testing.T, f *verifyFixture) { f.versions[f.v.CLIPath] = "0.8.7-rc.20" }},
		{"installed CLI gone", cli, func(_ *testing.T, f *verifyFixture) { delete(f.versions, f.v.CLIPath) }},
		{"no installed CLI", cli, func(_ *testing.T, f *verifyFixture) { f.v.CLIPath = "" }},
		{"no editor CLI", binary, func(_ *testing.T, f *verifyFixture) { f.v.EditorCLI = "" }},
		{"extension stale", binary, func(_ *testing.T, f *verifyFixture) { f.listed = "nightgauge.nightgauge@0.8.7-rc.20\n" }},
		{"no recorded bundle", binary, func(_ *testing.T, f *verifyFixture) {
			f.v.RecordedBundle = func() (string, error) { return "", errors.New("no record") }
		}},
		{"no bundle lookup", binary, func(_ *testing.T, f *verifyFixture) { f.v.RecordedBundle = nil }},
		// The editor lists the right version while the binary inside is stale:
		// the listed version is not evidence for the binary.
		{"bundled binary stale", binary, func(_ *testing.T, f *verifyFixture) {
			f.versions[filepath.Join(f.bundle, bundleBinaryRel)] = "0.8.7-rc.20"
		}},
		{"bundled binary gone", binary, func(_ *testing.T, f *verifyFixture) {
			delete(f.versions, filepath.Join(f.bundle, bundleBinaryRel))
		}},
		{"skills stamped older", skills, func(t *testing.T, f *verifyFixture) {
			writeVerifyFile(t, filepath.Join(f.bundle, bundleBuildInfoRel), `{"version":"0.8.7-rc.20"}`)
		}},
		{"no build stamp", skills, func(t *testing.T, f *verifyFixture) {
			if err := os.Remove(filepath.Join(f.bundle, bundleBuildInfoRel)); err != nil {
				t.Fatal(err)
			}
		}},
		{"a stage's skill missing", skills, func(t *testing.T, f *verifyFixture) {
			dir := filepath.Join(f.bundle, BundleSkillsRel, skillrender.StageSkillDirs["feature-dev"])
			if err := os.RemoveAll(dir); err != nil {
				t.Fatal(err)
			}
		}},
		{"override on another tree", skills, func(t *testing.T, f *verifyFixture) { f.v.SkillsOverride = t.TempDir() }},
		{"override on a missing tree", skills, func(t *testing.T, f *verifyFixture) {
			f.v.SkillsOverride = filepath.Join(t.TempDir(), "gone")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newVerifyFixture(t)
			c.spoil(t, f)
			err := f.v.Verify(context.Background(), f.p)
			if err == nil || !strings.HasPrefix(err.Error(), c.part) {
				t.Errorf("Verify = %v, want a failure named %q", err, c.part)
			}
		})
	}
}

// Installed is the mismatch card's check: one consistent build, whatever runs.
//
// BEHAVIOURAL RED-PROOF: return the CLI's version unchecked and every broken
// case reports a consistent install.
func TestRunningVerifierInstalled(t *testing.T) {
	ctx := context.Background()
	f := newVerifyFixture(t)
	// Neither the running version nor this process's skills root is compared.
	f.v.Running = "0.8.6"
	f.v.SkillsOverride = t.TempDir()
	if got, path, err := f.v.Installed(ctx); err != nil || got != verifyTarget || path != f.v.CLIPath {
		t.Fatalf("Installed = %q, %q, %v; want the consistent build", got, path, err)
	}

	for name, breakIt := range map[string]func(t *testing.T, f *verifyFixture){
		"no CLI":                    func(_ *testing.T, f *verifyFixture) { f.v.CLIPath = "" },
		"CLI does not run":          func(_ *testing.T, f *verifyFixture) { delete(f.versions, f.v.CLIPath) },
		"CLI at another version":    func(_ *testing.T, f *verifyFixture) { f.versions[f.v.CLIPath] = "0.8.6" },
		"no editor":                 func(_ *testing.T, f *verifyFixture) { f.v.EditorCLI = "" },
		"extension at another":      func(_ *testing.T, f *verifyFixture) { f.listed = "nightgauge.nightgauge@0.8.6\n" },
		"bundled binary at another": func(_ *testing.T, f *verifyFixture) { f.versions[filepath.Join(f.bundle, bundleBinaryRel)] = "0.8.6" },
		"skills at another": func(t *testing.T, f *verifyFixture) {
			writeVerifyFile(t, filepath.Join(f.bundle, bundleBuildInfoRel), `{"version":"0.8.6"}`)
		},
		"a skill missing": func(t *testing.T, f *verifyFixture) {
			if err := os.RemoveAll(filepath.Join(f.bundle, BundleSkillsRel)); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newVerifyFixture(t)
			breakIt(t, f)
			if got, _, err := f.v.Installed(ctx); err == nil || got != "" {
				t.Fatalf("Installed = %q, %v: an inconsistent install read as one build", got, err)
			}
		})
	}
}
