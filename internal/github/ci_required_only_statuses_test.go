package github

import (
	"context"
	"net/http/httptest"
	"slices"
	"testing"
)

// requiredOnlyStatusServer serves one unrelated successful check run `build`
// and a `cla` commit status in claState for ref "head" (#3872).
func requiredOnlyStatusServer(t *testing.T, claState string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(PagedFixture{T: t, Pages: map[string][]string{
		"/repos/o/r/commits/head/check-runs": {CheckRunsPage(1, "build:completed:success")},
		"/repos/o/r/commits/head/status": {
			`{"sha":"head","statuses":[{"context":"cla","state":"` + claState + `"}]}`,
		},
	}})
}

func requiredOnlyStatusFor(t *testing.T, claState string) *CheckStatus {
	t.Helper()
	server := requiredOnlyStatusServer(t, claState)
	defer server.Close()
	svc := newCIServiceForRESTTest(server)
	st, err := svc.requiredOnlyStatusForRef(context.Background(), "o", "r", "head", 7, []string{"cla"})
	if err != nil {
		t.Fatalf("requiredOnlyStatusForRef: %v", err)
	}
	return st
}

func TestRequiredOnlyStatus_StatusOnlyRequiredSuccess(t *testing.T) {
	st := requiredOnlyStatusFor(t, "success")
	if st.State != "SUCCESS" || !st.IsTerminal {
		t.Fatalf("State=%q IsTerminal=%v, want SUCCESS terminal", st.State, st.IsTerminal)
	}
	if len(st.MissingRequiredNames) != 0 {
		t.Errorf("MissingRequiredNames=%v, want empty", st.MissingRequiredNames)
	}
}

func TestRequiredOnlyStatus_StatusOnlyRequiredPending(t *testing.T) {
	st := requiredOnlyStatusFor(t, "pending")
	if st.IsTerminal || st.State != "PENDING" {
		t.Fatalf("State=%q IsTerminal=%v, want PENDING non-terminal", st.State, st.IsTerminal)
	}
	if slices.Contains(st.MissingRequiredNames, "cla") {
		t.Errorf("cla reported missing: %v", st.MissingRequiredNames)
	}
}

func TestRequiredOnlyStatus_StatusOnlyRequiredFailure(t *testing.T) {
	st := requiredOnlyStatusFor(t, "failure")
	if st.State != "FAILURE" || !st.IsTerminal {
		t.Fatalf("State=%q IsTerminal=%v, want FAILURE terminal", st.State, st.IsTerminal)
	}
}

// A required check run and a required status must both be read: a reader of
// either surface alone reports the other missing.
func TestRequiredOnlyStatus_RequiredRunAndStatus(t *testing.T) {
	server := requiredOnlyStatusServer(t, "success")
	defer server.Close()
	svc := newCIServiceForRESTTest(server)
	st, err := svc.requiredOnlyStatusForRef(context.Background(), "o", "r", "head", 7, []string{"build", "cla"})
	if err != nil {
		t.Fatalf("requiredOnlyStatusForRef: %v", err)
	}
	if st.State != "SUCCESS" || !st.IsTerminal || len(st.MissingRequiredNames) != 0 {
		t.Fatalf("State=%q IsTerminal=%v Missing=%v, want SUCCESS terminal, none missing",
			st.State, st.IsTerminal, st.MissingRequiredNames)
	}
}

// A failed status read is an error, never a verdict from check runs alone.
func TestRequiredOnlyStatus_StatusReadErrorFails(t *testing.T) {
	server := httptest.NewServer(PagedFixture{T: t, Pages: map[string][]string{
		"/repos/o/r/commits/head/check-runs": {CheckRunsPage(1, "build:completed:success")},
	}})
	defer server.Close()
	svc := newCIServiceForRESTTest(server)
	st, err := svc.requiredOnlyStatusForRef(context.Background(), "o", "r", "head", 7, []string{"build"})
	if err == nil {
		t.Fatalf("err=nil status=%+v, want error when the status read fails", st)
	}
}
