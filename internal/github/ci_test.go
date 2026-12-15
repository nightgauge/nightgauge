package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newCIServiceWithGraphQL creates a CIService backed by a client that routes
// all GraphQL (and REST) calls to the given test server.
func newCIServiceWithGraphQL(server *httptest.Server) *CIService {
	c := NewClientWithURL("test-token", server.URL)
	return NewCIService(c)
}

func TestNewCIService(t *testing.T) {
	client := NewClientWithToken("test")
	svc := NewCIService(client)
	if svc == nil {
		t.Fatal("NewCIService returned nil")
	}
}

func TestDefaultWaitConfig(t *testing.T) {
	cfg := DefaultWaitConfig()
	if cfg.Timeout != 30*time.Minute {
		t.Errorf("Timeout = %v, want 30m", cfg.Timeout)
	}
	if cfg.PollInterval != 30*time.Second {
		t.Errorf("PollInterval = %v, want 30s", cfg.PollInterval)
	}
	if cfg.OnProgress != nil {
		t.Error("OnProgress should be nil by default")
	}
}

func TestCheckStatusIsTerminal(t *testing.T) {
	tests := []struct {
		state string
		want  bool
	}{
		{"SUCCESS", true},
		{"FAILURE", true},
		{"ERROR", true},
		{"PENDING", false},
		{"", false},
	}

	for _, tt := range tests {
		got := tt.state == "SUCCESS" || tt.state == "FAILURE" || tt.state == "ERROR"
		if got != tt.want {
			t.Errorf("isTerminal(%q) = %v, want %v", tt.state, got, tt.want)
		}
	}
}

// mockRESTTransport redirects HTTP requests whose host matches apiHost to the
// provided test server, allowing REST API methods to be tested without hitting
// the real GitHub API.
type mockRESTTransport struct {
	server *httptest.Server
}

func (t *mockRESTTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// Rewrite the request URL to point at the test server
	req = req.Clone(req.Context())
	req.URL.Scheme = "http"
	req.URL.Host = t.server.Listener.Addr().String()
	return http.DefaultTransport.RoundTrip(req)
}

// newCIServiceForRESTTest creates a CIService whose HTTP client redirects to server.
func newCIServiceForRESTTest(server *httptest.Server) *CIService {
	httpClient := &http.Client{Transport: &mockRESTTransport{server: server}}
	client := &Client{
		http: httpClient,
	}
	return &CIService{client: client}
}

// requiredChecksHandler routes the two probes GetRequiredCheckNames makes:
// classic branch protection and the branch rules API. Empty bodies mean 404.
func requiredChecksHandler(protectionJSON, rulesJSON string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/protection/required_status_checks"):
			if protectionJSON == "" {
				w.WriteHeader(404)
				return
			}
			_, _ = w.Write([]byte(protectionJSON))
		case strings.Contains(r.URL.Path, "/rules/branches/"):
			if rulesJSON == "" {
				w.WriteHeader(404)
				return
			}
			_, _ = w.Write([]byte(rulesJSON))
		default:
			w.WriteHeader(500)
		}
	}
}

func TestGetRequiredCheckNames_ClassicOnly(t *testing.T) {
	srv := httptest.NewServer(requiredChecksHandler(
		`{"contexts":["CI","build-and-test"]}`, `[]`))
	defer srv.Close()

	svc := newCIServiceForRESTTest(srv)
	names, err := svc.GetRequiredCheckNames(context.Background(), "owner", "repo", "main")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(names) != 2 {
		t.Fatalf("want 2 names, got %d: %v", len(names), names)
	}
	if names[0] != "CI" || names[1] != "build-and-test" {
		t.Errorf("unexpected names: %v", names)
	}
}

func TestGetRequiredCheckNames_RulesetOnly(t *testing.T) {
	// The #184 incident shape: no classic protection (404), required check
	// enforced via ruleset — the probe must see it.
	srv := httptest.NewServer(requiredChecksHandler(
		"",
		`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"Sentry Smoke (integration)"}]}}]`))
	defer srv.Close()

	svc := newCIServiceForRESTTest(srv)
	names, err := svc.GetRequiredCheckNames(context.Background(), "owner", "repo", "main")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(names) != 1 || names[0] != "Sentry Smoke (integration)" {
		t.Fatalf("want ruleset-enforced check visible, got %v", names)
	}
}

func TestGetRequiredCheckNames_UnionDedupes(t *testing.T) {
	srv := httptest.NewServer(requiredChecksHandler(
		`{"contexts":["CI","shared"]}`,
		`[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"shared"},{"context":"ruleset-only"}]}}]`))
	defer srv.Close()

	svc := newCIServiceForRESTTest(srv)
	names, err := svc.GetRequiredCheckNames(context.Background(), "owner", "repo", "main")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"CI", "shared", "ruleset-only"}
	if len(names) != len(want) {
		t.Fatalf("want %v, got %v", want, names)
	}
	for i := range want {
		if names[i] != want[i] {
			t.Errorf("names[%d] = %q, want %q", i, names[i], want[i])
		}
	}
}

// TestGetRequiredCheckNames_ClassicBestEffort pins #2055: rulesets are
// primary and authoritative for errors, classic protection is best-effort.
func TestGetRequiredCheckNames_ClassicBestEffort(t *testing.T) {
	const rulesOK = `[{"type":"required_status_checks","parameters":{"required_status_checks":[{"context":"ruleset-check"}]}}]`
	tests := []struct {
		name          string
		classicStatus int
		classicBody   string
		rulesStatus   int
		rulesBody     string
		want          []string
		wantErr       bool
	}{
		{
			name:          "classic 403, rulesets OK",
			classicStatus: 403,
			classicBody:   `{"message":"Resource not accessible by integration"}`,
			rulesStatus:   200,
			rulesBody:     rulesOK,
			want:          []string{"ruleset-check"},
		},
		{
			name:          "classic 404, rulesets OK",
			classicStatus: 404,
			rulesStatus:   200,
			rulesBody:     rulesOK,
			want:          []string{"ruleset-check"},
		},
		{
			name:          "classic 500 contributes nothing",
			classicStatus: 500,
			rulesStatus:   200,
			rulesBody:     rulesOK,
			want:          []string{"ruleset-check"},
		},
		{
			name:          "both present, union",
			classicStatus: 200,
			classicBody:   `{"contexts":["CI","ruleset-check"]}`,
			rulesStatus:   200,
			rulesBody:     rulesOK,
			want:          []string{"CI", "ruleset-check"},
		},
		{
			name:          "rulesets error fails the call",
			classicStatus: 200,
			classicBody:   `{"contexts":["CI"]}`,
			rulesStatus:   500,
			rulesBody:     `{"message":"boom"}`,
			wantErr:       true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case strings.Contains(r.URL.Path, "/protection/required_status_checks"):
					w.WriteHeader(tc.classicStatus)
					_, _ = w.Write([]byte(tc.classicBody))
				case strings.Contains(r.URL.Path, "/rules/branches/"):
					w.WriteHeader(tc.rulesStatus)
					_, _ = w.Write([]byte(tc.rulesBody))
				default:
					w.WriteHeader(500)
				}
			}))
			defer srv.Close()

			svc := newCIServiceForRESTTest(srv)
			names, err := svc.GetRequiredCheckNames(context.Background(), "owner", "repo", "main")
			if tc.wantErr {
				if err == nil {
					t.Fatalf("want error, got names %v", names)
				}
				if names != nil {
					t.Errorf("want nil names on error, got %v", names)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if len(names) != len(tc.want) {
				t.Fatalf("want %v, got %v", tc.want, names)
			}
			for i := range tc.want {
				if names[i] != tc.want[i] {
					t.Errorf("names[%d] = %q, want %q", i, names[i], tc.want[i])
				}
			}
		})
	}
}

func TestGetRequiredCheckNames_NoProtection(t *testing.T) {
	srv := httptest.NewServer(requiredChecksHandler("", ""))
	defer srv.Close()

	svc := newCIServiceForRESTTest(srv)
	names, err := svc.GetRequiredCheckNames(context.Background(), "owner", "repo", "main")
	if err != nil {
		t.Fatalf("unexpected error on 404: %v", err)
	}
	if names != nil {
		t.Errorf("want nil names on 404, got %v", names)
	}
}

func TestWaitForChecks_RequiredOnly_PassesWhenRequiredPass(t *testing.T) {
	// required: "CI" passes, non-required: "codex-smoke" fails — should still succeed
	svc := &CIService{}
	status, err := svc.getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "CI", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "codex-smoke", Status: "COMPLETED", Conclusion: "FAILURE"},
	}, []string{"CI"}, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "SUCCESS" {
		t.Errorf("want State=SUCCESS, got %s", status.State)
	}
	if !status.RequiredPassed {
		t.Error("want RequiredPassed=true")
	}
	if !status.IsTerminal {
		t.Error("want IsTerminal=true")
	}
}

func TestWaitForChecks_RequiredOnly_FailsWhenRequiredFails(t *testing.T) {
	status, err := (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "CI", Status: "COMPLETED", Conclusion: "FAILURE"},
	}, []string{"CI"}, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "FAILURE" {
		t.Errorf("want State=FAILURE, got %s", status.State)
	}
	if status.RequiredPassed {
		t.Error("want RequiredPassed=false")
	}
	if !status.IsTerminal {
		t.Error("want IsTerminal=true")
	}
}

// TestGetRequiredOnlyStatusWithChecks_MissingRequiredCheckStaysPending is the
// #1540 regression guard at the PR-gate level: a rollup that OMITS a required
// check entirely (not merely leaves it pending) must not let the vacuous
// "0 of 0 required checks present" case read as done.
func TestGetRequiredOnlyStatusWithChecks_MissingRequiredCheckStaysPending(t *testing.T) {
	status, err := (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS"},
		// "lint" and "publication boundary" are required but absent from the
		// rollup — the observed #1540 defect (total_count=16, zero pending).
	}, []string{"build", "lint", "publication boundary"}, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "PENDING" {
		t.Errorf("State = %q, want PENDING — a required check absent from the rollup is not done", status.State)
	}
	if status.IsTerminal {
		t.Error("IsTerminal = true, want false while a required check is absent from the rollup")
	}
}

// TestGetRequiredOnlyStatusWithChecks_DecisiveFailureWithAbsentRequired is
// the #3179 guard at the ci-wait level: required checks that never post on a
// PR head must not hold a concluded required failure at PENDING.
func TestGetRequiredOnlyStatusWithChecks_DecisiveFailureWithAbsentRequired(t *testing.T) {
	status, err := (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "Security & license gates", Status: "COMPLETED", Conclusion: "FAILURE"},
		{Name: "build", Status: "IN_PROGRESS"},
	}, []string{"lint", "cla", "Security & license gates", "build"}, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "FAILURE" || !status.IsTerminal {
		t.Fatalf("State=%q IsTerminal=%v, want FAILURE/terminal", status.State, status.IsTerminal)
	}
	found := false
	for _, c := range status.Checks {
		if c.Name == "Security & license gates" && c.Required {
			found = true
		}
	}
	if !found {
		t.Errorf("Checks = %+v, want the failed check present with Required=true", status.Checks)
	}
	if strings.Join(status.MissingRequiredNames, ",") != "lint,cla" {
		t.Errorf("MissingRequiredNames = %v, want [lint cla]", status.MissingRequiredNames)
	}
}

// TestWaitForChecks_TimeoutCarriesLastPoll is the #3179 guard: a TIMEOUT
// verdict must carry the last observed poll, not a zero struct.
func TestWaitForChecks_TimeoutCarriesLastPoll(t *testing.T) {
	required := []string{"build", "cla"}
	poll := func() (*CheckStatus, error) {
		return (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
			{Name: "build", Status: "COMPLETED", Conclusion: "SUCCESS"},
			{Name: "advisory", Status: "COMPLETED", Conclusion: "FAILURE"},
		}, required, 42)
	}
	status, err := waitForChecksWith(context.Background(), WaitConfig{
		Timeout: 30 * time.Millisecond, PollInterval: 10 * time.Millisecond,
	}, true, poll)
	if err == nil {
		t.Fatal("want a timeout error")
	}
	if status.State != "TIMEOUT" || !status.IsTerminal || status.RequiredPassed {
		t.Fatalf("State=%q IsTerminal=%v RequiredPassed=%v, want TIMEOUT/terminal/false", status.State, status.IsTerminal, status.RequiredPassed)
	}
	if status.PRNumber != 42 || status.Failed < 1 || len(status.Checks) != 2 {
		t.Errorf("PRNumber=%d Failed=%d Checks=%d, want 42/>=1/2", status.PRNumber, status.Failed, len(status.Checks))
	}
	if len(status.RequiredCheckNames) != 2 || strings.Join(status.MissingRequiredNames, ",") != "cla" {
		t.Errorf("RequiredCheckNames=%v MissingRequiredNames=%v", status.RequiredCheckNames, status.MissingRequiredNames)
	}
}

func TestWaitForChecks_RequiredOnly_WaitsWhenRequiredPending(t *testing.T) {
	status, err := (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "CI", Status: "IN_PROGRESS", Conclusion: ""},
	}, []string{"CI"}, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "PENDING" {
		t.Errorf("want State=PENDING, got %s", status.State)
	}
	if status.IsTerminal {
		t.Error("want IsTerminal=false while required check is pending")
	}
}

// newCIServiceForCombinedTest creates a CIService whose GraphQL client posts
// directly to server.URL AND whose REST calls — GetIndividualCheckRuns is
// hardcoded to https://api.github.com/... — are redirected to the same
// server via mockRESTTransport. GetCheckStatus's terminal-failure
// augmentation (#273) issues both a GraphQL PR fetch and a REST check-runs
// fetch, so tests exercising it need both wired to one fake server.
func newCIServiceForCombinedTest(server *httptest.Server) *CIService {
	c := NewClientWithURL("test-token", server.URL)
	c.http.Transport = &mockRESTTransport{server: server}
	return &CIService{client: c}
}

// failureRolloutHandler simulates the exact moment described in #273
// (a dogfood mobile-repo PR): the GraphQL StatusCheckRollup
// already reads FAILURE while the individual check-runs REST endpoint shows
// one failed, one still running, and one still queued.
func failureRolloutHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": map[string]interface{}{
					"repository": map[string]interface{}{
						"pullRequest": map[string]interface{}{
							"id":             "PR_293",
							"number":         293,
							"title":          "test PR",
							"body":           "",
							"state":          "OPEN",
							"headRefName":    "feat/test",
							"baseRefName":    "main",
							"url":            "https://github.com/owner/repo/pull/293",
							"mergeable":      "MERGEABLE",
							"isDraft":        false,
							"reviewDecision": "",
							"additions":      1,
							"deletions":      0,
							"labels":         map[string]interface{}{"nodes": []interface{}{}},
							"commits": map[string]interface{}{
								"nodes": []interface{}{
									map[string]interface{}{
										"commit": map[string]interface{}{
											"statusCheckRollup": map[string]interface{}{
												"state": "FAILURE",
											},
										},
									},
								},
							},
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/check-runs"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"check_runs": []map[string]interface{}{
					{"name": "build-and-test", "status": "completed", "conclusion": "failure"},
					{"name": "e2e", "status": "in_progress", "conclusion": ""},
					{"name": "lint", "status": "queued", "conclusion": ""},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/status"):
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"sha": "abc", "statuses": []interface{}{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// TestGetCheckStatus_FailurePopulatesChecks verifies the fix for #273: a
// terminal FAILURE verdict must carry the failing check(s) in checks[], not
// checks=nil/total=0/completed=0. Before the fix, GetCheckStatus derived
// State solely from the aggregate StatusCheckRollup and never looked at
// individual check runs outside required-only mode.
func TestGetCheckStatus_FailurePopulatesChecks(t *testing.T) {
	srv := httptest.NewServer(failureRolloutHandler())
	defer srv.Close()

	svc := newCIServiceForCombinedTest(srv)
	status, err := svc.GetCheckStatus(context.Background(), "owner", "repo", 293)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "FAILURE" {
		t.Fatalf("want State=FAILURE, got %s", status.State)
	}
	if !status.IsTerminal {
		t.Fatal("want IsTerminal=true for a FAILURE verdict")
	}
	if status.Total != 3 {
		t.Errorf("want Total=3, got %d", status.Total)
	}
	if status.Completed != 1 {
		t.Errorf("want Completed=1, got %d", status.Completed)
	}
	if status.Failed != 1 {
		t.Errorf("want Failed=1, got %d", status.Failed)
	}
	if status.Pending != 2 {
		t.Errorf("want Pending=2, got %d", status.Pending)
	}
	if len(status.Checks) != 3 {
		t.Fatalf("want 3 checks populated, got %d: %+v", len(status.Checks), status.Checks)
	}
}

// TestWaitForChecks_EarlyExitFailurePopulatesChecks covers the exact
// regression from #273: WaitForChecks's pre-tick pollFn() call already sees
// IsTerminal=true on the very first poll (the "early exit" before the ticker
// loop ever runs) whenever the rollup reads FAILURE immediately. The
// returned CheckStatus must still carry the failing check(s), not an empty
// evidence set.
func TestWaitForChecks_EarlyExitFailurePopulatesChecks(t *testing.T) {
	srv := httptest.NewServer(failureRolloutHandler())
	defer srv.Close()

	svc := newCIServiceForCombinedTest(srv)
	result, err := svc.WaitForChecks(context.Background(), "owner", "repo", 293, WaitConfig{
		Timeout:      time.Minute,
		PollInterval: time.Minute, // long enough that only the pre-tick early-exit path can fire
	})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if result.State != "FAILURE" || !result.IsTerminal {
		t.Fatalf("want terminal FAILURE, got state=%s isTerminal=%v", result.State, result.IsTerminal)
	}
	if result.Total == 0 || result.Completed == 0 {
		t.Fatalf("want non-zero total/completed on early-exit FAILURE verdict, got total=%d completed=%d", result.Total, result.Completed)
	}
	if len(result.Checks) == 0 {
		t.Fatal("want non-empty checks[] on early-exit FAILURE verdict")
	}
}

// TestGetCheckStatus_FailureChecksFetchErrorStaysTerminal verifies that a
// failure while fetching individual check-runs (e.g. transient REST error)
// does not turn a terminal FAILURE verdict into an error return — the
// augmentation in #273 is best-effort so a flaky auxiliary lookup can never
// make WaitForChecks fail outright when it already has a real verdict.
func TestGetCheckStatus_FailureChecksFetchErrorStaysTerminal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"data": map[string]interface{}{
					"repository": map[string]interface{}{
						"pullRequest": map[string]interface{}{
							"id":             "PR_293",
							"number":         293,
							"title":          "test PR",
							"body":           "",
							"state":          "OPEN",
							"headRefName":    "feat/test",
							"baseRefName":    "main",
							"url":            "https://github.com/owner/repo/pull/293",
							"mergeable":      "MERGEABLE",
							"isDraft":        false,
							"reviewDecision": "",
							"additions":      1,
							"deletions":      0,
							"labels":         map[string]interface{}{"nodes": []interface{}{}},
							"commits": map[string]interface{}{
								"nodes": []interface{}{
									map[string]interface{}{
										"commit": map[string]interface{}{
											"statusCheckRollup": map[string]interface{}{
												"state": "FAILURE",
											},
										},
									},
								},
							},
						},
					},
				},
			})
		case strings.Contains(r.URL.Path, "/check-runs"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	svc := newCIServiceForCombinedTest(srv)
	status, err := svc.GetCheckStatus(context.Background(), "owner", "repo", 293)
	if err != nil {
		t.Fatalf("want no error even when the check-runs augmentation fetch fails, got: %v", err)
	}
	if status.State != "FAILURE" || !status.IsTerminal {
		t.Fatalf("want terminal FAILURE verdict preserved despite augmentation failure, got state=%s isTerminal=%v", status.State, status.IsTerminal)
	}
}

// TestGetCheckStatus_OutOfBandMerge verifies that GetCheckStatus returns
// SUCCESS+MergedExternally=true when the PR state is MERGED, even when
// CI checks are still PENDING. This is the fix for #3655.
func TestGetCheckStatus_OutOfBandMerge(t *testing.T) {
	// GraphQL server returns a PR with state=MERGED and no CI rollup
	// (simulating PENDING checks that will never complete).
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"data": map[string]interface{}{
				"repository": map[string]interface{}{
					"pullRequest": map[string]interface{}{
						"id":             "PR_merged",
						"number":         42,
						"title":          "test PR",
						"body":           "",
						"state":          "MERGED",
						"headRefName":    "feat/test",
						"baseRefName":    "main",
						"url":            "https://github.com/owner/repo/pull/42",
						"mergeable":      "MERGEABLE",
						"isDraft":        false,
						"reviewDecision": "APPROVED",
						"additions":      1,
						"deletions":      0,
						"labels":         map[string]interface{}{"nodes": []interface{}{}},
						"commits": map[string]interface{}{
							"nodes": []interface{}{
								map[string]interface{}{
									"commit": map[string]interface{}{
										// null rollup simulates pending checks on a merged PR
										"statusCheckRollup": nil,
									},
								},
							},
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	svc := newCIServiceWithGraphQL(srv)
	status, err := svc.GetCheckStatus(context.Background(), "owner", "repo", 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "SUCCESS" {
		t.Errorf("want State=SUCCESS when PR is MERGED, got %s", status.State)
	}
	if !status.IsTerminal {
		t.Error("want IsTerminal=true when PR is MERGED")
	}
	if !status.MergedExternally {
		t.Error("want MergedExternally=true when PR was merged out-of-band")
	}
}

// TestRequiredOnly_NamesFailingAdvisoryChecks is the regression guard for
// #1248.
//
// `State` is computed from required checks only, deliberately: blocking on an
// advisory job would hang the pipeline on any non-required check. But the
// failing check then vanished entirely — no field carried it, so the merge
// skill could not have mentioned it even if it wanted to. That is how two PRs
// in one workspace repo merged minutes after a non-required end-to-end job
// concluded FAILURE, with nothing in the run record.
//
// The gate stays unblocked. The failure becomes sayable.
func TestRequiredOnly_NamesFailingAdvisoryChecks(t *testing.T) {
	status, err := (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "Build and Test", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "E2E (Docker)", Status: "COMPLETED", Conclusion: "FAILURE"},
		{Name: "Smoke (integration)", Status: "COMPLETED", Conclusion: "SUCCESS"},
	}, []string{"Build and Test"}, 42)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// The gate is unchanged: a failing advisory check must NOT block.
	if status.State != "SUCCESS" {
		t.Errorf("State = %q, want SUCCESS — an advisory failure must not block the merge", status.State)
	}
	if !status.RequiredPassed {
		t.Error("RequiredPassed = false, want true — the required check passed")
	}

	// ...but it must be reportable.
	if len(status.AdvisoryFailedNames) != 1 || status.AdvisoryFailedNames[0] != "E2E (Docker)" {
		t.Errorf("AdvisoryFailedNames = %v, want [\"E2E (Docker)\"] — a merge that proceeds past a red check must be able to say which one",
			status.AdvisoryFailedNames)
	}
}

// A required failure is not an advisory one: it already blocks, and listing it
// twice would double-report the same check.
func TestRequiredOnly_RequiredFailureIsNotReportedAsAdvisory(t *testing.T) {
	status, err := (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "CI", Status: "COMPLETED", Conclusion: "FAILURE"},
	}, []string{"CI"}, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.State != "FAILURE" {
		t.Errorf("State = %q, want FAILURE", status.State)
	}
	if len(status.AdvisoryFailedNames) != 0 {
		t.Errorf("AdvisoryFailedNames = %v, want empty — a required failure blocks, it is not advisory",
			status.AdvisoryFailedNames)
	}
}

// An all-green PR must produce no advisory noise, or the merge report learns
// to ignore the field.
func TestRequiredOnly_NoAdvisoryNoiseWhenEverythingPasses(t *testing.T) {
	status, err := (&CIService{}).getRequiredOnlyStatusWithChecks([]CheckDetail{
		{Name: "CI", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "lint", Status: "COMPLETED", Conclusion: "SUCCESS"},
		{Name: "skipped-job", Status: "COMPLETED", Conclusion: "SKIPPED"},
	}, []string{"CI"}, 1)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(status.AdvisoryFailedNames) != 0 {
		t.Errorf("AdvisoryFailedNames = %v, want empty on an all-green PR", status.AdvisoryFailedNames)
	}
}

// statusFailureHandler serves a FAILURE rollup whose only failing context is a
// commit status (#4150). statusCode overrides the /status response when non-zero.
func statusFailureHandler(state string, statusCode int) http.HandlerFunc {
	base := failureRolloutHandler()
	return func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			base(w, r)
		case strings.Contains(r.URL.Path, "/check-runs"):
			w.Header().Set("Content-Type", "application/json")
			runs := []interface{}{}
			if statusCode != 0 {
				runs = append(runs, map[string]interface{}{"name": "build", "status": "completed", "conclusion": "failure"})
			}
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"total_count": len(runs), "check_runs": runs})
		case strings.HasSuffix(r.URL.Path, "/status"):
			if statusCode != 0 {
				w.WriteHeader(statusCode)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"sha":      "abc",
				"statuses": []map[string]interface{}{{"context": "cla", "state": state}},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}
}

// TestGetCheckStatus_FailureIncludesFailingCommitStatus verifies #4150: a
// failing commit status appears in checks[] and the failed count.
func TestGetCheckStatus_FailureIncludesFailingCommitStatus(t *testing.T) {
	for _, tc := range []struct{ state, conclusion string }{
		{"failure", "FAILURE"},
		{"error", "ERROR"},
	} {
		t.Run(tc.state, func(t *testing.T) {
			srv := httptest.NewServer(statusFailureHandler(tc.state, 0))
			defer srv.Close()
			status, err := newCIServiceForCombinedTest(srv).GetCheckStatus(context.Background(), "owner", "repo", 293)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if status.Failed != 1 || status.Total != 1 || status.Completed != 1 {
				t.Fatalf("want failed=1 total=1 completed=1, got failed=%d total=%d completed=%d",
					status.Failed, status.Total, status.Completed)
			}
			found := false
			for _, c := range status.Checks {
				if c.Name == "cla" && c.Conclusion == tc.conclusion {
					found = true
				}
			}
			if !found {
				t.Fatalf("want cla with conclusion %s in checks, got %+v", tc.conclusion, status.Checks)
			}
		})
	}
}

// TestGetCheckStatus_FailureStatusesFetchErrorStaysTerminal verifies the
// best-effort contract holds when the statuses fetch fails (#4150).
func TestGetCheckStatus_FailureStatusesFetchErrorStaysTerminal(t *testing.T) {
	srv := httptest.NewServer(statusFailureHandler("failure", http.StatusInternalServerError))
	defer srv.Close()
	status, err := newCIServiceForCombinedTest(srv).GetCheckStatus(context.Background(), "owner", "repo", 293)
	if err != nil {
		t.Fatalf("want nil error, got %v", err)
	}
	if status.State != "FAILURE" || !status.IsTerminal {
		t.Fatalf("want terminal FAILURE, got state=%s isTerminal=%v", status.State, status.IsTerminal)
	}
	// Deliberate (#4150 plan): the shared reader is all-or-nothing, so the
	// check-run evidence is dropped with the failed statuses fetch.
	if len(status.Checks) != 0 {
		t.Fatalf("want empty Checks when the statuses fetch fails, got %+v", status.Checks)
	}
}

// TestGetCheckStatus_FailureMergesBothSurfaces verifies check runs and commit
// statuses are counted together in one terminal-failure snapshot (#4150).
func TestGetCheckStatus_FailureMergesBothSurfaces(t *testing.T) {
	base := failureRolloutHandler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/status") {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"sha":      "abc",
				"statuses": []map[string]interface{}{{"context": "cla", "state": "failure"}},
			})
			return
		}
		base(w, r)
	}))
	defer srv.Close()
	status, err := newCIServiceForCombinedTest(srv).GetCheckStatus(context.Background(), "owner", "repo", 293)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if status.Total != 4 || status.Failed != 2 {
		t.Fatalf("want total=4 failed=2, got total=%d failed=%d", status.Total, status.Failed)
	}
	names := map[string]bool{}
	for _, c := range status.Checks {
		names[c.Name] = true
	}
	if !names["build-and-test"] || !names["cla"] {
		t.Fatalf("want build-and-test and cla in checks, got %+v", status.Checks)
	}
}
