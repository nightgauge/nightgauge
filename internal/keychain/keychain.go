// Package keychain stores Nightgauge credentials in the operating system's
// credential store — macOS Keychain, Windows Credential Manager, or the
// Secret Service on Linux — and falls back to the 0600 machine-tier config
// file on a host that has none (a headless CI runner, a container, an SSH
// session with a locked login keychain).
//
// # The entry contract
//
// Every entry lives under the fixed service name [Service]. The account name
// is the credential's dotted machine-tier config path, so the fallback file
// and the keychain address a credential by the same string. The VS Code
// extension does not open the keychain itself: it pipes the key to
// `nightgauge auth license set`, so this package is the only writer and
// reader of the entry. The strings are pinned by tests on both sides; change
// them in both places or not at all.
//
// On macOS the stored value carries go-keyring's `go-keyring-base64:` prefix
// (the library encodes every value so non-ASCII survives the `security`
// tool). Read the entry through this package, not through `security`.
//
// # License-key resolution
//
// [Store.ResolveLicenseKey] is the one resolution the CLI and the daemon use,
// highest precedence first:
//
//  1. the NIGHTGAUGE_LICENSE_KEY environment variable ([SourceEnv]);
//  2. the keychain entry ([SourceKeychain]);
//  3. platform.license_key in the machine-tier config file
//     ([SourceMachineFile]).
//
// No value is ever logged; a [Result] carries the value for the caller and a
// source label for everything else.
//
// # Model-provider API keys
//
// A model-provider API key (ADR-024 § 5, amended by #3850) lives only in the
// keychain, account `provider.<name>.api_key` ([ProviderAccount]), written by
// `nightgauge auth provider set` on stdin. Unlike the license key it never
// falls back to the machine-tier file: a plaintext model key on disk is what
// storing it in the keychain exists to avoid. [Store.ResolveProviderKey]
// reads the provider's environment variable first, then the keychain entry.
// The supported providers are the rows of the provider table
// ([SupportedProviders]).
//
// # CI hosts
//
// When `CI=true`, [Store.Set] refuses to write anywhere (ADR-024 § 5): a
// self-hosted runner shared between jobs would otherwise carry one job's key
// into the next. Credentials in CI come from the environment.
//
// # Threat model
//
// The keychain protects a credential from other OS users, from backups and
// sync of plain files, and from commits. It does not protect it from code
// running as the same user: an item created through macOS's `security` tool
// (which go-keyring uses) can be read back by any same-user process running
// `/usr/bin/security` without a prompt, and pipeline agents are same-user
// processes. The license key is therefore per device and revocable.
package keychain

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/zalando/go-keyring"
	"golang.org/x/crypto/scrypt"
)

const (
	// Service is the keychain service name every Nightgauge entry uses.
	Service = "nightgauge"
	// AccountLicenseKey is the account name of the platform license key. It is
	// also the key's dotted path in the machine-tier config file.
	AccountLicenseKey = "platform.license_key"
	// EnvLicenseKey is the environment variable that overrides every stored
	// license key.
	EnvLicenseKey = "NIGHTGAUGE_LICENSE_KEY"
)

// Source says where a credential came from.
type Source string

const (
	SourceEnv         Source = "env"
	SourceKeychain    Source = "keychain"
	SourceMachineFile Source = "machine-file"
	SourceNone        Source = "none"
)

// defaultTimeout bounds each keychain call. On Linux the Secret Service is
// reached over D-Bus, and a host without a session bus can stall rather than
// fail; gh bounds the same calls the same way.
const defaultTimeout = 3 * time.Second

// backend is the subset of go-keyring the store needs.
type backend interface {
	Get(service, account string) (string, error)
	Set(service, account, value string) error
	Delete(service, account string) error
}

// libraryBackend delegates to go-keyring's package-level provider, which
// keyring.MockInit replaces with an in-memory store in tests.
type libraryBackend struct{}

func (libraryBackend) Get(s, a string) (string, error) { return keyring.Get(s, a) }
func (libraryBackend) Set(s, a, v string) error        { return keyring.Set(s, a, v) }
func (libraryBackend) Delete(s, a string) error        { return keyring.Delete(s, a) }

// Store reads and writes Nightgauge credentials.
type Store struct {
	backend backend
	timeout time.Duration
	getenv  func(string) string
}

// New returns a store backed by the OS keychain.
func New() *Store {
	return &Store{backend: libraryBackend{}, timeout: defaultTimeout, getenv: os.Getenv}
}

// Result is the outcome of a read or write. Value is set only by reads.
type Result struct {
	Value  string
	Source Source
	// Path is the machine-tier file when Source is SourceMachineFile, and the
	// file a plaintext copy was removed from when RemovedFileCopy is true.
	Path string
	// KeychainErr is non-nil when the keychain could not be used and the
	// machine-tier file was used instead; it says why. It never contains the
	// credential.
	KeychainErr error
	// RemovedFileCopy reports that a keychain write also removed a plaintext
	// copy from the machine-tier file; FileCleanupErr says why it could not.
	RemovedFileCopy bool
	FileCleanupErr  error
}

// ErrTimeout reports a keychain call that did not return in time. A write
// that times out may still complete (a macOS unlock prompt can be answered
// later), so it is never followed by a plaintext fallback.
var ErrTimeout = errors.New("the OS keychain did not respond")

// fingerprintSalt domain-separates the fingerprint KDF. Changing it (or any
// scrypt parameter below) changes every fingerprint: bump the version and the
// extension's sync-record key together.
const fingerprintSalt = "nightgauge/license-fingerprint/v1"

// Fingerprint is a non-reversible identifier of a key: the first 12 hex
// characters of scrypt(key, fingerprintSalt, N=32768, r=8, p=1, 32 bytes). It
// lets two holders of a key compare copies without either printing the key,
// and a slow KDF makes an offline guess against a printed or stored
// fingerprint expensive whatever the key's entropy. The VS Code extension
// computes the same function (licenseKeychainBridge.ts).
func Fingerprint(key string) string {
	if key == "" {
		return ""
	}
	sum, err := scrypt.Key([]byte(key), []byte(fingerprintSalt), 32768, 8, 1, 32)
	if err != nil {
		return "" // unreachable: the parameters are valid constants
	}
	return hex.EncodeToString(sum)[:12]
}

// call runs fn with the store's timeout. A call that overruns is abandoned:
// its goroutine finishes (or not) on its own, and the caller falls back.
func (s *Store) call(fn func() (string, error)) (string, error) {
	type outcome struct {
		v   string
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		v, err := fn()
		ch <- outcome{v, err}
	}()
	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	select {
	case o := <-ch:
		return o.v, o.err
	case <-timer.C:
		return "", fmt.Errorf("%w within %s", ErrTimeout, s.timeout)
	}
}

// Get returns the credential stored for account: the keychain entry when
// there is one, otherwise the machine-tier file's value. Source is SourceNone
// when neither holds it. An error means the machine-tier file could not be
// read; an unusable keychain is reported in Result.KeychainErr instead.
func (s *Store) Get(account string) (Result, error) {
	v, err := s.call(func() (string, error) { return s.backend.Get(Service, account) })
	if err == nil && v != "" {
		return Result{Value: v, Source: SourceKeychain}, nil
	}
	var res Result
	if err != nil && !errors.Is(err, keyring.ErrNotFound) {
		res.KeychainErr = err
	}
	value, path, ferr := config.ReadMachineString(account)
	if ferr != nil {
		res.Source = SourceNone
		return res, ferr
	}
	if value == "" {
		res.Source = SourceNone
		return res, nil
	}
	res.Value, res.Source, res.Path = value, SourceMachineFile, path
	return res, nil
}

// Set stores value for account in the keychain and removes any plaintext copy
// from the machine-tier file, so a rotated key never leaves the old one on
// disk. When the keychain answers that it cannot be used (no Secret Service,
// no D-Bus, a locked keychain that refuses interaction) it writes the
// machine-tier file instead (mode 0600, never through a symlink) and returns
// Source SourceMachineFile with the reason in KeychainErr. A keychain that
// does not answer in time is an error, not a fallback: the abandoned write can
// still land, and a second copy on disk is what the keychain exists to avoid.
//
// On a CI host (`CI=true`) it writes nothing, neither to the keychain nor to
// the machine-tier file, and returns an error wrapping
// config.ErrCredentialWriteInCI (ADR-024 § 5): a runner shared between jobs
// would otherwise hand one job's key to the next.
func (s *Store) Set(account, value string) (Result, error) {
	if value == "" {
		return Result{}, errors.New("refusing to store an empty value")
	}
	if config.CIHost(s.getenv) {
		hint := ""
		if account == AccountLicenseKey {
			hint = "; set " + EnvLicenseKey + " in the job's environment"
		}
		return Result{}, fmt.Errorf("%w%s", config.ErrCredentialWriteInCI, hint)
	}
	_, err := s.call(func() (string, error) { return "", s.backend.Set(Service, account, value) })
	if err == nil {
		res := Result{Source: SourceKeychain}
		old, path, rerr := config.ReadMachineString(account)
		switch {
		case rerr != nil:
			res.FileCleanupErr = rerr
		case old != "":
			if _, werr := config.WriteMachinePrivateValue(account, ""); werr != nil {
				res.FileCleanupErr = werr
			} else {
				res.RemovedFileCopy, res.Path = true, path
			}
		}
		return res, nil
	}
	if errors.Is(err, ErrTimeout) {
		return Result{KeychainErr: err}, fmt.Errorf("%w; the key was not written anywhere else. "+
			"If the keychain asked to be unlocked, unlock it and run the command again", err)
	}
	if errors.Is(err, keyring.ErrSetDataTooBig) {
		return Result{}, err
	}
	path, werr := config.WriteMachinePrivateValue(account, value)
	if werr != nil {
		return Result{KeychainErr: err}, fmt.Errorf("keychain unavailable (%v) and the machine-tier fallback failed: %w", err, werr)
	}
	return Result{Source: SourceMachineFile, Path: path, KeychainErr: err}, nil
}

// Removed reports what Delete removed.
type Removed struct {
	Keychain    bool
	MachineFile bool
	Path        string
	// KeychainErr is non-nil when the keychain could not be used.
	KeychainErr error
	// NoKeychain reports that KeychainErr means this host has no keychain
	// service at all (no backend, no D-Bus session, no Secret Service), so
	// no entry can exist. Otherwise (a timeout or an unexpected error) an
	// entry may remain.
	NoKeychain bool
}

// noKeychainMarkers are the error texts of a host with no keychain service:
// no D-Bus session bus, no Secret Service on it, or no backend binary.
var noKeychainMarkers = []string{
	"couldn't determine address of session bus",
	"org.freedesktop.DBus.Error.ServiceUnknown",
	"org.freedesktop.secrets was not provided",
	"dbus-launch",
}

// IsNoKeychain reports whether err says the host has no keychain service, as
// opposed to a keychain that timed out or failed in a way that may leave an
// entry behind.
func IsNoKeychain(err error) bool {
	if err == nil || errors.Is(err, ErrTimeout) {
		return false
	}
	if errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) || errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	msg := err.Error()
	for _, m := range noKeychainMarkers {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// Delete removes account from the keychain and from the machine-tier file, so
// no stored copy survives. Deleting what is not there is not an error.
func (s *Store) Delete(account string) (Removed, error) {
	var out Removed
	_, err := s.call(func() (string, error) { return "", s.backend.Delete(Service, account) })
	switch {
	case err == nil:
		out.Keychain = true
	case !errors.Is(err, keyring.ErrNotFound):
		out.KeychainErr = err
		out.NoKeychain = IsNoKeychain(err)
	}
	value, path, ferr := config.ReadMachineString(account)
	out.Path = path
	if ferr != nil {
		return out, ferr
	}
	if value != "" {
		if _, werr := config.WriteMachinePrivateValue(account, ""); werr != nil {
			return out, werr
		}
		out.MachineFile = true
	}
	return out, nil
}

// ResolveLicenseKey resolves the platform license key: the environment
// variable, then the keychain entry, then the machine-tier file. The
// environment is always consulted first, which is the order ADR-024 § 5
// requires on a CI host.
func (s *Store) ResolveLicenseKey() (Result, error) {
	if v := strings.TrimSpace(s.getenv(EnvLicenseKey)); v != "" {
		return Result{Value: v, Source: SourceEnv}, nil
	}
	return s.Get(AccountLicenseKey)
}

// NormalizeLicenseKey trims surrounding whitespace and rejects a value that is
// empty or is not a single printable token. The error never quotes the input.
func NormalizeLicenseKey(raw string) (string, error) {
	return normalizeToken(raw, "license key")
}

// NormalizeProviderKey applies the same rule to a model-provider API key.
func NormalizeProviderKey(raw string) (string, error) {
	return normalizeToken(raw, "API key")
}

// normalizeToken trims raw and requires one printable token; label names the
// credential in the error, which never quotes the input.
func normalizeToken(raw, label string) (string, error) {
	key := strings.TrimSpace(raw)
	if key == "" {
		return "", fmt.Errorf("no %s on stdin", label)
	}
	for _, r := range key {
		if unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return "", fmt.Errorf("the %s must be a single token with no spaces or control characters", label)
		}
	}
	return key, nil
}

// Provider is a model provider whose API key Nightgauge can store.
type Provider struct {
	// Name is the provider's command-line name and the middle segment of its
	// keychain account.
	Name string
	// EnvVar is the environment variable that overrides the stored key.
	EnvVar string
}

// providers is the supported-provider table, in display order. Adding a
// provider is one row.
var providers = []Provider{
	{Name: "anthropic", EnvVar: "ANTHROPIC_API_KEY"},
}

// SupportedProviders returns the supported provider names in table order.
func SupportedProviders() []string {
	names := make([]string, len(providers))
	for i, p := range providers {
		names[i] = p.Name
	}
	return names
}

// LookupProvider returns the provider named name.
func LookupProvider(name string) (Provider, bool) {
	for _, p := range providers {
		if p.Name == name {
			return p, true
		}
	}
	return Provider{}, false
}

// ProviderAccount is the keychain account of a provider's API key,
// `provider.<name>.api_key`.
func ProviderAccount(name string) string {
	return "provider." + name + ".api_key"
}

// SetProviderKey stores a provider's API key in the keychain and nowhere
// else. On a CI host it writes nothing and returns an error wrapping
// config.ErrCredentialWriteInCI that names the provider's environment
// variable. A keychain that is unavailable or does not answer in time is an
// error: there is no machine-tier fallback for a provider key.
func (s *Store) SetProviderKey(p Provider, key string) (Result, error) {
	if key == "" {
		return Result{}, errors.New("refusing to store an empty value")
	}
	if config.CIHost(s.getenv) {
		return Result{}, fmt.Errorf("%w; set %s in the job's environment", config.ErrCredentialWriteInCI, p.EnvVar)
	}
	account := ProviderAccount(p.Name)
	_, err := s.call(func() (string, error) { return "", s.backend.Set(Service, account, key) })
	switch {
	case err == nil:
		return Result{Source: SourceKeychain}, nil
	case errors.Is(err, ErrTimeout):
		return Result{KeychainErr: err}, fmt.Errorf("%w; the key was not written anywhere else. "+
			"If the keychain asked to be unlocked, unlock it and run the command again", err)
	case IsNoKeychain(err):
		return Result{KeychainErr: err}, fmt.Errorf("no OS keychain on this host (%w); set %s in the environment instead", err, p.EnvVar)
	default:
		return Result{KeychainErr: err}, fmt.Errorf("the OS keychain refused the write (%w); the key was not stored. "+
			"Set %s in the environment instead", err, p.EnvVar)
	}
}

// ResolveProviderKey resolves a provider's API key: its environment variable,
// then the keychain entry. It never reads the machine-tier file. A keychain
// that cannot be used yields SourceNone with the reason in KeychainErr.
func (s *Store) ResolveProviderKey(p Provider) (Result, error) {
	if v := strings.TrimSpace(s.getenv(p.EnvVar)); v != "" {
		return Result{Value: v, Source: SourceEnv}, nil
	}
	account := ProviderAccount(p.Name)
	v, err := s.call(func() (string, error) { return s.backend.Get(Service, account) })
	switch {
	case err == nil && v != "":
		return Result{Value: v, Source: SourceKeychain}, nil
	case err != nil && !errors.Is(err, keyring.ErrNotFound):
		return Result{Source: SourceNone, KeychainErr: err}, nil
	default:
		return Result{Source: SourceNone}, nil
	}
}
