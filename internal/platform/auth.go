package platform

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	api "github.com/nightgauge/nightgauge/api/generated/go/platform"
	"github.com/nightgauge/nightgauge/internal/githuboauth"
)

// GitHubOAuthClientID is the public client ID of Nightgauge's GitHub OAuth
// app, used for GitHub's device flow. It is not a secret: the device flow uses
// no client secret. It is empty unless a build sets it with
//
//	-ldflags "-X github.com/nightgauge/nightgauge/internal/platform.GitHubOAuthClientID=<id>"
//
// and GitHubClientIDEnv overrides it at run time.
var GitHubOAuthClientID = ""

// GitHubClientIDEnv names the variable that overrides GitHubOAuthClientID.
const GitHubClientIDEnv = "NIGHTGAUGE_GITHUB_CLIENT_ID"

// DefaultGitHubBaseURL is where GitHub's OAuth device flow endpoints live.
const DefaultGitHubBaseURL = "https://github.com"

// GitHubOAuthURLEnv names the variable that points the device flow at another
// GitHub host (GitHub Enterprise Server, or a test server).
const GitHubOAuthURLEnv = "NIGHTGAUGE_GITHUB_OAUTH_URL"

const (
	// githubDeviceScope is the OAuth scope the device flow asks GitHub for:
	// enough for the platform to resolve the user's identity and email.
	githubDeviceScope = "read:user user:email"
	// githubDeviceGrantType is RFC 8628's device-code grant.
	githubDeviceGrantType = "urn:ietf:params:oauth:grant-type:device_code"
	githubDeviceCodePath  = "/login/device/code"
	githubTokenPath       = "/login/oauth/access_token"
	githubHTTPTimeout     = 30 * time.Second
	// maxAuthResponseBytes caps every auth response body this file reads.
	maxAuthResponseBytes = 1 << 20
)

// ErrSignInRefused reports that the platform did not accept the GitHub
// credential: it answered 401 or 403, or did not answer at all. It is a
// sign-in failure, never an offline state, and callers show its text as is.
var ErrSignInRefused = errors.New("could not sign in to your Nightgauge account")

// errCredentialRefused marks a refusal the platform judged on the credential
// itself (HTTP 401/403); retrying the same GitHub token cannot succeed. Its
// text is empty so wrapping it leaves the message unchanged.
var errCredentialRefused = errors.New("")

// ErrGitHubClientIDMissing reports that no GitHub OAuth client ID is set, so
// the device flow cannot start. No request is sent.
var ErrGitHubClientIDMissing = fmt.Errorf(
	"GitHub sign-in is not configured: no GitHub OAuth client ID (set %s)", GitHubClientIDEnv)

// AuthService handles authentication flows: GitHub's device flow, run directly
// against GitHub, and the exchange of the resulting GitHub token for a
// platform session at POST /v1/auth/github.
type AuthService struct {
	client        *Client
	githubBaseURL string
	clientID      string
	httpClient    *http.Client
}

// AuthOption configures an AuthService.
type AuthOption func(*AuthService)

// WithGitHubBaseURL points the device flow at another GitHub host, taking
// precedence over GitHubOAuthURLEnv. Empty keeps the env value or default.
func WithGitHubBaseURL(baseURL string) AuthOption {
	return func(s *AuthService) {
		if baseURL != "" {
			s.githubBaseURL = strings.TrimRight(baseURL, "/")
		}
	}
}

// WithGitHubClientID sets the GitHub OAuth client ID explicitly, taking
// precedence over GitHubClientIDEnv and GitHubOAuthClientID.
func WithGitHubClientID(id string) AuthOption {
	return func(s *AuthService) {
		s.clientID = strings.TrimSpace(id)
	}
}

// NewAuthService creates an authentication service.
func NewAuthService(client *Client, opts ...AuthOption) *AuthService {
	s := &AuthService{
		client:        client,
		githubBaseURL: DefaultGitHubBaseURL,
		// A client of its own: GitHub must never see the platform credential
		// the platform client's editors attach.
		httpClient: &http.Client{Timeout: githubHTTPTimeout},
	}
	if v := strings.TrimSpace(os.Getenv(GitHubOAuthURLEnv)); v != "" {
		s.githubBaseURL = strings.TrimRight(v, "/")
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

// githubClientID resolves the OAuth client ID: an explicit option, then the
// environment, then the build-injected value.
func (s *AuthService) githubClientID() string {
	if s.clientID != "" {
		return s.clientID
	}
	if v := strings.TrimSpace(os.Getenv(GitHubClientIDEnv)); v != "" {
		return v
	}
	return strings.TrimSpace(GitHubOAuthClientID)
}

// ExchangeGitHubToken exchanges a GitHub OAuth token for a platform JWT. The
// token travels both in the body and as the request's bearer credential, which
// overrides whatever credential the client holds for this one call.
//
// A refused exchange (no response, 401 or 403) returns an error wrapping
// ErrSignInRefused.
func (s *AuthService) ExchangeGitHubToken(ctx context.Context, githubToken string) (*api.AuthTokenResponse, error) {
	// The raw call, not the parsing wrapper: a refusal whose body does not
	// match the error schema must still read as a refusal, not as a transport
	// failure, so the status is judged before any body is parsed.
	httpResp, err := s.client.api.AuthGithub(ctx, api.AuthGithubJSONRequestBody{
		GithubAccessToken: githubToken,
	}, bearerEditor(githubToken))
	if err != nil {
		return nil, fmt.Errorf("%w: no response from the platform: %w", ErrSignInRefused, err)
	}
	defer httpResp.Body.Close()
	switch code := httpResp.StatusCode; code {
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, fmt.Errorf("%w: the platform refused the GitHub credential (HTTP %d)%w", ErrSignInRefused, code, errCredentialRefused)
	case http.StatusOK:
	default:
		return nil, fmt.Errorf("exchange github token: unexpected response %d", code)
	}
	var out api.AuthTokenResponse
	if err := json.NewDecoder(io.LimitReader(httpResp.Body, maxAuthResponseBytes)).Decode(&out); err != nil {
		return nil, fmt.Errorf("exchange github token: decode response: %w", err)
	}
	if out.AccessToken == "" {
		return nil, fmt.Errorf("exchange github token: the platform returned no access token")
	}
	return &out, nil
}

// StartDeviceFlow begins GitHub's device authorization flow (RFC 8628),
// directly against GitHub with the public client ID and no secret.
func (s *AuthService) StartDeviceFlow(ctx context.Context) (*api.AuthDeviceCodeResult, error) {
	clientID := s.githubClientID()
	if clientID == "" {
		return nil, ErrGitHubClientIDMissing
	}
	form := url.Values{"client_id": {clientID}, "scope": {githubDeviceScope}}
	out, err := githuboauth.Post(ctx, s.httpClient, s.githubBaseURL, githubDeviceCodePath, form)
	if err != nil {
		return nil, fmt.Errorf("start device flow: %w", err)
	}
	if out.Error != "" {
		return nil, fmt.Errorf("start device flow: GitHub answered %s", githuboauth.ErrorText(out.Error, out.ErrorDescription))
	}
	if out.DeviceCode == "" || out.UserCode == "" {
		return nil, fmt.Errorf("start device flow: GitHub returned no device code")
	}
	result := out.AuthDeviceCodeResult
	return &result, nil
}

// PollDeviceToken polls GitHub for device flow completion and, once GitHub
// issues a token, exchanges it for a platform session.
// Returns (tokenResp, nil, nil) on success, (nil, pendingResp, nil) if still pending,
// (nil, nil, err) on error.
func (s *AuthService) PollDeviceToken(ctx context.Context, deviceCode string) (*api.AuthTokenResponse, *api.AuthPendingResponse, error) {
	clientID := s.githubClientID()
	if clientID == "" {
		return nil, nil, ErrGitHubClientIDMissing
	}
	form := url.Values{
		"client_id":   {clientID},
		"device_code": {deviceCode},
		"grant_type":  {githubDeviceGrantType},
	}
	// GitHub redeems a device code once. A token from an earlier poll whose
	// exchange failed for a retryable reason is exchanged again instead of
	// asking GitHub, which would answer that the code was already used.
	githubToken, ok := redeemed.take(deviceCode)
	if !ok {
		var pending string
		var err error
		githubToken, pending, err = s.redeemDeviceCode(ctx, form)
		if err != nil {
			return nil, nil, err
		}
		if pending != "" {
			return nil, &api.AuthPendingResponse{Status: api.AuthPendingResponseStatus(pending)}, nil
		}
	}

	tokenResp, err := s.ExchangeGitHubToken(ctx, githubToken)
	if err != nil {
		if !errors.Is(err, errCredentialRefused) {
			redeemed.put(deviceCode, githubToken)
		}
		return nil, nil, err
	}
	if tokenResp.Status == "" {
		tokenResp.Status = api.Authorized
	}
	return tokenResp, nil, nil
}

// redeemDeviceCode asks GitHub for the device code's token. While the user
// has not yet authorized, it returns GitHub's pending status instead.
func (s *AuthService) redeemDeviceCode(ctx context.Context, form url.Values) (token, pending string, err error) {
	out, err := githuboauth.Post(ctx, s.httpClient, s.githubBaseURL, githubTokenPath, form)
	if err != nil {
		return "", "", fmt.Errorf("poll device token: %w", err)
	}
	switch out.Error {
	case "":
	case string(api.AuthorizationPending), string(api.SlowDown):
		return "", out.Error, nil
	default:
		return "", "", fmt.Errorf("poll device token: GitHub answered %s", githuboauth.ErrorText(out.Error, out.ErrorDescription))
	}
	if out.AccessToken == "" {
		return "", "", fmt.Errorf("poll device token: GitHub returned no access token")
	}
	return out.AccessToken, "", nil
}

// redeemedTokenTTL bounds how long a redeemed GitHub token waits for a
// successful exchange; GitHub device codes live 15 minutes.
const redeemedTokenTTL = 15 * time.Minute

type redeemedEntry struct {
	token   string
	expires time.Time
}

// redeemedTokens holds GitHub tokens whose platform exchange failed for a
// retryable reason, keyed by device code. It is process-wide because the IPC
// server builds an AuthService per request.
type redeemedTokens struct {
	mu sync.Mutex
	m  map[string]redeemedEntry
}

var redeemed = &redeemedTokens{m: map[string]redeemedEntry{}}

func (r *redeemedTokens) put(deviceCode, token string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for k, e := range r.m {
		if now.After(e.expires) {
			delete(r.m, k)
		}
	}
	r.m[deviceCode] = redeemedEntry{token: token, expires: now.Add(redeemedTokenTTL)}
}

// take removes and returns the token held for deviceCode, if unexpired.
func (r *redeemedTokens) take(deviceCode string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	e, ok := r.m[deviceCode]
	delete(r.m, deviceCode)
	if !ok || time.Now().After(e.expires) {
		return "", false
	}
	return e.token, true
}

// RefreshToken rotates a refresh token for a new JWT pair.
func (s *AuthService) RefreshToken(ctx context.Context, refreshToken string) (*api.AuthTokenResponse, error) {
	resp, err := s.client.api.AuthRefreshWithResponse(ctx, api.AuthRefreshJSONRequestBody{
		RefreshToken: refreshToken,
	})
	if err != nil {
		return nil, fmt.Errorf("refresh token: %w", err)
	}
	if resp.JSON200 == nil {
		return nil, fmt.Errorf("refresh token: unexpected response %d", resp.StatusCode())
	}
	return resp.JSON200, nil
}
