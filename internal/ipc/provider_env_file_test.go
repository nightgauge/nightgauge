package ipc

import (
	"bytes"
	"context"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/state"
)

const providerEnvTestKey = "sk-ant-api03-test-secret-value-3856"

func TestWriteProviderEnvFile_PrivateJSONAndCleanup(t *testing.T) {
	path, cleanup, err := writeProviderEnvFile(map[string]string{"ANTHROPIC_API_KEY": providerEnvTestKey})
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, want 0600", fi.Mode().Perm())
	}
	data, _ := os.ReadFile(path)
	var got map[string]string
	if err := json.Unmarshal(data, &got); err != nil || got["ANTHROPIC_API_KEY"] != providerEnvTestKey {
		t.Fatalf("content = %q (%v)", data, err)
	}
	cleanup()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("cleanup left the file: %v", err)
	}
	cleanup() // idempotent
}

func TestWriteProviderEnvFile_EmptyEnvWritesNothing(t *testing.T) {
	if path, _, err := writeProviderEnvFile(nil); err == nil || path != "" {
		t.Fatalf("empty env: path=%q err=%v", path, err)
	}
}

// runKeyedStage dispatches a granted stage, captures the emitted payload and
// the log, and delivers result to it.
func runKeyedStage(t *testing.T, result StageResultParams) (payload string, logs string, envFile string, res *orchestrator.StageRunResult) {
	t.Helper()
	var buf lockedBuffer
	var logBuf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logBuf)
	t.Cleanup(func() { log.SetOutput(prev) })

	runner := NewIpcStageRunner(&Server{
		writer:         &buf,
		methods:        make(map[string]Handler),
		activeRuntimes: make(map[string]*runEntry),
	}, nil)
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3856, "item", testRunID)
	runtime.BeginStage(state.StageFeatureDev)
	params := orchestrator.StageRunParams{
		Stage: state.StageFeatureDev, IssueNumber: 3856, Repo: "nightgauge/nightgauge",
		Timeout: 30 * time.Second, RunID: testRunID, Runtime: runtime,
		ProviderEnv: map[string]string{"ANTHROPIC_API_KEY": providerEnvTestKey},
	}
	done := make(chan *orchestrator.StageRunResult, 1)
	go func() {
		r, _ := runner.RunStage(context.Background(), params)
		done <- r
	}()
	var ev struct {
		Params RunStageParams `json:"data"`
	}
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		payload = buf.String()
		for _, line := range strings.Split(payload, "\n") {
			if strings.Contains(line, "pipeline.runStage") {
				_ = json.Unmarshal([]byte(line), &ev)
			}
		}
		if ev.Params.ProviderEnvFile != "" {
			break
		}
	}
	envFile = ev.Params.ProviderEnvFile
	if envFile == "" {
		t.Fatalf("pipeline.runStage carried no providerEnvFile: %s", payload)
	}
	fi, err := os.Stat(envFile)
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("provider env file not a 0600 file during the stage: %v %v", fi, err)
	}
	if data, _ := os.ReadFile(envFile); !strings.Contains(string(data), providerEnvTestKey) {
		t.Fatal("provider env file does not hold the key")
	}
	result.Stage, result.IssueNumber = "feature-dev", 3856
	if !runner.DeliverStageResult(result) {
		t.Fatal("no pending stage")
	}
	select {
	case res = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RunStage did not return")
	}
	return payload, logBuf.String(), envFile, res
}

func TestRunStage_ProviderKeyTravelsByFileNeverInPayloadOrLog(t *testing.T) {
	for _, applied := range []bool{true, false} {
		payload, logs, envFile, res := runKeyedStage(t, StageResultParams{Success: true, ProviderEnvApplied: applied})
		if strings.Contains(payload, providerEnvTestKey) {
			t.Fatal("the key value appeared in an IPC payload")
		}
		if strings.Contains(logs, providerEnvTestKey) {
			t.Fatal("the key value appeared in the log")
		}
		if _, err := os.Stat(envFile); !os.IsNotExist(err) {
			t.Fatalf("provider env file survived RunStage: %v", err)
		}
		if res.ProviderEnvWithheld == applied {
			t.Fatalf("applied=%v: ProviderEnvWithheld=%v", applied, res.ProviderEnvWithheld)
		}
	}
}

// An IPC stage that applied the key reports its cost; the scheduler books
// that figure to the key's ledger, so the runner must forward it (#3858).
func TestRunStage_KeyedStageForwardsCostForBooking(t *testing.T) {
	_, _, _, res := runKeyedStage(t, StageResultParams{Success: true, ProviderEnvApplied: true, CostUsd: 1.25})
	if res.CostUsd != 1.25 || res.ProviderEnvWithheld {
		t.Fatalf("CostUsd=%v ProviderEnvWithheld=%v, want 1.25 and false", res.CostUsd, res.ProviderEnvWithheld)
	}
}

// With no in-scope key the dispatch carries no providerEnvFile and writes
// no temp file: the stage runs exactly as before (#3858).
func TestRunStage_NoProviderEnvSendsNoFile(t *testing.T) {
	var buf lockedBuffer
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	runner := NewIpcStageRunner(&Server{
		writer:         &buf,
		methods:        make(map[string]Handler),
		activeRuntimes: make(map[string]*runEntry),
	}, nil)
	runtime := state.NewRuntimeState("nightgauge/nightgauge", 3858, "item", testRunID)
	runtime.BeginStage(state.StageFeatureDev)
	params := orchestrator.StageRunParams{
		Stage: state.StageFeatureDev, IssueNumber: 3858, Repo: "nightgauge/nightgauge",
		Timeout: 30 * time.Second, RunID: testRunID, Runtime: runtime,
	}
	done := make(chan *orchestrator.StageRunResult, 1)
	go func() {
		r, _ := runner.RunStage(context.Background(), params)
		done <- r
	}()
	line := ""
	for deadline := time.Now().Add(2 * time.Second); line == "" && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		for _, l := range strings.Split(buf.String(), "\n") {
			if strings.Contains(l, "pipeline.runStage") {
				line = l
			}
		}
	}
	if line == "" {
		t.Fatalf("no pipeline.runStage emitted: %s", buf.String())
	}
	if strings.Contains(line, "providerEnvFile") {
		t.Fatalf("a keyless dispatch carried providerEnvFile: %s", line)
	}
	if entries, _ := os.ReadDir(tmp); len(entries) != 0 {
		t.Fatalf("a keyless dispatch wrote temp files: %v", entries)
	}
	if !runner.DeliverStageResult(StageResultParams{Stage: "feature-dev", IssueNumber: 3858, Success: true}) {
		t.Fatal("no pending stage")
	}
	select {
	case res := <-done:
		if res.ProviderEnvWithheld {
			t.Fatal("a keyless stage reported a withheld key")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RunStage did not return")
	}
}

// String returns everything written so far, under the buffer's lock.
func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// writeAgedKeyFile writes a key file named like a one-shot env file, last
// modified at mod.
func writeAgedKeyFile(t *testing.T, dir, id string, mod time.Time) string {
	t.Helper()
	path := filepath.Join(dir, strings.Replace(providerEnvFilePattern, "*", id, 1))
	if err := os.WriteFile(path, []byte(`{"ANTHROPIC_API_KEY":"`+grantTestKey+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSweepProviderEnvFiles(t *testing.T) {
	dir := t.TempDir()
	const minAge = time.Hour
	old := writeAgedKeyFile(t, dir, "old", grantTestNow.Add(-minAge-time.Second))
	fresh := writeAgedKeyFile(t, dir, "fresh", grantTestNow.Add(-minAge))

	other := filepath.Join(dir, "someone-elses.json")
	target := filepath.Join(t.TempDir(), "target.json")
	subdir := filepath.Join(dir, strings.Replace(providerEnvFilePattern, "*", "dir", 1))
	if err := os.Mkdir(subdir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{other, target} {
		if err := os.WriteFile(p, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	link := filepath.Join(dir, strings.Replace(providerEnvFilePattern, "*", "link", 1))
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	longAgo := grantTestNow.Add(-1000 * time.Hour)
	for _, p := range []string{other, target, subdir} {
		if err := os.Chtimes(p, longAgo, longAgo); err != nil {
			t.Fatal(err)
		}
	}
	// The link's own age cannot be set portably, so a second pass far in the
	// future makes it old too.
	sweepProviderEnvFiles(dir, grantTestNow, minAge)
	if _, err := os.Lstat(old); !os.IsNotExist(err) {
		t.Errorf("the old key file was kept: %v", err)
	}
	if _, err := os.Lstat(fresh); err != nil {
		t.Errorf("the newer key file was removed: %v", err)
	}
	sweepProviderEnvFiles(dir, time.Now().Add(1000*time.Hour), minAge)
	for _, p := range []string{link, target, other, subdir} {
		if _, err := os.Lstat(p); err != nil {
			t.Errorf("the sweep removed %s: %v", p, err)
		}
	}
	sweepProviderEnvFiles(filepath.Join(dir, "missing"), grantTestNow, minAge) // logs only
}
