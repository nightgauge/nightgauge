// Package githuboauth is the transport for GitHub's OAuth device flow
// (RFC 8628). GitHub is not the Nightgauge platform, so these requests live
// outside internal/platform, whose requests must all come from the platform
// operation contract.
package githuboauth

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"unicode"

	api "github.com/nightgauge/nightgauge/api/generated/go/platform"
)

const (
	// maxResponseBytes caps every GitHub response body read here.
	maxResponseBytes = 1 << 20
	// maxErrorTextLen bounds GitHub's error text echoed to the caller.
	maxErrorTextLen = 200
)

// Response is the union GitHub's device flow endpoints answer with: the
// success fields, or an OAuth error (often with HTTP 200).
type Response struct {
	api.AuthDeviceCodeResult
	AccessToken      string `json:"access_token"`
	Error            string `json:"error"`
	ErrorDescription string `json:"error_description"`
}

// Post sends a form-encoded POST to GitHub's OAuth endpoints, asking for
// JSON, and decodes the answer. A non-200 answer is an error that carries
// GitHub's OAuth error text when the body has one.
func Post(ctx context.Context, client *http.Client, baseURL, path string, form url.Values) (*Response, error) {
	if err := CheckBaseURL(baseURL); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+path, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, fmt.Errorf("build GitHub request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("contact GitHub: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return nil, fmt.Errorf("read GitHub response: %w", err)
	}
	var out Response
	decodeErr := json.Unmarshal(body, &out)
	if resp.StatusCode != http.StatusOK {
		if decodeErr == nil && out.Error != "" {
			return nil, fmt.Errorf("GitHub returned HTTP %d: %s", resp.StatusCode, ErrorText(out.Error, out.ErrorDescription))
		}
		return nil, fmt.Errorf("GitHub returned HTTP %d", resp.StatusCode)
	}
	if decodeErr != nil {
		return nil, fmt.Errorf("decode GitHub response: %w", decodeErr)
	}
	return &out, nil
}

// CheckBaseURL refuses a device-flow host that would carry the device
// code and the issued GitHub token in cleartext: https is required, and http
// is allowed only for a loopback host (a local test server).
func CheckBaseURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("invalid GitHub OAuth URL %q", raw)
	}
	switch u.Scheme {
	case "https":
		return nil
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host == "localhost" || (ip != nil && ip.IsLoopback()) {
			return nil
		}
	}
	return fmt.Errorf("GitHub OAuth URL %q must use https", raw)
}

// ErrorText renders GitHub's OAuth error code and description for an
// error message, bounded and stripped of control characters: both come from
// the network and reach the user verbatim.
func ErrorText(code, description string) string {
	clean := func(s string) string {
		s = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) {
				return -1
			}
			return r
		}, s)
		if r := []rune(s); len(r) > maxErrorTextLen {
			s = string(r[:maxErrorTextLen]) + "…"
		}
		return s
	}
	code, description = clean(code), clean(description)
	if description != "" {
		return fmt.Sprintf("%s (%s)", code, description)
	}
	return code
}
