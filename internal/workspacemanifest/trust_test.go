package workspacemanifest

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// parseRemoteOwner adapts parseRemote to the (host, owner, ok) shape that
// TestParseRemoteOwner in root_of_test.go checks, so those rows stay as they
// were before #3525.
func parseRemoteOwner(url string) (host, owner string, ok bool) {
	o, err := parseRemote(url)
	if err != nil {
		return "", "", false
	}
	return o.host, o.owner, true
}

func TestParseRemote_RejectsDotAndEmptySegments(t *testing.T) {
	for _, in := range []string{
		"https://github.com/acme/../evil/x",
		"https://github.com/acme/%2e%2e/evil/x",
		"https://github.com/acme/%2E%2E/evil/x",
		"https://github.com/acme/%2e/x",
		"https://github.com/./acme/x",
		"git@github.com:acme/../evil/x",
		"https://github.com/acme//x",
		"https://github.com/acme/%zz/x",
		"https://github.com/acme%2fevil/x",
		"ssh://git@github.com/../acme/x",
		"https://github.com//acme/x",
		"https://github.com/acme/x//",
		"git@github.com:acme/x//",
	} {
		if o, err := parseRemote(in); err == nil {
			t.Errorf("parseRemote(%q) = %v, want an error", in, o)
		} else if !strings.Contains(err.Error(), "invalid, dot or empty path segment") {
			t.Errorf("parseRemote(%q) error = %v, want the dot/empty segment reason", in, err)
		}
	}
}

func TestParseRemote_ForgeOwners(t *testing.T) {
	cases := []struct {
		in                 string
		forge, host, owner string
	}{
		{"https://github.com/Acme/repo.git", forgeGeneric, "github.com", "acme"},
		{"https://bitbucket.org/team/repo.git", forgeGeneric, "bitbucket.org", "team"},
		{"https://dev.azure.com/OrgA/proj/_git/repo", forgeAzureDevOps, "dev.azure.com", "orga"},
		{"https://orga@dev.azure.com/orga/proj/_git/repo", forgeAzureDevOps, "dev.azure.com", "orga"},
		{"git@ssh.dev.azure.com:v3/orga/proj/repo", forgeAzureDevOps, "dev.azure.com", "orga"},
		{"ssh://git@ssh.dev.azure.com/v3/orga/proj/repo", forgeAzureDevOps, "dev.azure.com", "orga"},
		{"orga@vs-ssh.visualstudio.com:v3/orga/proj/repo", forgeAzureDevOps, "dev.azure.com", "orga"},
		{"https://orga.visualstudio.com/proj/_git/repo", forgeAzureDevOps, "dev.azure.com", "orga"},
		{"https://orga.visualstudio.com/DefaultCollection/proj/_git/repo",
			forgeAzureDevOps, "dev.azure.com", "orga"},
		{"https://bb.example/scm/PROJ/r.git", forgeBitbucketServer, "bb.example", "proj"},
		{"https://bb.example/ctx/scm/proj/r", forgeBitbucketServer, "bb.example", "ctx/proj"},
		{"git@github.com:/acme/x", forgeGeneric, "github.com", "acme"},
		{"https://github.com/acme/x/", forgeGeneric, "github.com", "acme"},
		{"https://gitlab.com/g/sub/r", forgeGeneric, "gitlab.com", "g/sub"},
		{"https://gitlab.com/scm/x/r", forgeBitbucketServer, "gitlab.com", "x"},
	}
	for _, c := range cases {
		o, err := parseRemote(c.in)
		want := remoteOwner{c.forge, c.host, c.owner}
		if err != nil || o != want {
			t.Errorf("parseRemote(%q) = %v, %v; want %v", c.in, o, err, want)
		}
	}
}

// git ends the authority at '?' or '#'; a URL the two parsers could read with
// different hosts, or one carrying control characters into a log, fails closed.
func TestParseRemote_RejectsQueryFragmentAndControl(t *testing.T) {
	for _, in := range []string{
		"https://evil.example?@github.com/acme/x",
		"https://evil.example#@github.com/acme/x",
		"https://github.com/acme/x?ref=1",
		"https://github.com/ac\x1bme/x",
		"https://github.com/ac%1bme/x",
	} {
		if o, err := parseRemote(in); err == nil {
			t.Errorf("parseRemote(%q) = %v, want an error", in, o)
		}
	}
}

func TestParseRemote_AzureShapeMismatchFailsClosed(t *testing.T) {
	for _, in := range []string{
		"https://dev.azure.com/orga/proj/repo",
		"https://dev.azure.com/orga",
		"git@ssh.dev.azure.com:orga/proj/repo",
		"git@ssh.dev.azure.com:v3/orga/repo",
		"https://orga.visualstudio.com/proj/repo",
		"https://a.b.visualstudio.com/proj/_git/repo",
	} {
		if o, err := parseRemote(in); err == nil {
			t.Errorf("parseRemote(%q) = %v, want an error", in, o)
		}
	}
}

func TestSameOwner(t *testing.T) {
	parse := func(u string) remoteOwner {
		t.Helper()
		o, err := parseRemote(u)
		if err != nil {
			t.Fatalf("parseRemote(%q): %v", u, err)
		}
		return o
	}
	same := [][2]string{
		{"https://dev.azure.com/OrgA/p/_git/r", "git@ssh.dev.azure.com:v3/orga/q/s"},
		{"https://orga.visualstudio.com/p/_git/r", "https://dev.azure.com/orga/q/_git/s"},
		{"https://github.com/acme/a", "git@github.com:ACME/b.git"},
		{"https://gitlab.com/g/sub/a", "git@gitlab.com:g/sub/b"},
	}
	for _, p := range same {
		if !sameOwner(parse(p[0]), parse(p[1])) {
			t.Errorf("sameOwner(%q, %q) = false, want true", p[0], p[1])
		}
	}
	different := [][2]string{
		{"https://dev.azure.com/orga/p/_git/r", "https://dev.azure.com/orgb/p/_git/r"},
		{"git@ssh.dev.azure.com:v3/orga/p/r", "https://orgb.visualstudio.com/p/_git/r"},
		{"https://github.com/acme/a", "https://gitlab.com/acme/b"},
		{"https://gitlab.com/g/sub/a", "https://gitlab.com/g/b"},
		{"https://gitlab.com/scm/x/r", "https://gitlab.com/x/r"},
		{"https://bb.example/scm/proj/a", "ssh://git@bb.example:7999/proj/b"},
		{"https://h.example/a/scm/proj/r", "https://h.example/b/scm/proj/r"},
	}
	for _, p := range different {
		if sameOwner(parse(p[0]), parse(p[1])) {
			t.Errorf("sameOwner(%q, %q) = true, want false", p[0], p[1])
		}
	}
	if sameOwner(remoteOwner{}, remoteOwner{}) {
		t.Error("two unknown owners compared equal")
	}
}

// Errors are logged, so they must not carry a credential from the URL.
func TestParseRemote_ErrorRedactsCredentials(t *testing.T) {
	cases := []struct{ in, want string }{
		{"https://user:ghp_SECRET@github.com/acme?x=SECRET#SECRET", `"https://github.com/acme"`},
		{"https://user:SECRET@orga.visualstudio.com/_git/r", `"https://orga.visualstudio.com/_git/r"`},
		{"SECRET@github.com:acme/../x", `"github.com:acme/../x"`},
	}
	for _, c := range cases {
		_, err := parseRemote(c.in)
		if err == nil || strings.Contains(err.Error(), "SECRET") ||
			!strings.Contains(err.Error(), c.want) {
			t.Errorf("parseRemote(%q) error = %v, want %s without the secret", c.in, err, c.want)
		}
	}
}

func TestScrubGitEnv(t *testing.T) {
	got := scrubGitEnv([]string{
		"GIT_DIR=/x", "GIT_WORK_TREE=/x", "GIT_COMMON_DIR=/x", "GIT_CONFIG_COUNT=1",
		"GIT_CEILING_DIRECTORIES=/x", "GIT_DISCOVERY_ACROSS_FILESYSTEM=1",
		"HOME=/h", "GIT_TERMINAL_PROMPT=0",
	})
	if strings.Join(got, " ") != "HOME=/h GIT_TERMINAL_PROMPT=0" {
		t.Fatalf("scrubGitEnv kept %q", got)
	}
}

// A sibling that is a plain directory inside another repository must not
// borrow that repository's origin (#3525 part B).
func TestRootOf_SiblingInsideAnotherRepoRefused(t *testing.T) {
	isolateMachineConfig(t, "")
	buf := captureRefusals(t)
	outer := withOrigin(t, mkdir(t, filepath.Join(realTemp(t), "outer")),
		"https://github.com/acme/outer")
	ws := writeManifestAt(t, mkdir(t, filepath.Join(outer, "ws")), "../repo")
	repo := withOrigin(t, mkdir(t, filepath.Join(outer, "repo")), "https://github.com/acme/repo")
	if got := RootOf(repo); got != repo {
		t.Fatalf("RootOf(%s) = %s, want %s", repo, got, repo)
	}
	out := buf.String()
	if !strings.Contains(out, ws) || !strings.Contains(out, "is not a git repository") {
		t.Fatalf("refusal log = %q, want the not-a-repository reason for %s", out, ws)
	}
}

// A repository whose work tree is elsewhere (core.worktree) is not the top
// level of the directory holding the manifest.
func TestRootOf_SiblingNotTopLevelRefused(t *testing.T) {
	isolateMachineConfig(t, "")
	buf := captureRefusals(t)
	base := realTemp(t)
	elsewhere := mkdir(t, filepath.Join(base, "elsewhere"))
	ws := writeManifestAt(t, withOrigin(t, mkdir(t, filepath.Join(base, "ws")),
		"https://github.com/acme/ws"), "../repo")
	gittest.Run(t, ws, "config", "core.worktree", elsewhere)
	repo := withOrigin(t, mkdir(t, filepath.Join(base, "repo")), "https://github.com/acme/repo")
	if got := RootOf(repo); got != repo {
		t.Fatalf("RootOf(%s) = %s, want %s", repo, got, repo)
	}
	if out := buf.String(); !strings.Contains(out, "not the top level of its own git repository") {
		t.Fatalf("refusal log = %q, want the not-top-level reason", out)
	}
}

func TestRootOf_SiblingRefusalReasons(t *testing.T) {
	cases := []struct {
		name, rootURL, repoURL, reason string
		plainRoot                      bool
	}{
		{"dot segment on sibling", "https://github.com/acme/../evil/ws", "https://github.com/acme/repo",
			"sibling: ", false},
		{"dot segment on checkout", "https://github.com/acme/ws", "https://github.com/acme/%2e%2e/repo",
			"checkout: ", false},
		{"azure cross-org",
			"https://dev.azure.com/orgb/p/_git/ws", "git@ssh.dev.azure.com:v3/orga/p/repo",
			`different owners ("azure-devops dev.azure.com/orgb" vs "azure-devops dev.azure.com/orga")`, false},
		{"gitlab subgroups differ", "https://gitlab.com/g/other/ws", "https://gitlab.com/g/sub/repo",
			"different owners", false},
		{"sibling not a repository", "", "https://github.com/acme/repo", "is not a git repository", true},
		{"checkout has no origin", "https://github.com/acme/ws", "", "has no origin remote", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateMachineConfig(t, "")
			buf := captureRefusals(t)
			base := realTemp(t)
			wsDir := mkdir(t, filepath.Join(base, "ws"))
			if !tc.plainRoot {
				withOrigin(t, wsDir, tc.rootURL)
			}
			ws := writeManifestAt(t, wsDir, "../repo")
			repo := withOrigin(t, mkdir(t, filepath.Join(base, "repo")), tc.repoURL)
			if got := RootOf(repo); got != repo {
				t.Fatalf("RootOf(%s) = %s, want %s", repo, got, repo)
			}
			out := buf.String()
			if strings.Count(out, "\n") != 1 || !strings.Contains(out, ws) ||
				!strings.Contains(out, tc.reason) {
				t.Fatalf("refusal log = %q, want one line naming %s and %q", out, ws, tc.reason)
			}
		})
	}
}

func TestRootOf_AzureSameOrgAcrossFormsTrusted(t *testing.T) {
	isolateMachineConfig(t, "")
	buf := captureRefusals(t)
	base := realTemp(t)
	ws := writeManifestAt(t, withOrigin(t, mkdir(t, filepath.Join(base, "ws")),
		"https://OrgA@dev.azure.com/OrgA/p/_git/ws"), "../repo")
	repo := withOrigin(t, mkdir(t, filepath.Join(base, "repo")),
		"git@ssh.dev.azure.com:v3/orga/q/repo")
	if got := RootOf(repo); got != ws {
		t.Fatalf("RootOf(%s) = %s, want %s", repo, got, ws)
	}
	if buf.Len() != 0 {
		t.Fatalf("refusal logged for a trusted claim: %q", buf.String())
	}
}
