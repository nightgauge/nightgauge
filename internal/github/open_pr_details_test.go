package github

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// The Dependabot supervisor (#3477) decides who opened a PR, from which
// repository and at which head commit from this read. A wrong JSON tag would
// leave a field empty and every PR unsupervised (or misjudged), so each one is
// pinned against the REST shape.
func TestListOpenPRDetailsReadsTheV3Digest(t *testing.T) {
	f := newRESTFake(t)
	f.bodies["/repos/o/r/pulls"] = `[{
	  "number": 7, "node_id": "PR_kw7", "draft": true,
	  "html_url": "https://github.com/o/r/pull/7",
	  "user": {"login": "dependabot[bot]"},
	  "labels": [{"name": "dependencies"}, {"name": "go"}],
	  "head": {"ref": "dependabot/go_modules/x", "sha": "abc123", "repo": {"full_name": "o/r"}},
	  "base": {"ref": "main"}
	}]`
	got, err := NewPRService(restClient(f, NewConditionalStore(t.TempDir()), "tok:a")).ListOpenPRDetails(context.Background(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	want := []OpenPRDetail{{Number: 7, HeadRepo: "o/r", NodeID: "PR_kw7", Author: "dependabot[bot]", HeadSHA: "abc123",
		BaseRef: "main", Labels: []string{"dependencies", "go"}, Draft: true, URL: "https://github.com/o/r/pull/7"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func openPullsPage(from, to int, author string) string {
	var prs []string
	for n := from; n <= to; n++ {
		prs = append(prs, fmt.Sprintf(`{"number":%d,"node_id":"PR_%d","user":{"login":%q},"head":{"ref":"b%d","sha":"s%d"},"base":{"ref":"main"}}`,
			n, n, author, n, n))
	}
	return "[" + strings.Join(prs, ",") + "]"
}

// A repository with more than 100 open PRs is read whole: the Dependabot PR
// here is on the second page (#3477).
func TestListOpenPRDetailsReadsEveryPage(t *testing.T) {
	f := newRESTFake(t)
	first := openPullsPath("o", "r")
	second := first + "&page=2"
	f.bodies[first] = openPullsPage(1, 100, "octocat")
	f.links[first] = `<https://api.github.com` + second + `>; rel="next"`
	f.bodies[second] = openPullsPage(101, 101, "dependabot[bot]")
	s := NewPRService(restClient(f, NewConditionalStore(t.TempDir()), "tok:a"))

	got, err := s.ListOpenPRDetails(context.Background(), "o", "r")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 101 || got[100].Number != 101 || got[100].Author != "dependabot[bot]" {
		t.Fatalf("read %d PRs, want 101 ending in Dependabot's #101", len(got))
	}

	// A page that cannot be read fails the list: part of it is not the list.
	delete(f.bodies, second)
	f.status[second] = 502
	if got, err := s.ListOpenPRDetails(context.Background(), "o", "r"); err == nil {
		t.Errorf("a failed second page returned %d PRs and no error", len(got))
	}
}

func TestListPRCommitsReadsEveryPageAndGitHubsAttribution(t *testing.T) {
	f := newRESTFake(t)
	first := "/repos/o/r/pulls/7/commits?per_page=100"
	second := first + "&page=2"
	f.bodies[first] = `[{"sha":"c1","commit":{"author":{"email":"49699333+dependabot[bot]@users.noreply.github.com"},
	  "verification":{"verified":true}},"author":{"login":"dependabot[bot]"},"committer":{"login":"web-flow"}}]`
	f.links[first] = `<https://api.github.com` + second + `>; rel="next"`
	// A forged author email: GitHub matches no account and no signature.
	f.bodies[second] = `[{"sha":"c2","commit":{"author":{"email":"49699333+dependabot[bot]@users.noreply.github.com"},
	  "verification":{"verified":false}},"author":null,"committer":null}]`

	got, err := NewPRService(restClient(f, NewConditionalStore(t.TempDir()), "tok:a")).ListPRCommits(context.Background(), "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	want := []PRCommit{{SHA: "c1", Author: "dependabot[bot]", Committer: "web-flow", Verified: true}, {SHA: "c2"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestBranchTip(t *testing.T) {
	f := newRESTFake(t)
	f.bodies["/repos/o/r/git/ref/heads/release/1.2"] = `{"object":{"sha":"tip1"}}`
	f.status["/repos/o/r/git/ref/heads/gone"] = 404
	s := NewPRService(restClient(f, NewConditionalStore(t.TempDir()), "tok:a"))
	if got, err := s.BranchTip(context.Background(), "o", "r", "release/1.2"); err != nil || got != "tip1" {
		t.Errorf("BranchTip = %q, %v", got, err)
	}
	if _, err := s.BranchTip(context.Background(), "o", "r", "gone"); err == nil {
		t.Error("a branch that could not be read returned no error")
	}
}
