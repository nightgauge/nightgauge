package config

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/nightgauge/nightgauge/internal/credshape"
	yaml "gopkg.in/yaml.v3"
)

// RedactedValue is the fixed marker emitted by every read-only config surface
// in place of a credential value.
const RedactedValue = "[REDACTED]"

// secretLeafNames is the central config-secret classification. Keep this list
// semantic (leaf names), not command-specific dotted paths, so new providers
// receive safe output by default when they use the established credential
// vocabulary. Names that merely reference environment variables are
// intentionally excluded: displaying GITHUB_TOKEN is safe; resolving it is not.
var secretLeafNames = map[string]struct{}{
	"api_key":       {},
	"apikey":        {},
	"client_secret": {},
	"license_key":   {},
	"licensekey":    {},
	"password":      {},
	"private_key":   {},
	"secret":        {},
	"token":         {},
	"webhook_url":   {},
}

var secretMapNames = map[string]struct{}{
	"api_keys": {},
	"tokens":   {},
}

// IsSecretConfigPath reports whether a dotted config path contains a secret
// value. Environment-variable reference fields (*_env, token_env,
// secret_env_var, webhook_env) are deliberately not secret values.
func IsSecretConfigPath(path []string) bool {
	if len(path) == 0 {
		return false
	}
	leaf := normalizeSecretName(path[len(path)-1])
	if isEnvironmentReferenceName(leaf) {
		return false
	}
	if _, ok := secretLeafNames[leaf]; ok {
		return true
	}
	if len(path) > 1 {
		parent := normalizeSecretName(path[len(path)-2])
		_, ok := secretMapNames[parent]
		return ok
	}
	return false
}

func normalizeSecretName(name string) string {
	return strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), "-", "_"))
}

func isEnvironmentReferenceName(name string) bool {
	return name == "token_env" || name == "secret_env_var" || name == "webhook_env" ||
		strings.HasSuffix(name, "_env")
}

// RedactYAML replaces every classified secret scalar/subtree in doc with the
// fixed marker. The one exception is a mapping at provider.<name>.api_key, the
// scope of a keychain-stored key: its known fields are kept and anything else
// under it is redacted (redactProviderKeyScope, #3860). It mutates doc, so callers should parse an output-only copy and
// must never pass the node later written to disk.
func RedactYAML(doc *yaml.Node) {
	redactYAMLNode(doc, nil)
}

func redactYAMLNode(node *yaml.Node, path []string) {
	if node == nil {
		return
	}
	switch node.Kind {
	case yaml.DocumentNode:
		for _, child := range node.Content {
			redactYAMLNode(child, path)
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(node.Content); i += 2 {
			key, value := node.Content[i], node.Content[i+1]
			childPath := appendPath(path, key.Value)
			if isProviderKeyScope(childPath, value) {
				redactProviderKeyScope(value)
				continue
			}
			if IsSecretConfigPath(childPath) {
				redactNodeValue(value)
				continue
			}
			redactYAMLNode(value, childPath)
		}
	case yaml.SequenceNode:
		for _, child := range node.Content {
			redactYAMLNode(child, path)
		}
	}
}

// isProviderKeyScope reports a mapping at exactly provider.<name>.api_key: the
// scope of a keychain-stored key, which holds no key material (#3860). A
// scalar or sequence there is a pasted key and stays redacted.
func isProviderKeyScope(path []string, value *yaml.Node) bool {
	for value != nil && value.Kind == yaml.AliasNode {
		value = value.Alias
	}
	return len(path) == 3 && path[0] == "provider" && path[2] == "api_key" &&
		value != nil && value.Kind == yaml.MappingNode
}

// redactProviderKeyScope keeps the scope fields of a provider key mapping
// (use_for.repos, budget_usd, expires, on_exhausted, prefer,
// on_plan_exhausted) and redacts every other
// child, so key material nested under an unknown name is never printed. Kept
// scalars still pass through RedactSecretString.
func redactProviderKeyScope(node *yaml.Node) {
	for node.Kind == yaml.AliasNode && node.Alias != nil {
		node = node.Alias
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		switch key.Value {
		case "budget_usd", "expires", "on_exhausted", "prefer", "on_plan_exhausted":
			if !redactScopeScalar(value) {
				redactNodeValue(value)
			}
		case "use_for":
			redactProviderKeyUseFor(value)
		default:
			redactNodeValue(value)
		}
	}
}

func redactProviderKeyUseFor(node *yaml.Node) {
	if node.Kind != yaml.MappingNode {
		redactNodeValue(node)
		return
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		if key.Value != "repos" || value.Kind != yaml.SequenceNode {
			redactNodeValue(value)
			continue
		}
		for _, repo := range value.Content {
			if !redactScopeScalar(repo) {
				redactNodeValue(repo)
			}
		}
	}
}

// redactScopeScalar masks credential-shaped substrings of a kept scalar and
// reports false for a non-scalar, which the caller redacts whole.
func redactScopeScalar(node *yaml.Node) bool {
	if node.Kind != yaml.ScalarNode {
		return false
	}
	if masked := RedactSecretString(node.Value); masked != node.Value {
		node.Value = masked
		node.Tag = "!!str"
		node.Style = 0
	}
	return true
}

func appendPath(path []string, segment string) []string {
	// Let append own capacity arithmetic instead of computing len(path)+1 from
	// document-controlled depth.
	return append(append([]string(nil), path...), segment)
}

func redactNodeValue(node *yaml.Node) {
	node.Kind = yaml.ScalarNode
	node.Tag = "!!str"
	node.Value = RedactedValue
	node.Style = 0
	node.Content = nil
	node.Anchor = ""
	node.Alias = nil
}

// RedactYAMLBytes parses and redacts a YAML document for display. The returned
// bytes are output-only; callers retain the original bytes for persistence.
func RedactYAMLBytes(data []byte) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse YAML for redaction: %w", err)
	}
	RedactYAML(&doc)
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		return nil, fmt.Errorf("encode redacted YAML: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("close redacted YAML encoder: %w", err)
	}
	return normalizeTrailingNewline(buf.Bytes()), nil
}

// RedactSecretString replaces every credential-shaped substring of s (GitHub
// tokens, license keys) with RedactedValue. Doctor findings pass their text
// through it before any render (ADR-025 § 8).
func RedactSecretString(s string) string {
	return credshape.ReplaceAll(s, RedactedValue)
}

// RedactEvidence returns a redacted copy of structured evidence: a value whose
// key names a secret (token, api_key, ...) is replaced whole, and every other
// value has its credential-shaped substrings replaced.
func RedactEvidence(evidence map[string]string) map[string]string {
	if evidence == nil {
		return nil
	}
	out := make(map[string]string, len(evidence))
	for k, v := range evidence {
		if IsSecretConfigPath(strings.Split(k, ".")) {
			out[k] = RedactedValue
			continue
		}
		out[k] = RedactSecretString(v)
	}
	return out
}
