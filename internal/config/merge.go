package config

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"

	yaml "gopkg.in/yaml.v3"

	"github.com/nightgauge/nightgauge/internal/configpath"
)

// errConfigNotFound is the sentinel returned when a tier file is absent.
// Callers treat this as "skip this tier" rather than a hard error.
var errConfigNotFound = errors.New("config file not found")

// MachineTierKeys lists the dotted YAML key paths that belong to the
// machine tier (~/.nightgauge/config.yaml) per
// docs/SETTINGS_ARCHITECTURE.md. Presence of any of these keys in the
// project YAML (.nightgauge/config.yaml) shadows a developer's
// machine setting and is almost always a mistake — the loader emits a
// startup warning in that case.
//
// Updated for #3641 (autonomous policy reclassification): autonomy
// preferences must be Machine-tier so they apply consistently across
// git worktrees, where the per-workspace-folder runtime memento is
// invisible to spawned binaries.
//
// Each entry is a dotted path matching the YAML schema (snake_case).
// The check is structural — a path matches when every segment exists
// in the project YAML's mapping nodes.
var MachineTierKeys = []string{
	"github_user",
	"github_auth",
	"notifications.discord.enabled",
	"lm_studio",
	// opencode is the OpenCode adapter's block (ADR-022 § 7): the binary,
	// the model server's URL and loaded limits, and the opt-in into the
	// operator's own OpenCode config. LoadOpenCodeConfig reads it from the
	// machine tier alone and refuses a committed project declaration.
	"opencode",
	"autonomous.enabled_repos",
	// autonomous.allow_self_repo is a per-machine safety opt-out (#292):
	// which binary is "self" is a property of the machine's checkout, and
	// the hazard it accepts is machine-local. Same tier as enabled_repos.
	"autonomous.allow_self_repo",
	"ui.core.adapter",
	"ui.core.default_model",
	"ui.core.fallback_model",
	"ui.core.auth_provider",
	"platform",
	// autonomous.repositories.* — every entry in the map counts; handled
	// specially in warnMachineKeysInProjectYAML.
	//
	// Note: autonomous.max_concurrent is intentionally NOT here. It is
	// already deprecated in favor of pipeline.max_concurrent (see
	// docs/DEPRECATIONS.md) — adding it as a machine-tier key would steer
	// users toward a setting they should be removing entirely.
	"pipeline.max_concurrent",
	// concurrency is the scheduler's capacity policy, owned by the machine
	// tier (#2510): how many pipelines a box runs is a property of the box.
	"concurrency",
	// users is the inbound-auth identity map (#2510); a repo must not supply it.
	"users",
	// Log retention caps (ADR-024 § 11, #2029): how much disk a machine gives
	// its logs is a property of the machine, read by internal/logretention
	// from this tier alone.
	"pipeline.logs.max_size_mb",
	"pipeline.logs.max_age_days",
	// workspace.trusted_roots lets a sibling manifest claim a checkout whose
	// origin owner differs (#3495). internal/workspacemanifest reads it from
	// this tier alone: a committed file must not grant that trust.
	"workspace.trusted_roots",
	// hooks.allow_branch_force_delete lets `git branch -D` past the workflow
	// gate (#4284). config.MachineAllowsBranchForceDelete reads it from this
	// tier alone: a committed file must not loosen the operator's gate.
	"hooks.allow_branch_force_delete",
}

// machineConfigPathHook lets tests override the resolved machine-tier path;
// nil means defaultMachineConfigPath. It is atomic because a reader can run
// on another goroutine (a doctor check, a watcher) while a test swaps it.
var machineConfigPathHook atomic.Pointer[func() (string, error)]

// machineConfigPathFn resolves the machine-tier path through the hook.
func machineConfigPathFn() (string, error) {
	if fn := machineConfigPathHook.Load(); fn != nil {
		return (*fn)()
	}
	return defaultMachineConfigPath()
}

// swapMachineConfigPath installs fn as the resolver and returns a cleanup
// that restores the previous one.
func swapMachineConfigPath(fn func() (string, error)) func() {
	prev := machineConfigPathHook.Swap(&fn)
	return func() { machineConfigPathHook.Store(prev) }
}

var machineGOOSFn = func() string { return runtime.GOOS }

func defaultMachineConfigPath() (string, error) {
	// The resolution order lives in internal/configpath so packages this one
	// imports (internal/github's gh-fallback warning) can name the same file.
	return configpath.ForGOOS(machineGOOSFn())
}

// MachineConfigPath returns the absolute path of the machine-tier config
// file (~/.nightgauge/config.yaml on POSIX). Exposed so external
// callers — e.g. the IPC server's hot-reload watcher — can resolve the
// same path the loader uses.
func MachineConfigPath() (string, error) {
	return machineConfigPathFn()
}

// MachineConfigDir returns the directory holding the machine-tier config file
// Load reads: the directory of MachineConfigPath.
//
// A child process given NIGHTGAUGE_CONFIG_HOME set to it reads the same
// machine tier as this process, whatever XDG_CONFIG_HOME it runs under. The
// opencode adapter moves XDG_CONFIG_HOME into a per-run root (ADR-022 § 8),
// and without this pin every nightgauge command a stage runs would lose the
// machine tier.
func MachineConfigDir() (string, error) {
	path, err := machineConfigPathFn()
	if err != nil {
		return "", err
	}
	return filepath.Dir(path), nil
}

// MachineConfigFile names the machine-tier config file Load reads, for a
// message that tells the operator where to put a value: MachineConfigPath.
// It follows NIGHTGAUGE_CONFIG_HOME and
// XDG_CONFIG_HOME, so a refusal never sends the operator to a file this
// process does not read. When the home directory cannot be resolved it
// returns ~/.nightgauge/config.yaml, the macOS default, as a hint.
func MachineConfigFile() string {
	path, err := machineConfigPathFn()
	if err != nil {
		return filepath.Join("~", ".nightgauge", "config.yaml")
	}
	return path
}

// SwapMachineConfigPathForTest replaces the resolver used by Load and
// MachineConfigPath with the supplied function. Returns a cleanup that
// restores the previous resolver. Intended only for tests in external
// packages; in-package tests call swapMachineConfigPath.
func SwapMachineConfigPathForTest(fn func() (string, error)) func() {
	return swapMachineConfigPath(fn)
}

// readMachineConfigBytes returns the raw bytes of the machine-tier YAML
// file, or (nil, errConfigNotFound) if it does not exist.
func readMachineConfigBytes() ([]byte, error) {
	path, err := machineConfigPathFn()
	if err != nil {
		// Home directory unresolvable — skip the tier silently.
		return nil, errConfigNotFound
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			// No fallback: the Linux ~/.nightgauge/config.yaml an older build
			// read is moved here by `nightgauge doctor --fix` (ADR-024 § 15).
			return nil, errConfigNotFound
		}
		return nil, fmt.Errorf("read machine config %q: %w", path, err)
	}
	return data, nil
}

// IsMachineConfigRoot reports whether workspaceRoot's .nightgauge directory
// holds machine-tier configuration rather than a project's, so its
// config.yaml must never load as the project tier (#2423). That is the case
// when <root>/.nightgauge/config.yaml is the machine-tier file itself (the
// macOS default, or wherever NIGHTGAUGE_CONFIG_HOME points), or when root is
// the home directory, whose ~/.nightgauge/config.yaml is the macOS machine
// file and the machine file an older Linux build read. Run from $HOME, the
// loader used to read the machine file twice, once as each tier, and warned
// that every machine-owned key shadowed itself.
func IsMachineConfigRoot(workspaceRoot string) bool {
	root, err := filepath.Abs(workspaceRoot)
	if err != nil {
		return false
	}
	if home, herr := os.UserHomeDir(); herr == nil && home != "" && sameDir(root, home) {
		return true
	}
	machine, merr := machineConfigPathFn()
	if merr != nil || machine == "" {
		return false
	}
	return sameDir(filepath.Join(root, ".nightgauge"), filepath.Dir(machine))
}

// sameDir reports whether a and b name one directory: the same file when
// both exist (symlinks and case-insensitive file systems included), else
// the same cleaned absolute path.
func sameDir(a, b string) bool {
	if ai, err := os.Stat(a); err == nil {
		if bi, err := os.Stat(b); err == nil {
			return os.SameFile(ai, bi)
		}
	}
	aa, aerr := filepath.Abs(a)
	ba, berr := filepath.Abs(b)
	return aerr == nil && berr == nil && aa == ba
}

// readProjectConfigBytes returns the raw bytes of the project-tier YAML
// file, or (nil, errConfigNotFound) if it does not exist or is the
// machine tier's (IsMachineConfigRoot).
func readProjectConfigBytes(workspaceRoot string) ([]byte, error) {
	if IsMachineConfigRoot(workspaceRoot) {
		return nil, errConfigNotFound
	}
	path := ProjectConfigPath(workspaceRoot)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errConfigNotFound
		}
		return nil, fmt.Errorf("read project config %q: %w", path, err)
	}
	return data, nil
}

// readLocalConfigBytes returns the raw bytes of the local-tier YAML
// file (.nightgauge/config.local.yaml), or (nil, errConfigNotFound). A
// machine-config root (IsMachineConfigRoot) has no local tier either.
func readLocalConfigBytes(workspaceRoot string) ([]byte, error) {
	if IsMachineConfigRoot(workspaceRoot) {
		return nil, errConfigNotFound
	}
	path := LocalConfigPath(workspaceRoot)
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, errConfigNotFound
		}
		return nil, fmt.Errorf("read local config %q: %w", path, err)
	}
	return data, nil
}

// LoadMerged reads configuration from all three persistent tiers and
// returns the merged effective config. Precedence (later overrides earlier):
//
//  1. Machine: ~/.nightgauge/config.yaml — per-developer preferences
//     (autonomy policy, install state). Cross-worktree consistent.
//  2. Project: .nightgauge/config.yaml — team-shared policy. Committed.
//  3. Local: .nightgauge/config.local.yaml — gitignored per-checkout overrides.
//
// Missing tiers are skipped silently. If only one tier exists, the merge
// is trivial. When project YAML contains a key classified as machine-tier
// (per MachineTierKeys), LoadMerged emits a structured warning — the
// project value will shadow the developer's machine setting, which is
// almost always a setup mistake.
//
// See docs/SETTINGS_ARCHITECTURE.md for the tier model and the
// per-key classification table.
func LoadMerged(workspaceRoot string) (*Config, error) {
	machineData, machineErr := readMachineConfigBytes()
	if machineErr != nil && !errors.Is(machineErr, errConfigNotFound) {
		return nil, machineErr
	}
	projectData, projectErr := readProjectConfigBytes(workspaceRoot)
	if projectErr != nil && !errors.Is(projectErr, errConfigNotFound) {
		return nil, projectErr
	}
	localData, localErr := readLocalConfigBytes(workspaceRoot)
	if localErr != nil && !errors.Is(localErr, errConfigNotFound) {
		return nil, localErr
	}

	hasMachine := machineErr == nil
	hasProject := projectErr == nil
	hasLocal := localErr == nil

	// A credential in a repository-controlled tier is refused outright, before
	// anything is merged and before any caller can build a client from it: the
	// project file is committed and pushed to every clone, and the local file
	// is one `git add -f` from the same fate. Only env: references are accepted
	// there; the literal value belongs in the machine tier (#2023).
	if hasProject {
		if err := ValidateRepoTierSecrets(projectData, ProjectConfigPath(workspaceRoot)); err != nil {
			return nil, err
		}
	}
	if hasLocal {
		if err := ValidateRepoTierSecrets(localData, LocalConfigPath(workspaceRoot)); err != nil {
			return nil, err
		}
	}
	// A merge key could bring a stripped block back after the strip below,
	// so a repository tier may not use one at all.
	if hasProject {
		if err := ValidateRepoTierStructure(projectData, ProjectConfigPath(workspaceRoot)); err != nil {
			return nil, err
		}
	}
	if hasLocal {
		if err := ValidateRepoTierStructure(localData, LocalConfigPath(workspaceRoot)); err != nil {
			return nil, err
		}
	}

	// Surface shadow warnings only when both machine and project YAML define
	// the same key (actual conflict), not just when the project has the key.
	//
	// #1049: THIS MUST RUN BEFORE THE STRIP BELOW. It used to run after, and it
	// inspects `projectData` — from which `platform` had already been deleted —
	// so the one key the loader hard-strips could never trigger its own warning.
	// The asymmetry was the tell: `github_user` warned in the same run because
	// it is merely SHADOWED, while `platform` is DELETED, and deletion is
	// quieter than shadowing. An operator wrote `platform.enabled: false`, saw
	// the warning system working for another key, saw nothing for theirs, and
	// reasonably concluded the value was accepted. It was discarded.
	if hasMachine && hasProject {
		warnMachineKeysInProjectYAML(projectData, machineData)
	}
	// A hard-stripped block is ignored whether or not the machine tier sets
	// it, so it is reported whenever a repository tier carries it: an opt-out
	// such as platform.telemetry.enabled: false written there would otherwise
	// be discarded without a word.
	if hasProject {
		warnIgnoredRepoTierKeys(projectData, "project", ProjectConfigPath(workspaceRoot))
	}
	if hasLocal {
		warnIgnoredRepoTierKeys(localData, "local", LocalConfigPath(workspaceRoot))
	}

	// Platform credentials and preferences are machine-owned. Never allow a
	// repository-controlled file (including local checkout overrides) to shadow
	// the machine identity used by the backend.
	for _, k := range repoTierProtectedKeys {
		if !k.hardStrip {
			continue
		}
		if hasProject {
			projectData = removeTopLevelYAMLKey(projectData, k.root)
		}
		if hasLocal {
			localData = removeTopLevelYAMLKey(localData, k.root)
		}
	}
	// Forge endpoints, token variables and TLS settings are machine-owned
	// too: a repository tier may declare a forge's kind and auth method, never
	// where its credential goes (repoTierForgeMachineFields).
	if hasProject {
		var removed []string
		projectData, removed = stripRepoTierForgeEndpoints(projectData)
		warnStrippedForgeFields(removed, "project", ProjectConfigPath(workspaceRoot))
	}
	if hasLocal {
		var removed []string
		localData, removed = stripRepoTierForgeEndpoints(localData)
		warnStrippedForgeFields(removed, "local", LocalConfigPath(workspaceRoot))
	}

	// No tier present at all — return defaults.
	if !hasMachine && !hasProject && !hasLocal {
		return DefaultConfig(), nil
	}

	// Build merged YAML node tree.
	root, err := mergeYAMLDocuments(machineData, projectData, localData)
	if err != nil {
		return nil, err
	}

	// Serialize merged document back to bytes for the existing parser.
	mergedBytes, err := yaml.Marshal(root)
	if err != nil {
		return nil, fmt.Errorf("serialize merged config: %w", err)
	}
	return parseYAML(mergedBytes)
}

func removeTopLevelYAMLKey(data []byte, key string) []byte {
	if len(data) == 0 {
		return data
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil || doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return data
	}
	// LoadMerged refuses these first (ValidateRepoTierStructure); a strip
	// that meets one anyway drops the whole tier rather than guess.
	if repoTierUnsafeStructure(&doc) {
		return []byte{}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return data
	}
	for i := 0; i+1 < len(root.Content); i += 2 {
		if root.Content[i].Value == key {
			root.Content = append(root.Content[:i], root.Content[i+2:]...)
			out, err := yaml.Marshal(&doc)
			if err == nil {
				return out
			}
			// Never fall back to the unstripped bytes: drop the tier.
			return []byte{}
		}
	}
	return data
}

// mergeYAMLDocuments deep-merges up to three YAML documents in tier order
// (machine, project, local) and returns the merged root mapping node.
// Any input may be nil — nil tiers are skipped. The function expects each
// non-nil document to be a top-level mapping node (the standard config
// shape); empty bytes produce an empty mapping.
func mergeYAMLDocuments(tiers ...[]byte) (*yaml.Node, error) {
	merged := &yaml.Node{Kind: yaml.MappingNode, Tag: "!!map"}

	for i, data := range tiers {
		if len(data) == 0 {
			continue
		}
		var doc yaml.Node
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("parse tier yaml: %w", err)
		}
		if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
			continue
		}
		// Tier 0 is the machine tier; the rest are repository-controlled and
		// may not carry a merge key (checked before resolution folds it away).
		if i > 0 && repoTierUnsafeStructure(&doc) {
			return nil, fmt.Errorf("%w: a project or local config tier", ErrRepoTierMergeKey)
		}
		// Each tier is resolved on its own, so no node is shared across tiers.
		root, err := resolveYAMLTier(doc.Content[0])
		if err != nil {
			return nil, err
		}
		if root.Kind != yaml.MappingNode {
			continue
		}
		if err := mergeMappingInto(merged, root, i > 0); err != nil {
			return nil, err
		}
	}

	return merged, nil
}

// mergeMappingInto deep-merges keys from src into dst. Both must be
// MappingNodes. Conflict resolution:
//   - Both values are mappings → recurse.
//   - Otherwise → src replaces dst (scalars and sequences replace whole).
//
// Sequences intentionally replace rather than concatenate. A user who
// wants the union of machine and project lists must spell that out
// explicitly — implicit list concatenation produces non-obvious results
// for things like enabled_repos (where duplicates would surprise).
//
// repoTier marks src as a repository-controlled tier (project or local). Such
// a tier may not carry a YAML merge key anywhere: the merged document is
// re-parsed, which would resolve it, and could reintroduce a block the loader
// stripped by name. The machine tier may.
func mergeMappingInto(dst, src *yaml.Node, repoTier bool) error {
	if repoTier && hasYAMLMergeKey(src) {
		return fmt.Errorf("%w: a project or local config tier", ErrRepoTierMergeKey)
	}
	for i := 0; i+1 < len(src.Content); i += 2 {
		srcKey := src.Content[i]
		srcVal := src.Content[i+1]

		existingIdx := -1
		for j := 0; j+1 < len(dst.Content); j += 2 {
			if dst.Content[j].Value == srcKey.Value {
				existingIdx = j
				break
			}
		}

		if existingIdx < 0 {
			dst.Content = append(dst.Content, cloneNode(srcKey), cloneNode(srcVal))
			continue
		}

		dstVal := dst.Content[existingIdx+1]
		if dstVal.Kind == yaml.MappingNode && srcVal.Kind == yaml.MappingNode {
			// src was checked whole above; the subtree needs no second walk.
			_ = mergeMappingInto(dstVal, srcVal, false)
		} else {
			dst.Content[existingIdx+1] = cloneNode(srcVal)
		}
	}
	return nil
}

// cloneNode returns a deep copy of a yaml.Node. yaml.v3 does not provide
// one. We use it so the merged document doesn't share node pointers with
// any of the tier documents (avoiding accidental mutation aliasing).
func cloneNode(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	clone := *n
	if len(n.Content) > 0 {
		clone.Content = make([]*yaml.Node, len(n.Content))
		for i, c := range n.Content {
			clone.Content[i] = cloneNode(c)
		}
	}
	return &clone
}

// warnedShadowKeys deduplicates the machine-tier shadow warnings so each
// distinct conflicting key is logged at most once per process. Config is
// re-merged on essentially every IPC call (each board.list resolves config),
// so without this guard a single conflicting key floods the daemon's stderr —
// e.g. the ~3s "WARN config: github_user ..." storm reported in #360. The
// warning is advisory and unchanging, so once per process is sufficient.
var warnedShadowKeys sync.Map

// warnShadowOnce logs msg the first time it is called for key, and is a no-op
// on every subsequent call for the same key within the process lifetime.
func warnShadowOnce(key, msg string) {
	if _, seen := warnedShadowKeys.LoadOrStore(key, struct{}{}); seen {
		return
	}
	log.Print(msg)
}

// resetShadowWarnDedup clears the once-per-process dedup set. Tests that assert
// the shadow warning fires call this first so a prior test (or a `-count>1`
// run) that already logged the same key does not suppress the expected output.
func resetShadowWarnDedup() {
	warnedShadowKeys.Range(func(k, _ any) bool {
		warnedShadowKeys.Delete(k)
		return true
	})
}

// warnMachineKeysInProjectYAML emits one log warning per machine-tier
// key that appears in BOTH the project and machine YAML (an actual shadow
// conflict). Keys present only in the project YAML — with no corresponding
// machine setting — are not warned about, since there is nothing to shadow.
//
// Each distinct conflicting key is logged only once per process (see
// warnShadowOnce / #360), not once per config merge.
// isHardStrippedMachineKey reports whether LoadMerged deletes this key from the
// project/local tiers outright, rather than merely letting the machine tier
// outrank it (#1049). It reads repoTierProtectedKeys, the same list the strip
// in LoadMerged and the plaintext-secret rejection read.
func isHardStrippedMachineKey(key string) bool {
	for _, k := range repoTierProtectedKeys {
		if k.hardStrip && k.root == key {
			return true
		}
	}
	return false
}

func warnMachineKeysInProjectYAML(projectData, machineData []byte) {
	if len(projectData) == 0 {
		return
	}
	projectRoot := parseYAMLRoot(projectData)
	machineRoot := parseYAMLRoot(machineData)
	if projectRoot == nil {
		return
	}

	for _, key := range MachineTierKeys {
		// A hard-stripped key is reported by warnIgnoredRepoTierKeys, whether
		// or not the machine tier sets it (#1049).
		if isHardStrippedMachineKey(key) {
			continue
		}
		segs := strings.Split(key, ".")
		if nodeHasPath(projectRoot, segs) && nodeHasPath(machineRoot, segs) {
			warnShadowOnce("key:"+key, fmt.Sprintf("WARN config: %s is in project YAML but is owned by the machine tier (~/.nightgauge/config.yaml). The project value shadows your machine setting. See docs/SETTINGS_ARCHITECTURE.md.", key))
		}
	}

	// autonomous.repositories.<repo> — warn only for slugs present in both
	// machine and project YAML (actual conflict).
	projectRepos := autonomousRepositoryKeys(projectRoot)
	machineRepos := autonomousRepositoryKeys(machineRoot)
	for slug := range projectRepos {
		if machineRepos[slug] {
			warnShadowOnce("repo:"+slug, fmt.Sprintf("WARN config: autonomous.repositories.%s is in project YAML but is owned by the machine tier. The project value shadows your machine setting. See docs/SETTINGS_ARCHITECTURE.md.", slug))
		}
	}
}

// warnIgnoredRepoTierKeys reports every hard-stripped block (#1049) a
// repository tier carries: LoadMerged deletes it before the merge, so the
// value is IGNORED, not merely shadowed, whatever the machine tier says. tier
// is "project" or "local", and path the file it was read from.
func warnIgnoredRepoTierKeys(data []byte, tier, path string) {
	root := parseYAMLRoot(data)
	if root == nil {
		return
	}
	machinePath := "~/.nightgauge/config.yaml"
	if p, err := MachineConfigPath(); err == nil && p != "" {
		machinePath = p
	}
	for _, k := range repoTierProtectedKeys {
		if !k.hardStrip || !nodeHasPath(root, []string{k.root}) {
			continue
		}
		warnShadowOnce("ignored:"+tier+":"+k.root, fmt.Sprintf(
			"WARN config: %s is in %s YAML (%s) but is owned by the machine tier (%s). The %s value is IGNORED — it is removed before the merge, whether or not the machine tier sets it. See docs/SETTINGS_ARCHITECTURE.md.",
			k.root, tier, path, machinePath, tier))
	}
}

// parseYAMLRoot parses YAML bytes and returns the top-level mapping node,
// or nil if the document is empty or not a mapping.
func parseYAMLRoot(data []byte) *yaml.Node {
	if len(data) == 0 {
		return nil
	}
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil
	}
	if doc.Kind != yaml.DocumentNode || len(doc.Content) == 0 {
		return nil
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return nil
	}
	return root
}

// autonomousRepositoryKeys returns a set of repo slugs defined under
// autonomous.repositories in the given mapping root. Returns nil if the
// section is absent.
func autonomousRepositoryKeys(root *yaml.Node) map[string]bool {
	if root == nil {
		return nil
	}
	autoNode := findChildByKey(root, "autonomous")
	if autoNode == nil || autoNode.Kind != yaml.MappingNode {
		return nil
	}
	reposNode := findChildByKey(autoNode, "repositories")
	if reposNode == nil || reposNode.Kind != yaml.MappingNode {
		return nil
	}
	slugs := make(map[string]bool, len(reposNode.Content)/2)
	for i := 0; i+1 < len(reposNode.Content); i += 2 {
		slugs[reposNode.Content[i].Value] = true
	}
	return slugs
}

// nodeHasPath returns true when the given dotted-path segments resolve
// to a non-null value in the mapping tree rooted at node.
func nodeHasPath(node *yaml.Node, segments []string) bool {
	cur := node
	for _, seg := range segments {
		if cur == nil || cur.Kind != yaml.MappingNode {
			return false
		}
		next := findChildByKey(cur, seg)
		if next == nil {
			return false
		}
		cur = next
	}
	if cur == nil {
		return false
	}
	// Null scalar (`key: ~` / `key:`) is treated as absent.
	if cur.Kind == yaml.ScalarNode && (cur.Tag == "!!null" || cur.Value == "") {
		return false
	}
	return true
}

// findChildByKey returns the value node for the given key within a
// MappingNode, or nil if the key is absent.
func findChildByKey(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

// maxResolvedYAMLNodes and maxResolvedYAMLBytes bound alias expansion in
// resolveYAMLTier, so a file whose aliases nest exponentially (a "billion
// laughs" document), or repeat a large scalar, fails to load instead of
// exhausting memory when the merged tree is re-serialized and parsed.
const (
	maxResolvedYAMLNodes = 1 << 20
	maxResolvedYAMLBytes = 4 << 20
)

// yamlBudget is what is left of both limits during one tier's resolution.
type yamlBudget struct{ nodes, bytes int }

// errYAMLTooLarge marks a tier whose aliases expand past maxResolvedYAMLNodes.
var errYAMLTooLarge = errors.New("config yaml expands past the alias limit")

// resolveYAMLTier returns a deep copy of n with every alias replaced by a
// copy of its target, every `<<` merge key folded into its mapping (explicit
// keys win, then the merged mappings in order, the first winning), and every
// anchor dropped. Tiers are resolved one at a time before they are merged, so
// no node is shared between tiers: a repository tier's key merged into a
// mapping can never change another place the machine tier aliased it.
func resolveYAMLTier(n *yaml.Node) (*yaml.Node, error) {
	budget := yamlBudget{nodes: maxResolvedYAMLNodes, bytes: maxResolvedYAMLBytes}
	return resolveYAMLNode(n, &budget)
}

func resolveYAMLNode(n *yaml.Node, budget *yamlBudget) (*yaml.Node, error) {
	if n == nil {
		return nil, nil
	}
	if n.Kind != yaml.AliasNode {
		// Every emitted node costs one node and its text (a key is a scalar
		// node, so key lengths are counted here too). An alias costs what
		// its expansion emits.
		budget.nodes--
		budget.bytes -= len(n.Value)
		if budget.nodes < 0 || budget.bytes < 0 {
			return nil, errYAMLTooLarge
		}
	}
	if n.Kind == yaml.AliasNode {
		return resolveYAMLNode(n.Alias, budget)
	}
	out := *n
	out.Anchor = ""
	out.Alias = nil
	out.Content = nil
	if n.Kind != yaml.MappingNode {
		for _, c := range n.Content {
			rc, err := resolveYAMLNode(c, budget)
			if err != nil {
				return nil, err
			}
			out.Content = append(out.Content, rc)
		}
		return &out, nil
	}
	seen := map[string]bool{}
	var merges []*yaml.Node
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if yamlMergeKey(k) {
			merges = append(merges, v)
			continue
		}
		rk, err := resolveYAMLNode(k, budget)
		if err != nil {
			return nil, err
		}
		rv, err := resolveYAMLNode(v, budget)
		if err != nil {
			return nil, err
		}
		seen[rk.Value] = true
		out.Content = append(out.Content, rk, rv)
	}
	for _, m := range merges {
		rm, err := resolveYAMLNode(m, budget)
		if err != nil {
			return nil, err
		}
		var sources []*yaml.Node
		switch rm.Kind {
		case yaml.MappingNode:
			sources = []*yaml.Node{rm}
		case yaml.SequenceNode:
			sources = rm.Content
		default:
			return nil, fmt.Errorf("parse tier yaml: a << merge key must name a mapping or a sequence of mappings (line %d)", m.Line)
		}
		for _, src := range sources {
			if src.Kind != yaml.MappingNode {
				return nil, fmt.Errorf("parse tier yaml: a << merge key must name a mapping or a sequence of mappings (line %d)", m.Line)
			}
			for j := 0; j+1 < len(src.Content); j += 2 {
				if key := src.Content[j].Value; !seen[key] {
					seen[key] = true
					out.Content = append(out.Content, src.Content[j], src.Content[j+1])
				}
			}
		}
	}
	return &out, nil
}
