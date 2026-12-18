package credshape

import "testing"

// An Anthropic API key is credential-shaped (#4226), so a config error that
// quotes a value through Contains never echoes one.
func TestContains_AnthropicAPIKey(t *testing.T) {
	key := "sk-ant-api03-" + "abcdefghijklmnopqrstuvwxyz0123456789_-ABCDEF"
	if !Contains(key) {
		t.Fatalf("an Anthropic API key must be credential-shaped")
	}
	if !Contains("use_for.repos: [" + key + "]") {
		t.Fatalf("an Anthropic API key inside a value must be credential-shaped")
	}
	for _, s := range []string{"sk-ant-", "ANTHROPIC_API_KEY", "acme/app", "sk-ant-api03-short"} {
		if Contains(s) {
			t.Fatalf("%q is not a credential", s)
		}
	}
}
