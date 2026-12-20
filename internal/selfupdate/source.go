package selfupdate

// The network rules of the self-update (#3477): every read is https to a
// known GitHub host, and the credential goes only to the API, never to the
// host a redirect names.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// maxRedirects bounds one download's redirects.
const maxRedirects = 5

// actionsBlobHost is Actions artifact storage.
var actionsBlobHost = regexp.MustCompile(`^productionresultssa[0-9]+\.blob\.core\.windows\.net$`)

// allowedHost is the download allowlist: GitHub's API and web hosts, its
// asset CDN and Actions artifact storage.
func allowedHost(host string) bool {
	switch host {
	case "api.github.com", "github.com":
		return true
	}
	return strings.HasSuffix(host, ".githubusercontent.com") || actionsBlobHost.MatchString(host)
}

// checkDownloadURL refuses a URL outside the rules. Its error carries no query
// string: a storage URL's is a signed credential.
func checkDownloadURL(u *url.URL, allow func(host string) bool) error {
	switch {
	case u.Scheme != "https":
		return fmt.Errorf("refusing a non-https URL %q", redactURL(u))
	case u.User != nil:
		return errors.New("refusing a URL with credentials in it")
	case !allow(strings.ToLower(u.Hostname())):
		return fmt.Errorf("refusing a download from %q: not a GitHub release or artifact host", u.Host)
	}
	return nil
}

func redactURL(u *url.URL) string {
	clean := *u
	clean.User, clean.RawQuery, clean.Fragment = nil, "", ""
	return clean.String()
}

// noForwardClient is client with the credential dropped on every redirect and
// each hop checked by check.
func noForwardClient(client *http.Client, check func(*url.URL) error) *http.Client {
	out := *client
	out.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		req.Header.Del("Authorization")
		if len(via) > maxRedirects {
			return errors.New("too many redirects")
		}
		if check != nil {
			return check(req.URL)
		}
		return nil
	}
	return &out
}

// SourceAccessError reports that GitHub refused to show the channel's source.
type SourceAccessError struct {
	Source string
	Status int
}

func (e *SourceAccessError) Error() string {
	return fmt.Sprintf("GitHub refused to read %s (HTTP %d): %s", e.Source, e.Status, tokenNeeded(e.Source))
}

// tokenNeeded names the credential the rc channel needs.
func tokenNeeded(source string) string {
	return "the daemon needs a token with Actions read on " + source +
		" (the GitHub credential configured for that repository, or GH_TOKEN)"
}

// errNotFound is an API 404.
var errNotFound = errors.New("not found")

// accessRefused reports a refused credential. GitHub also answers a rate
// limit with 403, which is not one.
func accessRefused(resp *http.Response, body []byte) bool {
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return true
	case http.StatusForbidden:
		return resp.Header.Get("X-RateLimit-Remaining") != "0" && resp.Header.Get("Retry-After") == "" &&
			!strings.Contains(strings.ToLower(string(body)), "rate limit")
	}
	return false
}

func (r GitHubResolver) apiBase() string {
	if base := strings.TrimRight(r.BaseURL, "/"); base != "" {
		return base
	}
	return defaultAPIBase
}

// getJSON reads one API path into out.
func (r GitHubResolver) getJSON(ctx context.Context, path string, out any) error {
	client := r.HTTP
	if client == nil {
		client = &http.Client{Timeout: apiTimeout}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.apiBase()+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	if r.Token != nil {
		if token := r.Token(ctx); token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
	}
	resp, err := noForwardClient(client, nil).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, apiErrBodyCap))
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return fmt.Errorf("GET %s: %w", path, errNotFound)
		case accessRefused(resp, body):
			return &SourceAccessError{Source: r.Source, Status: resp.StatusCode}
		}
		return fmt.Errorf("GET %s: HTTP %d: %s", path, resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, apiBodyCap)).Decode(out); err != nil {
		return fmt.Errorf("decode %s: %w", path, err)
	}
	return nil
}
