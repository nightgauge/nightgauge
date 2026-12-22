package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"testing"

	"github.com/nightgauge/nightgauge/internal/platform"
)

func TestEffectiveVersionPrefersLinkerValue(t *testing.T) {
	original := version
	t.Cleanup(func() { version = original })

	version = "0.2.0"
	if got := effectiveVersion(); got != "0.2.0" {
		t.Fatalf("effectiveVersion() = %q, want %q", got, "0.2.0")
	}
}

func TestEffectiveVersionDevelopmentFallback(t *testing.T) {
	original := version
	t.Cleanup(func() { version = original })

	version = "dev"
	if got := effectiveVersion(); got != "dev" {
		t.Fatalf("effectiveVersion() = %q, want dev for a local test build", got)
	}
}

func TestDevVersionFromVCS(t *testing.T) {
	if got := devVersionFromVCS(nil); got != "dev" {
		t.Fatalf("no VCS info = %q, want dev", got)
	}
	got := devVersionFromVCS([]debug.BuildSetting{
		{Key: "vcs.revision", Value: "57f00c5e0123456789abcdef"},
		{Key: "vcs.modified", Value: "true"},
	})
	if got != "dev+57f00c5e0123-dirty" {
		t.Fatalf("devVersionFromVCS = %q", got)
	}
}

// TestRootCmdSetsPlatformClientVersion pins the wiring: a platform client built
// after the root command reports the version `nightgauge --version` prints.
func TestRootCmdSetsPlatformClientVersion(t *testing.T) {
	original := version
	t.Cleanup(func() {
		version = original
		platform.SetClientVersion(effectiveVersion())
	})
	version = "9.8.7-rc.1"
	rootCmd()

	got := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Get("X-Nightgauge-Client-Version")
	}))
	defer srv.Close()

	c, err := platform.NewClient(platform.Config{BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.API().GetHealthWithResponse(context.Background()); err != nil {
		t.Fatal(err)
	}
	if v := <-got; v != "9.8.7-rc.1" {
		t.Errorf("client version header = %q, want %q", v, "9.8.7-rc.1")
	}
}
