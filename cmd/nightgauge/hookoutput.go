package main

import (
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/hooks"
)

// preToolUseOutput is Claude Code's PreToolUse hook output contract.
//
// The internal hooks.GateDecision shape (`{"decision":"allow"|"block"}`) is not
// that contract. `decision` *is* a recognized top-level hook key, but its
// PreToolUse enum never contained "allow"/"block", so a known key carrying an
// out-of-enum value fails the root union and every invocation returns:
//
//	PreToolUse hook error — Hook JSON output validation failed — (root): Invalid input
//
// Claude Code surfaces that as a *non-blocking* error, so the tool call
// proceeds: a gate that correctly decided "block" was silently discarded. That
// is #354 — `git push origin main` was never actually blocked by workflow-gate.
//
// Keeping this translation at the cmd layer leaves hooks.GateDecision (and the
// internal callers and tests that depend on its shape) untouched.
type preToolUseOutput struct {
	HookSpecificOutput preToolUseDecision `json:"hookSpecificOutput"`
}

type preToolUseDecision struct {
	HookEventName            string `json:"hookEventName"`
	PermissionDecision       string `json:"permissionDecision"`
	PermissionDecisionReason string `json:"permissionDecisionReason,omitempty"`
}

// preToolUseFallbackReason is used when a gate blocks without stating why, so a
// denial is never rendered with an empty explanation.
const preToolUseFallbackReason = "Blocked by a nightgauge PreToolUse gate."

// printPreToolUse renders a gate decision in Claude Code's PreToolUse schema.
//
// Only the block path emits output. An allow decision deliberately prints
// NOTHING, because exit 0 with empty stdout is the documented way to say "no
// decision — continue through the normal permission flow". Both ways of
// speaking up on the allow path would be actively harmful:
//
//   - permissionDecision:"allow" *bypasses* the permission system and
//     auto-approves the tool call, so emitting it from a gate matched on
//     Bash|Edit|Write would silently disable the user's permission prompts for
//     every command the gate did not block — a far worse hole than the bug.
//   - permissionDecision:"defer" (added in Claude Code 2.1.89) pauses headless
//     sessions so they can resume with `-p --resume` and re-evaluate, which
//     would stall pipeline runs at every tool call.
//
// Silence is the only mapping that both validates and preserves existing
// permission behavior.
func printPreToolUse(decision hooks.GateDecision) error {
	if decision.Decision != "block" {
		return nil
	}

	reason := decision.Reason
	if reason == "" {
		reason = preToolUseFallbackReason
	}

	return printJSON(preToolUseOutput{
		HookSpecificOutput: preToolUseDecision{
			HookEventName:            "PreToolUse",
			PermissionDecision:       "deny",
			PermissionDecisionReason: reason,
		},
	})
}

// readHookInput reads a hook payload from stdin.
//
// PreToolUse, PostToolUse, and Notification hooks are invoked with the payload
// on stdin and NO argv, so a hook command that declares a required flag is
// rejected by cobra before any work runs (#354). Reading through
// cmd.InOrStdin() rather than os.Stdin keeps the commands drivable in-process
// from tests.
//
// A read failure yields nil, which every caller treats as "no payload" and
// fails open — a hook that cannot read its input must not block the session.
// resolveSanitizationMode returns the sanitization enforcement level for the
// working directory (#2765, ADR-021):
//
//   - not opted in (no .nightgauge/config.yaml) → warn: the user-scoped plugin
//     must not start denying prompts in a repository that never chose it;
//   - opted in, config fails to load → block: a broken config never silently
//     weakens the gate;
//   - opted in → the configured mode, or config.DefaultSanitizationMode
//     (block) when no `sanitization:` block is present.
func resolveSanitizationMode() config.SanitizationMode {
	workdir, err := os.Getwd()
	if err != nil || !hooks.RepoOptedIn(workdir) {
		return config.SanitizationModeWarn
	}
	cfg, loadErr := config.Load(workdir)
	if loadErr != nil || cfg == nil {
		return config.SanitizationModeBlock
	}
	return cfg.Sanitization.ResolvedMode()
}

// resolvePushGate loads hooks.push_gate from config.yaml. Any failure yields
// nil, the off default (#2124): the hook then blocks no push.
func resolvePushGate() *config.PushGateConfig {
	workdir, err := os.Getwd()
	if err != nil {
		return nil
	}
	cfg, loadErr := config.Load(workdir)
	if loadErr != nil || cfg == nil {
		return nil
	}
	return cfg.Hooks.PushGateOrNil()
}

// gateSettings wires the workflow gate to its configuration: the sanitization
// mode, the repository's hooks.push_gate, and hooks.allow_branch_force_delete
// from the machine tier alone (#4284), so the switch applies in every
// repository, including one with no .nightgauge/config.yaml, and no repository
// can turn it on for the operator. The gate reads each one only when a command
// needs it.
func gateSettings() hooks.GateSettings {
	return hooks.GateSettings{
		SanitizationMode:       resolveSanitizationMode,
		PushGate:               resolvePushGate,
		AllowBranchForceDelete: config.MachineAllowsBranchForceDelete,
	}
}

func readHookInput(cmd *cobra.Command) []byte {
	data, err := io.ReadAll(cmd.InOrStdin())
	if err != nil {
		return nil
	}
	return data
}
