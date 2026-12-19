package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/zalando/go-keyring"
)

// providerSentinel is a key no output may ever contain.
const providerSentinel = "sk-ant-SENTINEL-must-never-print-0123456789"

const anthropicAccount = "provider.anthropic.api_key"

// providerFixture isolates the machine tier and the (mock) keychain, and
// clears every variable that would change resolution or the CI rule.
func providerFixture(t *testing.T) string {
	t.Helper()
	path := licenseFixture(t)
	t.Setenv("ANTHROPIC_API_KEY", "")
	return path
}

func runProviderCmd(t *testing.T, stdin string, args ...string) (string, string, error) {
	t.Helper()
	cmd := authProviderCmd()
	var out, errOut bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errOut)
	cmd.SetIn(strings.NewReader(stdin))
	cmd.SetArgs(args)
	_, err := cmd.ExecuteC()
	return out.String(), errOut.String(), err
}

func assertNoSentinel(t *testing.T, label string, outs ...string) {
	t.Helper()
	for _, o := range outs {
		if strings.Contains(o, providerSentinel) {
			t.Fatalf("%s printed the key:\n%s", label, o)
		}
	}
}

func TestProviderSetStatusClear(t *testing.T) {
	path := providerFixture(t)

	out, errOut, err := runProviderCmd(t, providerSentinel+"\n", "set", "anthropic")
	if err != nil {
		t.Fatalf("set: %v\n%s", err, errOut)
	}
	assertNoSentinel(t, "set", out, errOut)
	if !strings.Contains(out, anthropicAccount) {
		t.Errorf("set output does not name the account: %q", out)
	}
	if strings.Contains(errOut, "takes precedence") {
		t.Errorf("set noted env precedence with no env var set: %q", errOut)
	}
	if v, gerr := keyring.Get(keychain.Service, anthropicAccount); gerr != nil || v != providerSentinel {
		t.Fatalf("keychain entry = %q, %v", v, gerr)
	}
	if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("set wrote the machine file: %v", serr)
	}

	out, errOut, err = runProviderCmd(t, "", "status", "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "status", out, errOut)
	fp := keychain.Fingerprint(providerSentinel)
	if !strings.Contains(out, "source: keychain") || !strings.Contains(out, "fingerprint: "+fp) {
		t.Errorf("status = %q; want source keychain and fingerprint %s", out, fp)
	}

	out, errOut, err = runProviderCmd(t, "", "status", "anthropic", "--json")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "status --json", out, errOut)
	var st providerStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("status --json: %v\n%s", err, out)
	}
	if st.Source != keychain.SourceKeychain || st.Fingerprint != fp || st.EnvVar != "ANTHROPIC_API_KEY" || !st.KeychainAvailable {
		t.Errorf("status --json = %+v", st)
	}

	out, errOut, err = runProviderCmd(t, "", "clear", "anthropic")
	if err != nil {
		t.Fatalf("clear: %v\n%s", err, errOut)
	}
	assertNoSentinel(t, "clear", out, errOut)
	if !strings.Contains(out, "Removed the anthropic API key from the OS keychain") {
		t.Errorf("clear output = %q", out)
	}
	if _, gerr := keyring.Get(keychain.Service, anthropicAccount); !errors.Is(gerr, keyring.ErrNotFound) {
		t.Fatalf("the keychain entry survived clear: %v", gerr)
	}
	out, _, _ = runProviderCmd(t, "", "status", "anthropic")
	if !strings.Contains(out, "source: none") || strings.Contains(out, "fingerprint") {
		t.Errorf("status after clear = %q; want source none", out)
	}
}

func TestProviderSetJSONNeverCarriesKey(t *testing.T) {
	providerFixture(t)
	out, errOut, err := runProviderCmd(t, providerSentinel, "set", "anthropic", "--json")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "set --json", out, errOut)
	var r providerSetResult
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("set --json: %v\n%s", err, out)
	}
	if r.Source != keychain.SourceKeychain || r.Fingerprint != keychain.Fingerprint(providerSentinel) || r.Provider != "anthropic" {
		t.Errorf("set --json = %+v", r)
	}
	out, errOut, err = runProviderCmd(t, "", "clear", "anthropic", "--json")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "clear --json", out, errOut)
	var c providerClearResult
	if err := json.Unmarshal([]byte(out), &c); err != nil || !c.KeychainCleared {
		t.Errorf("clear --json = %+v, %v", c, err)
	}
}

func TestProviderEnvTakesPrecedence(t *testing.T) {
	providerFixture(t)
	if err := keyring.Set(keychain.Service, anthropicAccount, "sk-ant-stored"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", providerSentinel)

	out, errOut, err := runProviderCmd(t, "", "status", "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "status", out, errOut)
	if !strings.Contains(out, "source: env") || !strings.Contains(out, keychain.Fingerprint(providerSentinel)) {
		t.Errorf("status with env set = %q; want source env with the env key's fingerprint", out)
	}

	out, errOut, err = runProviderCmd(t, "sk-ant-new\n", "set", "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	assertNoSentinel(t, "set", out, errOut)
	if !strings.Contains(errOut, "ANTHROPIC_API_KEY is set in this environment and takes precedence") {
		t.Errorf("set did not note env precedence: %q", errOut)
	}
}

func TestProviderSetInCIStoresNothing(t *testing.T) {
	path := providerFixture(t)
	t.Setenv("CI", "true")
	out, errOut, err := runProviderCmd(t, providerSentinel, "set", "anthropic")
	if !errors.Is(err, config.ErrCredentialWriteInCI) {
		t.Fatalf("set in CI: err = %v, want ErrCredentialWriteInCI", err)
	}
	if !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Errorf("error %q does not name ANTHROPIC_API_KEY", err)
	}
	assertNoSentinel(t, "set in CI", out, errOut, err.Error())
	if _, gerr := keyring.Get(keychain.Service, anthropicAccount); gerr == nil {
		t.Error("the keychain holds a key written in CI")
	}
	if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
		t.Errorf("the machine file was written in CI: %v", serr)
	}
}

func TestProviderSetRejectsKeyAsArgument(t *testing.T) {
	providerFixture(t)
	out, errOut, err := runProviderCmd(t, "", "set", "anthropic", providerSentinel)
	if err == nil {
		t.Fatal("set accepted the key as an argument")
	}
	assertNoSentinel(t, "set with key argument", out, errOut, err.Error())
	if _, gerr := keyring.Get(keychain.Service, anthropicAccount); gerr == nil {
		t.Error("a key passed as an argument was stored")
	}
}

func TestProviderUnknownExitsTwo(t *testing.T) {
	providerFixture(t)
	for _, sub := range []string{"set", "status", "clear", "enable", "disable"} {
		t.Run(sub, func(t *testing.T) {
			cmd := authProviderCmd()
			var out, errOut bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&errOut)
			cmd.SetIn(strings.NewReader(providerSentinel))
			cmd.SetArgs([]string{sub, "openai"})
			ran, err := cmd.ExecuteC()
			if code := exitCodeFor(&bytes.Buffer{}, ran, err); code != 2 {
				t.Fatalf("exit code = %d (err %v), want 2", code, err)
			}
			if !strings.Contains(errOut.String(), `unknown provider "openai"; supported: anthropic`) {
				t.Errorf("stderr = %q; want the supported list", errOut.String())
			}
			if strings.Contains(errOut.String(), "Error:") {
				t.Errorf("cobra printed a duplicate error line: %q", errOut.String())
			}
		})
	}
	// A key pasted where the name belongs is not echoed.
	_, errOut, _ := runProviderCmd(t, "", "status", providerSentinel)
	assertNoSentinel(t, "status with a key as the provider", errOut)
}

// TestProviderClearKeychainFailureExitsNonZero: a keychain that fails in a way
// that may leave the entry makes clear exit non-zero.
func TestProviderClearKeychainFailureExitsNonZero(t *testing.T) {
	providerFixture(t)
	keyring.MockInitWithError(errors.New("the keychain refused the operation"))
	t.Cleanup(keyring.MockInit)
	_, _, err := runProviderCmd(t, "", "clear", "anthropic")
	if !errors.Is(err, errKeychainNotCleared) {
		t.Fatalf("clear with a failing keychain: err = %v, want errKeychainNotCleared", err)
	}
}

// TestProviderSetNoKeychainHasNoFileFallback: with no keychain, set fails and
// writes no plaintext copy.
func TestProviderSetNoKeychainHasNoFileFallback(t *testing.T) {
	path := providerFixture(t)
	keyring.MockInitWithError(errors.New("couldn't determine address of session bus"))
	t.Cleanup(keyring.MockInit)
	out, errOut, err := runProviderCmd(t, providerSentinel, "set", "anthropic")
	if err == nil || !strings.Contains(err.Error(), "ANTHROPIC_API_KEY") {
		t.Fatalf("set without a keychain: err = %v; want an error naming ANTHROPIC_API_KEY", err)
	}
	assertNoSentinel(t, "set without a keychain", out, errOut, err.Error())
	if _, serr := os.Stat(path); !errors.Is(serr, os.ErrNotExist) {
		t.Fatalf("set wrote the machine file: %v", serr)
	}
}

// TestProviderClearNoKeychainSucceeds: a host with no keychain service has
// nothing to clear there, so clear succeeds and says so.
func TestProviderClearNoKeychainSucceeds(t *testing.T) {
	providerFixture(t)
	keyring.MockInitWithError(errors.New("couldn't determine address of session bus"))
	t.Cleanup(keyring.MockInit)
	out, _, err := runProviderCmd(t, "", "clear", "anthropic", "--json")
	if err != nil {
		t.Fatalf("clear with no keychain: %v", err)
	}
	var c providerClearResult
	if err := json.Unmarshal([]byte(out), &c); err != nil || !c.NoKeychain || c.KeychainCleared {
		t.Fatalf("clear --json = %+v, %v; want noKeychain", c, err)
	}
	out, _, err = runProviderCmd(t, "", "clear", "anthropic")
	if err != nil || !strings.Contains(out, "This host has no OS keychain") {
		t.Fatalf("clear = %q, %v", out, err)
	}
}

func TestProviderClearEmptyAndStrayFileCopy(t *testing.T) {
	path := providerFixture(t)
	t.Setenv("ANTHROPIC_API_KEY", providerSentinel)
	out, errOut, err := runProviderCmd(t, "", "clear", "anthropic")
	if err != nil || !strings.Contains(out, "No stored anthropic API key to remove") {
		t.Fatalf("clear with nothing stored = %q, %v", out, err)
	}
	if !strings.Contains(errOut, "ANTHROPIC_API_KEY is still set") {
		t.Errorf("clear did not note the env var: %q", errOut)
	}
	assertNoSentinel(t, "clear", out, errOut)

	if err := os.WriteFile(path, []byte("provider:\n  anthropic:\n    api_key: sk-ant-stray\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, _, err = runProviderCmd(t, "", "clear", "anthropic", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var c providerClearResult
	if err := json.Unmarshal([]byte(out), &c); err != nil || !c.FileCleared || c.Path != path {
		t.Fatalf("clear --json = %+v, %v; want the stray file copy removed", c, err)
	}
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "sk-ant-stray") {
		t.Fatalf("the stray copy survived clear:\n%s", b)
	}
}

func TestProviderStatusKeychainUnavailable(t *testing.T) {
	providerFixture(t)
	keyring.MockInitWithError(errors.New("couldn't determine address of session bus"))
	t.Cleanup(keyring.MockInit)
	out, _, err := runProviderCmd(t, "", "status", "anthropic")
	if err != nil || !strings.Contains(out, "source: none") || !strings.Contains(out, "keychain: unavailable (") {
		t.Fatalf("status = %q, %v", out, err)
	}
	out, _, err = runProviderCmd(t, "", "status", "anthropic", "--json")
	var st providerStatus
	if err != nil || json.Unmarshal([]byte(out), &st) != nil || st.KeychainAvailable || st.KeychainError == "" {
		t.Fatalf("status --json = %q, %v", out, err)
	}
}

// assertScopeIntact checks the machine-tier scope after a toggle flip: the
// toggle reads back as `enabled`, and every other key of the block kept its
// value.
func assertScopeIntact(t *testing.T, enabled bool) {
	t.Helper()
	sc, err := config.MachineProviderKeyScope("anthropic")
	if err != nil || sc == nil {
		t.Fatalf("MachineProviderKeyScope = (%+v, %v); want the scope", sc, err)
	}
	if sc.Enabled != enabled {
		t.Fatalf("Enabled = %t, want %t", sc.Enabled, enabled)
	}
	if sc.BudgetUSD == nil || *sc.BudgetUSD != 200 || sc.Expires != "2027-01-12" || sc.Mode() != config.OnExhaustedFallback ||
		len(sc.UseFor.Repos) != 1 || sc.UseFor.Repos[0] != "acme/app" ||
		!sc.AllowsAdapter("claude") || !sc.AllowsAdapter("claude-sdk") {
		t.Fatalf("the flip clobbered the scope block: %+v", sc)
	}
}

// TestProviderToggleRoundTrip (#4232 AC 2): enable and disable flip
// provider.<name>.api_key.enabled in the machine tier without touching the
// rest of the scope block, and status reports the toggle.
func TestProviderToggleRoundTrip(t *testing.T) {
	path := providerFixture(t)
	blocked := "provider:\n  anthropic:\n    api_key:\n" +
		"      # the operator's own note\n" +
		"      use_for:\n        repos: [acme/app]\n        adapters: [claude, claude-sdk]\n" +
		"      budget_usd: 200\n      expires: 2027-01-12\n      on_exhausted: fallback\n"
	if err := os.WriteFile(path, []byte(blocked), 0o600); err != nil {
		t.Fatal(err)
	}

	out, errOut, err := runProviderCmd(t, "", "enable", "anthropic")
	if err != nil {
		t.Fatalf("enable: %v\n%s", err, errOut)
	}
	if !strings.Contains(out, "provider.anthropic.api_key.enabled = true") || !strings.Contains(out, path) {
		t.Errorf("enable output = %q", out)
	}
	assertScopeIntact(t, true)

	out, _, err = runProviderCmd(t, "", "status", "anthropic")
	if err != nil || !strings.Contains(out, "api-key toggle: on (provider.anthropic.api_key.enabled)") {
		t.Fatalf("status with the toggle on = %q, %v", out, err)
	}

	out, _, err = runProviderCmd(t, "", "enable", "anthropic", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var r providerToggleResult
	if err := json.Unmarshal([]byte(out), &r); err != nil || r.Provider != "anthropic" || !r.Enabled || r.Path != path {
		t.Fatalf("enable --json = %q, %v", out, err)
	}

	out, errOut, err = runProviderCmd(t, "", "disable", "anthropic")
	if err != nil {
		t.Fatalf("disable: %v\n%s", err, errOut)
	}
	if !strings.Contains(out, "provider.anthropic.api_key.enabled = false") {
		t.Errorf("disable output = %q", out)
	}
	assertScopeIntact(t, false)

	out, _, err = runProviderCmd(t, "", "status", "anthropic", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var st providerStatus
	if err := json.Unmarshal([]byte(out), &st); err != nil || st.Enabled || st.ScopeError != "" {
		t.Fatalf("status --json = %+v, %v", st, err)
	}
	out, _, err = runProviderCmd(t, "", "status", "anthropic")
	if err != nil || !strings.Contains(out, "api-key toggle: off") || !strings.Contains(out, "nightgauge auth provider enable anthropic") {
		t.Fatalf("status with the toggle off = %q, %v", out, err)
	}

	// The comment and every other key survived both flips.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"the operator's own note", "repos: [acme/app]", "adapters: [claude, claude-sdk]",
		"budget_usd: 200", "expires: 2027-01-12", "on_exhausted: fallback"} {
		if !strings.Contains(string(data), want) {
			t.Errorf("the machine file lost %q:\n%s", want, data)
		}
	}
}

// TestProviderToggleNotes: a flip with no stored key to gate earns the
// "no stored key" note, and a scope naming no repository earns the repos
// note; with both in place neither appears.
func TestProviderToggleNotes(t *testing.T) {
	path := providerFixture(t)

	_, errOut, err := runProviderCmd(t, "", "enable", "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(errOut, "no stored anthropic API key yet") || !strings.Contains(errOut, "names no repository yet") {
		t.Fatalf("enable notes = %q; want both", errOut)
	}

	if err := keyring.Set(keychain.Service, anthropicAccount, "sk-ant-toggle-notes-0123456789"); err != nil {
		t.Fatal(err)
	}
	scoped := "provider:\n  anthropic:\n    api_key:\n      use_for:\n        repos: [acme/app]\n      budget_usd: 5\n"
	if err := os.WriteFile(path, []byte(scoped), 0o600); err != nil {
		t.Fatal(err)
	}
	_, errOut, err = runProviderCmd(t, "", "enable", "anthropic")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(errOut, "Note:") {
		t.Fatalf("enable with a key and a scope noted: %q", errOut)
	}
	sc, serr := config.MachineProviderKeyScope("anthropic")
	if serr != nil || sc == nil || !sc.Enabled {
		t.Fatalf("MachineProviderKeyScope = (%+v, %v); want the enabled scope", sc, serr)
	}
}

func TestProviderArgEdgeCases(t *testing.T) {
	providerFixture(t)
	if _, _, err := runProviderCmd(t, "", "status"); err == nil || !strings.Contains(err.Error(), "anthropic") {
		t.Fatalf("status with no provider: err = %v; want the supported list", err)
	}
	long := strings.Repeat("a", maxProviderNameLen+1)
	_, errOut, _ := runProviderCmd(t, "", "status", long)
	if strings.Contains(errOut, long) || !strings.Contains(errOut, redactedProviderName) {
		t.Fatalf("an over-long provider name was echoed: %q", errOut)
	}
}
