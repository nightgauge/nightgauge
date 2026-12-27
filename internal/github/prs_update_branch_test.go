package github

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/forge"
)

// TestUpdatePRBranch pins the update-branch request and how each answer reads
// (#4362). Both 422 forms share a status, so only the message tells an
// up-to-date branch (success) from a conflict.
func TestUpdatePRBranch(t *testing.T) {
	cases := []struct {
		name     string
		status   int
		body     string
		wantErr  string // "" means success
		conflict bool
	}{
		{"accepted", 202, `{"message":"Updating pull request branch."}`, "", false},
		{"up to date", 422, `{"message":"There are no new commits on the base branch."}`, "", false},
		{"conflict", 422, `{"message":"merge conflict between base and head"}`, "merge conflict between base and head", true},
		{"unknown 422", 422, `{"message":"expected_head_sha mismatch"}`, "expected_head_sha mismatch", false},
		{"unparseable 422", 422, `oops`, "oops", false},
		{"throttled", 429, `{"message":"slow down"}`, "slow down", false},
		{"forbidden", 403, `{"message":"Resource not accessible"}`, "Resource not accessible", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				requests = append(requests, r.Method+" "+r.URL.Path+" "+string(body))
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer srv.Close()

			err := NewPRService(NewClientWithURL("t", srv.URL)).UpdatePRBranch(context.Background(), "acme", "web", 7, "abc123")
			if tc.wantErr == "" && err != nil {
				t.Fatalf("err = %v, want nil", err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want it to carry %q", err, tc.wantErr)
			}
			if got := errors.Is(err, ErrUpdateBranchConflict); got != tc.conflict {
				t.Errorf("is conflict = %v, want %v (%v)", got, tc.conflict, err)
			}
			if got := errors.Is(err, forge.ErrRateLimited); got != (tc.status == 429) {
				t.Errorf("is rate limit = %v for status %d", got, tc.status)
			}
			if len(requests) != 1 || requests[0] != `PUT /repos/acme/web/pulls/7/update-branch {"expected_head_sha":"abc123"}` {
				t.Errorf("requests = %q, want one PUT to update-branch with the judged head", requests)
			}
		})
	}
}

// A caller that judged no head sends no expectation, not an empty one (#4367).
func TestUpdatePRBranch_WithoutAnExpectedHead(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = string(body)
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	if err := NewPRService(NewClientWithURL("t", srv.URL)).UpdatePRBranch(context.Background(), "acme", "web", 7, ""); err != nil {
		t.Fatal(err)
	}
	if got != "{}" {
		t.Errorf("body = %q, want {}", got)
	}
}
