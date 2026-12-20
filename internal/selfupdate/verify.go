package selfupdate

// Verification after the restart (#3477). Three artifacts were installed and
// each is checked by itself, because any one of them can be stale while the
// others read right: the CLI (with the files shipped beside it, whose digests
// it pins), the binary inside the editor extension's bundle and the skills
// inside that bundle. Anything that cannot be checked is a failure, never a
// pass.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nightgauge/nightgauge/internal/skillrender"
)

// The bundle's layout, relative to the extension's directory.
var (
	bundleBinaryRel    = filepath.Join("dist", "bin", binaryName)
	bundleBuildInfoRel = filepath.Join("dist", "build-info.json")
	// BundleSkillsRel is the skills tree inside an extension directory.
	BundleSkillsRel = filepath.Join("dist", "skills")
)

// RunningVerifier checks the restarted process against the marker: the
// installed CLI, the extension's bundled binary and the bundled skills.
type RunningVerifier struct {
	// Running is this process's version.
	Running string
	// CLIPath is the CLI this machine installs to, resolved at start. It is
	// never read back from the pending-verify marker: agent stages can write
	// that directory, and verification runs this path.
	CLIPath string
	// EditorCLI is the editor's command. Empty fails verification: without it
	// the extension, which carries the bundled binary and skills, was neither
	// installed nor can be checked.
	EditorCLI string
	// RecordedBundle returns the extension directory the editor records as
	// installed, its binary's signature already checked. It never guesses
	// among the directories on disk.
	RecordedBundle func() (string, error)
	// SkillsOverride is NIGHTGAUGE_SKILLS_ROOT as this process sees it; when
	// set it is the tree stages render from, so it must be the bundle's.
	SkillsOverride string
	// ShippedFiles is the running build's check of the files shipped beside
	// it against the digests it pins. Nil fails verification.
	ShippedFiles func() error
	Run          CommandRunner
}

// Verify implements Verifier. The error names the part that failed.
func (v RunningVerifier) Verify(ctx context.Context, p Pending) error {
	if p.Version == "" {
		return errors.New("the pending-verify marker names no version")
	}
	run := v.Run
	if run == nil {
		run = ExecRunner
	}
	if err := v.verifyCLI(ctx, run, p); err != nil {
		return fmt.Errorf("installed CLI: %w", err)
	}
	bundle, err := v.verifyExtension(ctx, run, p)
	if err != nil {
		return fmt.Errorf("extension's bundled binary: %w", err)
	}
	if err := v.verifySkills(bundle, p); err != nil {
		return fmt.Errorf("installed skills: %w", err)
	}
	if err := v.verifyOverride(bundle); err != nil {
		return fmt.Errorf("installed skills: %w", err)
	}
	if v.ShippedFiles == nil {
		return errors.New("installed CLI: no check for the files shipped beside it")
	}
	if err := v.ShippedFiles(); err != nil {
		return fmt.Errorf("installed CLI: shipped files: %w", err)
	}
	return nil
}

// Installed implements Verifier: the installed CLI's version, when the
// extension, its bundled binary and the bundled skills are that same version.
// The running process, its skills root and its pins are not compared: those
// belong to a build that may not be the installed one, and the restart into
// it verifies them.
func (v RunningVerifier) Installed(ctx context.Context) (version, cliPath string, err error) {
	run := v.Run
	if run == nil {
		run = ExecRunner
	}
	if v.CLIPath == "" {
		return "", "", errors.New("installed CLI: no installed CLI was found to check")
	}
	got, err := binaryVersion(ctx, run, v.CLIPath)
	if err != nil {
		return "", "", fmt.Errorf("installed CLI: run %s: %w", v.CLIPath, err)
	}
	p := Pending{Version: got}
	bundle, err := v.verifyExtension(ctx, run, p)
	if err != nil {
		return "", "", fmt.Errorf("extension's bundled binary: %w", err)
	}
	if err := v.verifySkills(bundle, p); err != nil {
		return "", "", fmt.Errorf("installed skills: %w", err)
	}
	return got, v.CLIPath, nil
}

func (v RunningVerifier) verifyCLI(ctx context.Context, run CommandRunner, p Pending) error {
	if strings.TrimPrefix(v.Running, "v") != p.Version {
		return fmt.Errorf("the running binary is %s, want %s", v.Running, p.Version)
	}
	if v.CLIPath == "" {
		return errors.New("no installed CLI was found to check")
	}
	return wantBinaryVersion(ctx, run, v.CLIPath, p.Version)
}

// verifyExtension checks the installed extension and the binary it bundles,
// and returns the extension's directory.
func (v RunningVerifier) verifyExtension(ctx context.Context, run CommandRunner, p Pending) (string, error) {
	if v.EditorCLI == "" {
		return "", fmt.Errorf("no editor CLI (code) is on PATH, so the extension was not installed and cannot be checked: "+
			"install %s@%s, put code on PATH and restart the daemon", ExtensionID, p.Version)
	}
	out, err := run(ctx, v.EditorCLI, "--list-extensions", "--show-versions")
	if err != nil {
		return "", fmt.Errorf("list editor extensions: %w", err)
	}
	want := ExtensionID + "@" + p.Version
	if !slices.ContainsFunc(strings.Split(string(out), "\n"), func(line string) bool {
		return strings.EqualFold(strings.TrimSpace(line), want)
	}) {
		return "", fmt.Errorf("the editor extension is not %s", want)
	}
	if v.RecordedBundle == nil {
		return "", errors.New("no lookup for the extension's recorded bundle")
	}
	dir, err := v.RecordedBundle()
	if err != nil {
		return "", fmt.Errorf("find the recorded bundle: %w", err)
	}
	if err := wantBinaryVersion(ctx, run, filepath.Join(dir, bundleBinaryRel), p.Version); err != nil {
		return "", err
	}
	return dir, nil
}

// verifySkills checks the bundle's build stamp and that every stage's skill
// is in it.
func (v RunningVerifier) verifySkills(bundle string, p Pending) error {
	path := filepath.Join(bundle, bundleBuildInfoRel)
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read the bundle's build stamp: %w", err)
	}
	var info struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(data, &info); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	if strings.TrimPrefix(info.Version, "v") != p.Version {
		return fmt.Errorf("%s is stamped %q, want %s", path, info.Version, p.Version)
	}
	root := filepath.Join(bundle, BundleSkillsRel)
	for _, stage := range slices.Sorted(maps.Keys(skillrender.StageSkillDirs)) {
		if _, err := skillrender.Locate(stage, []string{root}); err != nil {
			return fmt.Errorf("the bundle has no %s skill: %w", stage, err)
		}
	}
	return nil
}

// verifyOverride checks that an explicit skills root points at the bundle.
func (v RunningVerifier) verifyOverride(bundle string) error {
	root := filepath.Join(bundle, BundleSkillsRel)
	if v.SkillsOverride == "" {
		return nil
	}
	same, err := samePath(v.SkillsOverride, root)
	if err != nil {
		return fmt.Errorf("resolve %s: %w", skillrender.SkillsRootEnv, err)
	}
	if !same {
		return fmt.Errorf("%s is %s, not the installed bundle's %s", skillrender.SkillsRootEnv, v.SkillsOverride, root)
	}
	return nil
}

func wantBinaryVersion(ctx context.Context, run CommandRunner, path, want string) error {
	got, err := binaryVersion(ctx, run, path)
	if err != nil {
		return fmt.Errorf("run %s: %w", path, err)
	}
	if got != want {
		return fmt.Errorf("%s reports %s, want %s", path, got, want)
	}
	return nil
}

func samePath(a, b string) (bool, error) {
	ai, err := os.Stat(a)
	if err != nil {
		return false, err
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false, err
	}
	return os.SameFile(ai, bi), nil
}
