package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/nightgauge/nightgauge/internal/keychain"
	"github.com/spf13/cobra"
)

// newProviderStore is the store every provider-key read and write goes
// through.
var newProviderStore = keychain.New

// exitUnknownProvider is the exit code of an unknown provider name.
const exitUnknownProvider = 2

// maxProviderNameLen is the longest argument echoed back as a provider name;
// anything longer, or with a character no name uses, may be a pasted key and
// is shown as redactedProviderName.
const (
	maxProviderNameLen   = 32
	redactedProviderName = "<redacted>"
)

func authProviderCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "provider",
		Short: "Store, inspect or clear a model-provider API key",
		Long: `Manages a model-provider API key in the OS keychain (service "nightgauge",
account "provider.<name>.api_key") — macOS Keychain, Windows Credential
Manager, or the Secret Service on Linux. There is no file fallback: on a host
with no keychain, set the provider's environment variable instead.

A provider key resolves in this order:
  1. the provider's environment variable (ANTHROPIC_API_KEY for anthropic)
  2. the OS keychain entry

Supported providers: ` + strings.Join(keychain.SupportedProviders(), ", ") + `.
The key is never printed. Storing a key does not yet change how runs
authenticate.`,
	}
	cmd.AddCommand(authProviderSetCmd(), authProviderStatusCmd(), authProviderClearCmd())
	return cmd
}

// providerArg validates the single provider argument before any stdin read.
// An unknown name prints the supported list and exits 2. A second argument
// is rejected without being quoted back: it may be the key.
func providerArg(cmd *cobra.Command, args []string) error {
	switch {
	case len(args) == 0:
		return fmt.Errorf("name a provider: %s", strings.Join(keychain.SupportedProviders(), ", "))
	case len(args) > 1:
		return errors.New("takes exactly one provider name; the key is read from stdin, never from arguments: " +
			"printf '%s' \"$KEY\" | nightgauge auth provider set <provider>")
	}
	if _, ok := keychain.LookupProvider(args[0]); !ok {
		fmt.Fprintf(cmd.ErrOrStderr(), "unknown provider %q; supported: %s\n",
			redactProviderName(args[0]), strings.Join(keychain.SupportedProviders(), ", "))
		cmd.SilenceErrors = true
		return verdictExit{code: exitUnknownProvider}
	}
	return nil
}

// redactProviderName keeps a key pasted where the provider name belongs out
// of the error: a name is short and has no characters a key would carry.
func redactProviderName(name string) string {
	if len(name) > maxProviderNameLen {
		return redactedProviderName
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return redactedProviderName
		}
	}
	return name
}

// providerSetResult is the `auth provider set --json` shape. It never carries
// the key.
type providerSetResult struct {
	Provider    string          `json:"provider"`
	Source      keychain.Source `json:"source"`
	Fingerprint string          `json:"fingerprint"`
}

func authProviderSetCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "set <provider>",
		Short: "Store a provider API key read from stdin in the OS keychain",
		Long: `Reads the provider's API key from stdin and stores it in the OS keychain. The
key is never accepted as an argument, because arguments are visible to every
process on the machine. At a terminal the key is read without echo. On a CI
host nothing is written: set the provider's environment variable in the job.`,
		Example:      `  printf '%s' "$ANTHROPIC_API_KEY" | nightgauge auth provider set anthropic`,
		Args:         providerArg,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, _ := keychain.LookupProvider(args[0])
			raw, err := readSecretInput(cmd, p.Name+" API key")
			if err != nil {
				return err
			}
			key, err := keychain.NormalizeProviderKey(raw)
			if err != nil {
				return err
			}
			res, err := newProviderStore().SetProviderKey(p, key)
			if err != nil {
				return fmt.Errorf("store %s API key: %w", p.Name, err)
			}
			if providerEnvSet(p.EnvVar) {
				fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s is set in this environment and takes precedence.\n", p.EnvVar)
			}
			out := cmd.OutOrStdout()
			if jsonOutput {
				return json.NewEncoder(out).Encode(providerSetResult{Provider: p.Name, Source: res.Source,
					Fingerprint: keychain.Fingerprint(key)})
			}
			fmt.Fprintf(out, "%s API key stored in the OS keychain (service %q, account %q).\n",
				p.Name, keychain.Service, keychain.ProviderAccount(p.Name))
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output where the key was stored as JSON")
	return cmd
}

// providerStatus is the `auth provider status --json` shape. It never carries
// the key.
type providerStatus struct {
	Provider          string          `json:"provider"`
	Source            keychain.Source `json:"source"`
	EnvVar            string          `json:"envVar"`
	Fingerprint       string          `json:"fingerprint,omitempty"`
	KeychainAvailable bool            `json:"keychainAvailable"`
	KeychainError     string          `json:"keychainError,omitempty"`
}

func authProviderStatusCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:          "status <provider>",
		Short:        "Print where a provider API key comes from, never the key",
		Args:         providerArg,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, _ := keychain.LookupProvider(args[0])
			res, err := newProviderStore().ResolveProviderKey(p)
			if err != nil {
				return fmt.Errorf("resolve %s API key: %w", p.Name, err)
			}
			st := providerStatus{Provider: p.Name, Source: res.Source, EnvVar: p.EnvVar,
				Fingerprint: keychain.Fingerprint(res.Value), KeychainAvailable: res.KeychainErr == nil}
			if res.KeychainErr != nil {
				st.KeychainError = res.KeychainErr.Error()
			}
			out := cmd.OutOrStdout()
			if jsonOutput {
				return json.NewEncoder(out).Encode(st)
			}
			fmt.Fprintf(out, "source: %s\n", st.Source)
			if st.Fingerprint != "" {
				fmt.Fprintf(out, "fingerprint: %s\n", st.Fingerprint)
			}
			if st.KeychainError != "" {
				fmt.Fprintf(out, "keychain: unavailable (%s)\n", st.KeychainError)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output as JSON")
	return cmd
}

// providerClearResult is the `auth provider clear --json` shape.
type providerClearResult struct {
	Provider        string `json:"provider"`
	KeychainCleared bool   `json:"keychainCleared"`
	FileCleared     bool   `json:"fileCleared"`
	Path            string `json:"path,omitempty"`
	KeychainError   string `json:"keychainError,omitempty"`
	// NoKeychain: the host has no keychain service, so nothing can remain
	// there and the command succeeds.
	NoKeychain bool `json:"noKeychain,omitempty"`
}

func authProviderClearCmd() *cobra.Command {
	var jsonOutput bool
	cmd := &cobra.Command{
		Use:   "clear <provider>",
		Short: "Delete a stored provider API key from the OS keychain",
		Long: `Deletes the provider's API key from the OS keychain (and any stray copy in the
machine-tier config file). Exits non-zero when the keychain timed out or
failed in a way that may leave an entry behind; a host with no keychain
service at all is not a failure.`,
		Args:         providerArg,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			p, _ := keychain.LookupProvider(args[0])
			removed, err := newProviderStore().Delete(keychain.ProviderAccount(p.Name))
			if err != nil {
				return fmt.Errorf("clear %s API key: %w", p.Name, err)
			}
			r := providerClearResult{Provider: p.Name, KeychainCleared: removed.Keychain, FileCleared: removed.MachineFile}
			if removed.MachineFile {
				r.Path = removed.Path
			}
			if removed.KeychainErr != nil {
				r.KeychainError = removed.KeychainErr.Error()
				r.NoKeychain = removed.NoKeychain
			}
			if providerEnvSet(p.EnvVar) {
				fmt.Fprintf(cmd.ErrOrStderr(), "Note: %s is still set in this environment.\n", p.EnvVar)
			}
			out := cmd.OutOrStdout()
			if jsonOutput {
				if encErr := json.NewEncoder(out).Encode(r); encErr != nil {
					return encErr
				}
			} else {
				if r.KeychainCleared {
					fmt.Fprintf(out, "Removed the %s API key from the OS keychain.\n", p.Name)
				}
				if r.FileCleared {
					fmt.Fprintf(out, "Removed %s from %s.\n", keychain.ProviderAccount(p.Name), r.Path)
				}
				if r.NoKeychain {
					fmt.Fprintf(out, "This host has no OS keychain (%s); nothing is stored there.\n", r.KeychainError)
				}
				if !r.KeychainCleared && !r.FileCleared && (r.KeychainError == "" || r.NoKeychain) {
					fmt.Fprintf(out, "No stored %s API key to remove.\n", p.Name)
				}
			}
			if removed.KeychainErr != nil && !removed.NoKeychain {
				return fmt.Errorf("%w (%v)", errKeychainNotCleared, removed.KeychainErr)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output what was removed as JSON")
	return cmd
}

// providerEnvSet reports whether the provider's environment variable is
// set (non-blank), the same test ResolveProviderKey applies.
func providerEnvSet(envVar string) bool {
	return strings.TrimSpace(os.Getenv(envVar)) != ""
}
