package stages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
	"github.com/nightgauge/nightgauge/internal/scan"
)

// secretStopRepo builds a repo with main and a feature branch one commit
// ahead, plus the pipeline state directory, and returns (repo, stateDir).
func secretStopRepo(t *testing.T, content string) (string, string) {
	t.Helper()
	repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	gittest.SetConfig(t, repo, "user.email", "fixture@example.invalid", "user.name", "Fixture")
	gittest.InitialCommit(t, repo)
	gittest.Run(t, repo, "checkout", "-q", "-b", "feat/42-pr-create")
	commitConf(t, repo, content, "feature")
	dir := filepath.Dir(pipelineContextPath(repo, "x"))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return repo, dir
}

func commitConf(t *testing.T, repo, content, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, "conf.txt"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "conf.txt")
	gittest.Run(t, repo, "commit", "-q", "-m", msg)
	return strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
}

// rewrittenRepo commits the secret, then rewrites it out of history: the
// returned SHA still exists as an object but is no longer an ancestor of
// HEAD, whose conf.txt holds final.
func rewrittenRepo(t *testing.T, final string) (repo, stateDir, oldSHA string) {
	t.Helper()
	repo, stateDir = secretStopRepo(t, criticalLine)
	oldSHA = strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	gittest.Run(t, repo, "reset", "-q", "--hard", "HEAD~1")
	commitConf(t, repo, final, "feature, rewritten")
	return repo, stateDir, oldSHA
}

func writeStop(t *testing.T, stateDir, scanner, head string) string {
	t.Helper()
	p := filepath.Join(stateDir, gateStopName(42))
	data, _ := json.Marshal(prCreateGateStop{Gate: gateSecurityScan, Scanner: scanner, Reason: "old", HeadSHA: head})
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func readBytes(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("record must survive: %v", err)
	}
	return b
}

// fakeGitleaks records each base it is asked to scan and returns n, err.
type fakeGitleaks struct {
	n     int
	err   error
	bases []string
}

func (f *fakeGitleaks) scan(_ context.Context, _, base string) (int, error) {
	f.bases = append(f.bases, base)
	return f.n, f.err
}

// stopRunner is newTestRunner with a fake gitleaks, so no test depends on a
// gitleaks install.
func stopRunner(snap PRCreateSnapshot, prc *fakePRClient, git gitClient, gl *fakeGitleaks) *DeterministicPRCreateRunner {
	r := newTestRunner(snap, prc, git)
	r.gitleaksScan = gl.scan
	return r
}

// A connection string with inline credentials: a critical pattern. Built at
// runtime so this source file does not itself carry the pattern.
var criticalLine = "DB=" + "postgresql" + "://admin:hunter2@db.internal/app\n"

const absentSHA = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"

func injectedStop() func(string, int) (*prCreateGateStop, error) {
	return func(string, int) (*prCreateGateStop, error) {
		return &prCreateGateStop{Gate: gateSecurityScan, Scanner: scannerDiffSecrets, HeadSHA: absentSHA}, nil
	}
}

func notAncestor(context.Context, string, string) (bool, error) { return false, nil }

func TestSecretStop_CriticalFindingBlocksAndRefreshesRecord(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, criticalLine)
	recPath := writeStop(t, stateDir, scannerDiffSecrets, old)
	head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))

	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{})
	res, err := r.Run(context.Background(), 42, "owner/repo", repo)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != CreatePathBlocked || res.Reason != ReasonSecurityScanFailed {
		t.Fatalf("got path=%q reason=%q, want blocked/%s", res.Path, res.Reason, ReasonSecurityScanFailed)
	}
	if prc.createCalls != 0 {
		t.Errorf("CreatePR called %d times on a blocked rescan", prc.createCalls)
	}
	var rec prCreateGateStop
	_ = json.Unmarshal(readBytes(t, recPath), &rec)
	if rec.Gate != gateSecurityScan || rec.HeadSHA != head || rec.Scanner != scannerDiffSecrets {
		t.Errorf("record = %+v, want gate %s scanner %s at head %s", rec, gateSecurityScan, scannerDiffSecrets, head)
	}
	if rec.Reason != "1 critical secret finding(s) in the changed files" || rec.CreatedAt == "" {
		t.Errorf("record reason/created_at not refreshed: %+v", rec)
	}
}

func TestSecretStop_CleanRescanClearsRecordAndCreates(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, "plain text\n")
	recPath := writeStop(t, stateDir, scannerDiffSecrets, old)

	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9, URL: "u"}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{})
	res, err := r.Run(context.Background(), 42, "owner/repo", repo)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != CreatePathCreated || prc.createCalls != 1 {
		t.Fatalf("got path=%q createCalls=%d, want created/1", res.Path, prc.createCalls)
	}
	if _, err := os.Stat(recPath); !os.IsNotExist(err) {
		t.Errorf("record must be removed after a clean rescan, stat err=%v", err)
	}
}

// AC 4 (Part B): a fix committed on top leaves the secret in history, so a
// clean HEAD does not clear the stop.
func TestSecretStop_RecordedCommitStillAncestorKeepsStop(t *testing.T) {
	repo, stateDir := secretStopRepo(t, criticalLine)
	secretSHA := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	commitConf(t, repo, "plain text\n", "remove the secret")
	recPath := writeStop(t, stateDir, scannerDiffSecrets, secretSHA)
	before := readBytes(t, recPath)

	gl := &fakeGitleaks{}
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, gl)
	res, err := r.Run(context.Background(), 42, "owner/repo", repo)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != CreatePathBlocked || prc.createCalls != 0 {
		t.Fatalf("got path=%q createCalls=%d, want blocked/0", res.Path, prc.createCalls)
	}
	if !strings.Contains(res.Detail, secretSHA[:12]) || !strings.Contains(res.Detail, "rewrite") {
		t.Errorf("detail must name the commit and the rewrite: %q", res.Detail)
	}
	if string(readBytes(t, recPath)) != string(before) {
		t.Error("record must be untouched while the commit is in history")
	}
	if len(gl.bases) != 0 {
		t.Errorf("gitleaks ran %d times while the stop held", len(gl.bases))
	}
}

// AC 5 / Part C: a gitleaks or unnamed-scanner stop is re-judged once the
// commit is out of history, instead of blocking every retry.
func TestSecretStop_GitleaksAndUnnamedStopsReJudgedCleanClear(t *testing.T) {
	for _, scanner := range []string{scannerGitleaks, ""} {
		repo, stateDir, old := rewrittenRepo(t, "plain text\n")
		recPath := writeStop(t, stateDir, scanner, old)
		gl := &fakeGitleaks{}
		prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
		r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, gl)
		res, err := r.Run(context.Background(), 42, "owner/repo", repo)
		if err != nil {
			t.Fatal(err)
		}
		if res.Path != CreatePathCreated || prc.createCalls != 1 {
			t.Errorf("scanner %q: got path=%q createCalls=%d, want created/1", scanner, res.Path, prc.createCalls)
		}
		if len(gl.bases) != 1 || gl.bases[0] != "main" {
			t.Errorf("scanner %q: gitleaks bases = %v, want [main]", scanner, gl.bases)
		}
		if _, err := os.Stat(recPath); !os.IsNotExist(err) {
			t.Errorf("scanner %q: record must be removed, stat err=%v", scanner, err)
		}
	}
}

func TestSecretStop_GitleaksMissingKeepsStop(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, "plain text\n")
	recPath := writeStop(t, stateDir, scannerGitleaks, old)
	before := readBytes(t, recPath)
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{err: scan.ErrGitleaksUnavailable})
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		t.Fatal("diffScan must not run when gitleaks cannot")
		return nil, nil
	}
	res, _ := r.Run(context.Background(), 42, "owner/repo", repo)
	if res.Path != CreatePathBlocked || prc.createCalls != 0 || !strings.Contains(res.Detail, "not installed") {
		t.Fatalf("got %+v createCalls=%d, want blocked naming the missing tool", res, prc.createCalls)
	}
	if string(readBytes(t, recPath)) != string(before) {
		t.Error("record must be untouched when gitleaks is missing")
	}
}

func TestSecretStop_GitleaksFailureKeepsStop(t *testing.T) {
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{err: errors.New("exit 2")})
	r.readGateStop = injectedStop()
	r.isAncestor = notAncestor
	r.writeGateStop = func(string, int, prCreateGateStop) error {
		t.Fatal("a failed gitleaks run must not rewrite the record")
		return nil
	}
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		t.Fatal("diffScan must not run when gitleaks failed")
		return nil, nil
	}
	res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if res.Path != CreatePathBlocked || prc.createCalls != 0 || !strings.Contains(res.Detail, "could not run") {
		t.Fatalf("got %+v createCalls=%d, want blocked naming the failed run", res, prc.createCalls)
	}
}

func TestSecretStop_GitleaksFindingsRefreshRecord(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, "plain text\n")
	recPath := writeStop(t, stateDir, scannerDiffSecrets, old)
	head := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{n: 2})
	res, _ := r.Run(context.Background(), 42, "owner/repo", repo)
	if res.Path != CreatePathBlocked || prc.createCalls != 0 {
		t.Fatalf("got path=%q createCalls=%d, want blocked/0", res.Path, prc.createCalls)
	}
	var rec prCreateGateStop
	_ = json.Unmarshal(readBytes(t, recPath), &rec)
	if rec.Scanner != scannerGitleaks || rec.HeadSHA != head || rec.Reason != "2 gitleaks finding(s) in main..HEAD" {
		t.Errorf("record = %+v, want scanner gitleaks at %s with the gitleaks count", rec, head)
	}
}

func TestSecretStop_EmptyHeadSHAKeepsStop(t *testing.T) {
	repo, stateDir := secretStopRepo(t, "plain text\n")
	recPath := writeStop(t, stateDir, scannerDiffSecrets, "")
	before := readBytes(t, recPath)
	gl := &fakeGitleaks{}
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, gl)
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		t.Fatal("diffScan must not run without a recorded commit")
		return nil, nil
	}
	res, _ := r.Run(context.Background(), 42, "owner/repo", repo)
	if res.Path != CreatePathBlocked || prc.createCalls != 0 || len(gl.bases) != 0 {
		t.Fatalf("got path=%q createCalls=%d gitleaks=%d, want blocked/0/0", res.Path, prc.createCalls, len(gl.bases))
	}
	if string(readBytes(t, recPath)) != string(before) {
		t.Error("record must be untouched")
	}
}

func TestSecretStop_PrunedRecordedCommitIsNotAncestor(t *testing.T) {
	repo, stateDir := secretStopRepo(t, "plain text\n")
	writeStop(t, stateDir, scannerDiffSecrets, absentSHA)
	gl := &fakeGitleaks{}
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, gl)
	res, _ := r.Run(context.Background(), 42, "owner/repo", repo)
	if res.Path != CreatePathCreated || len(gl.bases) != 1 {
		t.Fatalf("got path=%q gitleaks=%d (%s), want created after both scans", res.Path, len(gl.bases), res.Detail)
	}
}

func TestSecretStop_AncestorCheckErrorFailsClosed(t *testing.T) {
	gl := &fakeGitleaks{}
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, gl)
	r.readGateStop = injectedStop()
	r.isAncestor = func(context.Context, string, string) (bool, error) { return false, errors.New("corrupt pack") }
	res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if res.Path != CreatePathBlocked || prc.createCalls != 0 || len(gl.bases) != 0 {
		t.Fatalf("got path=%q createCalls=%d gitleaks=%d, want blocked/0/0", res.Path, prc.createCalls, len(gl.bases))
	}
}

func TestDefaultIsAncestor(t *testing.T) {
	repo, _ := secretStopRepo(t, criticalLine)
	first := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "HEAD"))
	ctx := context.Background()
	if ok, err := defaultIsAncestor(ctx, repo, first); err != nil || !ok {
		t.Errorf("HEAD itself: ok=%v err=%v, want true", ok, err)
	}
	gittest.Run(t, repo, "reset", "-q", "--hard", "HEAD~1")
	commitConf(t, repo, "x\n", "other")
	if ok, err := defaultIsAncestor(ctx, repo, first); err != nil || ok {
		t.Errorf("rewritten-out commit: ok=%v err=%v, want false", ok, err)
	}
	if ok, err := defaultIsAncestor(ctx, repo, absentSHA); err != nil || ok {
		t.Errorf("absent commit: ok=%v err=%v, want false", ok, err)
	}
	for _, bad := range []string{"main", "--all", "stale000"} {
		if _, err := defaultIsAncestor(ctx, repo, bad); err == nil {
			t.Errorf("%q: want an error for a non-commit id", bad)
		}
	}
	if _, err := defaultIsAncestor(ctx, t.TempDir(), first); err == nil {
		t.Error("outside a repo: want an error")
	}
}

func fakeGitleaksBin(t *testing.T, script string) string {
	t.Helper()
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args")
	body := "#!/bin/sh\nprintf '%s\\n' \"$@\" > " + argsFile + "\n" + script + "\n"
	if err := os.WriteFile(filepath.Join(dir, "gitleaks"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir)
	return argsFile
}

func TestDefaultGitleaksScan(t *testing.T) {
	ctx := context.Background()
	wd := t.TempDir()

	argsFile := fakeGitleaksBin(t, "echo 'RuleID: a'; echo 'RuleID: b'; echo 'leaks found: 2'; exit 1")
	n, err := defaultGitleaksScan(ctx, wd, "main")
	if err != nil || n != 2 {
		t.Errorf("findings: n=%d err=%v, want 2", n, err)
	}
	args, _ := os.ReadFile(argsFile)
	if want := "detect\n--source\n.\n--log-opts\n--no-color --text --no-textconv --no-ext-diff main..HEAD\n--no-banner\n"; string(args) != want {
		t.Errorf("args = %q, want %q", args, want)
	}

	fakeGitleaksBin(t, "echo 'leaks found: 1'; exit 1")
	if n, err := defaultGitleaksScan(ctx, wd, "main"); err != nil || n != 1 {
		t.Errorf("leaks found, no RuleID: n=%d err=%v, want 1", n, err)
	}

	fakeGitleaksBin(t, "echo 'no leaks found'; exit 0")
	if n, err := defaultGitleaksScan(ctx, wd, "main"); err != nil || n != 0 {
		t.Errorf("clean: n=%d err=%v, want 0", n, err)
	}

	fakeGitleaksBin(t, "echo 'fatal: bad revision'; exit 2")
	if _, err := defaultGitleaksScan(ctx, wd, "main"); err == nil || errors.Is(err, scan.ErrGitleaksUnavailable) {
		t.Errorf("failed run: err=%v, want a run error", err)
	}

	t.Setenv("PATH", t.TempDir())
	if _, err := defaultGitleaksScan(ctx, wd, "main"); !errors.Is(err, scan.ErrGitleaksUnavailable) {
		t.Errorf("missing: err=%v, want scan.ErrGitleaksUnavailable", err)
	}
}

func TestSecretStop_ScanUsesBaseAndRunsOnce(t *testing.T) {
	var calls []scan.DiffSecretsOptions
	snap := richSnap()
	snap.BaseBranch = "release/1.x"
	gl := &fakeGitleaks{}
	r := stopRunner(snap, &fakePRClient{createdPR: &CreatedPR{Number: 1}}, &fakeGit{branch: "feat/42-pr-create"}, gl)
	r.readGateStop = injectedStop()
	r.isAncestor = notAncestor
	r.removeGateStop = func(string, int) error { return nil }
	r.diffScan = func(_ context.Context, o scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		calls = append(calls, o)
		return &scan.DiffSecretsResult{HeadSHA: "h"}, nil
	}
	res, err := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || calls[0].Base != "release/1.x" || calls[0].Workdir != "/wd" {
		t.Fatalf("diffScan calls = %+v, want one with base release/1.x", calls)
	}
	if len(gl.bases) != 1 || gl.bases[0] != "release/1.x" {
		t.Fatalf("gitleaks bases = %v, want [release/1.x]", gl.bases)
	}
	if res.Path != CreatePathCreated {
		t.Errorf("a cleared security_scan stop must create, not punt: %+v", res)
	}
}

func TestSecretStop_NoRecordOrOtherGateIsNoop(t *testing.T) {
	for _, rec := range []*prCreateGateStop{nil, {Gate: "scope_drift"}} {
		gl := &fakeGitleaks{}
		r := stopRunner(richSnap(), &fakePRClient{createdPR: &CreatedPR{Number: 1}}, &fakeGit{branch: "feat/42-pr-create"}, gl)
		r.readGateStop = func(string, int) (*prCreateGateStop, error) { return rec, nil }
		r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
			t.Fatal("diffScan must not run without a security_scan record")
			return nil, nil
		}
		res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
		if res.Path != CreatePathCreated || len(gl.bases) != 0 {
			t.Errorf("record %+v: path = %q gitleaks=%d, want created/0", rec, res.Path, len(gl.bases))
		}
	}
}

func TestSecretStop_ScanErrorFailsClosed(t *testing.T) {
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{})
	r.readGateStop = injectedStop()
	r.isAncestor = notAncestor
	r.writeGateStop = func(string, int, prCreateGateStop) error {
		t.Fatal("a failed scan must not rewrite the record")
		return nil
	}
	r.removeGateStop = func(string, int) error {
		t.Fatal("a failed scan must not clear the record")
		return nil
	}
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		return nil, errors.New("base ref does not resolve")
	}
	res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if res.Path != CreatePathBlocked || prc.createCalls != 0 {
		t.Fatalf("got path=%q createCalls=%d, want blocked/0", res.Path, prc.createCalls)
	}
}

func TestSecretStop_UnreadableRecordFailsClosed(t *testing.T) {
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{})
	r.readGateStop = func(string, int) (*prCreateGateStop, error) {
		return nil, errors.New("parse gate-stop record: bad json")
	}
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		t.Fatal("diffScan must not run when the record is unreadable")
		return nil, nil
	}
	res, err := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if err != nil || res.Path != CreatePathBlocked || res.Reason != ReasonSecurityScanFailed || prc.createCalls != 0 {
		t.Fatalf("got %+v err=%v createCalls=%d, want blocked/security-scan-failed/0", res, err, prc.createCalls)
	}
}

func TestSecretStop_CorruptRecordOnDiskFailsClosed(t *testing.T) {
	repo, stateDir := secretStopRepo(t, "plain text\n")
	if err := os.WriteFile(filepath.Join(stateDir, gateStopName(42)), []byte("{not json"), 0o644); err != nil {
		t.Fatal(err)
	}
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{})
	res, _ := r.Run(context.Background(), 42, "owner/repo", repo)
	if res.Path != CreatePathBlocked || prc.createCalls != 0 {
		t.Fatalf("got path=%q createCalls=%d, want blocked/0", res.Path, prc.createCalls)
	}
}

func TestSecretStop_RemoveFailureBlocks(t *testing.T) {
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{})
	r.readGateStop = injectedStop()
	r.isAncestor = notAncestor
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		return &scan.DiffSecretsResult{}, nil
	}
	r.removeGateStop = func(string, int) error { return errors.New("eperm") }
	res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if res.Path != CreatePathBlocked || prc.createCalls != 0 {
		t.Fatalf("got path=%q createCalls=%d, want blocked/0", res.Path, prc.createCalls)
	}
}

func TestSecretStop_HeadNotFeatureBranchBlocks(t *testing.T) {
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "other"}, &fakeGitleaks{})
	r.readGateStop = injectedStop()
	r.isAncestor = func(context.Context, string, string) (bool, error) {
		t.Fatal("history must not be judged on a HEAD that is not the feature branch")
		return false, nil
	}
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		t.Fatal("diffScan must not judge a HEAD that is not the feature branch")
		return nil, nil
	}
	res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if res.Path != CreatePathBlocked || prc.createCalls != 0 {
		t.Fatalf("got path=%q createCalls=%d, want blocked/0", res.Path, prc.createCalls)
	}
}

// Both scanners fire: the reason carries both counts and gitleaks is named.
func TestSecretStop_BothScannersFindingsJoinReason(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, criticalLine)
	recPath := writeStop(t, stateDir, scannerDiffSecrets, old)
	r := stopRunner(richSnap(), &fakePRClient{createdPR: &CreatedPR{Number: 9}}, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{n: 3})
	res, _ := r.Run(context.Background(), 42, "owner/repo", repo)
	want := "3 gitleaks finding(s) in main..HEAD; 1 critical secret finding(s) in the changed files"
	if res.Path != CreatePathBlocked || res.Detail != want {
		t.Fatalf("got path=%q detail=%q, want blocked/%q", res.Path, res.Detail, want)
	}
	var rec prCreateGateStop
	_ = json.Unmarshal(readBytes(t, recPath), &rec)
	if rec.Scanner != scannerGitleaks || rec.Reason != want {
		t.Errorf("record = %+v, want scanner gitleaks with the joined reason", rec)
	}
}

func TestSecretStop_WriteFailureStaysBlocked(t *testing.T) {
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{n: 1})
	r.readGateStop = injectedStop()
	r.isAncestor = notAncestor
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		return &scan.DiffSecretsResult{}, nil
	}
	r.writeGateStop = func(string, int, prCreateGateStop) error { return errors.New("enospc") }
	res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if res.Path != CreatePathBlocked || prc.createCalls != 0 || !strings.Contains(res.Detail, "record not refreshed") {
		t.Fatalf("got %+v createCalls=%d, want blocked noting the unrefreshed record", res, prc.createCalls)
	}
}

// A cleared stop overrides a validate context that recorded the failed scan,
// so the create is not punted as security-scan-failed.
func TestSecretStop_ClearedStopOverridesFailedSnapshotScan(t *testing.T) {
	snap := richSnap()
	snap.SecurityScan = "failed"
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
	r := stopRunner(snap, prc, &fakeGit{branch: "feat/42-pr-create"}, &fakeGitleaks{})
	r.readGateStop = injectedStop()
	r.isAncestor = notAncestor
	r.removeGateStop = func(string, int) error { return nil }
	r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
		return &scan.DiffSecretsResult{}, nil
	}
	res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
	if res.Path != CreatePathCreated || prc.createCalls != 1 {
		t.Fatalf("got %+v createCalls=%d, want created/1", res, prc.createCalls)
	}
}

// Guards that fail closed before any history query or scan runs.
func TestSecretStop_PreScanGuardsFailClosed(t *testing.T) {
	cases := map[string]func(*PRCreateSnapshot, *fakeGit){
		"option-like base":     func(s *PRCreateSnapshot, _ *fakeGit) { s.BaseBranch = "--output=x" },
		"current branch error": func(_ *PRCreateSnapshot, g *fakeGit) { g.branchErr = errors.New("detached") },
	}
	for name, mutate := range cases {
		snap := richSnap()
		g := &fakeGit{branch: "feat/42-pr-create"}
		mutate(&snap, g)
		gl := &fakeGitleaks{}
		prc := &fakePRClient{createdPR: &CreatedPR{Number: 1}}
		r := stopRunner(snap, prc, g, gl)
		r.readGateStop = injectedStop()
		ancestryRan, diffRan := false, false
		r.isAncestor = func(context.Context, string, string) (bool, error) { ancestryRan = true; return false, nil }
		r.diffScan = func(context.Context, scan.DiffSecretsOptions) (*scan.DiffSecretsResult, error) {
			diffRan = true
			return &scan.DiffSecretsResult{}, nil
		}
		res, _ := r.Run(context.Background(), 42, "owner/repo", "/wd")
		if res.Path != CreatePathBlocked || prc.createCalls != 0 || ancestryRan || diffRan || len(gl.bases) != 0 {
			t.Errorf("%s: got path=%q createCalls=%d ancestry=%v diff=%v gitleaks=%d, want blocked with nothing run",
				name, res.Path, prc.createCalls, ancestryRan, diffRan, len(gl.bases))
		}
	}
}

// A stop cleared on local HEAD must not fall back to origin's branch when the
// push is rejected: origin may still hold the flagged commit.
func TestSecretStop_ClearedStopRejectedPushDoesNotUseRemote(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, "plain text\n")
	writeStop(t, stateDir, scannerDiffSecrets, old)

	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9, URL: "u"}}
	git := &fakeGit{branch: "feat/42-pr-create", pushErr: errors.New("non-fast-forward"), remoteExists: true}
	r := stopRunner(richSnap(), prc, git, &fakeGitleaks{})
	res, err := r.Run(context.Background(), 42, "owner/repo", repo)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != CreatePathBlocked || res.Reason != ReasonSecurityScanFailed {
		t.Fatalf("got path=%q reason=%q, want blocked/%s", res.Path, res.Reason, ReasonSecurityScanFailed)
	}
	if prc.createCalls != 0 {
		t.Errorf("CreatePR called %d times from origin's branch after a cleared stop", prc.createCalls)
	}
}

// A branch that edits the scanner's config or ignore file cannot clear its
// own stop with a clean rescan.
func TestSecretStop_ScannerConfigChangeKeepsStop(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, "plain text\n")
	recPath := writeStop(t, stateDir, scannerGitleaks, old)
	if err := os.WriteFile(filepath.Join(repo, ".gitleaksignore"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", ".gitleaksignore")
	gittest.Run(t, repo, "commit", "-q", "-m", "ignore")
	runConfigStop(t, repo, recPath, ".gitleaksignore")
}

// runConfigStop runs the secret-stop re-judge with the real config-change
// check and asserts it stays blocked naming file, with no rescan, no create
// and the record byte-for-byte unchanged.
func runConfigStop(t *testing.T, repo, recPath, file string) {
	t.Helper()
	before := readBytes(t, recPath)
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	gl := &fakeGitleaks{}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, gl)
	r.scannerConfigChanges = defaultScannerConfigChanges
	res, err := r.Run(context.Background(), 42, "owner/repo", repo)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != CreatePathBlocked || res.Reason != ReasonSecurityScanFailed || !strings.Contains(res.Detail, file) {
		t.Fatalf("got path=%q reason=%q detail=%q, want blocked naming %s", res.Path, res.Reason, res.Detail, file)
	}
	if prc.createCalls != 0 || len(gl.bases) != 0 {
		t.Errorf("createCalls=%d gitleaks runs=%d, want 0/0", prc.createCalls, len(gl.bases))
	}
	if after := readBytes(t, recPath); !bytes.Equal(before, after) {
		t.Errorf("record rewritten: %s -> %s", before, after)
	}
}

// An uncommitted edit to a scanner ignore file the base already carries is
// invisible to <base>...HEAD, yet gitleaks reads it: the stop must hold.
func TestSecretStop_UncommittedScannerIgnoreKeepsStop(t *testing.T) {
	repo, stateDir, old := baseIgnoreRepo(t)
	recPath := writeStop(t, stateDir, scannerGitleaks, old)
	writeRepoFile(t, repo, ".gitleaksignore", "base\n"+old+"\n")
	runConfigStop(t, repo, recPath, ".gitleaksignore")
}

// An untracked scanner config file silences gitleaks just as a committed one.
func TestSecretStop_UntrackedScannerConfigKeepsStop(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, "plain text\n")
	recPath := writeStop(t, stateDir, scannerGitleaks, old)
	if err := os.WriteFile(filepath.Join(repo, ".gitleaks.toml"), []byte("[allowlist]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runConfigStop(t, repo, recPath, ".gitleaks.toml")
}

// tokenRuleTOML is a config that reports the gitleaksTokenRepo token, and
// allowAllTOML one that hides every finding.
const (
	tokenRuleTOML = "[[rules]]\nid = 'fixture'\nregex = 'ghp_[A-Za-z0-9]{36}'\n"
	allowAllTOML  = "[[allowlists]]\npaths = ['.*']\n"
)

// A .gitleaks.json wins over .gitleaks.toml, so a branch that adds or edits one
// cannot clear its own stop (#4547). gitleaks parses it as TOML.
func TestSecretStop_GitleaksJSONKeepsStop(t *testing.T) {
	tomlOnly := map[string]string{".gitleaks.toml": tokenRuleTOML}
	both := map[string]string{".gitleaks.toml": tokenRuleTOML, ".gitleaks.json": tokenRuleTOML}
	cases := map[string]struct {
		files  map[string]string
		commit bool
	}{
		"added, committed":      {tomlOnly, true},
		"added, untracked":      {tomlOnly, false},
		"modified, committed":   {both, true},
		"modified, uncommitted": {both, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo, stateDir, old := extendRepo(t, tc.files)
			recPath := writeStop(t, stateDir, scannerGitleaks, old)
			writeRepoFile(t, repo, ".gitleaks.json", allowAllTOML)
			if tc.commit {
				gittest.Run(t, repo, "add", ".gitleaks.json")
				gittest.Run(t, repo, "commit", "-q", "-m", "allowlist")
			}
			runConfigStop(t, repo, recPath, ".gitleaks.json")
		})
	}
}

// Every file name gitleaks 8.30.1 reads, except a bare .gitleaks (see
// scannerConfigPaths), counts as scanner config. Spelled out, not taken from
// scannerConfigPaths, so a name dropped there fails here.
func TestDefaultScannerConfigChanges_EveryConfigName(t *testing.T) {
	repo, _, _ := rewrittenRepo(t, "plain text\n")
	for _, name := range []string{
		".gitleaks.toml", ".gitleaks.json", ".gitleaks.yaml", ".gitleaks.yml",
		".gitleaks.properties", ".gitleaks.props", ".gitleaks.prop", ".gitleaks.hcl",
		".gitleaks.tfvars", ".gitleaks.dotenv", ".gitleaks.env", ".gitleaks.ini",
		".gitleaksignore",
	} {
		writeRepoFile(t, repo, name, "")
		if got := configChanges(t, repo); !reflect.DeepEqual(got, []string{name}) {
			t.Errorf("%s: got %v, want it reported", name, got)
		}
		if err := os.Remove(filepath.Join(repo, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// A config that is not a regular file is an error, which keeps the stop. The
// directory case is what makes it safe to leave out a bare .gitleaks: gitleaks
// loads that name only then. A device must be refused, not read: /dev/zero has
// no end.
func TestDefaultScannerConfigChanges_IrregularConfigErrors(t *testing.T) {
	cases := map[string]func(t *testing.T, repo string){
		"toml directory beside a bare .gitleaks": func(t *testing.T, repo string) {
			if err := os.Mkdir(filepath.Join(repo, ".gitleaks.toml"), 0o755); err != nil {
				t.Fatal(err)
			}
			writeRepoFile(t, repo, ".gitleaks", allowAllTOML)
		},
		"json symlink to a device": func(t *testing.T, repo string) {
			if err := os.Symlink(os.DevNull, filepath.Join(repo, ".gitleaks.json")); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			repo, _, _ := rewrittenRepo(t, "plain text\n")
			setup(t, repo)
			if got, err := defaultScannerConfigChanges(context.Background(), repo, "main"); err == nil {
				t.Fatalf("got %v and no error, want an error", got)
			}
		})
	}
}

// baseIgnoreRepo is a rewritten-secret repo whose base carries a committed
// .gitleaksignore the feature branch has merged but not changed.
func baseIgnoreRepo(t *testing.T) (repo, stateDir, oldSHA string) {
	t.Helper()
	repo, stateDir, oldSHA = rewrittenRepo(t, "plain text\n")
	gittest.Run(t, repo, "checkout", "-q", "main")
	writeRepoFile(t, repo, ".gitleaksignore", "base\n")
	gittest.Run(t, repo, "add", ".gitleaksignore")
	gittest.Run(t, repo, "commit", "-q", "-m", "base ignore")
	gittest.Run(t, repo, "checkout", "-q", "feat/42-pr-create")
	gittest.Run(t, repo, "merge", "-q", "--no-edit", "main")
	return repo, stateDir, oldSHA
}

func writeRepoFile(t *testing.T, repo, name, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(repo, name), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func configChanges(t *testing.T, repo string) []string {
	t.Helper()
	got, err := defaultScannerConfigChanges(context.Background(), repo, "main")
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// Every way the working tree can differ from the merge base is reported.
func TestDefaultScannerConfigChanges_WorkingTreeCases(t *testing.T) {
	cases := map[string]struct {
		setup func(t *testing.T, repo string)
		want  []string
	}{
		"staged": {func(t *testing.T, repo string) {
			writeRepoFile(t, repo, ".gitleaksignore", "staged\n")
			gittest.Run(t, repo, "add", ".gitleaksignore")
		}, []string{".gitleaksignore"}},
		"deleted": {func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, ".gitleaksignore")); err != nil {
				t.Fatal(err)
			}
		}, []string{".gitleaksignore"}},
		"assume-unchanged": {func(t *testing.T, repo string) {
			gittest.Run(t, repo, "update-index", "--assume-unchanged", ".gitleaksignore")
			writeRepoFile(t, repo, ".gitleaksignore", "hidden\n")
		}, []string{".gitleaksignore"}},
		"skip-worktree": {func(t *testing.T, repo string) {
			gittest.Run(t, repo, "update-index", "--skip-worktree", ".gitleaksignore")
			writeRepoFile(t, repo, ".gitleaksignore", "hidden\n")
		}, []string{".gitleaksignore"}},
		"gitignored": {func(t *testing.T, repo string) {
			writeRepoFile(t, repo, ".git/info/exclude", ".gitleaks.toml\n")
			writeRepoFile(t, repo, ".gitleaks.toml", "[allowlist]\n")
		}, []string{".gitleaks.toml"}},
		"case variant": {func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, ".gitleaksignore")); err != nil {
				t.Fatal(err)
			}
			writeRepoFile(t, repo, ".GitLeaksIgnore", "base\n")
		}, []string{".GitLeaksIgnore"}},
		"both, committed and untracked": {func(t *testing.T, repo string) {
			writeRepoFile(t, repo, ".gitleaksignore", "branch\n")
			gittest.Run(t, repo, "commit", "-q", "-am", "branch ignore")
			writeRepoFile(t, repo, ".gitleaks.toml", "[allowlist]\n")
		}, []string{".gitleaks.toml", ".gitleaksignore"}},
		"base advanced after fork": {func(t *testing.T, repo string) {
			gittest.Run(t, repo, "checkout", "-q", "main")
			writeRepoFile(t, repo, ".gitleaksignore", "newer\n")
			gittest.Run(t, repo, "commit", "-q", "-am", "base moves")
			gittest.Run(t, repo, "checkout", "-q", "feat/42-pr-create")
		}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo, _, _ := baseIgnoreRepo(t)
			tc.setup(t, repo)
			if got := configChanges(t, repo); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// A config check that cannot run fails closed.
func TestDefaultScannerConfigChanges_UnresolvableBaseErrors(t *testing.T) {
	repo, _, _ := rewrittenRepo(t, "plain text\n")
	if _, err := defaultScannerConfigChanges(context.Background(), repo, "no-such-branch"); err == nil {
		t.Fatal("want an error for an unresolvable base")
	}
}

func TestSecretStop_ScannerConfigCheckErrorFailsClosed(t *testing.T) {
	repo, stateDir, old := rewrittenRepo(t, "plain text\n")
	recPath := writeStop(t, stateDir, scannerGitleaks, old)
	before := readBytes(t, recPath)
	prc := &fakePRClient{createdPR: &CreatedPR{Number: 9}}
	gl := &fakeGitleaks{}
	r := stopRunner(richSnap(), prc, &fakeGit{branch: "feat/42-pr-create"}, gl)
	r.scannerConfigChanges = func(context.Context, string, string) ([]string, error) {
		return nil, errors.New("boom")
	}
	res, err := r.Run(context.Background(), 42, "owner/repo", repo)
	if err != nil {
		t.Fatal(err)
	}
	if res.Path != CreatePathBlocked || !strings.Contains(res.Detail, "scanner config") {
		t.Fatalf("got path=%q detail=%q, want blocked on the config check", res.Path, res.Detail)
	}
	if prc.createCalls != 0 || len(gl.bases) != 0 || !bytes.Equal(before, readBytes(t, recPath)) {
		t.Errorf("createCalls=%d gitleaks runs=%d, record changed=%v", prc.createCalls, len(gl.bases),
			!bytes.Equal(before, readBytes(t, recPath)))
	}
}

// Scanner config unchanged from the merge base reports nothing, with or
// without a config file, even when unrelated files are dirty.
func TestDefaultScannerConfigChanges_UnchangedConfigIsEmpty(t *testing.T) {
	plain, _, _ := rewrittenRepo(t, "plain text\n")
	withIgnore, _, _ := baseIgnoreRepo(t)
	for _, repo := range []string{plain, withIgnore} {
		writeRepoFile(t, repo, "notes.txt", "dirty\n")
		if got := configChanges(t, repo); len(got) != 0 {
			t.Fatalf("got %v, want no scanner config changes", got)
		}
	}
}

// extendRepo is a rewritten-secret repo whose base commits files (name to
// content), which the feature branch has merged but not changed. Content
// "-> target" makes a symbolic link.
func extendRepo(t *testing.T, files map[string]string) (repo, stateDir, oldSHA string) {
	t.Helper()
	repo, stateDir, oldSHA = rewrittenRepo(t, "plain text\n")
	gittest.Run(t, repo, "checkout", "-q", "main")
	for name, content := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if target, ok := strings.CutPrefix(content, "-> "); ok {
			if err := os.Symlink(target, filepath.Join(repo, name)); err != nil {
				t.Fatal(err)
			}
		} else {
			writeRepoFile(t, repo, name, content)
		}
		gittest.Run(t, repo, "add", name)
	}
	gittest.Run(t, repo, "commit", "-q", "-m", "base scanner config")
	gittest.Run(t, repo, "checkout", "-q", "feat/42-pr-create")
	gittest.Run(t, repo, "merge", "-q", "--no-edit", "main")
	return repo, stateDir, oldSHA
}

// dotdotFiles is a base whose config extends conf/../a.toml through a real
// directory. With conf a link to elsewhere/deep, that opens elsewhere/a.toml.
func dotdotFiles() map[string]string {
	return map[string]string{
		".gitleaks.toml":      extendTOML("conf/../a.toml"),
		"a.toml":              "title = 'base'\n",
		"conf/keep":           "",
		"elsewhere/a.toml":    allowAllTOML,
		"elsewhere/deep/keep": "",
	}
}

// swapForLink replaces name in the working tree with a symbolic link to target.
func swapForLink(t *testing.T, repo, name, target string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(repo, name)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(repo, name)); err != nil {
		t.Fatal(err)
	}
}

func extendTOML(path string) string { return "[extend]\npath = \"" + path + "\"\n" }

// Files the config extends are followed as gitleaks follows them, and any that
// differs from the merge base is reported (#4407).
func TestDefaultScannerConfigChanges_ExtendedConfigs(t *testing.T) {
	const plain, edited = "title = 'base'\n", "title = 'branch'\n"
	one := map[string]string{".gitleaks.toml": extendTOML("conf/a.toml"), "conf/a.toml": plain}
	// conf/a.toml names conf/b.toml from the repository root.
	chain := map[string]string{
		".gitleaks.toml": extendTOML("conf/a.toml"),
		"conf/a.toml":    extendTOML("conf/b.toml"),
		"conf/b.toml":    extendTOML("conf/c.toml"),
		"conf/c.toml":    plain,
	}
	edit := func(name string) func(*testing.T, string) {
		return func(t *testing.T, repo string) { writeRepoFile(t, repo, name, edited) }
	}
	commitEdit := func(t *testing.T, repo string) {
		writeRepoFile(t, repo, "conf/a.toml", edited)
		gittest.Run(t, repo, "commit", "-q", "-am", "branch config")
	}
	with := func(files map[string]string, extra ...string) map[string]string {
		for i := 0; i < len(extra); i += 2 {
			files[extra[i]] = extra[i+1]
		}
		return files
	}
	// The base itself has conf as a link.
	linked := func() map[string]string {
		files := with(dotdotFiles(), "conf", "-> elsewhere/deep", "elsewhere/a.toml", plain)
		delete(files, "conf/keep")
		return files
	}
	// The link becomes a directory, so the path opens a.toml.
	unlink := func(t *testing.T, repo string) {
		if err := os.Remove(filepath.Join(repo, "conf")); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(repo, "conf"), 0o755); err != nil {
			t.Fatal(err)
		}
		writeRepoFile(t, repo, "conf/keep", "")
	}
	outside := t.TempDir()
	swap := func(t *testing.T, repo string) { swapForLink(t, repo, "conf", "elsewhere/deep") }
	cases := map[string]struct {
		files map[string]string
		setup func(t *testing.T, repo string)
		want  []string
	}{
		"committed":   {one, commitEdit, []string{"conf/a.toml"}},
		"uncommitted": {one, edit("conf/a.toml"), []string{"conf/a.toml"}},
		"committed, then reverted on disk": {one, func(t *testing.T, repo string) {
			commitEdit(t, repo)
			writeRepoFile(t, repo, "conf/a.toml", plain)
		}, []string{"conf/a.toml"}},
		"second level":                {chain, edit("conf/b.toml"), []string{"conf/b.toml"}},
		"third level is never loaded": {chain, edit("conf/c.toml"), nil},
		"two levels match the base":   {chain, nil, nil},
		"quoted dotted key": {map[string]string{
			".gitleaks.toml": "extend.\"path\" = 'a.toml'\n",
			"a.toml":         plain,
		}, edit("a.toml"), []string{"a.toml"}},
		"unclean path": {map[string]string{
			".gitleaks.toml": extendTOML("./conf/../a.toml"),
			"a.toml":         plain,
			"conf/keep":      "",
		}, edit("a.toml"), []string{"a.toml"}},
		"unclean path, unchanged": {map[string]string{
			".gitleaks.toml": extendTOML("./conf/../a.toml"),
			"a.toml":         plain,
			"conf/keep":      "",
		}, nil, nil},
		"directory swapped for a link, second level": {
			with(dotdotFiles(), ".gitleaks.toml", extendTOML("l1.toml"), "l1.toml", extendTOML("conf/../a.toml")),
			swap, []string{"conf"}},
		"directory swap committed, then reverted on disk": {dotdotFiles(), func(t *testing.T, repo string) {
			swap(t, repo)
			gittest.Run(t, repo, "add", "-A")
			gittest.Run(t, repo, "commit", "-q", "-m", "swap")
			if err := os.Remove(filepath.Join(repo, "conf")); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(repo, "conf"), 0o755); err != nil {
				t.Fatal(err)
			}
		}, []string{"conf"}},
		"link in the base, unchanged":           {linked(), nil, nil},
		"link in the base, target edited":       {linked(), edit("elsewhere/a.toml"), []string{"elsewhere/a.toml"}},
		"link in the base, lexical file edited": {linked(), edit("a.toml"), nil},
		"link in the base, retargeted": {with(linked(), "other/deep/keep", "", "other/a.toml", plain),
			func(t *testing.T, repo string) { swapForLink(t, repo, "conf", "other/deep") }, []string{"conf"}},
		"link in the base, now a directory": {linked(), unlink, []string{"conf"}},
		"link in the base, now a committed directory": {linked(), func(t *testing.T, repo string) {
			unlink(t, repo)
			gittest.Run(t, repo, "add", "-A")
			gittest.Run(t, repo, "commit", "-q", "-m", "swap")
		}, []string{"conf"}},
		"link in the base, retarget committed, then reverted on disk": {
			with(linked(), "other/deep/keep", "", "other/a.toml", plain),
			func(t *testing.T, repo string) {
				swapForLink(t, repo, "conf", "other/deep")
				gittest.Run(t, repo, "commit", "-q", "-am", "retarget")
				swap(t, repo)
			}, []string{"conf"}},
		"directory on the path is missing": {map[string]string{
			".gitleaks.toml": extendTOML("conf/../a.toml"),
			"a.toml":         plain,
		}, nil, []string{"conf"}},
		"absolute link in the base leads outside": {with(linked(), "conf", "-> "+outside), nil, nil},
		"two links, one below the root, unchanged": {map[string]string{
			".gitleaks.toml": extendTOML("sub/conf/../a.toml"),
			"sub/conf":       "-> hop",
			"sub/hop":        "-> x/deep",
			"sub/x/a.toml":   plain,
			"sub/x/deep/k":   "",
		}, nil, nil},
		"base file holding the link's text": {with(linked(), "conf", "elsewhere/deep"), swap, []string{"conf"}},
		"extended file is a link in the base": {map[string]string{
			".gitleaks.toml": extendTOML("a.toml"),
			"a.toml":         "-> conf/a.toml",
			"conf/a.toml":    plain,
		}, nil, nil},
		"outside as text, inside through the link": {map[string]string{
			".gitleaks.toml": extendTOML("conf/../../shared.toml"),
			"conf/keep":      "",
			"x/shared.toml":  allowAllTOML,
			"x/y/z/keep":     "",
		}, func(t *testing.T, repo string) { swapForLink(t, repo, "conf", "x/y/z") }, []string{"conf"}},
		"cycle through the root config": {map[string]string{
			".gitleaks.toml": extendTOML("a.toml"),
			"a.toml":         extendTOML(".gitleaks.toml"),
		}, nil, nil},
		"file that extends itself": {map[string]string{
			".gitleaks.toml": extendTOML("a.toml"),
			"a.toml":         extendTOML("a.toml"),
		}, nil, nil},
		"unparsable, same as the base": {map[string]string{
			".gitleaks.toml": extendTOML("a.toml"),
			"a.toml":         "not toml\n",
		}, nil, []string{"a.toml"}},
		"useDefault without a path": {map[string]string{
			".gitleaks.toml": "[extend]\nuseDefault = true\n",
		}, nil, nil},
		"missing file outside the repository": {map[string]string{
			".gitleaks.toml": extendTOML("../outside.toml"),
		}, nil, nil},
		"directory": {map[string]string{
			".gitleaks.toml": extendTOML("conf"),
			"conf/a.toml":    plain,
		}, nil, []string{"conf"}},
		"absent at base, untracked": {map[string]string{
			".gitleaks.toml": extendTOML("a.toml"),
		}, edit("a.toml"), []string{"a.toml"}},
		"json config, unchanged": {map[string]string{
			".gitleaks.json": extendTOML("a.toml"),
			"a.toml":         plain,
		}, nil, nil},
		"reached only from the json config": {map[string]string{
			".gitleaks.json": extendTOML("a.toml"),
			".gitleaks.toml": plain,
			"a.toml":         plain,
		}, edit("a.toml"), []string{"a.toml"}},
		"reached only from the toml config, json present": {map[string]string{
			".gitleaks.json": plain,
			".gitleaks.toml": extendTOML("a.toml"),
			"a.toml":         plain,
		}, edit("a.toml"), []string{"a.toml"}},
		"each config has its own depth": {map[string]string{
			".gitleaks.json": extendTOML("j1.toml"),
			"j1.toml":        extendTOML("j2.toml"),
			"j2.toml":        plain,
			".gitleaks.toml": extendTOML("t1.toml"),
			"t1.toml":        extendTOML("t2.toml"),
			"t2.toml":        plain,
		}, func(t *testing.T, repo string) {
			edit("j2.toml")(t, repo)
			edit("t2.toml")(t, repo)
		}, []string{"j2.toml", "t2.toml"}},
		"missing on disk": {one, func(t *testing.T, repo string) {
			if err := os.Remove(filepath.Join(repo, "conf/a.toml")); err != nil {
				t.Fatal(err)
			}
		}, []string{"conf/a.toml"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			repo, _, _ := extendRepo(t, tc.files)
			if tc.setup != nil {
				tc.setup(t, repo)
			}
			if got := configChanges(t, repo); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v, want %v", got, tc.want)
			}
		})
	}
}

// A file outside the repository is not reported itself, but it can lead back
// into the repository, and so can a relative path that leaves and returns.
func TestDefaultScannerConfigChanges_OutsideExtendPath(t *testing.T) {
	cases := map[string]func(repo, outside string) string{
		"absolute": func(_, outside string) string { return filepath.ToSlash(outside) },
		"relative": func(repo, outside string) string {
			rel, err := filepath.Rel(repo, outside)
			if err != nil {
				t.Fatal(err)
			}
			return filepath.ToSlash(rel)
		},
		"leaves and returns": func(repo, _ string) string {
			return "../" + filepath.Base(repo) + "/a.toml"
		},
	}
	for name, path := range cases {
		t.Run(name, func(t *testing.T) {
			outside := filepath.Join(t.TempDir(), "outside.toml")
			if err := os.WriteFile(outside, []byte(extendTOML("a.toml")), 0o644); err != nil {
				t.Fatal(err)
			}
			repo, _, _ := extendRepo(t, map[string]string{"a.toml": "title = 'base'\n"})
			gittest.Run(t, repo, "checkout", "-q", "main")
			writeRepoFile(t, repo, ".gitleaks.toml", extendTOML(path(repo, outside)))
			gittest.Run(t, repo, "add", ".gitleaks.toml")
			gittest.Run(t, repo, "commit", "-q", "-m", "base config")
			gittest.Run(t, repo, "checkout", "-q", "feat/42-pr-create")
			gittest.Run(t, repo, "merge", "-q", "--no-edit", "main")
			if got := configChanges(t, repo); len(got) != 0 {
				t.Fatalf("got %v, want no changes", got)
			}
			writeRepoFile(t, repo, "a.toml", "title = 'branch'\n")
			if got := configChanges(t, repo); !reflect.DeepEqual(got, []string{"a.toml"}) {
				t.Fatalf("got %v, want a.toml", got)
			}
		})
	}
}

// A device named by [extend] path is refused, never read: /dev/zero has no end.
func TestReadRegularFile_RefusesDevice(t *testing.T) {
	if _, err := readRegularFile(os.DevNull); err == nil {
		t.Fatal("want an error for a device")
	}
}

// gitleaksMaxExtend matches the installed gitleaks: an allowlist in the last
// file the walk checks hides the token, and one in the next file does not.
func TestGitleaksMaxExtend_RealGitleaks(t *testing.T) {
	for _, tc := range []struct{ level, want int }{{gitleaksMaxExtend, 0}, {gitleaksMaxExtend + 1, 1}} {
		repo := gitleaksTokenRepo(t, func(repo string) {
			writeRepoFile(t, repo, ".gitleaks.toml", extendTOML("l1.toml")+tokenRuleTOML)
			for i := 1; i < tc.level; i++ {
				writeRepoFile(t, repo, fmt.Sprintf("l%d.toml", i), extendTOML(fmt.Sprintf("l%d.toml", i+1)))
			}
			writeRepoFile(t, repo, fmt.Sprintf("l%d.toml", tc.level), allowAllTOML)
		})
		n, err := defaultGitleaksScan(context.Background(), repo, "main")
		if err != nil || n != tc.want {
			t.Errorf("allowlist at level %d: n=%d err=%v, want %d", tc.level, n, err, tc.want)
		}
	}
}

// The installed gitleaks looks up every listed config name: each one loads when
// .gitleaks.toml is a directory. With a regular .gitleaks.toml only
// .gitleaks.json replaces it. A name that starts to win there also belongs in
// the [extend] walk (addExtendedConfigChanges).
func TestScannerConfigPaths_RealGitleaks(t *testing.T) {
	for _, name := range scannerConfigPaths {
		if name == gitleaksConfigFile || name == ".gitleaksignore" {
			continue
		}
		repo := gitleaksTokenRepo(t, func(repo string) {
			writeRepoFile(t, repo, gitleaksConfigFile, tokenRuleTOML)
			writeRepoFile(t, repo, name, allowAllTOML)
		})
		want := 1
		if name == gitleaksJSONConfigFile {
			want = 0
		}
		n, err := defaultGitleaksScan(context.Background(), repo, "main")
		if err != nil || n != want {
			t.Errorf("%s: n=%d err=%v, want %d", name, n, err, want)
		}
		repo = gitleaksTokenRepo(t, func(repo string) {
			if err := os.Mkdir(filepath.Join(repo, gitleaksConfigFile), 0o755); err != nil {
				t.Fatal(err)
			}
			writeRepoFile(t, repo, name, allowAllTOML)
		})
		if n, err := defaultGitleaksScan(context.Background(), repo, "main"); err != nil || n != 0 {
			t.Errorf("%s beside a .gitleaks.toml directory: n=%d err=%v, want it loaded (0)", name, n, err)
		}
	}
}

// An uncommitted edit to an extended config keeps the stop, and gitleaks never
// runs.
func TestSecretStop_UncommittedExtendedConfigKeepsStop(t *testing.T) {
	repo, stateDir, old := extendRepo(t, map[string]string{
		".gitleaks.toml": extendTOML("conf/a.toml"), "conf/a.toml": "title = 'base'\n",
	})
	recPath := writeStop(t, stateDir, scannerGitleaks, old)
	writeRepoFile(t, repo, "conf/a.toml", "[allowlist]\npaths = ['.*']\n")
	runConfigStop(t, repo, recPath, "conf/a.toml")
}

// A branch that turns a directory on the extended path into a symbolic link
// makes gitleaks open another file, though both files match the base (#4548).
func TestSecretStop_ExtendedPathThroughLinkKeepsStop(t *testing.T) {
	for _, committed := range []bool{true, false} {
		t.Run(fmt.Sprintf("committed=%v", committed), func(t *testing.T) {
			repo, stateDir, old := extendRepo(t, dotdotFiles())
			recPath := writeStop(t, stateDir, scannerGitleaks, old)
			swapForLink(t, repo, "conf", "elsewhere/deep")
			if committed {
				gittest.Run(t, repo, "add", "-A")
				gittest.Run(t, repo, "commit", "-q", "-m", "swap")
			}
			runConfigStop(t, repo, recPath, "(conf)")
		})
	}
}

// An absolute link leads back into a repository that is itself opened through a
// link: the file it reaches is still compared.
func TestDefaultScannerConfigChanges_AbsoluteLinkIntoRepo(t *testing.T) {
	repo, _, _ := extendRepo(t, dotdotFiles())
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(repo, alias); err != nil {
		t.Fatal(err)
	}
	real, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	swapForLink(t, repo, "conf", filepath.Join(real, "elsewhere", "deep"))
	writeRepoFile(t, repo, "elsewhere/a.toml", "title = 'branch'\n")
	if got := configChanges(t, alias); !reflect.DeepEqual(got, []string{"conf", "elsewhere/a.toml"}) {
		t.Fatalf("got %v, want conf and elsewhere/a.toml", got)
	}
}

// The branch writes the path, so its length bounds the work.
func TestDefaultScannerConfigChanges_LongExtendPathErrors(t *testing.T) {
	repo, _, _ := extendRepo(t, dotdotFiles())
	const hop = "conf/../"
	writeRepoFile(t, repo, ".gitleaks.toml", extendTOML(strings.Repeat(hop, extendMaxPathLen/len(hop))+"a.toml"))
	got, err := defaultScannerConfigChanges(context.Background(), repo, "main")
	if err == nil || !strings.Contains(err.Error(), "longer than") {
		t.Fatalf("got %v, err %v, want an error", got, err)
	}
}

// A loop of symbolic links is an error, which keeps the stop.
func TestDefaultScannerConfigChanges_ExtendLinkLoopErrors(t *testing.T) {
	repo, _, _ := extendRepo(t, dotdotFiles())
	swapForLink(t, repo, "conf", "conf")
	got, err := defaultScannerConfigChanges(context.Background(), repo, "main")
	if err == nil || !strings.Contains(err.Error(), "symbolic links") {
		t.Fatalf("got %v, err %v, want an error", got, err)
	}
}

// The installed gitleaks opens an extended path uncleaned: through a real conf
// it loads a.toml, through a link the allowlist beside the link's target.
func TestExtendPathThroughLink_RealGitleaks(t *testing.T) {
	for _, tc := range []struct {
		link bool
		want int
	}{{false, 1}, {true, 0}} {
		repo := gitleaksTokenRepo(t, func(repo string) {
			for name, content := range dotdotFiles() {
				if err := os.MkdirAll(filepath.Dir(filepath.Join(repo, name)), 0o755); err != nil {
					t.Fatal(err)
				}
				writeRepoFile(t, repo, name, content)
			}
			writeRepoFile(t, repo, ".gitleaks.toml", extendTOML("conf/../a.toml")+tokenRuleTOML)
			if tc.link {
				swapForLink(t, repo, "conf", "elsewhere/deep")
			}
		})
		if n, err := defaultGitleaksScan(context.Background(), repo, "main"); err != nil || n != tc.want {
			t.Errorf("link=%v: n=%d err=%v, want %d", tc.link, n, err, tc.want)
		}
	}
}

// gitleaksTokenRepo builds a repo whose feature branch adds a file holding a
// token gitleaks' default rules detect. setup runs before that commit. The
// token is assembled at runtime so this source file does not trip scanners.
func gitleaksTokenRepo(t *testing.T, setup func(repo string)) string {
	t.Helper()
	if _, err := exec.LookPath("gitleaks"); err != nil {
		t.Skip("gitleaks not installed")
	}
	repo := gittest.InitRepo(t, t.TempDir(), "-q", "-b", "main")
	gittest.SetConfig(t, repo, "user.email", "fixture@example.invalid", "user.name", "Fixture")
	gittest.InitialCommit(t, repo)
	gittest.Run(t, repo, "checkout", "-q", "-b", "feat/3828")
	setup(repo)
	token := "ghp_" + "aB3dE5fG7hJ9kL1mN3pQ5rS7tU9vW1xY3zA5"
	if err := os.WriteFile(filepath.Join(repo, "creds.txt"), []byte("token = "+token+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gittest.Run(t, repo, "add", "-A")
	gittest.Run(t, repo, "commit", "-q", "-m", "feature")
	return repo
}

// A branch-committed `* -diff` .gitattributes makes git log -p print "Binary
// files differ"; the scan must still see the token (#3828).
func TestDefaultGitleaksScan_GitattributesNoDiff(t *testing.T) {
	repo := gitleaksTokenRepo(t, func(repo string) {
		if err := os.WriteFile(filepath.Join(repo, ".gitattributes"), []byte("* -diff\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	})
	n, err := defaultGitleaksScan(context.Background(), repo, "main")
	if err != nil || n != 1 {
		t.Errorf("-diff attribute: n=%d err=%v, want 1 finding", n, err)
	}
}

// .git/info/attributes plus a textconv driver that prints nothing, and
// color.ui=always, must not hide the token (#3828). The count only tells
// found from not-found: gitleaks runs without --verbose.
func TestDefaultGitleaksScan_InfoAttributesTextconv(t *testing.T) {
	ctx := context.Background()
	plain := gitleaksTokenRepo(t, func(string) {})
	baseline, err := defaultGitleaksScan(ctx, plain, "main")
	if err != nil || baseline != 1 {
		t.Fatalf("baseline: n=%d err=%v, want 1 finding", baseline, err)
	}
	repo := gitleaksTokenRepo(t, func(repo string) {
		gitDir := strings.TrimSpace(gittest.Run(t, repo, "rev-parse", "--git-dir"))
		if !filepath.IsAbs(gitDir) {
			gitDir = filepath.Join(repo, gitDir)
		}
		if err := os.MkdirAll(filepath.Join(gitDir, "info"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "info", "attributes"), []byte("* diff=hide\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		gittest.SetConfig(t, repo, "diff.hide.textconv", "sh -c true", "color.ui", "always")
	})
	n, err := defaultGitleaksScan(ctx, repo, "main")
	if err != nil || n != baseline {
		t.Errorf("info/attributes textconv: n=%d err=%v, want %d", n, err, baseline)
	}
}
