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
	"path"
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
	// downloadTimeout bounds one download: a staging zip holds every platform.
	downloadTimeout = 15 * time.Minute
)

// CommandRunner runs a program and returns its combined output. Tests inject
// one; production uses ExecRunner.
type CommandRunner func(ctx context.Context, name string, args ...string) ([]byte, error)

// Every subprocess has a deadline: verification runs before IPC is up, and an
// install runs under the drain, so a hung editor CLI must not block either.
const (
	queryTimeout     = 30 * time.Second
	extensionTimeout = 5 * time.Minute
	// commandWaitDelay bounds the wait for pipes a killed command's children
	// still hold open.
	commandWaitDelay = 5 * time.Second
)

// ExecRunner runs name with os/exec, for a bounded time.
func ExecRunner(ctx context.Context, name string, args ...string) ([]byte, error) {
	limit := queryTimeout
	if len(args) > 0 && args[0] == "--install-extension" {
		limit = extensionTimeout
	}
	return runBounded(ctx, limit, name, args...)
}

func runBounded(ctx context.Context, limit time.Duration, name string, args ...string) ([]byte, error) {
	bounded, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(bounded, name, args...)
	cmd.WaitDelay = commandWaitDelay
	out, err := cmd.CombinedOutput()
	if err != nil && bounded.Err() != nil {
		// The kill's own error ("signal: killed") does not say why.
		err = fmt.Errorf("%s did not finish (limit %s): %w", filepath.Base(name), limit, bounded.Err())
	}
	return out, err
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

// ReleaseInstaller installs a build's CLI, the files shipped beside it and
// the editor extension, from a Release or a staging artifact.
//
// Nothing on disk changes until every part is staged and checked: the archive
// and the VSIX are verified against checksums.txt and the extracted binary
// must report the target version. The extension is installed last, after the
// shipped files and the CLI were swapped, so a failure at any step can put
// the previous build back.
type ReleaseInstaller struct {
	// CLIPath is the CLI binary to replace.
	CLIPath string
	// EditorCLI is the editor's command (`code`). Empty installs the CLI only;
	// RunningVerifier then fails, so the update ends in the mismatch card.
	EditorCLI string
	// Running is this process's version: an installed CLI that differs from
	// it is a machine that already changed.
	Running string
	// Payloads are the running build's pins of the files shipped beside it.
	Payloads []PayloadPin
	// Token returns the credential for a staging artifact's download.
	Token  func(ctx context.Context) string
	GOOS   string
	GOARCH string
	HTTP   *http.Client
	Run    CommandRunner
	// allowHost replaces the download allowlist in tests.
	allowHost func(host string) bool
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
func (in ReleaseInstaller) Preflight(ctx context.Context, b Build) error {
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
	if b.Artifact != nil {
		return in.preflightArtifact(ctx, *b.Artifact)
	}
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

// Install implements Installer. A failure puts the previous build back; a
// change that cannot be undone, or a CLI that already differs from the
// running build, returns ErrPartialInstall.
func (in ReleaseInstaller) Install(ctx context.Context, b Build) (string, error) {
	target, err := in.target()
	if err != nil {
		return "", err
	}
	version := b.VersionString()

	// Every workspace's daemon installs to the same files.
	unlock, err := lockInstall(ctx, target)
	if err != nil {
		return "", err
	}
	defer unlock()

	// Read under the lock. Already installed (another daemon on this machine got there first): the
	// binary stays, but its shipped files and the extension are still owed.
	installed, verr := binaryVersion(ctx, in.runner(), target)
	already := verr == nil && installed == version
	if verr == nil && !already {
		if on, err := ParseVersion(installed); err == nil && on.Compare(b.Version) > 0 {
			return "", fmt.Errorf("%w: the installed CLI is already %s, newer than %s", ErrPartialInstall, installed, version)
		}
	}
	fail := func(err error) (string, error) {
		// The CLI on disk is then already not the running build, so "nothing
		// changed" would be false.
		if already && !errors.Is(err, ErrPartialInstall) && strings.TrimPrefix(in.Running, "v") != installed {
			err = fmt.Errorf("%w: the installed CLI is already %s while %s runs: %w", ErrPartialInstall, installed, in.Running, err)
		}
		return "", err
	}

	goos, goarch := in.platform()
	src, err := in.openAssets(ctx, b)
	if err != nil {
		return fail(err)
	}
	defer src.close()
	sums, err := src.read(ctx, checksumsAsset)
	if err != nil {
		return fail(err)
	}
	archiveName := ArchiveName(version, goos, goarch)
	data, err := verifiedAsset(ctx, src, sums, archiveName)
	if err != nil {
		return fail(err)
	}
	bin, files, err := extractRelease(data)
	if err != nil {
		return fail(fmt.Errorf("%s: %w", archiveName, err))
	}

	var staged string
	if !already {
		if staged, err = stage(target, bin); err != nil {
			return fail(err)
		}
		defer os.Remove(staged) // a no-op once renamed into place
		got, err := binaryVersion(ctx, in.runner(), staged)
		if err != nil {
			return fail(fmt.Errorf("run the staged binary: %w", err))
		}
		if got != version {
			return fail(fmt.Errorf("the staged binary reports %s, want %s", got, version))
		}
	}
	var vsix []byte
	vsixName := VSIXName(version, goos, goarch)
	if in.EditorCLI != "" {
		if vsix, err = verifiedAsset(ctx, src, sums, vsixName); err != nil {
			return fail(err)
		}
	}
	payloads, err := stagePayloads(filepath.Dir(target), files, in.Payloads)
	if err != nil {
		return fail(err)
	}

	// Everything is checked; from here each change has its undo.
	// staged's name is unique, so the backup's is too.
	backup, swapped := staged+".previous", false
	undo := func(cause error) (string, error) {
		var errs []error
		if swapped {
			if err := os.Rename(backup, target); err != nil {
				errs = append(errs, fmt.Errorf("the old CLI could not be restored from %s: %w", backup, err))
			}
		}
		if err := payloads.rollback(); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return "", fmt.Errorf("%w: %v, and %w", ErrPartialInstall, cause, errors.Join(errs...))
		}
		return fail(cause)
	}
	if err := payloads.apply(); err != nil {
		return undo(err)
	}
	if !already {
		if err := os.Rename(target, backup); err != nil {
			return undo(fmt.Errorf("set the old CLI aside: %w", err))
		}
		swapped = true
		if err := os.Rename(staged, target); err != nil {
			return undo(fmt.Errorf("move the new CLI into place: %w", err))
		}
	}
	if err := in.installExtension(ctx, vsixName, vsix); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			// Killed, the editor may have installed it or not: after the undo
			// "nothing changed" cannot be claimed.
			_, uerr := undo(err)
			if errors.Is(uerr, ErrPartialInstall) {
				return "", uerr
			}
			return "", fmt.Errorf("%w: the extension may have been installed: %w", ErrPartialInstall, uerr)
		}
		return undo(err)
	}
	// The new build is in place; a leftover backup is clutter, not a fault.
	payloads.commit()
	if swapped {
		_ = os.Remove(backup)
	}
	return target, nil
}

// verifiedAsset reads name and checks it against sums.
func verifiedAsset(ctx context.Context, src assetSource, sums []byte, name string) ([]byte, error) {
	want, err := checksumFor(sums, name)
	if err != nil {
		return nil, err
	}
	data, err := src.read(ctx, name)
	if err != nil {
		return nil, err
	}
	got := sha256.Sum256(data)
	if hex.EncodeToString(got[:]) != want {
		return nil, fmt.Errorf("%s: sha256 mismatch against %s", name, checksumsAsset)
	}
	return data, nil
}

func (in ReleaseInstaller) installExtension(ctx context.Context, name string, data []byte) error {
	if in.EditorCLI == "" {
		return nil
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

// extractRelease returns the archive's binary and the files shipped beside
// it. An unsafe path, a link or a special file refuses the whole archive.
func extractRelease(archive []byte) ([]byte, []payloadFile, error) {
	gz, err := gzip.NewReader(bytes.NewReader(archive))
	if err != nil {
		return nil, nil, err
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var bin []byte
	var files []payloadFile
	seen := map[string]bool{}
	var total int
	for n := 0; ; n++ {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		if n >= maxArchiveEntries {
			return nil, nil, fmt.Errorf("more than %d entries in the archive", maxArchiveEntries)
		}
		if !safeEntryName(h.Name) {
			return nil, nil, fmt.Errorf("unsafe path %q in the archive", h.Name)
		}
		switch h.Typeflag {
		case tar.TypeDir, tar.TypeXGlobalHeader:
			continue
		case tar.TypeReg:
		default:
			return nil, nil, fmt.Errorf("%q in the archive is a link or a special file", h.Name)
		}
		name := path.Clean(h.Name)
		if name != binaryName && !isPayload(name) {
			continue
		}
		if seen[name] {
			return nil, nil, fmt.Errorf("the archive has more than one %s", name)
		}
		seen[name] = true
		data, err := io.ReadAll(io.LimitReader(tr, int64(maxAssetBytes-total)+1))
		if err != nil {
			return nil, nil, err
		}
		if total += len(data); total > maxAssetBytes {
			return nil, nil, fmt.Errorf("the archive's files are larger than %d bytes", maxAssetBytes)
		}
		if name == binaryName {
			bin = data
			continue
		}
		mode := os.FileMode(0o644)
		if h.Mode&0o111 != 0 {
			mode = 0o755
		}
		files = append(files, payloadFile{path: name, data: data, mode: mode})
	}
	if !seen[binaryName] {
		return nil, nil, fmt.Errorf("no %s in the archive", binaryName)
	}
	return bin, files, nil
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
