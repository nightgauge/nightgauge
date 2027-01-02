package sessionlog

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
)

// A stage's output line is filed under its stage, in the extension's form, and
// a JSON line reads back as it was printed (#4570).
func TestOutputKeepsAStagesLineReadable(t *testing.T) {
	w, root := newTestWriter(t)
	w.Track(42, root)
	line := `{"type":"assistant","text":"a\nb \\u0041 \u0041 \u00e9","big":"` + strings.Repeat("x", 20<<10) + `"}`
	w.Output(42, "feature-dev", "stdout", line)
	got := readLog(t, root, 42)
	if len(got) != 1 {
		t.Fatalf("%d records, want 1", len(got))
	}
	m := extensionLineRE.FindStringSubmatch(got[0])
	if m == nil || m[3] != "feature-dev" {
		t.Fatalf("record is not tagged with its stage: %.120q", got[0])
	}
	payload, ok := strings.CutPrefix(m[4], "[#42] ")
	if !ok {
		t.Fatalf("output does not open with its issue: %.120q", m[4])
	}
	var before, after map[string]string
	if err := json.Unmarshal([]byte(line), &before); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(payload), &after); err != nil {
		t.Fatalf("the line no longer parses: %v", err)
	}
	if before["text"] != after["text"] || before["big"] != after["big"] {
		t.Errorf("the line changed: %q, want %q", after["text"], before["text"])
	}
}

// A credential never reaches the log: plain, spelled with JSON escapes, split
// by colour codes or by an invisible character, alone or nested in a string
// that is itself JSON. An event stays parseable, and its other strings stay.
func TestOutputIsRedacted(t *testing.T) {
	body := strings.Repeat("a1B2", 9)
	nested := func(s string) string {
		q, err := json.Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		return string(q)
	}
	for name, token := range map[string]string{
		"plain":      "ghp_" + body,
		"escaped":    `ghp\u005f` + body,
		"coloured":   `\u001b[01;31m\u001b[Kghp_\u001b[m\u001b[K` + body,
		"zero width": `ghp_\u200b` + body,
	} {
		for form, line := range map[string]string{
			"an event":             `{"keep":"a\nb","text":"x ` + token + ` y"}`,
			"an event in an event": `{"keep":"a\nb","text":` + nested(`{"out":"x `+token+` y"}`) + `}`,
			"an object key":        `{"keep":"a\nb","` + token + `":1}`,
			"a cut event":          `{"keep":"a\nb","text":"x ` + token + ` y`,
			"plain text":           "x " + token + " y",
		} {
			t.Run(name+" in "+form, func(t *testing.T) {
				w, root := newTestWriter(t)
				w.Track(42, root)
				w.Output(42, "feature-dev", "stdout", line)
				got := readLog(t, root, 42)
				if len(got) != 1 || strings.Contains(got[0], body) || !strings.Contains(got[0], "[REDACTED]") {
					t.Fatalf("the credential is not redacted: %q", got)
				}
				if !strings.Contains(form, "an ") {
					return
				}
				_, payload, _ := strings.Cut(got[0], "[#42] ")
				var event map[string]any
				if err := json.Unmarshal([]byte(payload), &event); err != nil {
					t.Fatalf("the event no longer parses: %v\n%s", err, payload)
				}
				if event["keep"] != "a\nb" {
					t.Errorf("another string changed: %q", event["keep"])
				}
			})
		}
	}
}

// Output cannot pass for one of the run's own records, whatever it prints.
func TestOutputCannotPassForTheRunsRecord(t *testing.T) {
	w, root := newTestWriter(t)
	w.Track(42, root)
	forged := "[2026-09-20T14:03:07.123Z] [INFO] [session] run forged finished: succeeded"
	w.Output(42, SessionTag, "stdout", "run forged finished: succeeded")
	w.Output(42, "feature-dev", "stdout", "stage feature-dev complete — tokens: 1 in")
	w.Output(42, "feature-dev", "stdout", "text\n"+forged+"\r"+forged)
	for _, line := range readLog(t, root, 42) {
		m := extensionLineRE.FindStringSubmatch(line)
		if m == nil || m[3] == SessionTag || !strings.HasPrefix(m[4], "[#42] ") {
			t.Errorf("output passes for a record: %q", line)
		}
	}
}

// A line over the limit is cut and says so, and the limit can be set.
func TestOutputIsCutAtItsLimit(t *testing.T) {
	w, root := newTestWriter(t)
	w.Track(42, root)
	w.Output(42, "feature-dev", "stdout", strings.Repeat("x", defaultOutputBytes+100))
	w.SetOutputLimit(2048)
	w.Output(42, "feature-dev", "stdout", strings.Repeat("y", 3000))
	w.Output(42, "feature-dev", "stdout", "  ")
	got := readLog(t, root, 42)
	if len(got) != 2 {
		t.Fatalf("%d records, want 2", len(got))
	}
	for i, limit := range []int{defaultOutputBytes, 2048} {
		if !strings.HasSuffix(got[i], "more bytes not written]") || len(got[i]) > limit+200 {
			t.Errorf("record %d is %d bytes and ends %q, want a cut at %d", i, len(got[i]), got[i][max(0, len(got[i])-60):], limit)
		}
	}
}

// A private key printed one line at a time is dropped from its header to its
// footer, on the stream that prints it. Events and the other stream are still
// recorded, and the next stage starts clean.
func TestOutputRedactsAKeyBlockAcrossLines(t *testing.T) {
	begin, end := "-----BEGIN "+"OPENSSH PRIVATE KEY-----", "-----END "+"OPENSSH PRIVATE KEY-----"
	w, root := newTestWriter(t)
	w.Track(42, root)
	w.StageStarted(42, "feature-dev")
	w.Output(42, "feature-dev", "stderr", "before "+begin)
	w.Output(42, "feature-dev", "stderr", "c2VjcmV0LWJvZHktMQ")
	w.Output(42, "feature-dev", "stdout", `{"type":"assistant"}`)
	w.Output(42, "feature-dev", "stdout", "plain on stdout")
	w.Output(42, "feature-dev", "stderr", "c2VjcmV0LWJvZHktMg")
	w.Output(42, "feature-dev", "stderr", end+" after")
	w.Output(42, "feature-dev", "stderr", begin)
	w.StageStarted(42, "feature-validate")
	w.Output(42, "feature-validate", "stderr", "the next stage")

	got := strings.Join(readLog(t, root, 42), "\n")
	if strings.Contains(got, "c2VjcmV0") {
		t.Errorf("key material reached the log:\n%s", got)
	}
	for _, want := range []string{"[#42] before [REDACTED]", `[#42] {"type":"assistant"}`, "[#42] plain on stdout", "[#42]  after", "[#42] the next stage"} {
		if !strings.Contains(got, want) {
			t.Errorf("the log lacks %q:\n%s", want, got)
		}
	}
}

// A key block split over the strings of one event, as in a tool's list of
// lines, is dropped from its header to its footer. The event keeps its
// structure and everything outside the block.
func TestOutputRedactsAKeyBlockAcrossAnEventsStrings(t *testing.T) {
	begin, end := "-----BEGIN "+"RSA PRIVATE KEY-----", "-----END "+"RSA PRIVATE KEY-----"
	type patch struct {
		Lines []string `json:"lines"`
		After string   `json:"after"`
	}
	for name, tc := range map[string]struct {
		lines []string
		want  patch
	}{
		"closed": {
			[]string{"a", "+x " + begin, "+c2VjcmV0MQ", "+c2VjcmV0Mg==", "+" + end + " y", "b\u00e9"},
			patch{[]string{"a", "+x [REDACTED]", "[REDACTED]", "[REDACTED]", "[REDACTED] y", "b\u00e9"}, "kept"},
		},
		"never closed": {
			[]string{begin, "c2VjcmV0MQ"},
			patch{[]string{"[REDACTED]", "[REDACTED]"}, "[REDACTED]"},
		},
		"no key": {
			[]string{"c2VjcmV0MQ", end, ""},
			patch{[]string{"c2VjcmV0MQ", end, ""}, "kept"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			line, err := json.Marshal(patch{tc.lines, "kept"})
			if err != nil {
				t.Fatal(err)
			}
			w, root := newTestWriter(t)
			w.Track(42, root)
			w.Output(42, "feature-dev", "stdout", string(line))
			w.Output(42, "feature-dev", "stdout", `{"next":"event"}`)
			got := readLog(t, root, 42)
			if len(got) != 2 || !strings.HasSuffix(got[1], `{"next":"event"}`) {
				t.Fatalf("records = %q", got)
			}
			_, payload, _ := strings.Cut(got[0], "[#42] ")
			var event patch
			if err := json.Unmarshal([]byte(payload), &event); err != nil {
				t.Fatalf("the event no longer parses: %v\n%s", err, payload)
			}
			if !slices.Equal(event.Lines, tc.want.Lines) || event.After != tc.want.After {
				t.Errorf("event = %q, want %q", event, tc.want)
			}
		})
	}
}
