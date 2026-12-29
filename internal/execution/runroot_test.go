package execution

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/runstate"
)

// rootAdapter has the PrepareRunRoot hook and creates the real root directory
// for the id it is given, then fails when err is set.
type rootAdapter struct {
	stageBinAdapter
	err error
	got adapters.RunRootRequest
}

func (a *rootAdapter) PrepareRunRoot(req adapters.RunRootRequest) (*adapters.RunRoot, error) {
	a.got = req
	state, err := layout.StateHome()
	if err != nil {
		return nil, err
	}
	dir, err := adapters.OpenCodeRunRoot(state, req.ID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if a.err != nil {
		return nil, a.err
	}
	return &adapters.RunRoot{Dir: dir}, nil
}

// plainAdapter has no PrepareRunRoot hook.
type plainAdapter struct{}

func (plainAdapter) Name() string    { return "plain" }
func (plainAdapter) UsesStdin() bool { return false }
func (plainAdapter) Agentic() bool   { return true }
func (plainAdapter) BuildCommand(adapters.RunOptions) (string, []string, map[string]string) {
	return "true", nil, nil
}

func isolateRunRoots(t *testing.T) (runs string) {
	t.Helper()
	state := t.TempDir()
	t.Setenv(layout.EnvStateHome, state)
	return adapters.OpenCodeRunsDir(state)
}

func TestPrepareRunRootWithoutTheHook(t *testing.T) {
	p, err := PrepareRunRoot(context.Background(), plainAdapter{}, adapters.RunOptions{}, "")
	if p != nil || err != nil {
		t.Fatalf("PrepareRunRoot = %+v, %v; want nothing for an adapter without the hook", p, err)
	}
}

func TestPrepareRunRootNamesTheRoot(t *testing.T) {
	runs := isolateRunRoots(t)
	const id = "01890a5d-ac96-774b-bcce-b302099a8059"
	a := &rootAdapter{}
	p, err := PrepareRunRoot(context.Background(), a, adapters.RunOptions{RunID: id}, "/ws")
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != id || p.Minted || p.Root.Dir != filepath.Join(runs, id) || a.got.WorkspaceRoot != "/ws" {
		t.Errorf("a dispatch with an identity: %+v, request %+v", p, a.got)
	}

	p, err = PrepareRunRoot(context.Background(), a, adapters.RunOptions{}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Minted || p.ID == id || !runstate.IsIdentity(p.ID) || a.got.ID != p.ID {
		t.Errorf("a dispatch without an identity: %+v", p)
	}
	if a.got.Run.RunID != "" {
		t.Errorf("the minted id reached RunOptions.RunID (%q), which adapters export", a.got.Run.RunID)
	}
	if err := RemoveRunRoot(p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(p.Root.Dir); !os.IsNotExist(err) {
		t.Errorf("RemoveRunRoot left %s: %v", p.Root.Dir, err)
	}
}

// A refused preparation deletes only a root nothing else can be using.
func TestPrepareRunRootCleansUpAMintedRootOnRefusal(t *testing.T) {
	runs := isolateRunRoots(t)
	refusal := errors.New("undeclared endpoint")
	_, err := PrepareRunRoot(context.Background(), &rootAdapter{err: refusal}, adapters.RunOptions{}, "")
	if !errors.Is(err, refusal) || !strings.Contains(err.Error(), "dispatch refused for adapter") {
		t.Fatalf("err = %v", err)
	}
	if left, _ := os.ReadDir(runs); len(left) != 0 {
		t.Errorf("a refused dispatch left %d root(s)", len(left))
	}
	const id = "01890a5d-ac96-774b-bcce-b302099a8059"
	if _, err := PrepareRunRoot(context.Background(), &rootAdapter{err: refusal}, adapters.RunOptions{RunID: id}, ""); err == nil {
		t.Fatal("no refusal")
	}
	if _, err := os.Stat(filepath.Join(runs, id)); err != nil {
		t.Errorf("the refusal deleted a root the run's other stages share: %v", err)
	}
}

// secretAdapter names one variable and one literal to redact.
type secretAdapter struct{ plainAdapter }

func (secretAdapter) RedactedEnv(adapters.RunOptions) []string { return []string{"THE_TOKEN"} }
func (secretAdapter) RedactedLiterals(adapters.RunOptions) []string {
	return []string{"http://192.168.7.7:8000/v1"}
}

// A secret is removed from the log even when two writes split it, or when it is
// on a last line with no newline.
func TestRedactedLog(t *testing.T) {
	// Joined at run time: the credential scan flags the whole assignment.
	head, tail := "abcdefgh", "-1234"
	var out strings.Builder
	l := NewRedactedLog(&out, secretAdapter{}, adapters.RunOptions{}, []string{"THE_TOKEN=" + head + tail})
	for _, s := range []string{"plain\nurl http://192.168.", "7.7:8000/v1/chat\n{\"a\":\"" + head, tail + "\"}\n", "end " + head + tail} {
		if n, err := l.Write([]byte(s)); err != nil || n != len(s) {
			t.Fatalf("Write = %d, %v", n, err)
		}
	}
	if err := l.Flush(); err != nil {
		t.Fatal(err)
	}
	want := "plain\nurl [REDACTED:endpoint-url]/chat\n{\"a\":\"[REDACTED:THE_TOKEN]\"}\nend [REDACTED:THE_TOKEN]"
	if out.String() != want {
		t.Errorf("log =\n%s\nwant\n%s", out.String(), want)
	}
}
