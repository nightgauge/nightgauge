package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	gh "github.com/nightgauge/nightgauge/internal/github"
)

type fakeLookup struct {
	itemID string
	err    error
}

func (f fakeLookup) FindItemID(context.Context, string, string, int) (string, error) {
	return f.itemID, f.err
}

// recordingWriter records every write and clear; failField fails writes to it.
type recordingWriter struct {
	calls     []string
	failField string
}

func (r *recordingWriter) rec(s, field string) error {
	if field == r.failField {
		return errors.New("boom")
	}
	r.calls = append(r.calls, s)
	return nil
}
func (r *recordingWriter) SetSingleSelectField(_ context.Context, item, f, o string) error {
	return r.rec(item+":"+f+"="+o, f)
}
func (r *recordingWriter) SetTextField(_ context.Context, item, f, v string) error {
	return r.rec(item+":"+f+"="+v, f)
}
func (r *recordingWriter) SetNumberField(_ context.Context, item, f string, v float64) error {
	return r.rec(fmt.Sprintf("%s:%s=%v", item, f, v), f)
}
func (r *recordingWriter) ClearField(_ context.Context, item, f string) error {
	return r.rec(item+":clear "+f, f)
}

var syncFields = []config.CustomFieldConfig{
	{Name: "Component", FieldID: "PVTSSF_c", LabelPrefix: "component", Type: "single_select",
		Mappings: map[string]string{"frontend": "Frontend", "backend": "Backend"}},
}

func labelsOf(l ...string) func(context.Context) ([]string, error) {
	return func(context.Context) ([]string, error) { return l, nil }
}

func TestSyncCustomFieldsSetsAddedLabel(t *testing.T) {
	w := &recordingWriter{}
	res, applied, err := syncCustomFields(context.Background(), fakeLookup{itemID: "I"},
		labelsOf("component:frontend"), w, syncFields, "acme", "widgets", 42, io.Discard)
	if err != nil || res != syncFieldsSynced {
		t.Fatalf("res=%q err=%v", res, err)
	}
	if !reflect.DeepEqual(w.calls, []string{"I:Component=Frontend"}) || len(applied) != 1 {
		t.Fatalf("calls=%q applied=%+v", w.calls, applied)
	}
}

func TestSyncCustomFieldsClearsRemovedLabel(t *testing.T) {
	w := &recordingWriter{}
	_, applied, err := syncCustomFields(context.Background(), fakeLookup{itemID: "I"},
		labelsOf("type:bug"), w, syncFields, "acme", "widgets", 42, io.Discard)
	if err != nil || !reflect.DeepEqual(w.calls, []string{"I:clear Component"}) || len(applied) != 1 || !applied[0].Cleared {
		t.Fatalf("err=%v calls=%q applied=%+v", err, w.calls, applied)
	}
}

// Not on the board: nothing is read or written, and it is not an error.
func TestSyncCustomFieldsNotOnBoardWritesNothing(t *testing.T) {
	w := &recordingWriter{}
	read := func(context.Context) ([]string, error) {
		t.Fatal("labels read for an off-board issue")
		return nil, nil
	}
	res, _, err := syncCustomFields(context.Background(),
		fakeLookup{err: fmt.Errorf("%w: issue #42", gh.ErrIssueNotOnBoard)}, read, w, syncFields, "acme", "widgets", 42, io.Discard)
	if err != nil || res != syncFieldsNotOnBoard || len(w.calls) != 0 {
		t.Fatalf("res=%q err=%v calls=%q", res, err, w.calls)
	}
}

func TestSyncCustomFieldsLookupErrorFails(t *testing.T) {
	sentinel := errors.New("network")
	w := &recordingWriter{}
	read := func(context.Context) ([]string, error) { t.Fatal("labels read after a failed lookup"); return nil, nil }
	_, _, err := syncCustomFields(context.Background(), fakeLookup{err: sentinel},
		read, w, syncFields, "acme", "widgets", 42, io.Discard)
	if !errors.Is(err, sentinel) || len(w.calls) != 0 {
		t.Fatalf("err=%v calls=%q", err, w.calls)
	}
}

func TestSyncCustomFieldsLabelReadErrorWritesNothing(t *testing.T) {
	w := &recordingWriter{}
	read := func(context.Context) ([]string, error) { return nil, errors.New("down") }
	_, _, err := syncCustomFields(context.Background(), fakeLookup{itemID: "I"}, read, w, syncFields, "acme", "widgets", 42, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "read labels of #42") || len(w.calls) != 0 {
		t.Fatalf("err=%v calls=%q", err, w.calls)
	}
}

// The same labels give exactly the writes project add's applyCustomFields makes.
func TestSyncCustomFieldsMatchesProjectAdd(t *testing.T) {
	labels := []string{"component:backend"}
	viaAdd := &recordingWriter{}
	want, err := applyCustomFields(context.Background(), viaAdd, syncFields, "I", 42, labels, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	viaSync := &recordingWriter{}
	_, got, err := syncCustomFields(context.Background(), fakeLookup{itemID: "I"}, labelsOf(labels...),
		viaSync, syncFields, "acme", "widgets", 42, io.Discard)
	if err != nil || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(viaSync.calls, viaAdd.calls) {
		t.Fatalf("sync %+v %q, add %+v %q (err %v)", got, viaSync.calls, want, viaAdd.calls, err)
	}
}

func TestSyncCustomFieldsFailedWriteNamesFieldAndIssue(t *testing.T) {
	_, _, err := syncCustomFields(context.Background(), fakeLookup{itemID: "I"}, labelsOf("component:frontend"),
		&recordingWriter{failField: "Component"}, syncFields, "acme", "widgets", 42, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "Component") || !strings.Contains(err.Error(), "#42") {
		t.Fatalf("err = %v", err)
	}
}

func projectSyncFieldsRun(t *testing.T, cfg string, args ...string) (string, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, ".nightgauge", "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)
	stubFollowupClient(t, nil, errors.New("network must not be reached"))
	cmd := rootCmd()
	var stderr bytes.Buffer
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"project", "sync-fields", "--repo", "acme/widgets", "--project", "7"}, args...))
	var runErr error
	stdout := captureStdout(t, func() { runErr = cmd.Execute() })
	return stdout, runErr
}

func TestProjectSyncFieldsNoFieldsIsOfflineNoOp(t *testing.T) {
	stdout, err := projectSyncFieldsRun(t, "owner: acme\nrepo: widgets\nproject:\n  number: 7\n", "42", "--json")
	if err != nil || !strings.Contains(stdout, `"result": "no-fields"`) {
		t.Fatalf("err=%v stdout=%s", err, stdout)
	}
}

func TestProjectSyncFieldsRejectsBadConfigBeforeNetwork(t *testing.T) {
	cfg := "owner: acme\nrepo: widgets\nproject:\n  number: 7\n  custom_fields:\n    - name: Component\n      field_id: PVTSSF_c\n      label_prefix: component\n      type: bogus\n"
	_, err := projectSyncFieldsRun(t, cfg, "42")
	if err == nil || !strings.Contains(err.Error(), "Component") || !strings.Contains(err.Error(), "bogus") {
		t.Fatalf("err = %v, want a config error", err)
	}
}

func TestFieldsBelongToOtherBoard(t *testing.T) {
	cases := []struct {
		cfg, resolved int
		want          bool
	}{
		{7, 7, false},
		{7, 9, true},
		{0, 9, false},
	}
	for _, c := range cases {
		if got := fieldsBelongToOtherBoard(c.cfg, c.resolved); got != c.want {
			t.Errorf("fieldsBelongToOtherBoard(%d, %d) = %v, want %v", c.cfg, c.resolved, got, c.want)
		}
	}
}
