package selfupdate

// The rc channel against the shapes GitHub's API and staging.yml produce:
// zero Releases, a tag-push run and its zip with dist/ and
// packages/nightgauge/ prefixes.

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	stagingSource = "acme/tool"
	stagingTag    = "v0.8.7-rc.24"
	stagingSHA    = "1111111111111111111111111111111111111111"
	stagingTagObj = "2222222222222222222222222222222222222222"
	stagingToken  = "actions-read-token"
)

// stagingFixture is the fake GitHub. Each field is one rule's input.
type stagingFixture struct {
	event, path, headRepo, conclusion, branch string
	tagSHA, compare, digest                   string
	expired                                   bool
	artifactRun                               int64
	broken                                    string // a path that answers 500
	zipStatus                                 int

	zip         []byte
	srv         *httptest.Server
	storageAuth []string
}

func newStagingFixture(t *testing.T) *stagingFixture {
	t.Helper()
	f := &stagingFixture{
		event: "push", path: stagingWorkflowPath, headRepo: stagingSource, conclusion: "success", branch: stagingTag,
		tagSHA: stagingSHA, compare: "ahead", artifactRun: 77, zipStatus: http.StatusFound,
	}
	version := strings.TrimPrefix(stagingTag, "v")
	archiveName, vsixName := ArchiveName(version, "darwin", "arm64"), VSIXName(version, "darwin", "arm64")
	archive, vsix := releaseTar(t, map[string]string{
		"LICENSE": "x", "nightgauge": newBinary,
		"opencode-plugin/index.js": "new index", "git-hooks/pre-push": "new hook",
	}), []byte("vsix")
	sum := func(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }
	f.zip = zipOf(t, map[string][]byte{
		"dist/" + archiveName:                  archive,
		"dist/checksums.txt":                   []byte(fmt.Sprintf("%s  %s\n%s  %s\n", sum(archive), archiveName, sum(vsix), vsixName)),
		"dist/manifest.json":                   []byte("{}"),
		"packages/nightgauge/" + vsixName:      vsix,
		"dist/" + archiveName + ".spdx.s.json": []byte("{}"),
	})
	f.digest = "sha256:" + sum(f.zip)

	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *stagingFixture) serve(w http.ResponseWriter, r *http.Request) {
	p := strings.TrimPrefix(r.URL.Path, "/repos/"+stagingSource)
	if f.broken != "" && p == f.broken {
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	switch p {
	case "/releases":
		fmt.Fprint(w, `[]`)
	case "/actions/workflows/staging.yml/runs":
		fmt.Fprintf(w, `{"total_count":1,"workflow_runs":[{"id":77,"path":%q,"event":%q,"status":"completed","conclusion":%q,
			"head_branch":%q,"head_sha":%q,"head_repository":{"full_name":%q}}]}`,
			f.path, f.event, f.conclusion, f.branch, stagingSHA, f.headRepo)
	case "":
		fmt.Fprint(w, `{"default_branch":"main"}`)
	case "/git/ref/tags/" + stagingTag:
		fmt.Fprintf(w, `{"object":{"type":"tag","sha":%q}}`, stagingTagObj)
	case "/git/tags/" + stagingTagObj:
		fmt.Fprintf(w, `{"object":{"type":"commit","sha":%q}}`, f.tagSHA)
	case "/compare/" + stagingSHA + "...main":
		fmt.Fprintf(w, `{"status":%q}`, f.compare)
	case "/actions/runs/77/artifacts":
		fmt.Fprintf(w, `{"total_count":1,"artifacts":[{"id":9,"name":"rc-artifacts-%s","expired":%v,"digest":%q,
			"workflow_run":{"id":%d}}]}`, stagingTag, f.expired, f.digest, f.artifactRun)
	case "/actions/artifacts/9/zip":
		if r.Header.Get("Authorization") != "Bearer "+stagingToken {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		if f.zipStatus != http.StatusFound {
			w.WriteHeader(f.zipStatus)
			return
		}
		u, _ := url.Parse(f.srv.URL)
		http.Redirect(w, r, "https://"+u.Host+"/storage/rc.zip?sig=signed", http.StatusFound)
	case "/storage/rc.zip":
		f.storageAuth = append(f.storageAuth, r.Header.Get("Authorization"))
		_, _ = w.Write(f.zip)
	default:
		http.NotFound(w, r)
	}
}

func (f *stagingFixture) resolver() GitHubResolver {
	return GitHubResolver{Source: stagingSource, BaseURL: f.srv.URL, HTTP: f.srv.Client()}
}

func (f *stagingFixture) installer(t *testing.T) ReleaseInstaller {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(dir, "nightgauge")
	writeVerifyFile(t, cli, "#!old-binary")
	return ReleaseInstaller{
		CLIPath: cli, EditorCLI: "code", Running: "0.8.7-rc.20", GOOS: "darwin", GOARCH: "arm64",
		Token: func(context.Context) string { return stagingToken },
		HTTP:  f.srv.Client(), allowHost: testHost,
		Run: func(_ context.Context, name string, _ ...string) ([]byte, error) {
			if name == cli {
				return []byte("nightgauge 0.8.7-rc.20\n"), nil
			}
			return []byte("nightgauge " + strings.TrimPrefix(stagingTag, "v") + "\n"), nil
		},
	}
}

// BEHAVIOURAL RED-PROOF: read rc from Releases only and nothing is found.
func TestRCChannelFindsTheStagingBuildWithZeroReleases(t *testing.T) {
	f := newStagingFixture(t)
	b, found, err := f.resolver().Newest(context.Background(), ChannelRC)
	if err != nil || !found || b.Tag != stagingTag || b.Artifact == nil || b.Artifact.RunID != 77 {
		t.Fatalf("Newest = %+v found=%v err=%v, want %s from run 77", b, found, err, stagingTag)
	}
	if _, found, err := f.resolver().Newest(context.Background(), ChannelStable); found || err != nil {
		t.Fatalf("stable: found=%v err=%v: a staging build is never on stable", found, err)
	}
}

func TestRCChannelRefusesAStagingBuildThatFailsARule(t *testing.T) {
	for name, breakRule := range map[string]func(f *stagingFixture){
		"dispatched scan run": func(f *stagingFixture) { f.event = "workflow_dispatch" },
		"main build":          func(f *stagingFixture) { f.branch, f.event = "main", "push" },
		"other workflow":      func(f *stagingFixture) { f.path = ".github/workflows/main-build.yml" },
		"fork":                func(f *stagingFixture) { f.headRepo = "outsider/tool" },
		"failed run":          func(f *stagingFixture) { f.conclusion = "failure" },
		"moved tag":           func(f *stagingFixture) { f.tagSHA = strings.Repeat("3", 40) },
		"off the main branch": func(f *stagingFixture) { f.compare = "diverged" },
		"expired":             func(f *stagingFixture) { f.expired = true },
		"no digest":           func(f *stagingFixture) { f.digest = "" },
		"another run's":       func(f *stagingFixture) { f.artifactRun = 78 },
	} {
		t.Run(name, func(t *testing.T) {
			f := newStagingFixture(t)
			breakRule(f)
			if b, found, err := f.resolver().Newest(context.Background(), ChannelRC); found || err != nil {
				t.Fatalf("Newest = %+v found=%v err=%v, want nothing eligible", b, found, err)
			}
		})
	}
}

func TestRCChannelAReadErrorFindsNothing(t *testing.T) {
	for _, path := range []string{
		"/releases", "/actions/workflows/staging.yml/runs", "/git/tags/" + stagingTagObj,
		"/compare/" + stagingSHA + "...main", "/actions/runs/77/artifacts",
	} {
		f := newStagingFixture(t)
		f.broken = path
		if _, found, err := f.resolver().Newest(context.Background(), ChannelRC); found || err == nil {
			t.Errorf("%s failing: found=%v err=%v, want an error", path, found, err)
		}
	}
}

func TestStagingArtifactInstallsWithItsPayloads(t *testing.T) {
	f := newStagingFixture(t)
	b, _, err := f.resolver().Newest(context.Background(), ChannelRC)
	if err != nil {
		t.Fatal(err)
	}
	in := f.installer(t)
	if err := in.Preflight(context.Background(), b); err != nil {
		t.Fatalf("Preflight: %v", err)
	}
	if len(f.storageAuth) != 0 {
		t.Fatal("Preflight downloaded the artifact")
	}
	if _, err := in.Install(context.Background(), b); err != nil {
		t.Fatalf("Install: %v", err)
	}
	dir := filepath.Dir(in.CLIPath)
	for rel, want := range map[string]string{
		"nightgauge": newBinary, "opencode-plugin/index.js": "new index", "git-hooks/pre-push": "new hook",
	} {
		if got, _ := os.ReadFile(filepath.Join(dir, rel)); string(got) != want {
			t.Errorf("%s = %q, want %q", rel, got, want)
		}
	}
	if len(f.storageAuth) != 1 || f.storageAuth[0] != "" {
		t.Errorf("storage saw Authorization %q: the token is never forwarded on a redirect", f.storageAuth)
	}
}

func TestStagingArtifactRefusals(t *testing.T) {
	ctx := context.Background()
	f := newStagingFixture(t)
	b, _, err := f.resolver().Newest(ctx, ChannelRC)
	if err != nil {
		t.Fatal(err)
	}

	t.Run("no token", func(t *testing.T) {
		in := f.installer(t)
		in.Token = func(context.Context) string { return "" }
		if err := in.Preflight(ctx, b); err == nil || !strings.Contains(err.Error(), "Actions read") {
			t.Fatalf("Preflight = %v, want the missing credential named before any drain", err)
		}
	})
	t.Run("token without Actions read", func(t *testing.T) {
		in := f.installer(t)
		in.Token = func(context.Context) string { return "wrong" }
		if err := in.Preflight(ctx, b); err == nil || !strings.Contains(err.Error(), "Actions read") {
			t.Fatalf("Preflight = %v", err)
		}
	})
	t.Run("bad digest", func(t *testing.T) {
		in := f.installer(t)
		bad := b
		artifact := *b.Artifact
		artifact.SHA256 = strings.Repeat("0", 64)
		bad.Artifact = &artifact
		if _, err := in.Install(ctx, bad); err == nil || !strings.Contains(err.Error(), "sha256") {
			t.Fatalf("Install = %v", err)
		}
		if got, _ := os.ReadFile(in.CLIPath); string(got) != "#!old-binary" {
			t.Error("a refused artifact changed the CLI")
		}
	})
	t.Run("unsafe path", func(t *testing.T) {
		g := newStagingFixture(t)
		g.zip = zipOf(t, map[string][]byte{"dist/../../checksums.txt": []byte("x")})
		h := sha256.Sum256(g.zip)
		g.digest = "sha256:" + hex.EncodeToString(h[:])
		build, _, err := g.resolver().Newest(ctx, ChannelRC)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.installer(t).Install(ctx, build); err == nil || !strings.Contains(err.Error(), "unsafe") {
			t.Fatalf("Install = %v", err)
		}
	})
}

// A newer RC published mid-drain installs once (criterion 1).
func TestRCMidDrainNewerBuildInstallsOnce(t *testing.T) {
	f := newStagingFixture(t)
	b, _, err := f.resolver().Newest(context.Background(), ChannelRC)
	if err != nil {
		t.Fatal(err)
	}
	older := Build{Tag: "v0.8.7-rc.23", Version: mustVersion(t, "0.8.7-rc.23")}
	r := &scriptedResolver{steps: []func() (Build, bool, error){
		func() (Build, bool, error) { return older, true, nil },
		func() (Build, bool, error) { return b, true, nil },
	}}
	in := &fakeInstaller{}
	c, restarts, _ := newController(t, r, &fakeAdmission{}, in)
	if _, err := c.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(in.installed) != 1 || in.installed[0] != stagingTag || len(*restarts) != 1 {
		t.Errorf("installed %v restarts %v", in.installed, *restarts)
	}
}

func TestDownloadAllowlist(t *testing.T) {
	for raw, ok := range map[string]bool{
		"https://api.github.com/repos/a/b/actions/artifacts/1/zip":         true,
		"https://github.com/a/b/releases/download/v1/x":                    true,
		"https://release-assets.githubusercontent.com/x":                   true,
		"https://productionresultssa7.blob.core.windows.net/x?sig=s":       true,
		"http://github.com/a/b":                                            false,
		"https://example.com/x":                                            false,
		"https://githubusercontent.com.example.com/x":                      false,
		"https://attacker.blob.core.windows.net/x":                         false,
		"https://user:secret@github.com/a/b":                               false,
		"https://productionresultssa7.blob.core.windows.net.example.com/x": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if err := checkDownloadURL(u, allowedHost); (err == nil) != ok {
			t.Errorf("%s: %v, want allowed=%v", raw, err, ok)
		}
	}
}

func zipOf(t *testing.T, files map[string][]byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
