package github

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func epicPolicyServer(t *testing.T, allowMerge bool, rulesStatus int, rules string) *Client {
	return epicPolicyServerWithProtection(t, allowMerge, rulesStatus, rules, http.StatusNotFound, `{"message":"Branch not protected"}`)
}

func epicPolicyServerWithProtection(t *testing.T, allowMerge bool, rulesStatus int, rules string, protectionStatus int, protection string) *Client {
	t.Helper()
	client, cleanup := newSettingsTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r":
			fmt.Fprintf(w, `{"full_name":"o/r","allow_merge_commit":%v,"allow_squash_merge":true,"default_branch":"main"}`, allowMerge)
		case "/repos/o/r/rules/branches/main":
			w.WriteHeader(rulesStatus)
			fmt.Fprint(w, rules)
		case "/repos/o/r/branches/main/protection":
			w.WriteHeader(protectionStatus)
			fmt.Fprint(w, protection)
		default:
			http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
		}
	})
	t.Cleanup(cleanup)
	return client
}

func TestCheckEpicMerge(t *testing.T) {
	for _, tc := range []struct {
		name       string
		allowMerge bool
		status     int
		rules      string
		allowed    bool
		reason     string
	}{
		{"squash-only repo", false, 200, `[]`, false, "allow_merge_commit=false"},
		{"pull_request rule squash only", true, 200, `[{"type":"pull_request","parameters":{"allowed_merge_methods":["squash"]}}]`, false, "pull_request rule allowed_merge_methods=[squash]"},
		{"merge queue squash", true, 200, `[{"type":"merge_queue","parameters":{"merge_method":"SQUASH"}}]`, false, "merge_queue rule merge_method=SQUASH"},
		{"merge allowed", true, 200, `[{"type":"pull_request","parameters":{"allowed_merge_methods":["merge","squash"]}},{"type":"merge_queue","parameters":{"merge_method":"MERGE"}}]`, true, ""},
		{"pull_request rule without methods is skipped", true, 200, `[{"type":"pull_request","parameters":{}}]`, true, ""},
		{"rules 404 setting allows", true, 404, `{}`, true, ""},
		{"rules 403 setting allows", true, 403, `{}`, true, ""},
		{"rules 403 setting refuses", false, 403, `{}`, false, "allow_merge_commit=false"},
		{"ruleset required_linear_history", true, 200, `[{"type":"required_linear_history"}]`, false, "main required_linear_history rule"},
		{"ruleset without linear history", true, 200, `[{"type":"pull_request","parameters":{"allowed_merge_methods":["merge"]}},{"type":"deletion"}]`, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewSettingsService(epicPolicyServer(t, tc.allowMerge, tc.status, tc.rules)).CheckEpicMerge(context.Background(), "o", "r")
			if err != nil {
				t.Fatal(err)
			}
			if tc.allowed && c.Reason != "" {
				t.Errorf("allowed check carries reason %q", c.Reason)
			}
			if c.Allowed != tc.allowed || !strings.Contains(c.Reason, tc.reason) || c.Method != EpicMergeMethod || c.Base != "main" {
				t.Errorf("got %+v, want allowed=%v reason~%q", c, tc.allowed, tc.reason)
			}
		})
	}
}

func TestCheckEpicMerge_ClassicProtection(t *testing.T) {
	enabled := `{"required_linear_history":{"enabled":true}}`
	for _, tc := range []struct {
		name             string
		rulesStatus      int
		protectionStatus int
		prot             string
		allowed          bool
	}{
		{"rules 403 classic enabled", 403, 200, enabled, false},
		{"rules 200 classic enabled", 200, 200, enabled, false},
		{"classic disabled", 200, 200, `{"required_linear_history":{"enabled":false}}`, true},
		{"classic 403", 200, 403, `{}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, err := NewSettingsService(epicPolicyServerWithProtection(t, true, tc.rulesStatus, `[]`, tc.protectionStatus, tc.prot)).CheckEpicMerge(context.Background(), "o", "r")
			if err != nil {
				t.Fatal(err)
			}
			if c.Allowed != tc.allowed {
				t.Errorf("got %+v, want allowed=%v", c, tc.allowed)
			}
			if tc.allowed && c.Reason != "" {
				t.Errorf("allowed check carries reason %q", c.Reason)
			}
			if !tc.allowed && !strings.Contains(c.Reason, "branch protection required_linear_history") {
				t.Errorf("reason %q does not name classic protection", c.Reason)
			}
		})
	}
}

func TestCheckEpicMerge_ClassicErrorReturned(t *testing.T) {
	_, err := NewSettingsService(epicPolicyServerWithProtection(t, true, 200, `[]`, 422, `{}`)).CheckEpicMerge(context.Background(), "o", "r")
	if err == nil {
		t.Fatal("a 422 protection read must be an error, not a decision")
	}
}

func TestCheckEpicMerge_ClassicDecodeErrorReturned(t *testing.T) {
	_, err := NewSettingsService(epicPolicyServerWithProtection(t, true, 200, `[]`, 200, `not json`)).CheckEpicMerge(context.Background(), "o", "r")
	if err == nil {
		t.Fatal("an undecodable protection body must be an error, not a decision")
	}
}

// Squash and rebase are linear, so linear history never refuses them.
func TestEvaluateEpicMerge_LinearHistoryOnlyRefusesMerge(t *testing.T) {
	rs := RepositorySettings{AllowMergeCommit: true, DefaultBranch: "main"}
	rules := []epicMergeRule{{Type: ruleTypeRequiredLinearHistory}}
	if c := evaluateEpicMerge(rs, rules, true, "SQUASH"); !c.Allowed {
		t.Errorf("SQUASH refused: %+v", c)
	}
	if c := evaluateEpicMerge(rs, rules, false, "MERGE"); c.Allowed {
		t.Error("MERGE allowed under required_linear_history")
	}
}

func TestCheckEpicMerge_RulesErrorReturned(t *testing.T) {
	_, err := NewSettingsService(epicPolicyServer(t, true, 422, `{}`)).CheckEpicMerge(context.Background(), "o", "r")
	if err == nil {
		t.Fatal("a 422 rules read must be an error, not a decision")
	}
}

func TestMergeEpicPR_RefusedNeverMerges(t *testing.T) {
	merged := false
	client, cleanup := newSettingsTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r":
			fmt.Fprint(w, `{"allow_merge_commit":true,"default_branch":"main"}`)
		case "/repos/o/r/rules/branches/main":
			fmt.Fprint(w, `[{"type":"merge_queue","parameters":{"merge_method":"SQUASH"}}]`)
		case "/repos/o/r/branches/main/protection":
			http.Error(w, "Branch not protected", http.StatusNotFound)
		default:
			merged = true
			http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
		}
	})
	defer cleanup()
	err := NewPRService(client).MergeEpicPR(context.Background(), "o", "r", "PR_node", "epic/1-x")
	var refused *EpicMergeRefusedError
	if !errors.As(err, &refused) || !strings.Contains(err.Error(), "MERGE") || !strings.Contains(err.Error(), "merge_queue") {
		t.Fatalf("err = %v, want EpicMergeRefusedError naming MERGE and merge_queue", err)
	}
	if merged {
		t.Error("a refused epic merge still called the merge or delete API")
	}
}

// The guard fails closed: a policy read error aborts the epic merge (#3358).
func TestMergeEpicPR_ProbeErrorNeverMerges(t *testing.T) {
	merged := false
	client, cleanup := newSettingsTestServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/r":
			fmt.Fprint(w, `{"allow_merge_commit":true,"default_branch":"main"}`)
		case "/repos/o/r/rules/branches/main":
			http.Error(w, "boom", http.StatusUnprocessableEntity)
		case "/repos/o/r/branches/main/protection":
			http.Error(w, "Branch not protected", http.StatusNotFound)
		default:
			merged = true
			http.Error(w, "unexpected "+r.URL.Path, http.StatusTeapot)
		}
	})
	defer cleanup()
	err := NewPRService(client).MergeEpicPR(context.Background(), "o", "r", "PR_node", "epic/1-x")
	var refused *EpicMergeRefusedError
	if err == nil || errors.As(err, &refused) {
		t.Fatalf("err = %v, want a probe error that is not a refusal", err)
	}
	if merged {
		t.Error("an unreadable epic merge policy still reached the merge or delete API")
	}
}
