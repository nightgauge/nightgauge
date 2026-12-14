package hooks

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/shippedfiles"
)

func TestMacOSNotifyCommand(t *testing.T) {
	title, msg := `has "quotes"`, `back\slash 'single' $HOME`
	cmd := macOSNotifyCommand("/x/nightgauge-notifier.app", title, msg)
	want := []string{
		filepath.Join("/x/nightgauge-notifier.app", "Contents", "MacOS", "nightgauge-notifier"),
		"--title", title, "--message", msg,
	}
	if cmd.Path != want[0] || !reflect.DeepEqual(cmd.Args, want) {
		t.Fatalf("cmd = %q %q, want %q", cmd.Path, cmd.Args, want)
	}
	for _, a := range cmd.Args {
		if strings.Contains(a, "osascript") {
			t.Fatalf("argv mentions osascript: %q", cmd.Args)
		}
	}
}

func stubNotifyRunner(t *testing.T) *[]*exec.Cmd {
	t.Helper()
	var ran []*exec.Cmd
	orig := runNotifyCommand
	runNotifyCommand = func(c *exec.Cmd) error { ran = append(ran, c); return nil }
	t.Cleanup(func() { runNotifyCommand = orig })
	return &ran
}

func TestNotifyMacOSUsesNotifier(t *testing.T) {
	ran := stubNotifyRunner(t)
	dir := t.TempDir()
	app := filepath.Join(dir, shippedfiles.MacNotifier)
	if err := os.MkdirAll(filepath.Join(app, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv(shippedfiles.EnvDir, dir)
	got := notifyMacOS("T", "M")
	if !got.Sent || got.Platform != "darwin" || got.Error != "" {
		t.Fatalf("got %+v", got)
	}
	if len(*ran) != 1 {
		t.Fatalf("ran %d commands, want 1", len(*ran))
	}
	if want := filepath.Join(app, "Contents", "MacOS", "nightgauge-notifier"); (*ran)[0].Path != want {
		t.Fatalf("path = %q, want %q", (*ran)[0].Path, want)
	}
}

func fakeNotifierDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, shippedfiles.MacNotifier, "Contents", "MacOS"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The real deliverer, not stubDeliverer: the disable switch must stop the
// notifier process from starting at all (AC4).
func TestEvaluateNotifyDisabledStartsNoNotifier(t *testing.T) {
	ran := stubNotifyRunner(t)
	t.Setenv(shippedfiles.EnvDir, fakeNotifierDir(t))
	t.Setenv(NotifyDisableEnv, "1")
	if got := EvaluateNotify(EventPermissionPrompt, "x"); got.Sent {
		t.Fatalf("disabled: got %+v", got)
	}
	if len(*ran) != 0 {
		t.Fatalf("disabled: started %d notifier processes", len(*ran))
	}
}

func TestNotifyMacOSRunnerError(t *testing.T) {
	orig := runNotifyCommand
	runNotifyCommand = func(c *exec.Cmd) error {
		_, _ = c.Stderr.Write([]byte("notifications not authorized for Nightgauge\n"))
		return errors.New("exit status 3")
	}
	t.Cleanup(func() { runNotifyCommand = orig })
	t.Setenv(shippedfiles.EnvDir, fakeNotifierDir(t))
	got := notifyMacOS("T", "M")
	want := "exit status 3: notifications not authorized for Nightgauge"
	if got.Sent || got.Platform != "darwin" || got.Error != want {
		t.Fatalf("got %+v, want error %q", got, want)
	}
}

func TestNotifyMacOSMissingNotifier(t *testing.T) {
	ran := stubNotifyRunner(t)
	t.Setenv(shippedfiles.EnvDir, t.TempDir())
	got := notifyMacOS("T", "M")
	if got.Sent || !strings.HasPrefix(got.Error, "nightgauge notifier not found: ") {
		t.Fatalf("got %+v", got)
	}
	if len(*ran) != 0 {
		t.Fatalf("ran %d commands, want 0", len(*ran))
	}
}

func TestEscapePowerShell(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"simple", "simple"},
		{"it's", "it''s"},
		{"$var", "`$var"},
		{"`backtick", "``backtick"},
	}

	for _, tt := range tests {
		got := escapePowerShell(tt.input)
		if got != tt.want {
			t.Errorf("escapePowerShell(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestDefaultTitles(t *testing.T) {
	events := []NotifyEvent{
		EventPermissionPrompt,
		EventIdlePrompt,
		EventAuthSuccess,
		EventElicitationDialog,
		EventPipelineComplete,
		EventPipelineError,
	}

	for _, event := range events {
		title := defaultTitles[event]
		if title == "" {
			t.Errorf("no default title for event %q", event)
		}
	}
}

func TestEscapeLinuxNotifyCommand(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"simple", "simple"},
		{"it's", "it''s"},
		{"$var", "\\$var"},
		{"`cmd`", "\\`cmd\\`"},
		{"$(inject)", "\\$(inject)"},
		{"multi '$1' `x`", "multi ''\\$1'' \\`x\\`"},
	}

	for _, tt := range tests {
		got := escapeLinuxNotifyCommand(tt.input)
		if got != tt.want {
			t.Errorf("escapeLinuxNotifyCommand(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestNotifyResultJSON(t *testing.T) {
	result := NotifyResult{Sent: true, Platform: "darwin"}
	data, err := json.Marshal(result)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var parsed NotifyResult
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	if !parsed.Sent || parsed.Platform != "darwin" {
		t.Errorf("parsed = %+v, want Sent=true Platform=darwin", parsed)
	}
}

func stubDeliverer(t *testing.T) *int {
	t.Helper()
	calls := 0
	orig := deliverNotification
	deliverNotification = func(title, message string) NotifyResult {
		calls++
		return NotifyResult{Sent: true, Platform: "stub"}
	}
	t.Cleanup(func() { deliverNotification = orig })
	return &calls
}

func TestEvaluateNotifyDisabled(t *testing.T) {
	calls := stubDeliverer(t)
	t.Setenv(NotifyDisableEnv, "1")
	got := EvaluateNotify(EventPermissionPrompt, "x")
	if got.Sent || got.Error != "notifications disabled (NIGHTGAUGE_NOTIFY_DISABLE=1)" {
		t.Fatalf("disabled: got %+v", got)
	}
	if *calls != 0 {
		t.Fatalf("disabled: deliverer called %d times", *calls)
	}
}

func TestEvaluateNotifyEnabled(t *testing.T) {
	for _, v := range []string{"", "0", "true"} {
		calls := stubDeliverer(t)
		t.Setenv(NotifyDisableEnv, v)
		if got := EvaluateNotify(EventPermissionPrompt, "x"); !got.Sent {
			t.Fatalf("%s=%q: got %+v", NotifyDisableEnv, v, got)
		}
		if *calls != 1 {
			t.Fatalf("%s=%q: deliverer called %d times, want 1", NotifyDisableEnv, v, *calls)
		}
	}
}

func TestNotifyFromHookNotificationType(t *testing.T) {
	cases := []struct {
		payload   string
		wantEvent NotifyEvent
		wantTitle string
	}{
		{`{"message":"m","notification_type":"permission_prompt"}`, EventPermissionPrompt, "Nightgauge - Permission Required"},
		{`{"message":"m","notification_type":"idle_prompt"}`, EventIdlePrompt, "Nightgauge - Idle"},
		{`{"message":"m","notification_type":"auth_success"}`, EventAuthSuccess, "Nightgauge - Authenticated"},
		{`{"message":"m","notification_type":"elicitation_dialog"}`, EventElicitationDialog, "Nightgauge - Input Needed"},
		{`{"message":"m","notification_type":"something_new"}`, "", "Nightgauge"},
		{`{"message":"m"}`, "", "Nightgauge"},
	}
	for _, c := range cases {
		event, msg := NotifyFromHook([]byte(c.payload))
		if event != c.wantEvent || msg != "m" {
			t.Errorf("%s: got (%q,%q), want (%q,\"m\")", c.payload, event, msg, c.wantEvent)
		}
		title := NotifyTitle(event)
		if title != c.wantTitle || title == "Nightgauge - Pipeline Complete" {
			t.Errorf("%s: title %q, want %q", c.payload, title, c.wantTitle)
		}
	}
	if event, msg := NotifyFromHook([]byte("not json")); event != "" || msg != "" {
		t.Errorf("bad payload: got (%q,%q)", event, msg)
	}
}
