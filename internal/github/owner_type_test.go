package github

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDetectOwnerType(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		want    OwnerType
		wantErr string
	}{
		{"organization", 200, `{"data":{"repositoryOwner":{"__typename":"Organization"}}}`, OwnerTypeOrg, ""},
		{"user", 200, `{"data":{"repositoryOwner":{"__typename":"User"}}}`, OwnerTypeUser, ""},
		{"null owner", 200, `{"data":{"repositoryOwner":null}}`, "", "owner not found"},
		{"graphql error", 200, `{"data":null,"errors":[{"message":"Could not resolve"}]}`, "", "Could not resolve"},
		{"unexpected type", 200, `{"data":{"repositoryOwner":{"__typename":"Bot"}}}`, "", "unexpected owner type"},
		{"malformed body", 200, `oops`, "", "decode"},
		{"http 500", 500, `oops`, "", "acme"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					Query     string            `json:"query"`
					Variables map[string]string `json:"variables"`
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil ||
					req.Variables["login"] != "acme" || !strings.Contains(req.Query, "repositoryOwner") {
					t.Errorf("request = %+v (%v), want repositoryOwner with login acme", req, err)
				}
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()
			c := NewClientWithURL("ghp_test", srv.URL+"/graphql")
			got, err := DetectOwnerType(context.Background(), c, "acme")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "acme") {
					t.Fatalf("err = %v, want containing %q and the login", err, tc.wantErr)
				}
				if got != "" {
					t.Fatalf("type = %q on error, want empty", got)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, err, tc.want)
			}
		})
	}
}
