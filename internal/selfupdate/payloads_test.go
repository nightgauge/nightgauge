package selfupdate

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/nightgauge/nightgauge/internal/shippedfiles"
)

func releaseTar(t *testing.T, files map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for name, body := range files {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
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

func readOr(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return "<absent>"
	}
	return string(b)
}

func TestPayloadSwapAndRollback(t *testing.T) {
	files := []payloadFile{
		{"opencode-plugin/index.js", []byte("new index"), 0o644},
		{"opencode-plugin/nightgauge/gates.js", []byte("new gates"), 0o644},
		{"git-hooks/pre-push", []byte("new hook"), 0o755},
	}
	seed := func(t *testing.T) (root, plugin string, pins []PayloadPin) {
		root = t.TempDir()
		plugin = filepath.Join(root, "opencode-plugin")
		writeVerifyFile(t, filepath.Join(plugin, "index.js"), "old index")
		writeVerifyFile(t, filepath.Join(plugin, "dropped.js"), "old only")
		sum, err := shippedfiles.Digest(plugin)
		if err != nil {
			t.Fatal(err)
		}
		return root, plugin, []PayloadPin{{Name: shippedfiles.OpenCodePlugin, SHA256: sum}}
	}

	t.Run("commit", func(t *testing.T) {
		root, plugin, pins := seed(t)
		s, err := stagePayloads(root, files, pins)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.apply(); err != nil {
			t.Fatal(err)
		}
		s.commit()
		if readOr(filepath.Join(plugin, "index.js")) != "new index" || readOr(filepath.Join(root, "git-hooks", "pre-push")) != "new hook" {
			t.Error("the new files are not in place")
		}
		if readOr(filepath.Join(plugin, "dropped.js")) != "<absent>" {
			t.Error("a file of the previous archive stayed and would fail the pin")
		}
		if left, _ := filepath.Glob(filepath.Join(root, ".nightgauge-update-*")); len(left) != 0 {
			t.Errorf("left %v", left)
		}
	})
	t.Run("rollback", func(t *testing.T) {
		root, plugin, pins := seed(t)
		s, err := stagePayloads(root, files, pins)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.apply(); err != nil {
			t.Fatal(err)
		}
		if err := s.rollback(); err != nil {
			t.Fatal(err)
		}
		if got, err := shippedfiles.Digest(plugin); err != nil || got != pins[0].SHA256 {
			t.Errorf("digest = %s, %v: want the previous tree back exactly", got, err)
		}
		if readOr(filepath.Join(root, "git-hooks", "pre-push")) != "<absent>" {
			t.Error("a file that did not exist was left behind")
		}
	})
	t.Run("a file the archive does not own stays", func(t *testing.T) {
		root, plugin, pins := seed(t)
		writeVerifyFile(t, filepath.Join(plugin, "operators.js"), "mine")
		s, err := stagePayloads(root, files, pins)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.apply(); err != nil {
			t.Fatal(err)
		}
		s.commit()
		if readOr(filepath.Join(plugin, "operators.js")) != "mine" {
			t.Error("removed a file no archive owns")
		}
	})
	t.Run("a linked entry is refused", func(t *testing.T) {
		root, outside := t.TempDir(), t.TempDir()
		if err := os.Symlink(outside, filepath.Join(root, "opencode-plugin")); err != nil {
			t.Fatal(err)
		}
		if _, err := stagePayloads(root, files, nil); err == nil {
			t.Fatal("staged through a symlink")
		}
	})
}

func TestExtractReleaseRefusesUnsafeEntries(t *testing.T) {
	for _, name := range []string{"../nightgauge", "/etc/passwd", "opencode-plugin/../../x"} {
		if _, _, err := extractRelease(releaseTar(t, map[string]string{"nightgauge": "bin", name: "x"})); err == nil {
			t.Errorf("%q: accepted", name)
		}
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	if err := tw.WriteHeader(&tar.Header{Name: "opencode-plugin/link", Typeflag: tar.TypeSymlink, Linkname: "/etc"}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := extractRelease(buf.Bytes()); err == nil {
		t.Error("a link was accepted")
	}
}

// BEHAVIOURAL RED-PROOF: skip the payload rollback and the plugin stays new
// beside the restored binary.
func TestInstallRollsBackPayloadsWithTheBinary(t *testing.T) {
	f := newStagingFixture(t)
	b, _, err := f.resolver().Newest(context.Background(), ChannelRC)
	if err != nil {
		t.Fatal(err)
	}
	in := f.installer(t)
	plugin := filepath.Join(filepath.Dir(in.CLIPath), "opencode-plugin", "index.js")
	writeVerifyFile(t, plugin, "old index")
	run := in.Run
	in.Run = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		if name == "code" {
			return nil, errors.New("editor refused")
		}
		return run(ctx, name, args...)
	}
	if _, err := in.Install(context.Background(), b); err == nil || errors.Is(err, ErrPartialInstall) {
		t.Fatalf("Install = %v, want a clean failure", err)
	}
	if readOr(plugin) != "old index" || readOr(in.CLIPath) != "#!old-binary" {
		t.Errorf("plugin = %q CLI = %q, want both back", readOr(plugin), readOr(in.CLIPath))
	}
}

// BEHAVIOURAL RED-PROOF: return a plain error from the already-installed path
// and the drain lifts over a CLI that is not the running build.
func TestAlreadyInstalledCLIWithAFailedExtensionIsPartial(t *testing.T) {
	f := newStagingFixture(t)
	b, _, err := f.resolver().Newest(context.Background(), ChannelRC)
	if err != nil {
		t.Fatal(err)
	}
	in := f.installer(t)
	in.Run = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name == "code" {
			return nil, errors.New("editor refused")
		}
		return []byte("nightgauge " + b.VersionString() + "\n"), nil
	}
	if _, err := in.Install(context.Background(), b); !errors.Is(err, ErrPartialInstall) {
		t.Fatalf("Install = %v, want ErrPartialInstall", err)
	}
}

func TestVerifyChecksTheShippedFiles(t *testing.T) {
	f := newVerifyFixture(t)
	f.v.ShippedFiles = func() error { return errors.New("stale pin") }
	if err := f.v.Verify(context.Background(), f.p); err == nil {
		t.Fatal("stale shipped files verified")
	}
	f.v.ShippedFiles = nil
	if err := f.v.Verify(context.Background(), f.p); err == nil {
		t.Fatal("an unchecked build verified")
	}
}
