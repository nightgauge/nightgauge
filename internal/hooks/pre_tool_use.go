package hooks

// EvaluatePreToolUse runs every check Claude Code makes before a Bash, Edit or
// Write call, in one process: the workflow gate, then for Bash the careful
// gate, the stage gate and the check on how the full local gate is started. The
// first denial wins.
//
// They used to be four hooks. Each started its own shell and two processes of
// the binary, so on an overloaded machine they competed with each other, ran
// past their time limits, and Claude Code ran the command unchecked.
//
// Each check ignores tools it does not cover and fails open on a payload it
// cannot parse. A check that cannot run at all is the wrapper's to handle:
// pre-tool-use.sh and hooks.json deny the call.
func EvaluatePreToolUse(inputJSON []byte, settings GateSettings) GateDecision {
	for _, check := range []func([]byte) GateDecision{
		func(in []byte) GateDecision { return EvaluateGateWithSettings(in, settings) },
		EvaluateCarefulGate,
		EvaluateStageGate,
		EvaluateGateBackground,
	} {
		if decision := check(inputJSON); decision.Decision == "block" {
			return decision
		}
	}
	return Allow()
}
