package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// maxAssetBytes bounds every download; a release archive is tens of MB.
const maxAssetBytes = 512 << 20

const (
	// checksumsAsset lists the sha256 of every other asset of a release.
	checksumsAsset = "checksums.txt"
	// binaryName is the CLI's file name inside the release archive.
	binaryName = "nightgauge"
	// downloadTimeout bounds one asset download.
	downloadTimeout = 5 * time.Minute
)

// CommandRunner runs a program and returns its combined output. Tests inject
// one; production uses ExecRunner.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// ExecRunner runs name with os/exec.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	return exec.CommandContext(ctx, name, args...).CombinedOutput()
}

// ArchiveName is the GoReleaser archive for a version and platform:
// nightgauge_<version>_<os>_<arch>.tar.gz.
func ArchiveName(version, goos, goarch string) string {
	return fmt.Sprintf("nightgauge_%s_%s_%s.tar.gz", version, goos, goarch)
}

// VSIXName is the per-target extension package: nightgauge-<target>-<version>.vsix.
func VSIXName(version, goos, goarch string) string {
	arch := goarch
	if arch == "amd64" {
		arch = "x64"
	}
	platform := goos
	if goos == "windows" {
		platform = "win32"
	}
	return fmt.Sprintf("nightgauge-%s-%s-%s.vsix", platform, arch, version)
}

// ExtensionID is the Marketplace id `code --list-extensions` prints.
const ExtensionID = "nightgauge.nightgauge"

// ReleaseInstaller installs a release's CLI and editor extension.
//
// Nothing on disk changes until every part is staged and checked: the archive
// is verified against checksums.txt, the extracted binary must report the
// target version, and the extension is installed before the CLI is moved into
// place with one rename. A failure at any step leaves the running build as the
// installed one.
type ReleaseInstaller struct {
	// CLIPath is the CLI binary to replace.
	CLIPath string
	// EditorCLI is the editor's command (`code`); empty skips the extension.
	EditorCLI string
	GOOS      string
	GOARCH    string
	HTTP      *http.Client
	Run       CommandRunner
}

func (in ReleaseInstaller) platform() (string, string) {
	goos, goarch := in.GOOS, in.GOARCH
	if goos == "" {
		goos = runtime.GOOS
	}
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	return goos, goarch
}

func (in ReleaseInstaller) runner() CommandRunner {
	if in.Run != nil {
		return in.Run
	}
	return ExecRunner
}

// managedPathMarkers are path segments of a CLI a package manager owns. A
// binary under one is updated by that manager, never replaced in place: a
// replaced Homebrew cask symlink becomes a plain file the manager no longer
// tracks.
var managedPathMarkers = []string{"/Cellar/", "/Caskroom/", "/nix/store/", "/linuxbrew/", "/snap/"}

// target resolves the CLI path to the file to replace, following symlinks,
// and refuses a binary a package manager owns.
func (in ReleaseInstaller) target() (string, error) {
	if in.CLIPath == "" {
		return "", errors.New("no CLI path to install to")
	}
	resolved, err := filepath.EvalSymlinks(in.CLIPath)
	if err != nil {
		return "", fmt.Errorf("resolve the CLI path %s: %w", in.CLIPath, err)
	}
	slashed := filepath.ToSlash(resolved)
	for _, m := range managedPathMarkers {
		if strings.Contains(slashed, m) {
			return "", fmt.Errorf("the CLI %s is managed by a package manager (%s): update it there", in.CLIPath, resolved)
		}
	}
	return resolved, nil
}

// Preflight implements Preflighter: the CLI can be replaced here and the
// release carries every asset this platform needs. Nothing is downloaded.
func (in ReleaseInstaller) Preflight(b Build) error {
	target, err := in.target()
	if err != nil {
		return err
	}
	probe, err := os.CreateTemp(filepath.Dir(target), ".nightgauge-update-probe-*")
	if err != nil {
		return fmt.Errorf("the CLI directory %s is not writable: %w", filepath.Dir(target), err)
	}
	probe.Close()
	os.Remove(probe.Name())
	version := b.VersionString()
	goos, goarch := in.platform()
	need := []string{checksumsAsset, ArchiveName(version, goos, goarch)}
	if in.EditorCLI != "" {
		need = append(need, VSIXName(version, goos, goarch))
	}
	for _, name := range need {
		if _, ok := assetURL(b, name); !ok {
			return fmt.Errorf("%s has no %s asset for %s/%s", b.Tag, name, goos, goarch)
		}
	}
	return nil
}

// Install implements Installer. The CLI is swapped first, with the old binary
// kept beside it, so the extension install is the step that can still be
// undone: when it fails the old CLI is put back. A swap that cannot be undone
// returns ErrPartialInstall.
func (in ReleaseInstaller) Install(ctx context.Context, b Build) (string, error) {
	target, err := in.target()
	if err != nil {
		return "", err
	}
	version := b.VersionString()
	goos, goarch := in.platform()
	sums, err := in.checksums(ctx, b)
	if err != nil {
		return "", err
	}

	// Already installed (another daemon on this machine got there first):
	// nothing to download for the CLI.
	if got, err := binaryVersion(ctx, in.runner(), target); err == nil && got == version {
		return target, in.installExtension(ctx, b, sums, goos, goarch)
	}

	archive := ArchiveName(version, goos, goarch)
	data, err := in.verifiedAsset(ctx, b, sums, archive)
	if err != nil {
		return "", err
	}
	bin, err := extractBinary(data, binaryName)
	if err != nil {
		return "", fmt.Errorf("%s: %w", archive, err)
	}

	staged, err := stage(target, bin)
	if err != nil {
		return "", err
	}
	defer os.Remove(staged) // a no-op once renamed into place
	got, err := binaryVersion(ctx, in.runner(), staged)
	if err != nil {
		return "", fmt.Errorf("run the staged binary: %w", err)
	}
	if got != version {
		return "", fmt.Errorf("the staged binary reports %s, want %s", got, version)
	}

	backup := target + ".nightgauge-previous"
	if err := os.Rename(target, backup); err != nil {
		return "", fmt.Errorf("set the old CLI aside: %w", err)
	}
	restore := func(cause error) error {
		if rerr := os.Rename(backup, target); rerr != nil {
			return fmt.Errorf("%w: %v, and the old CLI could not be restored from %s: %v", ErrPartialInstall, cause, backup, rerr)
		}
		return cause
	}
	if err := os.Rename(staged, target); err != nil {
		return "", restore(fmt.Errorf("move the new CLI into place: %w", err))
	}
	if err := in.installExtension(ctx, b, sums, goos, goarch); err != nil {
		return "", restore(err)
	}
	// The new build is in place; a leftover backup is clutter, not a fault.
	_ = os.Remove(backup)
	return target, nil
}

// checksums downloads the release's checksums.txt.
func (in ReleaseInstaller) checksums(ctx context.Context, b Build) ([]byte, error) {
	u, ok := assetURL(b, checksumsAsset)
	if !ok {
		return nil, fmt.Errorf("%s has no %s asset", b.Tag, checksumsAsset)
	}
	return in.download(ctx, u)
}

// verifiedAsset downloads name and checks it against sums.
func (in ReleaseInstaller) verifiedAsset(ctx context.Context, b Build, sums []byte, name string) ([]byte, error) {
	u, ok := assetURL(b, name)
	if !ok {
		return nil, fmt.Errorf("%s has no %s asset", b.Tag, name)
	}
	want, err := checksumFor(sums, name)
	if err != nil {
		return nil, err
	}
	data, err := in.download(ctx, u)
	if err != nil {
		return nil, err
	}
	got := sha256.Sum256(data)
	if hex.EncodeToString(got[:]) != want {
		return nil, fmt.Errorf("%s: sha256 mismatch against %s", name, checksumsAsset)
	}
	return data, nil
}

func (in ReleaseInstaller) installExtension(ctx context.Context, b Build, sums []byte, goos, goarch string) error {
	if in.EditorCLI == "" {
		return nil
	}
	name := VSIXName(b.VersionString(), goos, goarch)
	data, err := in.verifiedAsset(ctx, b, sums, name)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "nightgauge-self-update-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return err
	}
	if out, err := in.runner()(ctx, in.EditorCLI, "--install-extension", path, "--force"); err != nil {
		return fmt.Errorf("install %s: %w: %s", name, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (in ReleaseInstaller) download(ctx context.Context, u string) ([]byte, error) {
	if !strings.HasPrefix(u, "https://") {
		return nil, fmt.Errorf("refusing a non-https asset URL %q", u)
	}
	client := in.HTTP
	if client == nil {
		client = &http.Client{Timeout: downloadTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", u, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("download %s: HTTP %d", u, resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxAssetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", u, err)
	}
	if len(data) > maxAssetBytes {
		return nil, fmt.Errorf("download %s: larger than %d bytes", u, maxAssetBytes)
	}
	return data, nil
}

func assetURL(b Build, name string) (string, bool) {
	for _, a := range b.Assets {
		if a.Name == name {
			return a.URL, true
		}
	}
	return "", false
}

// checksumFor finds name's sha256 in a checksums.txt body.
func checksumFor(sums []byte, name string) (string, error) {
	for _, line := range strings.Split(string(sums), "\n") {
		f := strings.Fields(line)
		if len(f) == 2 && f[1] == name {
			return strings.ToLower(f[0]), nil
		}
	}
	return "", fmt.Errorf("checksums.txt has no entry for %s", name)
}

// extractBinary returns the regular file named name at the archive's top level.
func extractBinary(archive []byte, name string) ([]byte, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("no %s in the archive", name)
		}
		if err != nil {
			return nil, err
		}
		if h.Typeflag != tar.TypeReg || filepath.Base(h.Name) != name || strings.Contains(h.Name, "..") {
			continue
		}
		data, err := io.ReadAll(io.LimitReader(tr, maxAssetBytes+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxAssetBytes {
			return nil, fmt.Errorf("%s is larger than %d bytes", name, maxAssetBytes)
		}
		return data, nil
	}
}

// stage writes bin beside target so the final rename is atomic.
func stage(target string, bin []byte) (string, error) {
	f, err := os.CreateTemp(filepath.Dir(target), ".nightgauge-update-*")
	if err != nil {
		return "", fmt.Errorf("stage the new CLI: %w", err)
	}
	name := f.Name()
	if _, err := f.Write(bin); err != nil {
		f.Close()
		os.Remove(name)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(name)
		return "", err
	}
	if err := os.Chmod(name, 0o755); err != nil {
		os.Remove(name)
		return "", err
	}
	return name, nil
}

// binaryVersion runs `<path> version` and returns the version on its first
// line ("nightgauge 0.8.7-rc.21").
func binaryVersion(ctx context.Context, run CommandRunner, path string) (string, error) {
	out, err := run(ctx, path, "version")
	if err != nil {
		return "", err
	}
	first, _, _ := strings.Cut(string(out), "\n")
	f := strings.Fields(first)
	if len(f) < 2 {
		return "", fmt.Errorf("unexpected version output %q", first)
	}
	return strings.TrimPrefix(f[1], "v"), nil
}

// RunningVerifier checks the restarted process against the marker: the
// running binary's own version, and — when an editor CLI is configured — the
// installed extension's version. The extension bundles the skills, so its
// version is theirs too.
type RunningVerifier struct {
	Running   string
	EditorCLI string
	Run       CommandRunner
}

// Verify implements Verifier.
func (v RunningVerifier) Verify(ctx context.Context, p Pending) error {
	if strings.TrimPrefix(v.Running, "v") != p.Version {
		return fmt.Errorf("the running binary is %s, want %s", v.Running, p.Version)
	}
	if v.EditorCLI == "" {
		return nil
	}
	run := v.Run
	if run == nil {
		run = ExecRunner
	}
	out, err := run(ctx, v.EditorCLI, "--list-extensions", "--show-versions")
	if err != nil {
		return fmt.Errorf("list editor extensions: %w", err)
	}
	want := ExtensionID + "@" + p.Version
	for _, line := range strings.Split(string(out), "\n") {
		if strings.EqualFold(strings.TrimSpace(line), want) {
			return nil
		}
	}
	return fmt.Errorf("the editor extension is not %s", want)
}
