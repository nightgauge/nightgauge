package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
)

// Regression tests for #2377: the epic PR of an epic that auto-closed is
// opened from the epic branch in the epic's own repository's checkout, with
// that repository's title, in that repository. The sub-issue is
// example-org/app#21; its epic is example-org/platform#20.

// epicCheckout makes a checkout on main whose origin, a local bare
// repository, also carries branch.
func epicCheckout(t *testing.T, branch string) string {
	t.Helper()
	bare := gittest.InitRepo(t, t.TempDir(), "--bare", "-q")
	dir := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	gittest.Run(t, dir, "config", "user.email", "ipc-test@example.com")
	gittest.Run(t, dir, "config", "user.name", "IPC Test")
	gittest.Run(t, dir, "commit", "-q", "--allow-empty", "-m", "base")
	gittest.Run(t, dir, "remote", "add", "origin", bare)
	gittest.Run(t, dir, "push", "-q", "origin", "main", "main:refs/heads/"+branch)
	return dir
}

// epicServer returns a Server launched in the example-org/app checkout, with
// its scheduler resolving example-org/app and example-org/platform to their
// checkouts and refusing any other repository.
func epicServer(t *testing.T, buf *bytes.Buffer, app, platform, graphqlURL string) *Server {
	t.Helper()
	sched := orchestrator.NewScheduler(nil, orchestrator.SchedulerConfig{
		WorkspaceRoot: app,
		RuntimeConfig: &config.Config{Owner: "example-org", DefaultRepo: "app"},
	})
	sched.WithRepoPathResolver(epicRepoPaths(app, platform))
	s := newTestServer(buf)
	s.workspaceRoot = app
	s.scheduler = sched
	if graphqlURL != "" {
		s.client = gh.NewClientWithURL("test", graphqlURL)
		s.resolver = NewClientResolver(s.client, true)
	}
	return s
}

// epicRepoPaths resolves example-org/app and example-org/platform to their
// checkouts and any other repository to none.
func epicRepoPaths(app, platform string) func(string) string {
	return func(repo string) string {
		switch repo {
		case "example-org/app":
			return app
		case "example-org/platform":
			return platform
		}
		return ""
	}
}

// registerEpicMethods registers the server's methods, then restores the
// scheduler's checkouts: registration points the scheduler at the server's
// repository registry, which these tests leave empty so that no request
// resolves a real identity.
func registerEpicMethods(s *Server, app, platform string) {
	s.registerMethods()
	s.scheduler.WithRepoPathResolver(epicRepoPaths(app, platform))
}

type gqlRequest struct {
	Query     string                 `json:"query"`
	Variables map[string]interface{} `json:"variables"`
}

func TestEpicGitService_IsTheEpicRepositorysCheckout(t *testing.T) {
	app := epicCheckout(t, "epic/20-app-epic")
	platform := epicCheckout(t, "epic/20-platform-epic")
	s := epicServer(t, &bytes.Buffer{}, app, platform, "")

	svc, err := s.epicGitService("example-org/platform")
	if err != nil {
		t.Fatalf("epicGitService: %v", err)
	}
	if branch, err := svc.FindEpicBranch(20); err != nil || branch != "epic/20-platform-epic" {
		t.Errorf("FindEpicBranch(20) = %q, %v; want example-org/platform's epic/20-platform-epic", branch, err)
	}

	// A repository this workspace has no checkout of is refused, never
	// answered from the launch checkout's same-numbered branch.
	if svc, err := s.epicGitService("example-org/elsewhere"); err == nil {
		t.Errorf("epicGitService(example-org/elsewhere) = %s, want an error", svc.RepoPath())
	}
}

// Without a scheduler only a launch checkout whose origin is the epic's
// repository is used.
func TestEpicGitService_WithoutASchedulerChecksTheLaunchCheckout(t *testing.T) {
	launch := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	gittest.Run(t, launch, "remote", "add", "origin", "https://github.com/example-org/app.git")
	s := newTestServer(&bytes.Buffer{})
	s.workspaceRoot = launch

	if _, err := s.epicGitService("Example-Org/App"); err != nil {
		t.Errorf("epicGitService for the launch checkout's own repository: %v", err)
	}
	_, err := s.epicGitService("example-org/platform")
	if err == nil || !strings.Contains(err.Error(), "example-org/platform") {
		t.Errorf("epicGitService(example-org/platform) error = %v, want a refusal naming it", err)
	}
}

// fakeEpicForge answers the GitHub GraphQL requests the epic PR handlers make,
// and records each one. A PR lookup (the headRef query) is answered with an
// error, so a create path stops there once everything a test asserts is
// decided.
type fakeEpicForge struct {
	mu   sync.Mutex
	reqs []gqlRequest
}

func (f *fakeEpicForge) serve(w http.ResponseWriter, r *http.Request) {
	// MergeEpicPR's merge-policy check (#3358): a repository that takes merge
	// commits on its default branch, with no branch rules and no classic branch protection.
	switch r.URL.Path {
	case "/repos/example-org/platform":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"full_name":"example-org/platform","allow_merge_commit":true,"default_branch":"main"}`)
		return
	case "/repos/example-org/platform/rules/branches/main":
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `[]`)
		return
	case "/repos/example-org/platform/branches/main/protection":
		http.Error(w, "Branch not protected", http.StatusNotFound)
		return
	}
	var req gqlRequest
	_ = json.NewDecoder(r.Body).Decode(&req)
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	switch {
	case req.Variables["headRef"] != nil:
		fmt.Fprint(w, `{"errors":[{"message":"test stops at the PR lookup"}]}`)
	case strings.Contains(req.Query, "mergePullRequest("):
		fmt.Fprint(w, `{"data":{"mergePullRequest":{"pullRequest":{"id":"PR_20","state":"MERGED"}}}}`)
	case strings.Contains(req.Query, "ref(qualifiedName"):
		fmt.Fprint(w, `{"data":{"repository":{"ref":null}}}`)
	case strings.Contains(req.Query, "issue("):
		fmt.Fprint(w, `{"data":{"repository":{"issue":{"id":"I_20","number":20,"title":"Platform Epic","state":"CLOSED"}}}}`)
	default:
		// The merge-queue probe: unanswered, so the merge goes direct.
		fmt.Fprint(w, `{"errors":[{"message":"not faked"}]}`)
	}
}

// requests returns the recorded requests that carry variable key.
func (f *fakeEpicForge) requests(key string) []gqlRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []gqlRequest
	for _, r := range f.reqs {
		if _, ok := r.Variables[key]; ok {
			out = append(out, r)
		}
	}
	return out
}

// assertEpicPRLookupInPlatform checks that the epic's title was read from
// example-org/platform#20 and its PR looked up there for
// example-org/platform's own epic branch.
func assertEpicPRLookupInPlatform(t *testing.T, forge *fakeEpicForge) {
	t.Helper()
	issueReads := forge.requests("number")
	if len(issueReads) != 1 {
		t.Fatalf("epic reads = %+v, want one", issueReads)
	}
	if v := issueReads[0].Variables; v["owner"] != "example-org" || v["name"] != "platform" || v["number"] != float64(20) {
		t.Errorf("epic title read from %v/%v#%v, want example-org/platform#20", v["owner"], v["name"], v["number"])
	}
	lookups := forge.requests("headRef")
	if len(lookups) != 1 {
		t.Fatalf("PR lookups = %+v, want one", lookups)
	}
	if v := lookups[0].Variables; v["owner"] != "example-org" || v["name"] != "platform" || v["headRef"] != "epic/20-platform-epic" {
		t.Errorf("epic PR looked up in %v/%v for %v, want example-org/platform for epic/20-platform-epic",
			v["owner"], v["name"], v["headRef"])
	}
}

// epic.createPR looks for the epic branch in the checkout of the repository
// the request names. It used to search the launch checkout, which here is
// example-org/app and holds example-org/app#20's own epic/20-app-epic.
func TestEpicCreatePR_FindsTheBranchInTheNamedRepositorysCheckout(t *testing.T) {
	forge := &fakeEpicForge{}
	srv := httptest.NewServer(http.HandlerFunc(forge.serve))
	defer srv.Close()
	app := epicCheckout(t, "epic/20-app-epic")
	platform := epicCheckout(t, "epic/20-platform-epic")
	s := epicServer(t, &bytes.Buffer{}, app, platform, srv.URL)
	registerEpicMethods(s, app, platform)

	_, err := s.methods["epic.createPR"](context.Background(),
		json.RawMessage(`{"owner":"example-org","repo":"platform","epicNumber":20}`))
	if err == nil || !strings.Contains(err.Error(), "test stops at the PR lookup") {
		t.Fatalf("epic.createPR error = %v, want the fake forge's stop at the PR lookup", err)
	}
	assertEpicPRLookupInPlatform(t, forge)

	// A repository this workspace has no checkout of is refused before any
	// request, not answered from the launch checkout's epic/20-app-epic.
	forge.mu.Lock()
	forge.reqs = nil
	forge.mu.Unlock()
	if _, err := s.methods["epic.createPR"](context.Background(),
		json.RawMessage(`{"owner":"example-org","repo":"elsewhere","epicNumber":20}`)); err == nil {
		t.Error("epic.createPR for a repository with no checkout succeeded, want an error")
	}
	if n := len(forge.requests("owner")); n != 0 {
		t.Errorf("GitHub requests for a repository with no checkout = %d, want none", n)
	}
}

// epic.mergePR cleans the merged epic branch up in the checkout of the
// repository the PR merged in. Both checkouts here carry a branch named
// epic/20-shared; the launch checkout's belongs to example-org/app#20 and
// used to be the one deleted.
func TestEpicMergePR_CleansUpInTheNamedRepositorysCheckout(t *testing.T) {
	forge := &fakeEpicForge{}
	srv := httptest.NewServer(http.HandlerFunc(forge.serve))
	defer srv.Close()
	app := epicCheckout(t, "epic/20-shared")
	platform := epicCheckout(t, "epic/20-shared")
	s := epicServer(t, &bytes.Buffer{}, app, platform, srv.URL)
	registerEpicMethods(s, app, platform)

	res, err := s.methods["epic.mergePR"](context.Background(), json.RawMessage(
		`{"owner":"example-org","repo":"platform","epicNumber":20,"prNodeId":"PR_20","epicBranch":"epic/20-shared"}`))
	if err != nil {
		t.Fatalf("epic.mergePR: %v", err)
	}
	if m, _ := res.(map[string]interface{}); m["success"] != true {
		t.Fatalf("epic.mergePR result = %v, want success", res)
	}
	if heads := remoteHeadsOf(t, platform); strings.Contains(heads, "refs/heads/epic/20-shared") {
		t.Errorf("example-org/platform's epic/20-shared survived the cleanup:\n%s", heads)
	}
	if heads := remoteHeadsOf(t, app); !strings.Contains(heads, "refs/heads/epic/20-shared") {
		t.Errorf("example-org/app's own epic/20-shared was deleted:\n%s", heads)
	}
}

func remoteHeadsOf(t *testing.T, dir string) string {
	t.Helper()
	out, err := gittest.Command(dir, "ls-remote", "--heads", "origin").CombinedOutput()
	if err != nil {
		t.Fatalf("git ls-remote: %v\n%s", err, out)
	}
	return string(out)
}
