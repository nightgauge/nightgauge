package platform

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	api "github.com/nightgauge/nightgauge/api/generated/go/platform"
)

// useClientVersion sets the process-wide client version for one test. Tests
// using it must not run in parallel.
func useClientVersion(t *testing.T, version string) {
	t.Helper()
	previous, ok := clientVersion.Load().(string)
	if !ok {
		previous = fallbackClientVersion
	}
	t.Cleanup(func() { SetClientVersion(previous) })
	SetClientVersion(version)
}

// sendBothPaths sends one request through newRequest and one through the
// generated client, each trying to replace the client headers when override is
// set, and returns the headers the server received, by path.
func sendBothPaths(t *testing.T, cfg Config, override bool) map[string]http.Header {
	t.Helper()
	got := make(chan http.Header, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cfg.BaseURL = srv.URL
	c, err := NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}

	// Lower case on purpose: header names are case-insensitive.
	spec := requestSpec{Op: api.Operation{Method: http.MethodGet, Path: "/v1/health"}}
	var editors []api.RequestEditorFn
	if override {
		spec.Headers = map[string]string{
			"x-nightgauge-client-version": "caller",
			"x-nightgauge-client-kind":    "caller",
		}
		editors = append(editors, func(_ context.Context, req *http.Request) error {
			req.Header.Set("x-nightgauge-client-version", "caller")
			req.Header.Set("x-nightgauge-client-kind", "caller")
			return nil
		})
	}

	headers := map[string]http.Header{}
	req, err := c.newRequest(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("newRequest path: %v", err)
	}
	resp.Body.Close()
	headers["newRequest"] = <-got

	if _, err := c.API().GetHealthWithResponse(context.Background(), editors...); err != nil {
		t.Fatalf("generated client path: %v", err)
	}
	headers["generated client"] = <-got
	return headers
}

func assertClientHeaders(t *testing.T, headers map[string]http.Header, wantVersion string) {
	t.Helper()
	for path, h := range headers {
		if v := h.Values("X-Nightgauge-Client-Version"); !slices.Equal(v, []string{wantVersion}) {
			t.Errorf("%s: client version = %q, want only %q", path, v, wantVersion)
		}
		if v := h.Values("X-Nightgauge-Client-Kind"); !slices.Equal(v, []string{"cli"}) {
			t.Errorf("%s: client kind = %q, want only %q", path, v, "cli")
		}
	}
}

func TestClientHeaders_WithAndWithoutCredential(t *testing.T) {
	useClientVersion(t, "1.2.3")
	for name, tc := range map[string]struct {
		cfg      Config
		wantAuth string
	}{
		"with a credential":    {Config{LicenseKey: "lic"}, "Bearer lic"},
		"without a credential": {Config{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			headers := sendBothPaths(t, tc.cfg, false)
			assertClientHeaders(t, headers, "1.2.3")
			for path, h := range headers {
				if auth := h.Get("Authorization"); auth != tc.wantAuth {
					t.Errorf("%s: Authorization = %q, want %q", path, auth, tc.wantAuth)
				}
			}
		})
	}
}

func TestClientHeaders_CallerCannotReplace(t *testing.T) {
	useClientVersion(t, "1.2.3")
	assertClientHeaders(t, sendBothPaths(t, Config{}, true), "1.2.3")
}

func TestClientHeaders_VersionValues(t *testing.T) {
	for _, tc := range []struct{ name, version, want string }{
		{"development build", "dev", "dev"},
		{"development build with revision", "dev+57f00c5e0123-dirty", "dev+57f00c5e0123-dirty"},
		{"empty", "", "dev"},
		{"line break", "1.2.3\r\nX-Injected: 1", "dev"},
		{"trailing line break", "1.2.3\n", "dev"},
		{"longest allowed", strings.Repeat("1", 64), strings.Repeat("1", 64)},
		{"too long", strings.Repeat("1", 65), "dev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			useClientVersion(t, tc.version)
			assertClientHeaders(t, sendBothPaths(t, Config{}, false), tc.want)
		})
	}
}

func TestClientHeaders_VersionNeverSet(t *testing.T) {
	useClientVersion(t, "1.2.3") // restores the previous value afterwards
	clientVersion = atomic.Value{}
	assertClientHeaders(t, sendBothPaths(t, Config{}, false), "dev")
}
