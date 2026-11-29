package orchestrator

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	gh "github.com/nightgauge/nightgauge/internal/github"
)

// forgeCounter is an httptest GitHub that counts requests by kind (#3697).
type forgeCounter struct {
	mu       sync.Mutex
	counts   map[string]int
	comments []string // bodies served on the comments read; grows on addComment
	absent   bool     // the by-name label read answers 404
}

func (f *forgeCounter) handler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		p := r.URL.Path
		switch {
		case r.Method == http.MethodGet && p == "/repos/acme/web/labels/"+needsDecompositionLabel:
			f.counts["label-get"]++
			if f.absent {
				w.WriteHeader(http.StatusNotFound)
				fmt.Fprint(w, `{"message":"Not Found"}`)
				return
			}
			fmt.Fprintf(w, `{"node_id":"LA_ND","name":%q,"description":"d","color":"c"}`, needsDecompositionLabel)
		case r.Method == http.MethodGet && p == "/repos/acme/web/labels":
			f.counts["label-list"]++
			fmt.Fprint(w, `[]`)
		case r.Method == http.MethodGet && p == "/repos/acme/web":
			f.counts["repo-id"]++
			fmt.Fprint(w, `{"node_id":"R_1"}`)
		case r.Method == http.MethodGet && p == "/repos/acme/web/issues/42/comments":
			f.counts["comments-read"]++
			out := make([]map[string]string, 0, len(f.comments))
			for _, b := range f.comments {
				out = append(out, map[string]string{"body": b})
			}
			_ = json.NewEncoder(w).Encode(out)
		case strings.HasPrefix(p, "/repos/"):
			t.Errorf("unexpected REST %s %s", r.Method, p)
			w.WriteHeader(http.StatusNotFound)
		default:
			raw, _ := io.ReadAll(r.Body)
			var req struct {
				Query     string                 `json:"query"`
				Variables map[string]interface{} `json:"variables"`
			}
			_ = json.Unmarshal(raw, &req)
			switch {
			case strings.Contains(req.Query, "createLabel"):
				f.counts["createLabel"]++
				fmt.Fprint(w, `{"data":{"createLabel":{"label":{"id":"LA_NEW","name":"x"}}}}`)
			case strings.Contains(req.Query, "addLabelsToLabelable"):
				f.counts["addLabels"]++
				fmt.Fprint(w, `{"data":{"addLabelsToLabelable":{"labelable":{"__typename":"Issue"}}}}`)
			case strings.Contains(req.Query, "addComment"):
				f.counts["addComment"]++
				in, _ := req.Variables["input"].(map[string]interface{})
				body, _ := in["body"].(string)
				f.comments = append(f.comments, body)
				fmt.Fprint(w, `{"data":{"addComment":{"commentEdge":{"node":{"id":"IC_1"}}}}}`)
			case strings.Contains(req.Query, "issue(number"):
				f.counts["issue-read"]++
				fmt.Fprint(w, `{"data":{"repository":{"issue":{"id":"I_42","number":42,"title":"t"}}}}`)
			default:
				t.Errorf("unexpected GraphQL request: %s", req.Query)
				fmt.Fprint(w, `{"data":{}}`)
			}
		}
	}
}

// TestApplyNeedsDecompositionForge_RoundTrips counts the forge calls of a park
// against a repository that already has the label (#3697): one by-name label
// read, no listing, no repository-ID read, no createLabel, one issue node-id
// read shared by the label and comment writes. A second park finds the marker
// and posts nothing.
func TestApplyNeedsDecompositionForge_RoundTrips(t *testing.T) {
	t.Parallel()
	f := &forgeCounter{counts: map[string]int{}}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	resolve := func(context.Context, string, string) (*gh.Client, error) {
		return gh.NewClientWithURL("test-token", srv.URL), nil
	}
	detail := gateDetail(t)

	if err := ApplyNeedsDecompositionForge(context.Background(), resolve, "acme/web", 42, detail); err != nil {
		t.Fatalf("first park: %v", err)
	}
	want := map[string]int{"label-get": 1, "comments-read": 1, "issue-read": 1, "addLabels": 1, "addComment": 1}
	assertCounts(t, "first park", f, want)

	if err := ApplyNeedsDecompositionForge(context.Background(), resolve, "acme/web", 42, detail); err != nil {
		t.Fatalf("second park: %v", err)
	}
	want = map[string]int{"label-get": 2, "comments-read": 2, "issue-read": 2, "addLabels": 2, "addComment": 1}
	assertCounts(t, "second park", f, want)
}

func assertCounts(t *testing.T, step string, f *forgeCounter, want map[string]int) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	keys := map[string]bool{}
	for k := range want {
		keys[k] = true
	}
	for k := range f.counts {
		keys[k] = true
	}
	for k := range keys {
		if f.counts[k] != want[k] {
			t.Errorf("%s: %s = %d, want %d (all: %v)", step, k, f.counts[k], want[k], f.counts)
		}
	}
}

// TestApplyNeedsDecompositionForge_CreatesAbsentLabel covers the 404 path: one
// by-name read, one repository-ID read, one createLabel, then the label write
// with the name createLabel returned and no further label read.
func TestApplyNeedsDecompositionForge_CreatesAbsentLabel(t *testing.T) {
	t.Parallel()
	f := &forgeCounter{counts: map[string]int{}, absent: true}
	srv := httptest.NewServer(f.handler(t))
	defer srv.Close()
	resolve := func(context.Context, string, string) (*gh.Client, error) {
		return gh.NewClientWithURL("test-token", srv.URL), nil
	}
	if err := ApplyNeedsDecompositionForge(context.Background(), resolve, "acme/web", 42, gateDetail(t)); err != nil {
		t.Fatalf("park: %v", err)
	}
	assertCounts(t, "absent label", f, map[string]int{"label-get": 1, "repo-id": 1, "createLabel": 1,
		"comments-read": 1, "issue-read": 1, "addLabels": 1, "addComment": 1})
}
