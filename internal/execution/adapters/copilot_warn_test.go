package adapters

import (
	"bytes"
	"log"
	"log/slog"
	"testing"
)

// captureLog redirects the standard logger, which slog's default handler
// also writes through, and returns what fn printed.
func captureLog(t *testing.T, fn func()) string {
	t.Helper()
	var buf bytes.Buffer
	out, flags := log.Writer(), log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(out); log.SetFlags(flags) })
	fn()
	return buf.String()
}

func TestCopilotDroppedToolsWarningMatchesSlog(t *testing.T) {
	cases := []struct {
		stage   string
		dropped []string
	}{
		{"feature-dev", nil},
		{"feature-dev", []string{}},
		{"feature-dev", []string{"Task"}},
		{"feature-dev", []string{"Task", "NotebookEdit", "mcp__x"}},
		{"", []string{"Task"}},
		{"has space", []string{"Task"}},
		{"a=b", []string{"Task"}},
		{`q"uote`, []string{`T"ask`}},
		{"back\\slash", []string{"x\\y"}},
		{"tab\there", []string{"nl\nx"}},
		{"del\x7f", []string{"bell\x07"}},
		{"héllo", []string{"日本"}},
		{"nbsp\u00a0x", []string{"zw\u200bx"}},
		{"bad\xffutf8", []string{"\u2028"}},
	}
	for _, c := range cases {
		want := captureLog(t, func() { slog.Warn(copilotDroppedToolsMsg, "stage", c.stage, "dropped", c.dropped) })
		got := captureLog(t, func() { log.Print(copilotDroppedToolsWarning(c.stage, c.dropped)) })
		if got != want {
			t.Errorf("stage=%q dropped=%q:\n got %q\nwant %q", c.stage, c.dropped, got, want)
		}
	}
}

func TestCopilotBuildCommandWarningMatchesSlog(t *testing.T) {
	opts := RunOptions{Stage: "feature dev", AllowedTools: []string{"Read", "NoSuchCopilotTool"}}
	_, dropped := copilotToolPolicy(opts.AllowedTools)
	if len(dropped) == 0 {
		t.Fatal("fixture drops nothing; BuildCommand would not warn")
	}
	want := captureLog(t, func() { slog.Warn(copilotDroppedToolsMsg, "stage", opts.Stage, "dropped", dropped) })
	got := captureLog(t, func() { NewCopilotAdapter().BuildCommand(opts) })
	if got != want {
		t.Fatalf("BuildCommand warning:\n got %q\nwant %q", got, want)
	}
}
