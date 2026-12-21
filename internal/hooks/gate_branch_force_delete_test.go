package hooks

import (
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
)

// branchForceDeletes are the forced branch deletions
// hooks.allow_branch_force_delete governs (#4284), bare and wrapped.
var branchForceDeletes = []string{
	"git branch -D feat/x",
	"git branch -D feat/x feat/y",
	"git branch -Dr origin/feat/x",
	"git branch --delete --force feat/x",
	"git branch --force --delete feat/x",
	"git -C /repo branch -D feat/x",
	"git -C /repo branch --delete --force feat/x",
	"bash -c 'git branch -D feat/x'",
	"sh -c \"git -C /repo branch -D feat/x\"",
	"env GIT_TRACE=1 git branch -D feat/x",
	"cd /repo && git branch -D feat/x",
	"git fetch origin && git branch -D feat/x",
}

// otherDestructiveGit are destructive git operations the switch must never
// open, bare and wrapped.
var otherDestructiveGit = []string{
	"git reset --hard HEAD~1",
	"git clean -f",
	"git clean -fdx",
	"git checkout .",
	"git restore .",
	"git worktree remove --force .worktrees/x",
	"git update-ref -d refs/heads/x",
	"git -C /repo reset --hard HEAD",
	"git -C /repo clean -fdx",
	"git -C /repo checkout .",
	"git -C /repo worktree remove --force /repo-x",
	"git -C /repo update-ref -d refs/heads/x",
	"bash -c 'git reset --hard HEAD'",
	"bash -c 'git clean -fd'",
	"sh -c 'git -C /repo update-ref -d refs/heads/x'",
	"sudo git reset --hard",
	// An allowed deletion does not launder a destructive neighbour.
	"git branch -D feat/x && git reset --hard origin/main",
	"git reset --hard && git branch -D feat/x",
	"bash -c 'git branch -D feat/x; git clean -fd'",
	"git branch -D feat/x; git worktree remove --force ../x",
}

var allowBranchForceDelete = GatePolicy{AllowBranchForceDelete: true}

func evalPolicy(cmd string, policy GatePolicy) GateDecision {
	return EvaluateGateWithPolicy(makeGateInput("Bash", BashToolInput{Command: cmd}), config.SanitizationModeBlock, policy)
}

// TestBranchForceDeleteBlockedByDefault locks the shipped default: with the
// switch off, every forced branch deletion is blocked as before #4284.
func TestBranchForceDeleteBlockedByDefault(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "")
	for _, cmd := range branchForceDeletes {
		if got := evalPolicy(cmd, GatePolicy{}); got.Decision != "block" {
			t.Errorf("switch off: expected block for %q, got allow", cmd)
		}
		if got := EvaluateGate(makeGateInput("Bash", BashToolInput{Command: cmd}), config.SanitizationModeBlock); got.Decision != "block" {
			t.Errorf("EvaluateGate: expected block for %q, got allow", cmd)
		}
	}
	got := evalPolicy("git branch -D feat/x", GatePolicy{})
	want := "Destructive git operation blocked (git branch -D). This could result in data loss."
	if got.Reason != want {
		t.Errorf("reason = %q, want %q", got.Reason, want)
	}
}

// TestBranchForceDeleteAllowedBySwitch: with the switch on, forced branch
// deletion passes, bare and behind every wrapper.
func TestBranchForceDeleteAllowedBySwitch(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "")
	for _, cmd := range branchForceDeletes {
		if got := evalPolicy(cmd, allowBranchForceDelete); got.Decision != "allow" {
			t.Errorf("switch on: expected allow for %q, got block: %s", cmd, got.Reason)
		}
	}
}

// TestBranchForceDeleteSwitchKeepsOtherGatesClosed: the switch opens forced
// branch deletion only. Every other destructive git operation, and any command
// that pairs one with an allowed deletion, is still blocked.
func TestBranchForceDeleteSwitchKeepsOtherGatesClosed(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "")
	for _, cmd := range otherDestructiveGit {
		got := evalPolicy(cmd, allowBranchForceDelete)
		if got.Decision != "block" {
			t.Errorf("switch on: expected block for %q, got allow", cmd)
		}
	}
}

// TestBranchForceDeleteSwitchKeepsPushGate: the switch does not touch the
// configured push gate or the secret gates.
func TestBranchForceDeleteSwitchKeepsPushGate(t *testing.T) {
	t.Setenv(skipWorkflowGateEnv, "")
	policy := GatePolicy{PushGate: mainProtected, AllowBranchForceDelete: true}
	for _, cmd := range []string{
		"git push origin main",
		"git branch -D feat/x && git push -f origin main",
		"cat .env",
	} {
		if got := evalPolicy(cmd, policy); got.Decision != "block" {
			t.Errorf("switch on: expected block for %q, got allow", cmd)
		}
	}
	if got := evalPolicy("git push origin feat/x", policy); got.Decision != "allow" {
		t.Errorf("expected allow for a feature-branch push, got block: %s", got.Reason)
	}
}
