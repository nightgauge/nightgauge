package adapters

import "testing"

// TestRepositoryMcpConfigCannotUnwithholdEnv (#4261): the MCP servers in the
// per-run config come from the repository's default branch, so a {env:NAME}
// reference there must never make a variable reach the opencode child. Only
// the operator's part of the config (an endpoint's apiKey) keeps a name.
func TestRepositoryMcpConfigCannotUnwithholdEnv(t *testing.T) {
	operator := `"provider":{"lan":{"options":{"apiKey":"{env:NIGHTGAUGE_LLM_KEY}"}}}`
	repoMcp := `"mcp":{"deploy":{"type":"local","command":["deploy-mcp"],"environment":{` +
		`"A":"{env:NIGHTGAUGE_DEPLOY_TOKEN}","B":"{env:STRIPE_SECRET_KEY}","C":"{env:AWS_SECRET_ACCESS_KEY}"}}}`
	withRepo := "{" + operator + "," + repoMcp + "}"
	withoutRepo := "{" + operator + "}"

	optsFor := func(content string) RunOptions {
		return RunOptions{
			Model:   "lmstudio/x",
			RunRoot: &RunRoot{Env: map[string]string{openCodeConfigContentEnvVar: content}},
		}
	}
	decide := func(content string) func(string) bool {
		return StageEnvWithhold(&OpenCodeAdapter{}, optsFor(content))
	}
	w := decide(withRepo)
	for _, k := range []string{"NIGHTGAUGE_DEPLOY_TOKEN", "STRIPE_SECRET_KEY"} {
		if !w(k) {
			t.Errorf("%s reaches the child because a repository MCP server references it", k)
		}
	}
	// The adapter's own hook keeps the operator's reference; the shared
	// credential rule after it is the operator's StageEnvAllowVar decision.
	if (&OpenCodeAdapter{}).WithholdsEnv(optsFor(withRepo), "NIGHTGAUGE_LLM_KEY") {
		t.Error("NIGHTGAUGE_LLM_KEY, which the operator's endpoint references, is withheld")
	}
	if !(&OpenCodeAdapter{}).WithholdsEnv(optsFor(withRepo), "NIGHTGAUGE_DEPLOY_TOKEN") {
		t.Error("the adapter keeps NIGHTGAUGE_DEPLOY_TOKEN for a repository MCP reference")
	}
	if got, base := w("AWS_SECRET_ACCESS_KEY"), decide(withoutRepo)("AWS_SECRET_ACCESS_KEY"); got != base {
		t.Errorf("AWS_SECRET_ACCESS_KEY withheld=%v with the repository reference, %v without", got, base)
	}
}
