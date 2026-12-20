package github

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"
)

type supervisorTransport func(*http.Request) (*http.Response, error)

func (f supervisorTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func supervisorResponse(r *http.Request, status int, etag, body string) *http.Response {
	h := http.Header{"Content-Type": []string{"application/json"}}
	if etag != "" {
		h.Set("ETag", etag)
	}
	return &http.Response{StatusCode: status, Request: r, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

// A 304 reuses the stored reading (criterion 16).
//
// BEHAVIOURAL RED-PROOF: read through GetCommitChecks and the second read
// sends no validator.
func TestRevalidateCommitChecksReusesA304(t *testing.T) {
	var full, notModified int
	c := NewClientWithHTTPClient(&http.Client{Transport: supervisorTransport(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("If-None-Match") != "" {
			notModified++
			return supervisorResponse(r, http.StatusNotModified, "", ""), nil
		}
		full++
		body := `{"sha":"abc","statuses":[{"context":"cla","state":"pending"}]}`
		if strings.HasSuffix(r.URL.Path, "/check-runs") {
			body = `{"check_runs":[{"id":5,"name":"test","status":"completed","conclusion":"failure","head_sha":"abc","app":{"slug":"github-actions"}}]}`
		}
		return supervisorResponse(r, http.StatusOK, `"v1"`, body), nil
	})})
	c = c.WithConditionalStore(NewConditionalStore(""), "test-identity")
	svc := NewCIService(c)
	for range 2 {
		got, err := svc.RevalidateCommitChecks(context.Background(), "octocat", "acme", "abc")
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 2 || got[0].Conclusion != "FAILURE" || got[1].Status != "IN_PROGRESS" {
			t.Fatalf("checks = %+v", got)
		}
	}
	if full != 2 || notModified != 2 {
		t.Fatalf("full = %d, 304 = %d, want one full read and one 304 per surface", full, notModified)
	}
}

func TestCompareToTipReadsTheNewestCommits(t *testing.T) {
	const total = 250
	c := NewClientWithHTTPClient(&http.Client{Transport: supervisorTransport(func(r *http.Request) (*http.Response, error) {
		page, err := strconv.Atoi(r.URL.Query().Get("page"))
		if err != nil {
			return nil, err
		}
		var commits []string
		for i := (page - 1) * comparePageSize; i < min(page*comparePageSize, total); i++ {
			commits = append(commits, fmt.Sprintf(`{"sha":"c%d","parents":[{"sha":"c%d"}]}`, i, i-1))
		}
		return supervisorResponse(r, http.StatusOK, "", fmt.Sprintf(
			`{"merge_base_commit":{"sha":"base"},"total_commits":%d,"commits":[%s]}`, total, strings.Join(commits, ","))), nil
	})})
	got, err := NewCIService(c).CompareToTip(context.Background(), "octocat", "acme", "head", "tip")
	if err != nil {
		t.Fatal(err)
	}
	n := len(got.Commits)
	if got.MergeBase != "base" || n != 150 || got.Commits[n-1].SHA != "c249" || got.Commits[n-1].FirstParent != "c248" {
		t.Fatalf("base %q, %d commits, newest %+v", got.MergeBase, n, got.Commits[n-1])
	}
}

func TestIsTransientError(t *testing.T) {
	for _, err := range []error{
		errors.New("non-200 OK status code: 502 Bad Gateway"),
		errors.New("REST 503: unavailable"),
		fmt.Errorf("read: %w", io.ErrUnexpectedEOF),
		errors.New("API rate limit exceeded"),
		&MergeQueueError{Kind: MergeQueueTimeout, Cause: context.Canceled},
	} {
		if !IsTransientError(err) {
			t.Errorf("%v: want transient", err)
		}
	}
	for _, err := range []error{
		errors.New("merge PR #503: Pull Request is not mergeable"),
		errors.New("merge PR (SQUASH): review required"),
		&MergeQueueError{PRNumber: 504, Kind: MergeQueueDequeued, FailedChecks: []string{"timeout-tests"}},
		&MergeQueueError{Kind: MergeQueueNotReady, Detail: "blocked by review"},
	} {
		if IsTransientError(err) {
			t.Errorf("%v: want deterministic", err)
		}
	}
}

// The read-back of a comment whose response was lost.
func TestHasCommentSince(t *testing.T) {
	since := time.Date(2026, 11, 22, 7, 0, 0, 500, time.UTC)
	body := "@dependabot rebase"
	for name, c := range map[string]struct {
		status int
		json   string
		want   bool
		fails  bool
	}{
		"posted":       {200, `[{"body":"@dependabot rebase\n","created_at":"2026-11-22T07:00:00Z"}]`, true, false},
		"older":        {200, `[{"body":"@dependabot rebase","created_at":"2026-11-22T06:59:59Z"}]`, false, false},
		"only quoting": {200, `[{"body":"try @dependabot rebase","created_at":"2026-11-22T07:01:00Z"}]`, false, false},
		"unreadable":   {500, `{}`, false, true},
	} {
		client := NewClientWithHTTPClient(&http.Client{Transport: supervisorTransport(func(r *http.Request) (*http.Response, error) {
			return supervisorResponse(r, c.status, "", c.json), nil
		})})
		got, err := NewIssueService(client).HasCommentSince(context.Background(), "octocat", "acme", 1, body, since)
		if got != c.want || (err != nil) != c.fails {
			t.Errorf("%s: %v, %v", name, got, err)
		}
	}
}
