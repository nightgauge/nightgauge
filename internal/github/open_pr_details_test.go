package github

import (
	"context"
	"reflect"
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
