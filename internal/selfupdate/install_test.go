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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const newBinary = "#!new-binary"

func tarGz(t *testing.T, name, body string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, f := range []struct{ name, body string }{{"LICENSE", "x"}, {name, body}} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type installFixture struct {
	installer ReleaseInstaller
	build     Build
	cliPath   string
	calls     *[]string
}

// newInstallFixture serves a release over TLS and returns an installer whose
// commands are faked: `<path> version` reports the old version for the
// installed CLI and stagedVersion for a staged one.
func newInstallFixture(t *testing.T, stagedVersion string, corruptSum bool, tamperVSIX ...bool) installFixture {
	t.Helper()
	version := "0.8.7-rc.21"
	archive := tarGz(t, "nightgauge", newBinary)
	sum := sha256.Sum256(archive)
	sumHex := hex.EncodeToString(sum[:])
	if corruptSum {
		sumHex = strings.Repeat("0", 64)
	}
	archiveName := ArchiveName(version, "darwin", "arm64")
	vsixBytes := []byte("vsix")
	vs := sha256.Sum256(vsixBytes)
	vsixSum := hex.EncodeToString(vs[:])
	vsixName := VSIXName(version, "darwin", "arm64")
	files := map[string][]byte{
		"/" + archiveName: archive,
		"/checksums.txt":  []byte(fmt.Sprintf("%s  %s\n%s  %s\n%s  other.tar.gz\n", sumHex, archiveName, vsixSum, vsixName, strings.Repeat("1", 64))),
		"/" + vsixName:    vsixServed(vsixBytes, tamperVSIX),
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, ok := files[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	}))
	t.Cleanup(srv.Close)

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "nightgauge")
	if err := os.WriteFile(cli, []byte("#!old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	var calls []string
	var extensionErr error
	if len(tamperVSIX) > 1 && tamperVSIX[1] {
		extensionErr = fmt.Errorf("editor refused the extension")
	}
	run := func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		if len(args) == 1 && args[0] == "version" {
			if name == cli {
				return []byte("nightgauge 0.8.7-rc.20\nvendor: x\n"), nil
			}
			return []byte("nightgauge " + stagedVersion + "\n"), nil
		}
		if name == "code" {
			// The CLI is swapped first, the old one kept beside it, so the
			// extension install is the step that can still be undone.
			if got, _ := os.ReadFile(cli); string(got) != newBinary {
				t.Error("the extension installed before the CLI was swapped")
			}
			if extensionErr != nil {
				return []byte("boom"), extensionErr
			}
		}
		return nil, nil
	}
	var assets []Asset
	for path := range files {
		assets = append(assets, Asset{Name: strings.TrimPrefix(path, "/"), URL: srv.URL + path})
	}
	return installFixture{
		installer: ReleaseInstaller{CLIPath: cli, EditorCLI: "code", GOOS: "darwin", GOARCH: "arm64", HTTP: srv.Client(), Run: run},
		build:     Build{Tag: "v" + version, Version: mustVersion(t, version), Assets: assets},
		cliPath:   cli,
		calls:     &calls,
	}
}

func TestReleaseInstallerSwapsTheCLIThenInstallsTheExtension(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", false)
	path, err := f.installer.Install(context.Background(), f.build)
	if err != nil {
		t.Fatalf("Install: %v", err)
	}
	if path != f.cliPath {
		t.Errorf("path = %q, want %q", path, f.cliPath)
	}
	if got, _ := os.ReadFile(f.cliPath); string(got) != newBinary {
		t.Errorf("CLI content = %q, want the new binary", got)
	}
	joined := strings.Join(*f.calls, "\n")
	if !strings.Contains(joined, "code --install-extension") || !strings.Contains(joined, "--force") {
		t.Errorf("calls = %v, want the extension installed", *f.calls)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(f.cliPath), ".nightgauge-update-*")); len(left) != 0 {
		t.Errorf("staged files left behind: %v", left)
	}
	if left, _ := filepath.Glob(f.cliPath + ".nightgauge-previous"); len(left) != 0 {
		t.Errorf("staged files left behind: %v", left)
	}
}

func TestReleaseInstallerChangesNothingOnAChecksumMismatch(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", true)
	if _, err := f.installer.Install(context.Background(), f.build); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("Install err = %v, want a sha256 mismatch", err)
	}
	assertUntouched(t, f)
}

func TestReleaseInstallerChangesNothingWhenTheStagedBinaryIsWrong(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.19", false)
	if _, err := f.installer.Install(context.Background(), f.build); err == nil {
		t.Fatal("a staged binary reporting the wrong version must not be installed")
	}
	assertUntouched(t, f)
}

func assertUntouched(t *testing.T, f installFixture) {
	t.Helper()
	if got, _ := os.ReadFile(f.cliPath); string(got) != "#!old-binary" {
		t.Errorf("CLI content = %q, want the old binary untouched", got)
	}
	for _, c := range *f.calls {
		if strings.HasPrefix(c, "code ") {
			t.Errorf("the extension was installed (%s) for a build that failed its checks", c)
		}
	}
}

func TestReleaseInstallerRestoresTheOldCLIWhenTheExtensionFails(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", false, false, true)
	_, err := f.installer.Install(context.Background(), f.build)
	if err == nil || errors.Is(err, ErrPartialInstall) {
		t.Fatalf("Install err = %v, want a plain (undone) failure", err)
	}
	if got, _ := os.ReadFile(f.cliPath); string(got) != "#!old-binary" {
		t.Errorf("CLI content = %q, want the old binary restored", got)
	}
	if _, serr := os.Stat(f.cliPath + ".nightgauge-previous"); !os.IsNotExist(serr) {
		t.Error("the backup must be moved back, not left beside the CLI")
	}
}

func TestReleaseInstallerRefusesAPackageManagedCLI(t *testing.T) {
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	cellar := filepath.Join(dir, "Cellar", "nightgauge", "bin")
	if err := os.MkdirAll(cellar, 0o755); err != nil {
		t.Fatal(err)
	}
	real := filepath.Join(cellar, "nightgauge")
	if err := os.WriteFile(real, []byte("#!old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "nightgauge")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	in := ReleaseInstaller{CLIPath: link}
	if err := in.Preflight(Build{Tag: "v1.0.0"}); err == nil || !strings.Contains(err.Error(), "package manager") {
		t.Errorf("Preflight err = %v, want a package-manager refusal", err)
	}
	if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Error("the symlink must be left as it is")
	}
}

func TestReleaseInstallerPreflightNamesAMissingPlatformAsset(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", false)
	f.installer.GOARCH = "riscv64"
	if err := f.installer.Preflight(f.build); err == nil || !strings.Contains(err.Error(), "riscv64") {
		t.Errorf("Preflight err = %v, want the missing riscv64 asset named", err)
	}
	f.installer.GOARCH = "arm64"
	if err := f.installer.Preflight(f.build); err != nil {
		t.Errorf("Preflight = %v for a complete release", err)
	}
}

func TestRunningVerifier(t *testing.T) {
	list := func(out string) CommandRunner {
		return func(context.Context, string, ...string) ([]byte, error) { return []byte(out), nil }
	}
	p := Pending{Tag: "v0.8.7-rc.21", Version: "0.8.7-rc.21"}
	cases := []struct {
		name string
		v    RunningVerifier
		ok   bool
	}{
		{"match, no editor", RunningVerifier{Running: "0.8.7-rc.21"}, true},
		{"old binary running", RunningVerifier{Running: "0.8.7-rc.20"}, false},
		{"extension matches", RunningVerifier{Running: "v0.8.7-rc.21", EditorCLI: "code",
			Run: list("ms-python.python@1.0.0\nnightgauge.nightgauge@0.8.7-rc.21\n")}, true},
		{"extension stale", RunningVerifier{Running: "0.8.7-rc.21", EditorCLI: "code",
			Run: list("nightgauge.nightgauge@0.8.7-rc.20\n")}, false},
	}
	for _, c := range cases {
		if err := c.v.Verify(context.Background(), p); (err == nil) != c.ok {
			t.Errorf("%s: err = %v, want ok=%v", c.name, err, c.ok)
		}
	}
}

func TestAssetNames(t *testing.T) {
	if got := ArchiveName("0.8.7", "linux", "amd64"); got != "nightgauge_0.8.7_linux_amd64.tar.gz" {
		t.Errorf("ArchiveName = %s", got)
	}
	if got := VSIXName("0.8.7", "windows", "amd64"); got != "nightgauge-win32-x64-0.8.7.vsix" {
		t.Errorf("VSIXName = %s", got)
	}
}

func vsixServed(b []byte, tamper []bool) []byte {
	if len(tamper) > 0 && tamper[0] {
		return []byte("tampered")
	}
	return b
}

func TestReleaseInstallerRefusesATamperedExtension(t *testing.T) {
	f := newInstallFixture(t, "0.8.7-rc.21", false, true)
	if _, err := f.installer.Install(context.Background(), f.build); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("Install err = %v, want the VSIX refused on its checksum", err)
	}
	assertUntouched(t, f)
}
