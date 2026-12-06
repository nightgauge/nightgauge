package doctor

import (
	"context"
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
)

// exitErr returns a real *exec.ExitError (exit status 1).
func exitErr(t *testing.T) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit 1").Run()
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		t.Fatalf("precondition: want *exec.ExitError, got %v", err)
	}
	return err
}

// TestAIAdapterLogin_ExitNonZeroIsNGD106 guards #3758: an installed but
// logged-out claude read as ready on a plain `nightgauge doctor`.
func TestAIAdapterLogin_ExitNonZeroIsNGD106(t *testing.T) {
	var args []string
	fp := fakeProbe{
		paths:       map[string]string{"claude": "/opt/claude"},
		authOutputs: map[string]string{"/opt/claude": "Not logged in · Please run /login\n"},
		authErrs:    map[string]error{"/opt/claude": exitErr(t)},
		authArgs:    &args,
	}
	fs, detail := aiAdapterFindings(fp.toProbe(), "claude")
	if len(fs) != 1 {
		t.Fatalf("want exactly one finding, got %d: %q", len(fs), findingsText(fs))
	}
	f := fs[0]
	if f.Code != "NGD106" || f.Severity != SeverityWarning || f.Check != "ai_adapter" {
		t.Errorf("want NGD106 warning on ai_adapter, got %s %s %s", f.Code, f.Severity, f.Check)
	}
	text := findingsText(fs)
	for _, want := range []string{"claude auth login", "Not logged in"} {
		if !strings.Contains(text, want) {
			t.Errorf("finding must name %q, got %q", want, text)
		}
	}
	if strings.Join(args, " ") != "auth status" {
		t.Errorf("want `claude auth status`, got %v", args)
	}
	if !strings.Contains(detail, "not logged in") {
		t.Errorf("detail should report the login state, got %q", detail)
	}
}

func TestAIAdapterLogin_JSONLoggedOutIsNGD106(t *testing.T) {
	fp := fakeProbe{
		paths:       map[string]string{"claude": "/opt/claude"},
		authOutputs: map[string]string{"/opt/claude": `{"loggedIn": false, "authMethod": "none"}`},
	}
	fs, _ := aiAdapterFindings(fp.toProbe(), "claude")
	if len(fs) != 1 || fs[0].Code != "NGD106" {
		t.Fatalf("want one NGD106, got %q", findingsText(fs))
	}
}

func TestAIAdapterLogin_LoggedInRaisesNothing(t *testing.T) {
	fp := fakeProbe{
		paths:       map[string]string{"claude": "/opt/claude"},
		authOutputs: map[string]string{"/opt/claude": `{"loggedIn": true}`},
	}
	if fs, _ := aiAdapterFindings(fp.toProbe(), "claude"); len(fs) != 0 {
		t.Fatalf("logged-in claude must raise nothing, got %q", findingsText(fs))
	}
}

// Unknown is not logged out: a timeout, a spawn failure, or an older CLI
// without the subcommand must never raise a false NGD106.
func TestAIAdapterLogin_UnknownRaisesNothing(t *testing.T) {
	cases := map[string]struct {
		out string
		err error
	}{
		"timeout":           {"", context.DeadlineExceeded},
		"spawn failure":     {"", errors.New("fork/exec: permission denied")},
		"unknown command":   {"error: unknown command 'auth'", exitErr(t)},
		"unknown option":    {"error: unknown option 'status'", exitErr(t)},
		"unknown argument":  {"Unknown argument: login", exitErr(t)},
		"exit 0 plain text": {"Logged in using ChatGPT", nil},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fp := fakeProbe{
				paths:       map[string]string{"claude": "/opt/claude"},
				authOutputs: map[string]string{"/opt/claude": c.out},
				authErrs:    map[string]error{"/opt/claude": c.err},
			}
			if fs, _ := aiAdapterFindings(fp.toProbe(), "claude"); len(fs) != 0 {
				t.Fatalf("unknown login state must raise nothing, got %q", findingsText(fs))
			}
		})
	}
}

func TestAIAdapterLogin_CodexDefaultUsesLoginStatus(t *testing.T) {
	var args []string
	fp := fakeProbe{
		paths: map[string]string{"claude": "/opt/claude", "codex": "/opt/codex"},
		authOutputs: map[string]string{
			"/opt/codex": "Not logged in\n",
		},
		versions: map[string]string{"/opt/codex": "codex 0.112.0\n"},
		authErrs: map[string]error{"/opt/codex": exitErr(t)},
		authArgs: &args,
		env:      map[string]string{"NIGHTGAUGE_ADAPTER": "codex"},
	}
	probe := fp.toProbe()
	fs, _ := aiAdapterFindings(probe, doctorDefaultAdapter(nil, probe.getenv))
	if len(fs) != 1 || fs[0].Code != "NGD106" || !strings.Contains(findingsText(fs), "codex login") {
		t.Fatalf("want NGD106 naming `codex login`, got %q", findingsText(fs))
	}
	if strings.Join(args, " ") != "login status" {
		t.Errorf("want `codex login status`, got %v", args)
	}
}

func TestDoctorDefaultAdapter_Order(t *testing.T) {
	none := func(string) string { return "" }
	cfg := &config.Config{UI: &config.UIConfig{Core: &config.UICoreConfig{Adapter: "codex"}}}
	if got := doctorDefaultAdapter(nil, none); got != "claude" {
		t.Errorf("fallback: got %q", got)
	}
	if got := doctorDefaultAdapter(cfg, none); got != "codex" {
		t.Errorf("ui.core.adapter: got %q", got)
	}
	env := func(k string) string {
		if k == "NIGHTGAUGE_ADAPTER" {
			return "gemini"
		}
		return ""
	}
	if got := doctorDefaultAdapter(cfg, env); got != "gemini" {
		t.Errorf("env override: got %q", got)
	}
}

// TestDefaultAdapterProbe_NoModelProbe is AC 2: the plain doctor's probe wires
// the free login check and never the paid model probe (#1274).
func TestDefaultAdapterProbe_NoModelProbe(t *testing.T) {
	p := defaultAdapterProbe()
	if p.runAuthStatus == nil {
		t.Fatal("the default probe must wire the free login check (#3758)")
	}
	if p.runModelProbe != nil {
		t.Fatal("the default probe must not wire the paid model probe (#1274)")
	}
}

// A default with no free login check (gemini) or one that is not usable gets
// no login check, and the first usable adapter is not asked in its place.
func TestAIAdapterLogin_DefaultWithoutCheckIsNotProbed(t *testing.T) {
	for _, def := range []string{"gemini", "codex", "bogus"} {
		t.Run(def, func(t *testing.T) {
			fp := fakeProbe{paths: map[string]string{"claude": "/opt/claude"}}
			probe := fp.toProbe()
			probe.runAuthStatus = func(path string, _ []string) (string, error) {
				t.Fatalf("auth status must not run, ran %s", path)
				return "", nil
			}
			if fs, detail := aiAdapterFindings(probe, def); len(fs) != 0 || detail != "claude is usable" {
				t.Fatalf("want no finding and %q, got %q / %q", "claude is usable", findingsText(fs), detail)
			}
		})
	}
}

// `--only NGD106` must run the check that raises the logged-out finding.
func TestNGD106SelectsAIAdapter(t *testing.T) {
	if !checkOwns(Check{ID: "ai_adapter", Code: "NGD015"}, "NGD106") {
		t.Fatal("ai_adapter must own NGD106")
	}
}

// wiredLoginAdapters lists every adapter with a free login check, so a future
// wiring (gemini, copilot) is covered by the tests below automatically.
func wiredLoginAdapters(t *testing.T) []string {
	t.Helper()
	var names []string
	for name, spec := range adapterSpecs {
		if len(spec.authStatusArgs) > 0 {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		t.Fatal("precondition: at least one adapter wires authStatusArgs")
	}
	return names
}

// AC 4 (#3767): an installed, logged-out wired adapter raises one NGD106 that
// names the adapter and its login command.
func TestAdapterLoginFinding_WiredAdapterLoggedOutIsNGD106(t *testing.T) {
	for _, name := range wiredLoginAdapters(t) {
		t.Run(name, func(t *testing.T) {
			spec := adapterSpecs[name]
			probe := fakeProbe{}.toProbe()
			probe.runAuthStatus = func(string, []string) (string, error) { return "Not logged in\n", exitErr(t) }
			f, ok := adapterLoginFinding(AdapterHealth{Adapter: name, OK: true, Path: "/opt/" + spec.binary}, probe)
			if !ok || f.Code != "NGD106" {
				t.Fatalf("want NGD106, got ok=%v %+v", ok, f)
			}
			text := findingsText([]Finding{f})
			if !strings.Contains(f.Title, name) || !strings.Contains(text, spec.login) {
				t.Errorf("finding must name %q and %q, got %q", name, spec.login, text)
			}
		})
	}
}

// AC 5 (#3767): the login check runs exactly authStatusArgs, once, and never
// the catalog or the paid model probe.
func TestAdapterLoginFinding_RunsOnlyAuthStatusArgs(t *testing.T) {
	for _, name := range wiredLoginAdapters(t) {
		t.Run(name, func(t *testing.T) {
			spec := adapterSpecs[name]
			probe := fakeProbe{}.toProbe()
			probe.runCatalog = func(string, []string) (string, error) { t.Fatal("catalog must not run"); return "", nil }
			probe.runModelProbe = func(string, []string) (string, error) { t.Fatal("model probe must not run"); return "", nil }
			var calls [][]string
			probe.runAuthStatus = func(_ string, args []string) (string, error) {
				calls = append(calls, args)
				return `{"loggedIn": true}`, nil
			}
			if _, ok := adapterLoginFinding(AdapterHealth{Adapter: name, OK: true, Path: "/opt/x"}, probe); ok {
				t.Fatal("a logged-in adapter must raise nothing")
			}
			if len(calls) != 1 || strings.Join(calls[0], " ") != strings.Join(spec.authStatusArgs, " ") {
				t.Fatalf("want one call with %v, got %v", spec.authStatusArgs, calls)
			}
		})
	}
}

// AC 6 (#3767): a CLI without the status subcommand raises nothing, and a
// skip-path adapter is never asked.
func TestAdapterLoginFinding_UnknownCommandAndSkipPathRaiseNothing(t *testing.T) {
	for _, name := range wiredLoginAdapters(t) {
		probe := fakeProbe{}.toProbe()
		probe.runAuthStatus = func(string, []string) (string, error) {
			return "error: unknown command 'status'", exitErr(t)
		}
		if f, ok := adapterLoginFinding(AdapterHealth{Adapter: name, OK: true, Path: "/opt/x"}, probe); ok {
			t.Errorf("%s: unknown command must raise nothing, got %+v", name, f)
		}
	}
	for name, spec := range adapterSpecs {
		if spec.authStatusSkipReason == "" {
			continue
		}
		probe := fakeProbe{}.toProbe()
		probe.runAuthStatus = func(string, []string) (string, error) {
			t.Fatalf("%s: auth status must not run on a skip-path adapter", name)
			return "", nil
		}
		if _, ok := adapterLoginFinding(AdapterHealth{Adapter: name, OK: true, Path: "/opt/x"}, probe); ok {
			t.Errorf("%s: skip-path adapter must raise nothing", name)
		}
	}
}
