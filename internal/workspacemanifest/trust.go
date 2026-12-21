package workspacemanifest

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"unicode"

	"gopkg.in/yaml.v3"

	"github.com/nightgauge/nightgauge/internal/configpath"
)

// A sibling's manifest is committed content: any repository cloned beside a
// checkout can list `../victim` and so move the victim's workspace root (and
// with it the Action Center store key, #3495). RootOf therefore honours a
// sibling claim only on evidence the claiming repository cannot write:
//
//  1. both checkouts' git `origin` remotes name the same forge, host and
//     owner (see parseRemote for what "owner" means per forge);
//  2. the manifest root is listed in the machine config's
//     `workspace.trusted_roots`.
//
// Both come from places a clone's committed files never reach: each
// checkout's own `.git/config` (read with --local, the inherited git
// environment scrubbed, and only when the directory is the top level of its
// own repository) and the machine-tier config file. Any doubt fails closed: a
// remote URL form parseRemote does not recognise (a local path, file://,
// git://), a dot or empty path segment, or a directory that is not its own
// repository's top level yields an error, never an owner, and the refusal
// line names that reason (#3525).

// trustedRootsKey is the machine-tier key; internal/config.MachineTierKeys
// registers the same dotted path.
const trustedRootsKey = "workspace.trusted_roots"

// refusalLog receives the once-per-pair refusal notice; tests swap it.
var refusalLog io.Writer = os.Stderr

// refusedClaims dedupes refusal notices per (root, checkout) per process.
var refusedClaims sync.Map

// siblingClaimTrusted reports whether the canonical sibling root may claim
// the canonical checkout and, when it may not, why. trustedRoots is the
// machine config's trusted roots, resolved once per RootOf call; checkout
// reads the checkout's origin, and RootOf memoises it so it runs at most once
// and only when a claim is not settled by trustedRoots.
func siblingClaimTrusted(root string, trustedRoots []string,
	checkout func() (remoteOwner, error)) (bool, string) {
	if slices.Contains(trustedRoots, root) {
		return true, ""
	}
	checkoutOwner, checkoutErr := checkout()
	if checkoutErr != nil {
		return false, "checkout: " + checkoutErr.Error()
	}
	rootOwner, err := originOwner(root)
	if err != nil {
		return false, "sibling: " + err.Error()
	}
	if !sameOwner(rootOwner, checkoutOwner) {
		return false, fmt.Sprintf("their git origins name different owners (%q vs %q)",
			rootOwner, checkoutOwner)
	}
	return true, ""
}

// Forge kinds. The kind is part of the owner identity, so an owner parsed by
// one forge's rule never compares equal to one parsed by another's.
const (
	forgeAzureDevOps     = "azure-devops"
	forgeBitbucketServer = "bitbucket-server"
	forgeGeneric         = "generic"
)

// remoteOwner is a forge kind, lowercased host and lowercased owner. The zero
// value is "unknown" and never equals a known owner under sameOwner.
type remoteOwner struct {
	forge, host, owner string
}

func (o remoteOwner) String() string { return o.forge + " " + o.host + "/" + o.owner }

// sameOwner reports whether a and b are both known and name the same forge
// kind, host and owner.
func sameOwner(a, b remoteOwner) bool {
	return a.owner != "" && b.owner != "" && a == b
}

// logRefusedClaim writes the refusal, with its reason, once per (root,
// checkout) pair.
func logRefusedClaim(root, checkout, reason string) {
	if _, seen := refusedClaims.LoadOrStore([2]string{root, checkout}, struct{}{}); seen {
		return
	}
	fmt.Fprintf(refusalLog,
		"workspacemanifest: ignoring %q's manifest claim on %q: %s, and the root is not in %s\n",
		root, checkout, reason, trustedRootsKey)
}

// originOwners memoises originOwner per canonical directory for the life of
// the process (#4268): RootOf runs on every workspace store resolution. The
// accepted trade-off is that a re-pointed origin is not seen until the process
// restarts; trusted_roots and manifests stay uncached and take effect at once.
// Every answer git gives is cached, including the reason a directory has no
// owner, so a refused claim does not re-exec git; a failure to run git at all
// is not.
var originOwners sync.Map // canonical dir -> originAnswer

// originAnswer is one memoised readOriginOwner result.
type originAnswer struct {
	owner remoteOwner
	err   error
}

// originOwner returns the memoised owner of dir's own `origin` remote, or the
// memoised reason there is none.
func originOwner(dir string) (remoteOwner, error) {
	if v, ok := originOwners.Load(dir); ok {
		a := v.(originAnswer)
		return a.owner, a.err
	}
	owner, ran, err := readOriginOwner(dir)
	if !ran {
		return owner, err
	}
	v, _ := originOwners.LoadOrStore(dir, originAnswer{owner, err})
	a := v.(originAnswer)
	return a.owner, a.err
}

// readOriginOwner returns the owner of dir's own `origin` remote, or an error
// saying why there is none. dir must be the top level of its own repository:
// git discovers upward, so a plain directory inside another repository would
// otherwise report that repository's origin. Discovery is bounded by
// GIT_CEILING_DIRECTORIES at dir's parent and the result compared with dir.
// The origin is read from dir's repository config alone (--local), so no
// hooks run, and the git environment variables that would redirect git to
// another repository or inject a value (GIT_DIR from a hook, GIT_CONFIG_*
// pairs, an inherited ceiling) are dropped. ran is false when git itself did
// not run to an exit status, so the error is not an answer about dir.
func readOriginOwner(dir string) (owner remoteOwner, ran bool, err error) {
	env := append(scrubGitEnv(os.Environ()), "GIT_CEILING_DIRECTORIES="+filepath.Dir(dir))
	top := exec.Command("git", "-C", dir, "rev-parse", "--show-toplevel")
	top.Env = env
	out, err := top.Output()
	if err != nil {
		if exitErr := (*exec.ExitError)(nil); errors.As(err, &exitErr) {
			return remoteOwner{}, true, fmt.Errorf("%s is not a git repository", dir)
		}
		return remoteOwner{}, false, fmt.Errorf("%s: running git: %w", dir, err)
	}
	if canonicalPath(strings.TrimSpace(string(out))) != canonicalPath(dir) {
		return remoteOwner{}, true, fmt.Errorf("%s is not the top level of its own git repository", dir)
	}
	get := exec.Command("git", "-C", dir, "config", "--local", "--get", "remote.origin.url")
	get.Env = env
	out, err = get.Output()
	if err != nil {
		// git config --get exits 1 exactly when the key is unset.
		exitErr := (*exec.ExitError)(nil)
		ran := errors.As(err, &exitErr)
		if ran && exitErr.ExitCode() == 1 {
			return remoteOwner{}, true, fmt.Errorf("%s has no origin remote", dir)
		}
		return remoteOwner{}, ran, fmt.Errorf("%s: reading origin: %w", dir, err)
	}
	o, err := parseRemote(strings.TrimSpace(string(out)))
	if err != nil {
		return remoteOwner{}, true, fmt.Errorf("%s: %w", dir, err)
	}
	return o, true, nil
}

func scrubGitEnv(env []string) []string {
	kept := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		switch {
		case k == "GIT_DIR", k == "GIT_WORK_TREE", k == "GIT_COMMON_DIR",
			k == "GIT_CEILING_DIRECTORIES", k == "GIT_DISCOVERY_ACROSS_FILESYSTEM",
			strings.HasPrefix(k, "GIT_CONFIG_"):
			continue
		}
		kept = append(kept, kv)
	}
	return kept
}

// parseRemote extracts the forge kind, host and owner from
// https://host/path, http://, ssh://[user@]host[:port]/path and
// user@host:path. One trailing `/` (and the `/` of user@host:/path) is
// dropped; every path
// segment is then percent-decoded, and a bad escape, an empty segment, a
// decoded `.` or `..`, or a decoded `/` is an error, so `acme/../evil` cannot
// pass for owner `acme`. The owner is then:
//
//   - Azure DevOps (forge azure-devops, host normalised to dev.azure.com):
//     the organisation, from dev.azure.com/<org>/<project>/_git/<repo>,
//     ssh.dev.azure.com:v3/<org>/<project>/<repo> (also vs-ssh.visualstudio.com)
//     or <org>.visualstudio.com/[<collection>/]<project>/_git/<repo>;
//   - Bitbucket Server (forge bitbucket-server), recognised by path shape on
//     any host: the context path and project key, from
//     [<context>/]scm/<project>/<repo> (owner `<project>` or
//     `<context>/<project>`);
//   - any other host (forge generic): every segment before the repository
//     name, so a nested namespace (gitlab.com/group/sub/repo) is group/sub
//     and a two-segment URL (GitHub, Bitbucket Cloud) is its first segment.
//
// A URL that does not fit its forge's shape is an error. Errors name the URL
// with its userinfo, query and fragment removed, since they are logged.
func parseRemote(rawURL string) (remoteOwner, error) {
	o, err := parseRemoteURL(rawURL)
	if err != nil {
		return remoteOwner{}, fmt.Errorf("origin URL %q %w", redactURL(rawURL), err)
	}
	return o, nil
}

// redactURL drops the userinfo (a token in https://user:token@host/…), query
// and fragment from a remote URL before it is logged.
func redactURL(raw string) string {
	if i := strings.IndexAny(raw, "?#"); i >= 0 {
		raw = raw[:i]
	}
	scheme, rest, hasScheme := strings.Cut(raw, "://")
	sep := "/"
	if !hasScheme {
		rest, sep = raw, ":" // scp-like user@host:path
	}
	authority, path, hasPath := strings.Cut(rest, sep)
	if at := strings.LastIndexByte(authority, '@'); at >= 0 {
		authority = authority[at+1:]
	}
	out := authority
	if hasPath {
		out += sep + path
	}
	if hasScheme {
		out = scheme + "://" + out
	}
	return out
}

func parseRemoteURL(rawURL string) (remoteOwner, error) {
	// git ends a URL's authority at '?' or '#', while the split below ends it
	// at the first '/'; a query, fragment or control character would let the
	// two disagree about the host, so any of them fails closed.
	if strings.ContainsAny(rawURL, "?#") || strings.ContainsFunc(rawURL, unicode.IsControl) {
		return remoteOwner{}, errors.New("has a query, fragment or control character")
	}
	var host, rest string
	switch {
	case strings.HasPrefix(rawURL, "https://"), strings.HasPrefix(rawURL, "http://"),
		strings.HasPrefix(rawURL, "ssh://"):
		_, rest, _ = strings.Cut(rawURL, "://")
		slash := strings.IndexByte(rest, '/')
		if slash < 0 {
			return remoteOwner{}, errors.New("has no path")
		}
		host, rest = rest[:slash], rest[slash+1:]
		if at := strings.LastIndexByte(host, '@'); at >= 0 {
			host = host[at+1:]
		}
		if strings.HasPrefix(host, "[") {
			return remoteOwner{}, errors.New("names an IP literal host")
		}
		if colon := strings.IndexByte(host, ':'); colon >= 0 {
			host = host[:colon]
		}
	case !strings.HasPrefix(rawURL, "/") && strings.Contains(rawURL, "@") &&
		strings.Contains(rawURL, ":") && !strings.Contains(rawURL, "://"):
		at := strings.IndexByte(rawURL, '@')
		i := strings.IndexByte(rawURL[at:], ':')
		if i < 0 {
			return remoteOwner{}, errors.New("is not a recognised remote form")
		}
		colon := at + i
		// A leading '/' is git's absolute-path scp form, not an empty segment.
		host, rest = rawURL[at+1:colon], strings.TrimPrefix(rawURL[colon+1:], "/")
	default:
		return remoteOwner{}, errors.New("is not a recognised remote form")
	}
	if host == "" {
		return remoteOwner{}, errors.New("has no host")
	}
	host = strings.ToLower(host)
	trimmed := strings.TrimSuffix(rest, "/")
	if trimmed == "" {
		return remoteOwner{}, errors.New("has no owner")
	}
	parts := strings.Split(trimmed, "/")
	for i, seg := range parts {
		dec, err := url.PathUnescape(seg)
		if err != nil || dec == "" || dec == "." || dec == ".." || strings.Contains(dec, "/") ||
			strings.ContainsFunc(dec, unicode.IsControl) {
			return remoteOwner{}, errors.New("has an invalid, dot or empty path segment")
		}
		parts[i] = strings.ToLower(dec)
	}
	if o, ok, err := parseAzureDevOps(host, parts); ok {
		return o, err
	}
	if n := len(parts); n >= 3 && parts[n-3] == "scm" {
		owner := strings.Join(append(slices.Clone(parts[:n-3]), parts[n-2]), "/")
		return remoteOwner{forgeBitbucketServer, host, owner}, nil
	}
	if len(parts) < 2 {
		return remoteOwner{}, errors.New("has no owner")
	}
	return remoteOwner{forgeGeneric, host, strings.Join(parts[:len(parts)-1], "/")}, nil
}

// parseAzureDevOps applies the Azure DevOps owner rule when host is an Azure
// DevOps host (ok true); a path that does not fit the host's shape is an error.
func parseAzureDevOps(host string, parts []string) (o remoteOwner, ok bool, err error) {
	const azure = "dev.azure.com"
	bad := errors.New("is not an Azure DevOps repository path")
	n := len(parts)
	switch {
	case host == azure:
		if n != 4 || parts[2] != "_git" {
			return remoteOwner{}, true, bad
		}
		return remoteOwner{forgeAzureDevOps, azure, parts[0]}, true, nil
	case host == "ssh.dev.azure.com", host == "vs-ssh.visualstudio.com":
		if n != 4 || parts[0] != "v3" {
			return remoteOwner{}, true, bad
		}
		return remoteOwner{forgeAzureDevOps, azure, parts[1]}, true, nil
	case strings.HasSuffix(host, ".visualstudio.com"):
		org := strings.TrimSuffix(host, ".visualstudio.com")
		if org == "" || strings.Contains(org, ".") || (n != 3 && n != 4) || parts[n-2] != "_git" {
			return remoteOwner{}, true, bad
		}
		return remoteOwner{forgeAzureDevOps, azure, org}, true, nil
	}
	return remoteOwner{}, false, nil
}

// machineTrustedRoots reads workspace.trusted_roots from the machine config
// file alone: a merged config would let a committed project config trust
// itself. Relative entries are skipped; a missing or unparseable file yields
// none.
func machineTrustedRoots() []string {
	path, err := configpath.MachineConfigPath()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var cfg struct {
		Workspace struct {
			TrustedRoots []string `yaml:"trusted_roots"`
		} `yaml:"workspace"`
	}
	if yaml.Unmarshal(data, &cfg) != nil {
		return nil
	}
	roots := make([]string, 0, len(cfg.Workspace.TrustedRoots))
	for _, r := range cfg.Workspace.TrustedRoots {
		if filepath.IsAbs(r) {
			roots = append(roots, canonicalPath(r))
		}
	}
	return roots
}
