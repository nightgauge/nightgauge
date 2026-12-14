package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const (
	testGitHubClientID = "Iv1.test-client-id"
	testGitHubToken    = "gho_test_device_token"
)

// fakeAuthServer serves GitHub's device flow endpoints and the platform's
// /v1/auth/github on one httptest server (#4049). /v1/auth/github refuses any
// request whose Authorization is not "Bearer <the GitHub token in the body>";
// the platform's retired device endpoints fail the test. pollError is the
// OAuth error the GitHub token endpoint answers ("" issues the token).
func fakeAuthServer(t *testing.T, pollError string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/auth/device-code", "/v1/auth/device-token":
			t.Errorf("request to the platform's retired %s endpoint", r.URL.Path)
			w.WriteHeader(http.StatusGone)
		case "/login/device/code", "/login/oauth/access_token":
			if r.Header.Get("Authorization") != "" {
				t.Errorf("%s received an Authorization header: the platform credential leaked to GitHub", r.URL.Path)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if r.URL.Path == "/login/oauth/access_token" {
				githubToken(w, r, pollError)
				return
			}
			if r.Method != http.MethodPost || r.Header.Get("Accept") != "application/json" ||
				r.FormValue("client_id") != testGitHubClientID || r.FormValue("client_secret") != "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			jsonResponse(w, map[string]interface{}{
				"device_code":      "dev-code-123",
				"user_code":        "ABCD-1234",
				"verification_uri": "https://github.com/login/device",
				"expires_in":       900,
				"interval":         5,
			})
		case "/v1/auth/github":
			var body struct {
				Token string `json:"github_access_token"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.Token == "" || r.Header.Get("Authorization") != "Bearer "+body.Token {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				jsonResponse(w, map[string]interface{}{"error": "unauthorized", "message": "missing credential"})
				return
			}
			jsonResponse(w, map[string]interface{}{
				"access_token":  "platform-jwt-token",
				"refresh_token": "platform-refresh-token",
				"expires_in":    3600,
				"token_type":    "Bearer",
				"status":        "authorized",
			})
		default:
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

// githubToken answers the fake GitHub token endpoint.
func githubToken(w http.ResponseWriter, r *http.Request, pollError string) {
	if r.FormValue("client_id") != testGitHubClientID ||
		r.FormValue("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" ||
		r.FormValue("device_code") != "dev-code-123" {
		jsonResponse(w, map[string]interface{}{"error": "incorrect_device_code"})
		return
	}
	if pollError != "" {
		jsonResponse(w, map[string]interface{}{"error": pollError, "error_description": "desc"})
		return
	}
	jsonResponse(w, map[string]interface{}{"access_token": testGitHubToken, "token_type": "bearer"})
}

// newTestAuthService builds an AuthService whose client holds a stale session
// and a configured license key, so a request that does not attach the GitHub
// token itself presents the wrong credential.
func newTestAuthService(t *testing.T, platformURL, githubURL string) *AuthService {
	t.Helper()
	c, err := NewClient(Config{BaseURL: platformURL, APIKey: "test-key", LicenseKey: "ng_live_other"})
	if err != nil {
		t.Fatal(err)
	}
	c.SetSessionToken("stale.session.jwt")
	c.setMode(ModeOnline)
	return NewAuthService(c, WithGitHubBaseURL(githubURL), WithGitHubClientID(testGitHubClientID))
}

func assertSignInRefused(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, ErrSignInRefused) {
		t.Fatalf("err = %v, want ErrSignInRefused", err)
	}
	msg := err.Error()
	if !strings.Contains(msg, "could not sign in to your Nightgauge account") {
		t.Errorf("err = %q, want the could-not-sign-in message", msg)
	}
	if strings.Contains(strings.ToLower(msg), "offline") {
		t.Errorf("err = %q, a refused sign-in must never read as offline", msg)
	}
}

func TestAuthService_ExchangeGitHubToken_BearsTheGitHubToken(t *testing.T) {
	srv := fakeAuthServer(t, "")
	svc := newTestAuthService(t, srv.URL, srv.URL)

	resp, err := svc.ExchangeGitHubToken(context.Background(), "gh-token-123")
	if err != nil {
		t.Fatal(err)
	}
	if resp.AccessToken != "platform-jwt-token" {
		t.Errorf("access_token = %s, want platform-jwt-token", resp.AccessToken)
	}
	if resp.RefreshToken != "platform-refresh-token" {
		t.Errorf("refresh_token = %s, want platform-refresh-token", resp.RefreshToken)
	}
	if resp.ExpiresIn != 3600 {
		t.Errorf("expires_in = %d, want 3600", resp.ExpiresIn)
	}
}

func TestAuthService_ExchangeGitHubToken_Refused(t *testing.T) {
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				fmt.Fprint(w, `{"error":"refused","message":"refused"}`)
			}))
			defer srv.Close()

			_, err := newTestAuthService(t, srv.URL, srv.URL).ExchangeGitHubToken(context.Background(), "gh-token")
			assertSignInRefused(t, err)
			if !strings.Contains(err.Error(), fmt.Sprint(code)) {
				t.Errorf("err = %q, want the HTTP status named", err)
			}
		})
	}
}

func TestAuthService_ExchangeGitHubToken_NoResponse(t *testing.T) {
	// A listener that accepts and closes every connection: the exchange gets
	// no response, and no other test can take the port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			conn.Close()
		}
	}()
	url := "http://" + ln.Addr().String()

	_, err = newTestAuthService(t, url, url).ExchangeGitHubToken(context.Background(), "gh-token")
	assertSignInRefused(t, err)
}

// TestAuthService_ExchangeGitHubToken_ServerErrorIsNotARefusal pins the other
// side of AC3: a 5xx is platform trouble, not a refused credential.
func TestAuthService_ExchangeGitHubToken_ServerErrorIsNotARefusal(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	_, err := newTestAuthService(t, srv.URL, srv.URL).ExchangeGitHubToken(context.Background(), "gh-token")
	if err == nil || errors.Is(err, ErrSignInRefused) || !strings.Contains(err.Error(), "unexpected response 500") {
		t.Fatalf("err = %v, want 'unexpected response 500' that is not ErrSignInRefused", err)
	}
}

func TestAuthService_ExchangeGitHubToken_NoAccessToken(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, map[string]interface{}{"status": "authorized"})
	}))
	defer srv.Close()

	_, err := newTestAuthService(t, srv.URL, srv.URL).ExchangeGitHubToken(context.Background(), "gh-token")
	if err == nil || !strings.Contains(err.Error(), "no access token") {
		t.Fatalf("err = %v, want the no-access-token error", err)
	}
}

func TestAuthService_StartDeviceFlow_GitHubDirect(t *testing.T) {
	srv := fakeAuthServer(t, "")
	resp, err := newTestAuthService(t, srv.URL, srv.URL).StartDeviceFlow(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if resp.DeviceCode != "dev-code-123" {
		t.Errorf("device_code = %s, want dev-code-123", resp.DeviceCode)
	}
	if resp.UserCode != "ABCD-1234" {
		t.Errorf("user_code = %s, want ABCD-1234", resp.UserCode)
	}
	if resp.VerificationUri != "https://github.com/login/device" {
		t.Errorf("verification_uri = %s", resp.VerificationUri)
	}
	if resp.Interval != 5 || resp.ExpiresIn != 900 {
		t.Errorf("interval/expires_in = %d/%d, want 5/900", resp.Interval, resp.ExpiresIn)
	}
}

func TestAuthService_StartDeviceFlow_NoClientID(t *testing.T) {
	t.Setenv(GitHubClientIDEnv, "")
	prev := GitHubOAuthClientID
	GitHubOAuthClientID = ""
	t.Cleanup(func() { GitHubOAuthClientID = prev })

	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("no request may be sent without a client ID, got %s", r.URL.Path)
	}))
	defer srv.Close()
	c, err := NewClient(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	_, err = NewAuthService(c, WithGitHubBaseURL(srv.URL)).StartDeviceFlow(context.Background())
	if err == nil || !strings.Contains(err.Error(), "GitHub sign-in is not configured") {
		t.Fatalf("err = %v, want the not-configured error", err)
	}
}

func TestAuthService_GitHubClientID_Precedence(t *testing.T) {
	prev := GitHubOAuthClientID
	GitHubOAuthClientID = "built-in"
	t.Cleanup(func() { GitHubOAuthClientID = prev })

	t.Setenv(GitHubClientIDEnv, "")
	if got := NewAuthService(nil).githubClientID(); got != "built-in" {
		t.Errorf("built-in only: %q", got)
	}
	t.Setenv(GitHubClientIDEnv, "from-env")
	if got := NewAuthService(nil).githubClientID(); got != "from-env" {
		t.Errorf("env over built-in: %q", got)
	}
	if got := NewAuthService(nil, WithGitHubClientID("explicit")).githubClientID(); got != "explicit" {
		t.Errorf("option over env: %q", got)
	}
}

func TestAuthService_GitHubBaseURL_Env(t *testing.T) {
	t.Setenv(GitHubOAuthURLEnv, "https://ghe.example.com/")
	if got := NewAuthService(nil).githubBaseURL; got != "https://ghe.example.com" {
		t.Errorf("githubBaseURL = %q", got)
	}
	t.Setenv(GitHubOAuthURLEnv, "")
	if got := NewAuthService(nil).githubBaseURL; got != DefaultGitHubBaseURL {
		t.Errorf("githubBaseURL = %q, want the default", got)
	}
}

func TestAuthService_PollDeviceToken_Pending(t *testing.T) {
	for _, status := range []string{"authorization_pending", "slow_down"} {
		t.Run(status, func(t *testing.T) {
			srv := fakeAuthServer(t, status)
			tokenResp, pendingResp, err := newTestAuthService(t, srv.URL, srv.URL).
				PollDeviceToken(context.Background(), "dev-code-123")
			if err != nil {
				t.Fatal(err)
			}
			if tokenResp != nil {
				t.Error("expected nil tokenResp for pending state")
			}
			if pendingResp == nil || string(pendingResp.Status) != status {
				t.Fatalf("pendingResp = %+v, want status %s", pendingResp, status)
			}
		})
	}
}

func TestAuthService_PollDeviceToken_GitHubError(t *testing.T) {
	srv := fakeAuthServer(t, "access_denied")
	_, _, err := newTestAuthService(t, srv.URL, srv.URL).PollDeviceToken(context.Background(), "dev-code-123")
	if err == nil || !strings.Contains(err.Error(), "access_denied") {
		t.Fatalf("err = %v, want GitHub's access_denied", err)
	}
}

// TestAuthService_PollDeviceToken_ExchangesWithBearer pins #4049: once GitHub
// issues a token, it is exchanged at /v1/auth/github as the bearer — the fake
// refuses the stale session and keys the client holds.
func TestAuthService_PollDeviceToken_ExchangesWithBearer(t *testing.T) {
	srv := fakeAuthServer(t, "")
	tokenResp, pendingResp, err := newTestAuthService(t, srv.URL, srv.URL).
		PollDeviceToken(context.Background(), "dev-code-123")
	if err != nil {
		t.Fatal(err)
	}
	if pendingResp != nil {
		t.Error("expected nil pendingResp for authorized state")
	}
	if tokenResp == nil || tokenResp.AccessToken != "platform-jwt-token" {
		t.Fatalf("tokenResp = %+v, want the platform session", tokenResp)
	}
	if tokenResp.Status != "authorized" {
		t.Errorf("status = %s, want authorized", tokenResp.Status)
	}
}

func TestAuthService_PollDeviceToken_RefusedExchange(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			jsonResponse(w, map[string]interface{}{"access_token": testGitHubToken})
		case "/v1/auth/github":
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	_, _, err := newTestAuthService(t, srv.URL, srv.URL).PollDeviceToken(context.Background(), "dev-code-123")
	assertSignInRefused(t, err)
}

func TestAuthService_RefreshToken_Success(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/v1/auth/token/refresh" && r.Method == "POST":
			jsonResponse(w, map[string]interface{}{
				"access_token":  "new-jwt",
				"refresh_token": "new-refresh",
				"expires_in":    3600,
				"token_type":    "Bearer",
				"status":        "authorized",
			})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	resp, err := NewAuthService(c).RefreshToken(context.Background(), "old-refresh-token")
	if err != nil {
		t.Fatal(err)
	}
	if resp.AccessToken != "new-jwt" {
		t.Errorf("access_token = %s, want new-jwt", resp.AccessToken)
	}
	if resp.RefreshToken != "new-refresh" {
		t.Errorf("refresh_token = %s, want new-refresh", resp.RefreshToken)
	}
}

func TestAuthService_RefreshToken_Expired(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/auth/token/refresh" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(401)
			jsonResponse(w, map[string]interface{}{"error": "unauthorized", "message": "Refresh token expired"})
			return
		}
		w.WriteHeader(404)
	}))
	defer srv.Close()

	c, err := NewClient(Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	c.setMode(ModeOnline)

	if _, err := NewAuthService(c).RefreshToken(context.Background(), "expired-refresh"); err == nil {
		t.Fatal("expected error for expired refresh token")
	}
}

func TestAuthService_StartDeviceFlow_GitHubError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jsonResponse(w, map[string]interface{}{
			"error":             "device_flow_disabled",
			"error_description": "Device flow must be enabled\x07 for this app",
		})
	}))
	defer srv.Close()

	_, err := newTestAuthService(t, srv.URL, srv.URL).StartDeviceFlow(context.Background())
	if err == nil || !strings.Contains(err.Error(), "device_flow_disabled (Device flow must be enabled for this app)") {
		t.Fatalf("err = %v, want GitHub's error with its control characters stripped", err)
	}
}

func TestAuthService_PollDeviceToken_NoClientID(t *testing.T) {
	t.Setenv(GitHubClientIDEnv, "")
	prev := GitHubOAuthClientID
	GitHubOAuthClientID = ""
	t.Cleanup(func() { GitHubOAuthClientID = prev })

	_, _, err := NewAuthService(nil).PollDeviceToken(context.Background(), "dev-code-123")
	if !errors.Is(err, ErrGitHubClientIDMissing) {
		t.Fatalf("err = %v, want ErrGitHubClientIDMissing", err)
	}
}

// TestAuthService_PollDeviceToken_DefaultsStatus: an exchange response that
// omits status still reads as authorized to the caller.
func TestAuthService_PollDeviceToken_DefaultsStatus(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			jsonResponse(w, map[string]interface{}{"access_token": testGitHubToken})
		case "/v1/auth/github":
			jsonResponse(w, map[string]interface{}{"access_token": "jwt", "refresh_token": "rt", "expires_in": 60})
		}
	}))
	defer srv.Close()

	tokenResp, _, err := newTestAuthService(t, srv.URL, srv.URL).PollDeviceToken(context.Background(), "dev-code-123")
	if err != nil {
		t.Fatal(err)
	}
	if tokenResp.Status != "authorized" {
		t.Errorf("status = %q, want authorized", tokenResp.Status)
	}
}

func TestAuthService_WithGitHubBaseURL_OverridesEnv(t *testing.T) {
	t.Setenv(GitHubOAuthURLEnv, "https://ghe.example.com")
	if got := NewAuthService(nil, WithGitHubBaseURL("https://other.example.com/")).githubBaseURL; got != "https://other.example.com" {
		t.Errorf("githubBaseURL = %q, want the option, trimmed", got)
	}
	if got := NewAuthService(nil, WithGitHubBaseURL("")).githubBaseURL; got != "https://ghe.example.com" {
		t.Errorf("githubBaseURL = %q, want the env value kept", got)
	}
}

// A transient exchange failure keeps the redeemed GitHub token, so the next
// poll retries the exchange instead of asking GitHub, which redeems a device
// code only once.
func TestAuthService_PollDeviceToken_RetriesExchangeAfterTransientFailure(t *testing.T) {
	var githubPolls, exchanges int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			githubPolls++
			if githubPolls > 1 {
				jsonResponse(w, map[string]interface{}{"error": "bad_verification_code"})
				return
			}
			jsonResponse(w, map[string]interface{}{"access_token": testGitHubToken})
		case "/v1/auth/github":
			exchanges++
			if r.Header.Get("Authorization") != "Bearer "+testGitHubToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if exchanges == 1 {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			jsonResponse(w, map[string]interface{}{"access_token": "platform-jwt-token", "status": "authorized"})
		default:
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()

	svc := newTestAuthService(t, srv.URL, srv.URL)
	if _, _, err := svc.PollDeviceToken(context.Background(), "dev-code-retry"); err == nil {
		t.Fatal("first poll: want the transient exchange error")
	}
	tokenResp, _, err := newTestAuthService(t, srv.URL, srv.URL).PollDeviceToken(context.Background(), "dev-code-retry")
	if err != nil {
		t.Fatalf("second poll: %v", err)
	}
	if tokenResp == nil || tokenResp.AccessToken != "platform-jwt-token" {
		t.Fatalf("tokenResp = %+v, want the platform session", tokenResp)
	}
	if githubPolls != 1 || exchanges != 2 {
		t.Errorf("githubPolls=%d exchanges=%d, want 1 and 2", githubPolls, exchanges)
	}
}
