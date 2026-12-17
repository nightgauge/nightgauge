// Package skillrender is the ONE composer for a stage's executable skill text
// (ADR 016 §2–§4, issue #78).
//
// It owns locating SKILL.md, parsing frontmatter, expanding `<!-- include: -->`
// directives, resolving model overlays, injecting them, and rewriting
// skill-relative paths to absolute ones. Every consumer renders through here —
// the Go scheduler today, the extension and the plugin wrappers via
// `nightgauge skill render`. Overlay resolution added to two implementations
// would have doubled an existing drift liability, so the primitives moved here
// rather than being copied alongside a second mechanism.
//
// Skill LOCATION stays a host responsibility: the binary cannot reproduce the
// extension's bundle discovery (dist/skills/, plus the garbage-collected-bundle
// self-heal from #3883), so callers pass roots and this package owns only
// parsing, expansion, resolution, and composition.
//
// Fail-open is the designed default at every step. An unknown model, a local
// provider with no registry entry, or an unreadable fragment all render
// base-only and exit 0 — exactly today's behavior. A malformed overlay must
// never take down a pipeline run. Two things fail closed instead. The tool
// grant: failing open grants tools the skill did not name, so an `allowed-tools`
// field that lists no tool fails the render (errNoAllowedTools). And a missing
// include or phase-include target: an overlay is an optional refinement, but an
// include is part of the procedure, so a render without it is a different stage
// that still exits 0 (#2761).
package skillrender

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/models"
	"github.com/nightgauge/nightgauge/internal/opencodeallow"
)

// SchemaVersion is the JSON envelope version for `skill render --json`.
const SchemaVersion = 1

// ProfileCompact selects the compact render profile (ADR 023 §Q5, #1654):
// the stage skeleton — phase markers, artifact contracts, gates and the
// Completion Checklist — with the rest turned into on-demand `Read`
// directives instead of the full `_shared`/`_includes` content this package
// otherwise inlines or references.
//
// There is no ProfileFull constant: the empty string and "full" are
// equivalent and both mean "no compact profile" — Options.Profile's zero
// value is the byte-identical-to-today path, so a symmetrical constant would
// invite `Profile: skillrender.ProfileFull` call sites that quietly stop
// being the zero value the first time someone edits them.
const ProfileCompact = "compact"

// profilesDir is the fixed subdirectory a compact profile lives under,
// relative to a skill's own directory (ADR 023 §Q5's decision slot, filled by
// #1654): `<skillDir>/_profiles/<profile>.md`.
const profilesDir = "_profiles"

// OverlayAnchor optionally marks where the composed block is injected. When a
// base skill contains it, it wins over the positional fallback.
const OverlayAnchor = "<!-- overlay -->"

// AdaptationHeading titles the injected block. A single, predictable heading
// keeps the block greppable and lets the preflight gate (#80) find it.
const AdaptationHeading = "## Model Adaptation"

// Injection sites reported in --json.
const (
	SiteAnchor       = "anchor"
	SiteAfterContext = "after-context-includes"
	SiteTopOfBody    = "top-of-body"
	SiteNone         = "none"
	SiteWholeFile    = "whole-file-override"
)

// Overlay scopes reported in --json.
const (
	ScopeShared = "shared"
	ScopeSkill  = "skill"
)

// StageSkillDirs maps a renderable skill's stage key to its directory name.
//
// Not every key is a pipeline stage. "issue-refine" is dispatched by the
// autonomous refinement loop rather than by runPipeline, and it is in this map
// for the same reason the six stages are: it is the ONE place that answers
// "which directory holds the SKILL.md for this stage string", and a skill
// missing from it cannot be located by Render no matter which roots are
// searched. Every key here must also be shipped by the marketplace bundle —
// see TestBundleShipsEverySkillTheGoDirectPathRenders.
var StageSkillDirs = map[string]string{
	"issue-pickup":         "nightgauge-issue-pickup",
	"feature-planning":     "nightgauge-feature-planning",
	"feature-dev":          "nightgauge-feature-dev",
	"feature-validate":     "nightgauge-feature-validate",
	"pr-create":            "nightgauge-pr-create",
	"pr-merge":             "nightgauge-pr-merge",
	"issue-refine":         "nightgauge-issue-refine",
	"spike-materialize":    "nightgauge-spike-materialize",
	"followup-materialize": "nightgauge-followup-materialize",
}

// Options parameterize a render.
type Options struct {
	// Stage is the pipeline stage whose skill to render.
	Stage string
	// Model is a concrete registry id or a tier band. Empty renders base-only.
	Model string
	// Adapter selects the provider for tier resolution (claude, codex, …).
	// Empty defaults to anthropic, the pipeline's canonical routing currency.
	Adapter string
	// SkillsRoots are searched in order; first match wins. A root is a
	// directory CONTAINING skill directories (e.g. <repo>/skills).
	SkillsRoots []string
	// Profile selects the render density axis (ADR 023 §Q5, #1654). Empty or
	// "full" is today's render, byte-identical. ProfileCompact looks for
	// <skillDir>/_profiles/compact.md; a stage with none falls back to full
	// with a warning rather than erroring — the same fail-open convention
	// every other resolution step in this package already uses.
	Profile string
	// Warn receives non-fatal diagnostics (unreadable fragments). nil discards.
	Warn func(string)
	// IncludeBudget bounds the bytes of skill `_includes/` files a full
	// render supplies inline (SupplyPhaseIncludes, #2178). Zero uses
	// DefaultIncludeBudget; a negative value supplies none, leaving every
	// read directive as written.
	IncludeBudget int
	// SupplyIncludes makes a compact render supply its phase includes the
	// way a full render always does. Off by default: a compact profile must
	// fit windows the supplied bytes would overflow, so only a caller that
	// re-checks the fit (the scheduler's local-endpoint branch) sets it.
	SupplyIncludes bool
	// IncludeCacheDir holds the rewritten copies of `_includes/` files the
	// render leaves as reads (materializeReadIncludes, #2789). Empty uses
	// DefaultIncludeCacheDir.
	IncludeCacheDir string
	// Headless renders for a non-interactive run. Result.AllowedTools is then
	// what such a run is granted (FilterHeadlessTools), and a skill whose
	// allowed-tools lists nothing a headless run can use fails the render,
	// naming the file the tools came from (ErrNoHeadlessTools, #2390). Every
	// headless dispatcher sets it; the interactive ones do not.
	Headless bool
}

// Fragment is one overlay file that contributed to the composed block.
type Fragment struct {
	Key   string `json:"key"`
	Scope string `json:"scope"`
	Path  string `json:"path"`
}

// Result is the render output plus the provenance `--json` reports.
type Result struct {
	V             int    `json:"v"`
	Stage         string `json:"stage"`
	Model         string `json:"model,omitempty"`
	Provider      string `json:"provider,omitempty"`
	ResolvedModel string `json:"resolved_model_id,omitempty"`
	// ContextWindow is the resolved model descriptor's context window, when
	// one resolved (ADR 023 § "Prior Art" #5). Zero when the model is unknown
	// or unresolved — dispatch-time fit-check callers (internal/orchestrator)
	// read it straight off this Result rather than re-deriving the same
	// descriptor OverlayKeys already resolved a second time.
	ContextWindow int `json:"context_window,omitempty"`
	// Profile is ProfileCompact when the compact profile actually composed
	// this render. Empty (omitted from --json) for a full render, INCLUDING
	// a compact request that fell back to full because the stage has no
	// _profiles/compact.md — the fallback is reported through Warnings, not
	// this field, so a JSON consumer's happy-path check ("did compact apply")
	// does not have to distinguish "asked for full" from "asked for compact,
	// got full" by re-reading the warning text.
	Profile      string   `json:"profile,omitempty"`
	SkillPath    string   `json:"skill_path"`
	SkillName    string   `json:"skill_name,omitempty"`
	AllowedTools []string `json:"allowed_tools,omitempty"`
	// ProgrammaticTools and MCPTools are the remaining frontmatter tool
	// declarations. Carried so a `--json` consumer building a tool allowlist
	// (#79's plugin wrappers) reads them from the renderer rather than
	// re-parsing the frontmatter itself — the duplication #78 removes.
	ProgrammaticTools []string   `json:"programmatic_tools,omitempty"`
	MCPTools          []string   `json:"mcp_tools,omitempty"`
	Keys              []string   `json:"resolved_keys"`
	Fragments         []Fragment `json:"fragments"`
	InjectionSite     string     `json:"injection_site"`
	WholeFile         string     `json:"whole_file_override,omitempty"`
	// SuppliedIncludes are the skill `_includes/` files the render appended
	// in full, in order, so the model does not spend a read on each
	// (SupplyPhaseIncludes, #2178).
	SuppliedIncludes []string `json:"supplied_includes,omitempty"`
	// MaterializedIncludes are the absolute paths of the rewritten include
	// copies the prompt points at instead of the raw files (#2789).
	MaterializedIncludes []string `json:"materialized_includes,omitempty"`
	Warnings             []string `json:"warnings"`

	// Content is the composed skill text. Excluded from --json (it goes to
	// stdout) so the envelope stays readable.
	Content string `json:"-"`
}

// Locate finds a stage's SKILL.md across roots, first match wins. Each root is
// tried in both layouts before moving to the next root, so a root that carries
// the plugin-command form is not skipped in favour of a later root.
//
// The returned path is ABSOLUTE even when the caller passed a relative root.
// The whole point of the path rewrite is that a spawned agent resolves read
// directives from a worktree that is not this process's working directory
// (#196); a relative skill dir rewrites `skills/x/` to `skills/x/`, a silent
// no-op that looks like it worked and reproduces the exact failure.
func Locate(stage string, roots []string) (string, error) {
	dir, ok := StageSkillDirs[stage]
	if !ok || dir == "" {
		return "", fmt.Errorf("no skill directory for stage %q", stage)
	}
	if len(roots) == 0 {
		return "", fmt.Errorf("no --skills-root supplied; skill location is the caller's responsibility")
	}
	var tried []string
	for _, root := range roots {
		for _, candidate := range []string{
			filepath.Join(root, dir, "SKILL.md"),
			filepath.Join(root, dir+".md"),
		} {
			if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
				abs, err := filepath.Abs(candidate)
				if err != nil {
					return candidate, nil // cwd unreadable: relative beats failing
				}
				return abs, nil
			}
			tried = append(tried, candidate)
		}
	}
	return "", fmt.Errorf("SKILL.md not found for stage %q (searched roots %s; tried %s). "+
		"Fix: install the Claude Code plugin (%s, then %s), which this binary then searches "+
		"at %s; or run `export %s=<dir>` with <dir> containing %s/SKILL.md; "+
		"or put skills/ beside its nightgauge binary, "+
		"or install the bundle layout <prefix>/bin/nightgauge beside <prefix>/skills/",
		stage, strings.Join(roots, ", "), strings.Join(tried, ", "),
		PluginMarketplaceAddCommand, PluginInstallCommand, pluginSkillsRootDisplay,
		SkillsRootEnv, dir)
}

// opencodeHostAdapter is the one adapter whose model string is not a plain
// registry id or tier: it is a "<provider>/<id>" ADR-022 dispatch string, so
// the provider and the id OverlayKeys looks up in the registry come from
// splitting it (models.ParseOpenCodeModel), never from the raw string.
const opencodeHostAdapter = "opencode"

// OverlayKeys derives the overlay cascade for a model and its execution host,
// most general first: the host, then the provider, then the concrete id
// (ADR 016 §2 as amended by #582 — the band segment is retired with the band
// vocabulary; no band-named overlay file ever existed on disk — and by
// ADR-016's amendment / ADR-022 §14, which adds the host segment. A
// rank-keyed middle segment is deliberately NOT added back: no overlay needs
// it, and pre-customer we delete paths rather than speculate).
//
// The host segment is the execution adapter itself, most general of all.
// Unlike provider and concrete id it is knowable independently of whether the
// model below it resolves — "what adapter is running this" does not depend on
// "what did it resolve the model to" — so it survives an unknown model, a
// local provider (which has no registry entry by design), or no model at all.
// It is what makes an `opencode` host overlay reachable in the first place:
// `opencode` is not a provider, so nothing below it in the old two-segment
// cascade could ever key an overlay to "every opencode run, whatever the
// model".
//
// Returns nil for an unknown model and for every local provider, which have no
// registry entries by design — those render base-only for provider and model,
// which is the documented fail-open behavior and exactly what happened before
// the host segment; ok reports whether a ModelDescriptor resolved, which the
// host key alone never does.
//
// When adapter is non-empty, keys[0] is the host position . The
// host is never de-duplicated against the provider or id below it: `copilot`
// is both an adapter and a provider, and its host and provider overlays are
// different files (hosts/copilot.md and copilot.md), so dropping either
// position would silently skip a fragment (#1773).
func OverlayKeys(model, adapter string) (keys []string, descriptor models.ModelDescriptor, ok bool) {
	if adapter != "" {
		// host: most general, survives everything below it failing.
		keys = append(keys, adapter)
	}
	hostLen := len(keys)
	add := func(k string) {
		// Provider and id share one directory, so a repeat there is the same
		// file and is read once. The host position is not compared.
		if k == "" || slices.Contains(keys[hostLen:], k) {
			return
		}
		keys = append(keys, k)
	}

	if strings.TrimSpace(model) == "" {
		return keys, models.ModelDescriptor{}, false
	}
	provider := "anthropic"
	lookupID := model
	if adapter != "" {
		provider = models.ProviderFor(adapter, model)
	}
	if adapter == opencodeHostAdapter {
		_, bareID, _ := models.ParseOpenCodeModel(model)
		lookupID = bareID
	}
	m, found := models.Resolve(provider, lookupID)
	if !found {
		return keys, models.ModelDescriptor{}, false
	}
	// Use the RESOLVED descriptor's provider, not the requested one: concrete
	// ids are globally unique, so an exact-id lookup legitimately crosses
	// providers and must key off where the model actually lives.
	add(m.Provider)
	add(m.ID)
	return keys, m, true
}

// overlaySubdir returns the directory the cascade position at index i reads
// from, relative to a skill's or _shared's own _overlays/ directory. The host
// position (index 0 when the render has an adapter) gets its own hosts/
// subdirectory (ADR-016 amendment, ADR-022 §14) because an adapter name and a
// provider name can be the same string (copilot is both) — nesting the host
// position under its own directory means the two never contend for the same
// file, and applying one never means applying the other's namesake by
// accident.
//
// The choice is by POSITION, not by comparing the key with the adapter: a
// provider or id that happens to equal the adapter's name stays in
// _overlays/ (#1773).
func overlaySubdir(i int, hasHost bool) string {
	if hasHost && i == 0 {
		return filepath.Join("_overlays", "hosts")
	}
	return "_overlays"
}

// overlayKeySafe returns key's filesystem-safe form, or ("", false) when key
// must never become a path segment at all.
//
// A key becomes a literal path segment below _overlays/, and not every key
// reaching this function is operator-typed: --model can arrive from a remote
// source (#1656). "/" and "\" are ENCODED rather than rejected, because a
// legitimate key can contain one — an OpenCode local model's bare id keeps its
// own slash after the ADR-022 provider-key split strips only the first one
// (`qwen/qwen3.8-27b`, split from `lmstudio/qwen/qwen3.8-27b`). ".." and a NUL
// byte are refused outright, with a warning: there is no encoding that makes
// ".." safe, so the key is dropped — never read, verbatim or otherwise —
// rather than risking a read outside _overlays/.
func overlayKeySafe(key string, warn func(string)) (string, bool) {
	if strings.Contains(key, "..") || strings.ContainsRune(key, 0) {
		warn(fmt.Sprintf("overlay key %q is not a safe path segment (contains .. or a NUL byte), skipping", key))
		return "", false
	}
	return strings.NewReplacer("/", "__", "\\", "__").Replace(key), true
}

// Render composes the executable skill text for (stage, model, roots).
//
// Deterministic: for a fixed input triple and unchanged files the output is
// byte-stable. Every ordering below is explicit — no map iteration reaches the
// output.
//
// With opts.Headless the allowed tools are the ones a non-interactive run is
// granted, and a skill that declares tools but none a headless run can use is
// refused (#2390).
func Render(opts Options) (*Result, error) {
	res, err := render(opts)
	if err != nil || !opts.Headless {
		return res, err
	}
	tools, err := FilterHeadlessTools(res.AllowedTools)
	if err != nil {
		source := res.SkillPath
		if res.WholeFile != "" {
			source = res.WholeFile
		}
		return nil, fmt.Errorf("%s: %w", source, err)
	}
	res.AllowedTools = tools
	return res, nil
}

func render(opts Options) (*Result, error) {
	res := &Result{
		V:             SchemaVersion,
		Stage:         opts.Stage,
		Model:         opts.Model,
		Keys:          []string{},
		Fragments:     []Fragment{},
		Warnings:      []string{},
		InjectionSite: SiteNone,
	}
	warn := func(msg string) {
		res.Warnings = append(res.Warnings, msg)
		if opts.Warn != nil {
			opts.Warn(msg)
		}
	}

	skillPath, err := Locate(opts.Stage, opts.SkillsRoots)
	if err != nil {
		return nil, err
	}
	res.SkillPath = skillPath
	skillDir := filepath.Dir(skillPath)

	// Compact-profile source selection happens BEFORE overlay resolution so a
	// compact render still resolves overlays the same way a full one does
	// (ADR 023 §Q5's composition order: includes/overlays first, compact trim
	// last — here, "last" means the compact skeleton IS the trimmed body, so
	// overlay injection below still runs against it). No _profiles/compact.md
	// on disk is not an error: it is the AC1 fallback, warned and left on the
	// full base path.
	baseSourcePath := skillPath
	if opts.Profile == ProfileCompact {
		candidate := filepath.Join(skillDir, profilesDir, ProfileCompact+".md")
		if st, err := os.Stat(candidate); err == nil && !st.IsDir() {
			baseSourcePath = candidate
			res.Profile = ProfileCompact
		} else {
			warn(fmt.Sprintf("no compact profile for stage %q (%s not found), falling back to full render", opts.Stage, candidate))
		}
	}

	keys, descriptor, resolved := OverlayKeys(opts.Model, opts.Adapter)
	if resolved {
		res.Provider = descriptor.Provider
		res.ResolvedModel = descriptor.ID
		res.ContextWindow = descriptor.ContextWindow
	}
	res.Keys = append(res.Keys, keys...)
	hasHost := opts.Adapter != ""

	// The whole-file escape hatch replaces the base entirely (ADR 016 §8).
	// Most specific match wins, so walk the cascade backwards.
	for i := len(keys) - 1; i >= 0; i-- {
		safe, ok := overlayKeySafe(keys[i], warn)
		if !ok {
			continue
		}
		override := filepath.Join(skillDir, overlaySubdir(i, hasHost), safe+".SKILL.md")
		raw, err := os.ReadFile(override)
		if err != nil {
			continue
		}
		body, fm, err := splitFrontmatter(string(raw))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", override, err)
		}
		res.applyFrontmatter(fm)
		res.WholeFile = override
		res.InjectionSite = SiteWholeFile
		if body, err = composeIncludes(body, skillDir); err != nil {
			return nil, err
		}
		body, res.MaterializedIncludes = materializeReadIncludes(body, opts.Stage, skillDir, opts.IncludeCacheDir, nil, warn)
		res.Content = RewriteSkillRelativePaths(body, opts.Stage, skillDir)
		return res, nil
	}

	rawBytes, err := os.ReadFile(baseSourcePath)
	if err != nil {
		return nil, fmt.Errorf("read skill: %w", err)
	}
	body, fm, err := splitFrontmatter(string(rawBytes))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", baseSourcePath, err)
	}
	if baseSourcePath != skillPath {
		// A compact profile is a body-only skeleton (no frontmatter of its
		// own — see skills/nightgauge-pr-merge/_profiles/compact.md). The
		// tool declarations (allowed-tools, programmatic-tools, mcp-tools)
		// still have to come from somewhere: re-reading them off the base
		// SKILL.md means a compact render carries the SAME tool allowlist a
		// full render would, rather than silently losing it because the
		// skeleton file never declared one.
		baseRaw, err := os.ReadFile(skillPath)
		if err != nil {
			return nil, fmt.Errorf("read skill: %w", err)
		}
		if _, fm, err = splitFrontmatter(string(baseRaw)); err != nil {
			return nil, fmt.Errorf("%s: %w", skillPath, err)
		}
	}
	res.applyFrontmatter(fm)

	// Collect fragments: shared before skill-specific, general before specific
	// (ADR 016 §2). Read once — a fragment that vanishes between the existence
	// check and the read would otherwise be reported in --json as applied while
	// contributing nothing to the output.
	var texts []string
	collect := func(dir string, i int, scope string) {
		key := keys[i]
		safe, ok := overlayKeySafe(key, warn)
		if !ok {
			return
		}
		p := filepath.Join(dir, overlaySubdir(i, hasHost), safe+".md")
		text, ok := readFragment(p, warn)
		if !ok {
			return
		}
		res.Fragments = append(res.Fragments, Fragment{Key: key, Scope: scope, Path: p})
		texts = append(texts, text)
	}
	sharedDir := filepath.Join(filepath.Dir(skillDir), "_shared")
	for i := range keys {
		collect(sharedDir, i, ScopeShared)
	}
	for i := range keys {
		collect(skillDir, i, ScopeSkill)
	}

	if len(texts) > 0 {
		var block strings.Builder
		block.WriteString(AdaptationHeading + "\n\n")
		for i, text := range texts {
			if i > 0 {
				block.WriteString("\n")
			}
			block.WriteString(strings.TrimRight(text, "\n"))
			block.WriteString("\n")
		}
		body, res.InjectionSite = inject(body, block.String())
	}

	// Expansion runs AFTER injection so an overlay may itself carry includes,
	// and so the injection point is computed against the directives that are
	// still present — expansion erases them.
	if body, err = composeIncludes(body, skillDir); err != nil {
		return nil, err
	}
	if res.Profile != ProfileCompact || opts.SupplyIncludes {
		body, res.SuppliedIncludes = SupplyPhaseIncludes(body, skillDir, includeBudget(opts))
	}
	body, res.MaterializedIncludes = materializeReadIncludes(body, opts.Stage, skillDir, opts.IncludeCacheDir, res.SuppliedIncludes, warn)
	res.Content = RewriteSkillRelativePaths(body, opts.Stage, skillDir)
	return res, nil
}

// includeBudget resolves the budget for a render. feature-dev is the one stage
// that gets every include (#2784): an include left as a read directive was
// skipped by 30% of its stages, and the one the budget dropped was the review
// phases themselves. A caller's explicit budget always wins.
func includeBudget(opts Options) int {
	if opts.IncludeBudget == 0 && opts.Stage == "feature-dev" {
		return EveryPhaseInclude
	}
	return opts.IncludeBudget
}

// DefaultIncludeBudget is how many bytes of `_includes/` files a full render
// supplies inline when Options.IncludeBudget is zero. It holds every include
// feature-planning (46 KB), issue-pickup (50 KB) and pr-create (40 KB)
// direct a phase to read; the larger feature-validate and pr-merge sets are
// supplied, marked includes first, until it is spent, and the rest stay reads.
// feature-dev is exempt: see includeBudget.
//
// #3031: 80 KiB, up from 64. feature-validate's output contract
// (context-and-board.md, 16.6 KB) is supplied first, and at 64 KiB it would
// push run-tests.md back to a read; 80 KiB holds the contract plus the six
// includes feature-validate already got (77.6 KB in total). pr-merge now also
// gets post-merge.md.
//
// #2928: 84 KiB, up from 80. The per-user shim rung added ~420 bytes to each
// binary-discovery cascade; feature-validate's six includes carry five of
// them, which put run-tests.md 0.3 KB over the old budget and back to a read.
const DefaultIncludeBudget = 84 * 1024

// SupplyFirstMarker, on a line of its own in an `_includes/` file, makes
// SupplyPhaseIncludes take that include before unmarked ones (#3031). An
// include that holds a stage's output contract carries it, so the contract
// is never the one the budget runs out on.
const SupplyFirstMarker = "<!-- supply: first -->"

var supplyFirstRE = regexp.MustCompile(`(?m)^[ \t]*` + regexp.QuoteMeta(SupplyFirstMarker) + `[ \t]*\r?$`)

// EveryPhaseInclude is an Options.IncludeBudget that supplies every phase
// include, for a caller inspecting all the text a stage can be handed.
const EveryPhaseInclude = 1 << 30

// SuppliedIncludesHeading titles the block SupplyPhaseIncludes appends.
const SuppliedIncludesHeading = "## Supplied includes"

// phaseIncludeDirectiveRE matches a directive telling the model to read one
// of the skill's own `_includes/` files now: "Read `_includes/x.md` (same
// directory as this SKILL.md) now ...", including the forms that wrap over
// a blockquote line. A directive without "now" ("Read `_includes/x.md` when needed")
// is on demand and is left alone.
var phaseIncludeDirectiveRE = regexp.MustCompile("Read `_includes/([A-Za-z0-9._-]+\\.md)`([\\s>]+\\(same[\\s>]+directory[\\s>]+as[\\s>]+this[\\s>]+SKILL\\.md\\))?[\\s>]+now")

// SupplyPhaseIncludes appends, once, every `_includes/` file a phase
// directive tells the model to read now, and rewrites those directives to
// point at the appended copy (#2178). On OpenCode each such read was a tool
// call whose result, line-numbered, stayed in context for the rest of the
// stage (in #1659 leg 1 run 11, 52 KB of feature-planning's context), and a
// capped read would page a large include over several calls. Supplying them
// in the prompt costs the same text once, in the stable prefix, on every
// adapter.
//
// Includes marked with SupplyFirstMarker are taken first, then the rest;
// within each group the order is that of their first directive. One that
// does not fit in the remaining budget is skipped (its directives stay
// reads) and the next is tried, so the result is deterministic. Render has
// already refused a missing target (composeIncludes), so the one left behind
// here is an include that vanished since, and it stays a read directive. The
// SKILL.md on disk is unchanged: an interactive host that loads it directly
// still reads each include when its phase says to.
func SupplyPhaseIncludes(body, skillDir string, budget int) (string, []string) {
	if budget < 0 {
		return body, nil
	}
	if budget == 0 {
		budget = DefaultIncludeBudget
	}
	var names []string
	seen := map[string]bool{}
	for _, m := range phaseIncludeDirectiveRE.FindAllStringSubmatch(body, -1) {
		if !seen[m[1]] {
			seen[m[1]] = true
			names = append(names, m[1])
		}
	}
	type candidate struct {
		name string
		data []byte
	}
	var first, rest []candidate
	for _, name := range names {
		data, err := os.ReadFile(filepath.Join(skillDir, "_includes", name))
		if err != nil {
			continue
		}
		if supplyFirstRE.Match(data) {
			first = append(first, candidate{name, data})
		} else {
			rest = append(rest, candidate{name, data})
		}
	}
	supplied := map[string]string{}
	var order []string
	remaining := budget
	for _, c := range append(first, rest...) {
		if len(c.data) > remaining {
			continue
		}
		remaining -= len(c.data)
		supplied[c.name] = string(c.data)
		order = append(order, c.name)
	}
	if len(order) == 0 {
		return body, nil
	}
	body = phaseIncludeDirectiveRE.ReplaceAllStringFunc(body, func(match string) string {
		name := phaseIncludeDirectiveRE.FindStringSubmatch(match)[1]
		if _, ok := supplied[name]; !ok {
			return match
		}
		return "Follow `_includes/" + name + "` (supplied in full under \"" + strings.TrimPrefix(SuppliedIncludesHeading, "## ") + "\" at the end of this prompt; do not read it from disk) now"
	})
	var b strings.Builder
	b.WriteString(strings.TrimRight(body, "\n"))
	b.WriteString("\n\n---\n\n" + SuppliedIncludesHeading + "\n\n")
	b.WriteString("These files are supplied in full at dispatch. Where a phase says to follow one, use this copy; reading the file again only repeats it.\n")
	for _, name := range order {
		b.WriteString("\n### `_includes/" + name + "`\n\n")
		b.WriteString(strings.TrimRight(supplied[name], "\n"))
		b.WriteString("\n")
	}
	return b.String(), order
}

func readFragment(path string, warn func(string)) (string, bool) {
	st, err := os.Stat(path)
	if err != nil {
		return "", false // absence is the norm, not an error (ADR 016 §2)
	}
	if st.IsDir() {
		return "", false
	}
	data, err := os.ReadFile(path)
	if err != nil {
		// Present but unreadable is worth saying out loud — but never fatal.
		warn(fmt.Sprintf("overlay fragment %s is unreadable, skipping: %v", path, err))
		return "", false
	}
	return string(data), true
}

// contextIncludeRE matches an include of the shared context files that occupy
// the "how to behave" region at the head of every stage skill. The composed
// block lands after the LAST of them, which is read before the procedure
// rather than buried under it — the ordering that matters most for the small
// models overlays exist to help (ADR 016 §3).
var contextIncludeRE = regexp.MustCompile(`(?m)^[ \t]*<!-- include:[^>]*(?:PIPELINE_CONTEXT|AUTONOMY_CONTRACT)\.md[ \t]*-->[ \t]*$`)

// inject places the composed block and reports where it landed.
func inject(body, block string) (string, string) {
	if idx := strings.Index(body, OverlayAnchor); idx >= 0 {
		end := idx + len(OverlayAnchor)
		return body[:idx] + strings.TrimRight(block, "\n") + body[end:], SiteAnchor
	}
	if locs := contextIncludeRE.FindAllStringIndex(body, -1); len(locs) > 0 {
		at := locs[len(locs)-1][1]
		return body[:at] + "\n\n" + strings.TrimRight(block, "\n") + body[at:], SiteAfterContext
	}
	trimmed := strings.TrimLeft(body, "\n")
	return "\n" + strings.TrimRight(block, "\n") + "\n\n" + trimmed, SiteTopOfBody
}

// IncludePattern matches `<!-- include: path -->` directives. Exported so the
// dead-include gate (internal/preflight) resolves targets against the exact
// pattern the composer expands — a gate with its own copy of this regex would
// disagree about what the captured path IS, which is the whole bug in #337's
// malformed `EPIC_HANDLING.md (sub-issue fetch section)` directive: the
// parenthetical is part of capture group 1.
var IncludePattern = regexp.MustCompile(`<!-- include: (.+?) -->`)

// ExpandIncludes replaces include directives with file content, resolved
// relative to the SKILL.md's directory. A target that cannot be read is an
// error, joined with every other one so a removed directory names all of its
// files at once: leaving the directive in place sent the model a literal HTML
// comment where the procedure should have been, with exit 0 (#2761). A host that
// does not expand reads the source document and never reaches this function.
func ExpandIncludes(content string, skillDir string) (string, error) {
	var missing []error
	seen := map[string]bool{}
	out := IncludePattern.ReplaceAllStringFunc(content, func(match string) string {
		subs := IncludePattern.FindStringSubmatch(match)
		if len(subs) < 2 {
			return match
		}
		target := strings.TrimSpace(subs[1])
		data, err := os.ReadFile(filepath.Join(skillDir, target))
		if err != nil {
			if !seen[target] {
				seen[target] = true
				missing = append(missing, fmt.Errorf("%s: include %q: %w", skillDir, target, err))
			}
			return match
		}
		return string(data)
	})
	return out, errors.Join(missing...)
}

// checkPhaseIncludes reports every `_includes/` file a phase directive in body
// tells the model to read now and that does not exist. It runs apart from
// SupplyPhaseIncludes because supplying is optional: a compact profile and a
// negative budget skip it, and neither makes a missing file acceptable.
func checkPhaseIncludes(body, skillDir string) error {
	var missing []error
	seen := map[string]bool{}
	for _, m := range phaseIncludeDirectiveRE.FindAllStringSubmatch(body, -1) {
		if seen[m[1]] {
			continue
		}
		seen[m[1]] = true
		target := filepath.Join("_includes", m[1])
		if _, err := os.Stat(filepath.Join(skillDir, target)); err != nil {
			missing = append(missing, fmt.Errorf("%s: phase include %q: %w", skillDir, target, err))
		}
	}
	return errors.Join(missing...)
}

// composeIncludes expands body's includes and verifies its phase includes,
// reporting every failure of both kinds in one error.
func composeIncludes(body, skillDir string) (string, error) {
	expanded, expandErr := ExpandIncludes(body, skillDir)
	if err := errors.Join(expandErr, checkPhaseIncludes(expanded, skillDir)); err != nil {
		return "", err
	}
	return expanded, nil
}

// crossSkillRefRE matches a repo-relative reference to a skill directory. The
// left boundary keeps an already-absolute path, a URL and a longer name out, and
// the name class keeps a `{STAGE_NAME}` or `<name>` placeholder out.
var crossSkillRefRE = regexp.MustCompile(`(^|[^/\w.-])skills/(nightgauge-[a-z0-9-]+)/`)

// RewriteSkillRelativePaths rewrites skill-relative read-directive paths to
// absolute host paths. ADR-010 assumed CWD is the nightgauge repo root — only
// true when dogfooding nightgauge itself; cross-repo runs spawn in the target
// repo's worktree, which has no skills/ directory, and agents fell back to
// whole-filesystem scans and stale ~/.codex/skills copies (#196). The skill's
// OWN references are rewritten, plus the sibling skills/_shared/. A cross-skill
// reference is rewritten when that sibling exists under the same root, because
// the relative form resolves against a customer worktree that does not hold it.
// One with no sibling stays as written, which `preflight skill-bundle` reports.
func RewriteSkillRelativePaths(content string, stage string, skillDir string) string {
	dir := strings.TrimRight(skillDir, "/\\")
	shared := filepath.Join(filepath.Dir(dir), "_shared") + string(filepath.Separator)
	out := strings.ReplaceAll(content, "skills/_shared/", shared)
	// Sorted, not map order: the output must be byte-stable across runs.
	names := []string{filepath.Base(dir), "nightgauge-" + stage, stage}
	sort.Strings(names)
	seen := map[string]bool{}
	for _, name := range names {
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		out = strings.ReplaceAll(out, "skills/"+name+"/", dir+string(filepath.Separator))
	}
	// Skill-relative form (`_includes/foo.md` next to SKILL.md). Require the
	// leading backtick so an already-absolute path is not rewritten again.
	out = strings.ReplaceAll(out, "`_includes/", "`"+dir+string(filepath.Separator)+"_includes/")
	return rewriteRelativeSkillRefs(rewriteCrossSkillRefs(out, filepath.Dir(dir)), filepath.Dir(dir))
}

// relativeSkillRefRE matches a relative link target into the skill tree:
// (../)+nightgauge-<x>/ at any depth, or (../){2,}_shared/. Such a target is
// written relative to the file that holds it, often an _includes/ file, but once
// the composer inlines that file the prompt resolves it against the skill
// directory, so it points outside the bundle (#2800). A single ../_shared/
// already resolves against the skill directory and is left as written. The left
// boundary keeps an absolute path and a longer name out.
var relativeSkillRefRE = regexp.MustCompile(`(^|[^/\w.-])((?:\.\./)+)(nightgauge-[a-z0-9-]+|_shared)/`)

// rewriteRelativeSkillRefs points each relative skill-tree target at the
// existing sibling under root. One with no sibling stays as written, which
// `preflight skill-bundle` reports through SkillPaths.
func rewriteRelativeSkillRefs(content, root string) string {
	return relativeSkillRefRE.ReplaceAllStringFunc(content, func(match string) string {
		subs := relativeSkillRefRE.FindStringSubmatch(match)
		if subs[3] == "_shared" && len(subs[2]) < len("../../") {
			return match
		}
		sibling := filepath.Join(root, subs[3])
		if st, err := os.Stat(sibling); err != nil || !st.IsDir() {
			return match
		}
		return subs[1] + sibling + string(filepath.Separator)
	})
}

// DefaultIncludeCacheDir is where a render writes rewritten include copies
// when Options.IncludeCacheDir is empty: opencodeallow.IncludeCacheRoot, the
// per-user cache directory every adapter grants read access to. Empty when
// the user has no cache directory; materialization is then skipped rather
// than falling back to a shared temp path.
func DefaultIncludeCacheDir() string {
	return opencodeallow.IncludeCacheRoot()
}

// includeRefRE matches a backticked skill-relative include reference, the
// form RewriteSkillRelativePaths turns into the raw on-disk path.
var includeRefRE = regexp.MustCompile("`_includes/([A-Za-z0-9._-]+\\.md)")

// materializeReadIncludes gives every `_includes/` file the prompt still
// tells the agent to read a rewritten copy on disk (#2789). The prompt's
// paths are rewritten (RewriteSkillRelativePaths), but an include the render
// did not supply is read raw, and its skills/_shared/ and
// skills/nightgauge-<x>/ paths then resolve against the worktree. Each such
// include, and each include whose references reach one, is rewritten into
// <cacheDir>/<hash>/<name>; the body's references point at the copy. The
// hash covers stage, skill dir and the raw bytes of the copied set, so the
// path is byte-stable across renders and changes when any copy would. An
// include that needs no rewrite keeps its original reference. A failed
// write warns and leaves the references at the originals.
func materializeReadIncludes(body, stage, skillDir, cacheDir string, supplied []string, warn func(string)) (string, []string) {
	skip := map[string]bool{}
	for _, n := range supplied {
		skip[n] = true
	}
	// Closure of includes reachable from the body. Only the body skips
	// supplied includes: an include that tells the agent to re-read a
	// supplied one sends it to disk, so that one needs a copy too.
	var names []string
	raw := map[string]string{}
	refs := map[string][]string{}
	seen := map[string]bool{}
	queue := includeNames(body, skip)
	for len(queue) > 0 {
		name := queue[0]
		queue = queue[1:]
		if seen[name] {
			continue
		}
		seen[name] = true
		data, err := os.ReadFile(filepath.Join(skillDir, "_includes", name))
		if err != nil {
			continue
		}
		names = append(names, name)
		raw[name] = string(data)
		refs[name] = includeNames(string(data), nil)
		queue = append(queue, refs[name]...)
	}
	// An include is copied when its rewrite changes more than its include
	// references, or when it references a copied include (to a fixpoint).
	dir := strings.TrimRight(skillDir, "/\\")
	ownIncludes := "`" + dir + string(filepath.Separator) + "_includes/"
	copied := map[string]bool{}
	for _, n := range names {
		rewritten := RewriteSkillRelativePaths(raw[n], stage, skillDir)
		if strings.ReplaceAll(rewritten, ownIncludes, "`_includes/") != raw[n] {
			copied[n] = true
		}
	}
	for changed := true; changed; {
		changed = false
		for _, n := range names {
			if copied[n] {
				continue
			}
			for _, r := range refs[n] {
				if copied[r] {
					copied[n], changed = true, true
					break
				}
			}
		}
	}
	var set []string
	for _, n := range names {
		if copied[n] {
			set = append(set, n)
		}
	}
	if len(set) == 0 {
		return body, nil
	}
	sorted := slices.Clone(set)
	sort.Strings(sorted)
	h := sha256.New()
	h.Write([]byte(stage + "\x00" + dir + "\x00"))
	for _, n := range sorted {
		h.Write([]byte(n + "\x00" + raw[n] + "\x00"))
	}
	if cacheDir == "" {
		cacheDir = DefaultIncludeCacheDir()
	}
	if cacheDir == "" {
		if warn != nil {
			warn("no user cache directory for include copies; the agent reads the raw files")
		}
		return body, nil
	}
	outDir := filepath.Join(cacheDir, hex.EncodeToString(h.Sum(nil))[:16])
	pointAtCopies := func(text string) string {
		return includeRefRE.ReplaceAllStringFunc(text, func(m string) string {
			n := includeRefRE.FindStringSubmatch(m)[1]
			if !copied[n] {
				return m
			}
			return "`" + filepath.Join(outDir, n)
		})
	}
	for _, n := range set {
		if err := writeAtomic(filepath.Join(outDir, n), RewriteSkillRelativePaths(pointAtCopies(raw[n]), stage, skillDir)); err != nil {
			if warn != nil {
				warn(fmt.Sprintf("materialize include %s: %v; the agent reads the raw file", n, err))
			}
			return body, nil
		}
	}
	paths := make([]string, len(set))
	for i, n := range set {
		paths[i] = filepath.Join(outDir, n)
	}
	return pointAtCopies(body), paths
}

// includeNames lists the distinct include names text references, in order,
// minus skip.
func includeNames(text string, skip map[string]bool) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range includeRefRE.FindAllStringSubmatch(text, -1) {
		if !seen[m[1]] && !skip[m[1]] {
			seen[m[1]] = true
			out = append(out, m[1])
		}
	}
	return out
}

// writeAtomic writes data to path through a temp file and a rename, so a
// concurrent render never reads a partial copy. An existing file is kept only
// when its bytes already match; anything else, a symlink included, is
// replaced. Directories are 0o700 and copies 0o600: the copies are prompt
// text, and nobody but the rendering user should be able to change them.
func writeAtomic(path, data string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := checkPrivateDir(dir); err != nil {
		return err
	}
	if info, err := os.Lstat(path); err == nil && info.Mode().IsRegular() {
		if existing, err := os.ReadFile(path); err == nil && string(existing) == data {
			return nil
		}
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	if _, err := tmp.WriteString(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// checkPrivateDir refuses a cache directory that is a symlink or that group
// or other users can write, so a copy cannot be swapped under the agent.
func checkPrivateDir(dir string) error {
	_, err := privateDirInfo(dir)
	return err
}

// privateDirInfo is checkPrivateDir's rule, returning the Lstat result.
func privateDirInfo(dir string) (os.FileInfo, error) {
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("%s is not a directory", dir)
	}
	if info.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("%s is writable by other users", dir)
	}
	return info, nil
}

// rewriteCrossSkillRefs points each skills/nightgauge-<x>/ reference at the
// sibling <root>/nightgauge-<x>/ when that directory exists.
func rewriteCrossSkillRefs(content, root string) string {
	return crossSkillRefRE.ReplaceAllStringFunc(content, func(match string) string {
		subs := crossSkillRefRE.FindStringSubmatch(match)
		sibling := filepath.Join(root, subs[2])
		if st, err := os.Stat(sibling); err != nil || !st.IsDir() {
			return match
		}
		return subs[1] + sibling + string(filepath.Separator)
	})
}

// frontmatter holds the SKILL.md header fields the pipeline consumes.
type frontmatter struct {
	Name              string
	AllowedTools      []string
	ProgrammaticTools []string
	MCPTools          []string
}

func (r *Result) applyFrontmatter(fm frontmatter) {
	r.SkillName = fm.Name
	r.AllowedTools = fm.AllowedTools
	r.ProgrammaticTools = fm.ProgrammaticTools
	r.MCPTools = fm.MCPTools
}

// errNoAllowedTools refuses a skill whose `allowed-tools` field is there but
// lists no tool (#2358). A skill without the field gets each runner's default:
// the extension's default set, which grants Bash, Write and Edit, and full
// access under Codex. A field that read as empty used to get that default too,
// so a list written in a form the reader did not know granted more than it
// named. A field written only in a form the reader cannot read, such as a flow
// sequence that never closes, lists no tool and is refused too (#2385). The
// SDK refuses the same skill (skillAllowedTools.ts).
var errNoAllowedTools = errors.New("allowed-tools is present but lists no tool: " +
	"list the tools the skill needs (allowed-tools: Read Grep), or remove the field")

// splitFrontmatter strips a leading YAML frontmatter block and returns the
// body plus the parsed header. A document without frontmatter is not an error:
// the plugin-command layout carries none. A header whose allowed-tools field
// lists no tool is (errNoAllowedTools).
func splitFrontmatter(content string) (body string, fm frontmatter, err error) {
	body = content
	if !strings.HasPrefix(content, "---\n") {
		return body, fm, nil
	}
	endIdx := strings.Index(content[4:], "\n---")
	if endIdx < 0 {
		return body, fm, nil
	}
	head := content[4 : 4+endIdx]
	body = content[4+endIdx+4:]
	allowedTools, declared := extractToolList(head, "allowed-tools")
	if declared && len(allowedTools) == 0 {
		return body, fm, errNoAllowedTools
	}
	programmaticTools, _ := extractToolList(head, "programmatic-tools")
	mcpTools, _ := extractToolList(head, "mcp-tools")
	return body, frontmatter{
		Name:              extractYAMLField(head, "name"),
		AllowedTools:      allowedTools,
		ProgrammaticTools: programmaticTools,
		MCPTools:          mcpTools,
	}, nil
}

// extractYAMLField does line-based extraction of a top-level YAML field.
func extractYAMLField(frontmatter string, key string) string {
	prefix := key + ":"
	for _, line := range strings.Split(frontmatter, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, prefix) {
			return strings.Trim(strings.TrimSpace(strings.TrimPrefix(trimmed, prefix)), "\"'")
		}
	}
	return ""
}

// extractToolList reads a frontmatter tool field into its entries, and reports
// whether the field is there at all. The field is the first line that is the
// key's entry (keyEntry), or YAML's explicit form of it (explicitKey), whose
// value is on the next line that is not blank or a comment when that line is
// a `:` at the key's indent. An explicit key with no such line has no value.
// fieldValue reads the value.
//
// It used to read the key's line alone, so a block list declared no tools, and
// the extension, which gives a skill that declares none its default set, then
// granted Bash, Write and Edit to a skill that asked for Read and Grep (#2358).
// It used to match only a line starting with `key:`, so a quoted key or a
// space before the colon read as no field, with the same result (#2385). The
// SDK reads the same grammar (skillAllowedTools.ts).
func extractToolList(frontmatter string, key string) (entries []string, present bool) {
	lines := strings.Split(frontmatter, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if entry, ok := keyEntry(trimmed, key); ok {
			return fieldValue(lines, i, entry), true
		}
		if !explicitKey(trimmed, key) {
			continue
		}
		for j := i + 1; j < len(lines); j++ {
			next := strings.TrimSpace(lines[j])
			if next == "" || strings.HasPrefix(next, "#") {
				continue
			}
			if value, ok := strings.CutPrefix(next, ":"); ok && indentOf(lines[j]) == indentOf(line) {
				return fieldValue(lines, j, value), true
			}
			break
		}
		return nil, true
	}
	return nil, false
}

// keyEntry returns the text after the colon when a trimmed line is key's
// entry, the key written as YAML writes an implicit one: bare, double-quoted
// or single-quoted, then any spaces or tabs, then the colon.
func keyEntry(trimmed, key string) (string, bool) {
	rest, ok := strings.CutPrefix(trimmed, key)
	if !ok && trimmed != "" && (trimmed[0] == '"' || trimmed[0] == '\'') {
		rest, ok = strings.CutPrefix(trimmed[1:], key+trimmed[:1])
	}
	if !ok {
		return "", false
	}
	return strings.CutPrefix(strings.TrimLeft(rest, " \t"), ":")
}

// explicitKey reports whether a trimmed line is YAML's explicit form of key's
// entry: `?`, whitespace, the key bare or quoted, and nothing after it but a
// comment. Its value follows on a `:` line.
func explicitKey(trimmed, key string) bool {
	rest, ok := strings.CutPrefix(trimmed, "?")
	if !ok || rest == "" {
		return false
	}
	if r, _ := utf8.DecodeRuneInString(rest); !unicode.IsSpace(r) {
		return false
	}
	name := stripComment(strings.TrimSpace(rest))
	return name == key || name == `"`+key+`"` || name == "'"+key+"'"
}

// fieldValue reads the entries of a tool field whose entry is on line at,
// entry being the text after its colon.
//
// A value there is read without its comment (stripComment). A block scalar
// header (`|` or `>`) reads as the block's text (blockScalar), split by
// splitTools. A quoted value or a flow sequence closed on that line
// (closedOnItsLine) is read by toolValue. Any other value there continues
// over the lines indented deeper than the key: they are joined to it with
// spaces and read by toolValue as one value, which is how YAML continues a
// plain value, a quoted one or a flow sequence onto the next lines.
//
// With no value there, the value is on the lines after it: a YAML block list,
// one `- entry` per line with each entry read by toolValue, or else the lines
// indented deeper than the key, joined with spaces and read by toolValue as
// one value. Whichever the first of those lines is decides which it is. Blank
// and `#` comment lines are skipped, and the first other line ends the value.
func fieldValue(lines []string, at int, entry string) []string {
	keyIndent := indentOf(lines[at])
	below := lines[at+1:]
	value := stripComment(strings.TrimSpace(entry))
	if blockScalarHeader(value) {
		return splitTools(blockScalar(below, keyIndent))
	}
	if closedOnItsLine(value) {
		return toolValue(value)
	}
	var entries, continued []string
	inList, inValue := false, value != ""
	if inValue {
		continued = append(continued, value)
	}
	for _, next := range below {
		item := strings.TrimSpace(next)
		if item == "" || strings.HasPrefix(item, "#") {
			continue
		}
		if rest, ok := listItem(item); ok && !inValue {
			inList = true
			entries = append(entries, toolValue(stripComment(rest))...)
			continue
		}
		if !inList && indentOf(next) > keyIndent {
			inValue = true
			continued = append(continued, stripComment(item))
			continue
		}
		break
	}
	if inValue {
		return toolValue(strings.Join(continued, " "))
	}
	return entries
}

// blockScalarHeader reports whether a value is a YAML block scalar header:
// `|` or `>`, then at most one chomping indicator (`+` or `-`) and one
// indentation indicator (a digit 1 to 9), in either order.
func blockScalarHeader(value string) bool {
	if !strings.HasPrefix(value, "|") && !strings.HasPrefix(value, ">") {
		return false
	}
	chomping, indentation := false, false
	for _, r := range value[1:] {
		switch {
		case (r == '+' || r == '-') && !chomping:
			chomping = true
		case r >= '1' && r <= '9' && !indentation:
			indentation = true
		default:
			return false
		}
	}
	return true
}

// blockScalar returns the text of a block scalar whose header is on the key's
// line: the lines below it up to the first line, not blank, that is no deeper
// than the key. A `#` in it is text, as YAML reads it, not a comment.
func blockScalar(below []string, keyIndent int) string {
	var text []string
	for _, line := range below {
		if strings.TrimSpace(line) != "" && indentOf(line) <= keyIndent {
			break
		}
		text = append(text, line)
	}
	return strings.Join(text, "\n")
}

// closedOnItsLine reports whether a value is a quoted value or a flow
// sequence that ends on its own line. Any other value on the key's line
// continues over the deeper lines below it, as YAML continues a plain value
// and a quoted value or flow sequence that is not closed yet.
func closedOnItsLine(value string) bool {
	if strings.HasPrefix(value, "[") {
		return strings.Contains(value, "]")
	}
	if value == "" || (value[0] != '"' && value[0] != '\'') {
		return false
	}
	return len(value) >= 2 && value[len(value)-1] == value[0]
}

// listItem reports whether a trimmed line is a YAML block list item, a dash
// alone or a dash and whitespace (`-Read` is not one), and returns its text.
func listItem(item string) (string, bool) {
	rest, ok := strings.CutPrefix(item, "-")
	if !ok || (rest != "" && strings.TrimLeftFunc(rest, unicode.IsSpace) == rest) {
		return "", false
	}
	return strings.TrimSpace(rest), true
}

// indentOf counts the whitespace characters (unicode.IsSpace) a line starts
// with. It counts characters, not bytes, as the SDK does.
func indentOf(line string) int {
	return utf8.RuneCountInString(line) - utf8.RuneCountInString(strings.TrimLeftFunc(line, unicode.IsSpace))
}

// stripComment drops a YAML comment from a trimmed value: a `#` at its start
// or after whitespace, outside parentheses as splitTools counts them, and
// everything after it. `Read Grep # not Bash` used to grant Bash.
func stripComment(value string) string {
	depth, afterSpace := 0, true
	for i, r := range value {
		switch {
		case r == '#' && depth == 0 && afterSpace:
			return strings.TrimSpace(value[:i])
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		}
		afterSpace = unicode.IsSpace(r)
	}
	return value
}

// toolValue reads one value of a tool field, trimmed and without its comment.
// A YAML flow sequence, from `[` to `]`, reads as its items: splitTools splits
// what is between the brackets, and each item loses the quotes around it, so
// `[Read, "Bash(gh *)"]` lists Read and Bash(gh *). It used to read as `[Read`
// and `"Bash(gh *)"]`, which grant nothing. Any other value loses the quotes
// around it as a whole and is split by splitTools.
//
// A value that starts with `|` or `>` is a block scalar this reader takes no
// text for (one on the key's line is read by fieldValue), and a flow sequence
// with no `]` is never closed: neither lists a tool. Each used to read as a
// junk entry such as `|` or `[Read`, which grants nothing (#2385).
func toolValue(value string) []string {
	if strings.HasPrefix(value, "|") || strings.HasPrefix(value, ">") {
		return nil
	}
	if inner, ok := strings.CutPrefix(value, "["); ok {
		if inner, ok := strings.CutSuffix(inner, "]"); ok {
			var entries []string
			for _, entry := range splitTools(inner) {
				if entry = strings.Trim(entry, "\"'"); entry != "" {
					entries = append(entries, entry)
				}
			}
			return entries
		}
		if !strings.Contains(inner, "]") {
			return nil
		}
	}
	return splitTools(strings.Trim(value, "\"'"))
}

// splitTools splits a frontmatter tool list into its entries.
//
// Entries are separated by whitespace or commas, so the Agent Skills form
// (`Read Grep Glob`) and Claude Code's (`Read, Grep, Glob`) read the same. A
// separator inside parentheses does not split: a `Tool(pattern)` entry stays
// whole, so `Bash(gh *)` is one entry. It used to split on whitespace alone,
// which cut that entry into `Bash(gh` and `*)` and kept a comma on the tool
// name before it (#2358). An unclosed parenthesis keeps the rest of the list
// in its entry. The SDK reads the same grammar (skillAllowedTools.ts); both
// test suites read testdata/allowed_tools_expected.json, so the two cannot
// drift apart.
//
// It reports what the skill DECLARES, verbatim. It used to drop
// AskUserQuestion here, which was a headless-execution policy applied at parse
// time by a composer that has no idea who is calling: the same render serves
// the interactive dispatcher, where AskUserQuestion is exactly the tool the
// user is present to answer. Filtering therefore moved to the headless callers
// (FilterHeadlessTools) so the envelope stays a truthful reading of the
// frontmatter — #79 caught this by way of an interactive test that asserted
// the declared tool survives.
func splitTools(tools string) []string {
	var entries []string
	start, depth := -1, 0
	for i, r := range tools {
		switch {
		case depth == 0 && (r == ',' || unicode.IsSpace(r)):
			if start >= 0 {
				entries = append(entries, tools[start:i])
				start = -1
			}
			continue
		case r == '(':
			depth++
		case r == ')' && depth > 0:
			depth--
		}
		if start < 0 {
			start = i
		}
	}
	if start >= 0 {
		entries = append(entries, tools[start:])
	}
	return entries
}

// ErrNoHeadlessTools refuses a headless run of a skill whose allowed-tools
// lists tools but none a non-interactive run can use: today, a skill that
// declares only AskUserQuestion (#2390). Filtering left such a skill with no
// tools, which every headless caller then handed its adapter exactly as it
// hands a skill with no allowed-tools field, and Codex maps that to full
// access: the skill that asked for the least ran with the sandbox bypassed.
// Refusing is the fail-closed answer on every adapter: the skill can do
// nothing but ask a user, and a headless run has none to ask. A skill without
// the field is not refused; it keeps each runner's documented default.
var ErrNoHeadlessTools = errors.New("allowed-tools lists no tool a headless run can use " +
	"(AskUserQuestion needs a user present): add the tools the skill needs, or run it interactively")

// FilterHeadlessTools removes tools that cannot work in a non-interactive run.
//
// Exactly one tool qualifies today: the Claude CLI treats an AskUserQuestion
// call under `-p` as a permission denial, so the agent retries it in a loop and
// floods the output (#118, #171, #205). Every headless dispatcher applies it
// (Options.Headless) and the interactive dispatchers deliberately do not.
//
// A list that declares tools and keeps none fails closed with
// ErrNoHeadlessTools (#2390). An empty input is a skill that declares none
// and is returned unchanged.
func FilterHeadlessTools(tools []string) ([]string, error) {
	if len(tools) == 0 {
		return tools, nil
	}
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		if t != "AskUserQuestion" {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return nil, ErrNoHeadlessTools
	}
	return out, nil
}

// DefaultRoots is the conventional skills-root list for a workspace checkout.
// Hosts with their own discovery (the extension's bundle path) pass roots
// explicitly instead.
//
// One root, deliberately (#79). This used to also list
// `claude-plugins/nightgauge/commands` as the "plugin-command layout" fallback,
// which never resolved a stage skill: `git log --diff-filter=A` over that
// directory returns exactly one file for the life of the repository
// (`model-routing-report.md`), and ADR 007's #3876 amendment retired command
// wrappers altogether — "the skill IS the slash command". The plugin's own
// skills live at `claude-plugins/nightgauge/skills/<short>/` and are a
// GENERATED mirror of this tree (scripts/install-agent-skills.sh
// sync_plugin_skills), read by Claude Code's loader rather than by a render.
// A second root that cannot match is not a harmless fallback: it is a
// documented-looking answer to "where else do we look?" that costs a stat per
// stage and hides the fact that there is no second source.
//
// THE BUNDLE IS A SECOND SOURCE, AND IT CAN MATCH (#874). The paragraph above
// is still right about `claude-plugins/.../commands`, but its conclusion — one
// root, always — was generalised from that one dead layout to "there is no
// second source", and that is false. The VSCode extension ships the pipeline
// skills at `dist/skills/` beside the binary at `dist/bin/nightgauge`, and the
// TypeScript host already searched both.
// Only the Go-direct path did not, so `nightgauge queue run` and the Go
// autonomous scheduler could not render a single stage skill in any repository
// that does not vendor this repo's `skills/` tree — i.e. every user's repo,
// while the file they needed sat one directory over from the running binary.
//
// ADR 016 §4 makes skill LOCATION the host's job because the bundle path
// depends on the extension host. That holds for the IPC path, where the host
// passes roots explicitly. The Go-direct path has no host to ask, so it asks
// the one thing it does know: where its own executable lives. The IPC host
// keeps discovering its bundle, and passes that fact to `skill roots`, because
// its self-heal is not something the binary can see. It does not decide order.
//
// The objection above is answered rather than ignored: the bundle root is
// listed ONLY when it resolves to a real directory, so the returned list
// never contains a root that cannot match.
//
// THE OPERATOR CAN NAME A THIRD SOURCE (#2220). A binary built with `go build`
// or `go install` into any other location has no skills tree beside it, so the
// Go-direct path worked only inside this repository or from the extension
// bundle. SkillsRootEnv names a skills tree explicitly. Unlike the bundle arm
// it is listed even when it does not resolve: the operator asked for it, and a
// typo must show up in the not-found error's search list rather than vanish.
//
// THE CLAUDE CODE PLUGIN IS A FOURTH SOURCE (#3755). A `go install` and a
// plugin-only install have no bundle beside the binary (nor does a release
// tarball, #3798) and no skills/ in the user's repository, so those
// terminal installs left doctor blocked on NGD002. Installing the plugin from the `#stable`
// marketplace clones this repository to
// <claude-dir>/plugins/marketplaces/nightgauge-plugins/, whose root skills/
// is exactly the nightgauge-<stage>/SKILL.md layout Locate matches. That
// clone is listed only when it exists, like the bundle, and ranked last: it
// tracks `#stable` rather than this binary, so it fills the gap when nothing
// else resolves and never replaces a build's own skills or a checkout's.
//
// The order itself lives in ResolveRoots, which every host shares.
func DefaultRoots(workspaceRoot string) []string {
	exe, err := os.Executable()
	if err != nil {
		exe = ""
	}
	// A refused plugin tree is omitted, as a refused bundle is.
	plugin, _ := PluginSkillsRoot()
	return defaultRoots(workspaceRoot, exe, os.Getenv(SkillsRootEnv), plugin)
}

// PluginMarketplaceName is the marketplace name the `#stable` install
// registers (.claude-plugin/marketplace.json), and so the directory Claude
// Code clones it into under <claude-dir>/plugins/marketplaces/.
const PluginMarketplaceName = "nightgauge-plugins"

// PluginMarketplaceAddCommand and PluginInstallCommand are the terminal
// commands that install the Claude Code plugin, and with it the skills tree
// PluginSkillsRoot finds. Remedies quote them verbatim so a user can paste them.
const (
	PluginMarketplaceAddCommand = "claude plugin marketplace add " +
		"https://github.com/nightgauge/nightgauge.git#stable"
	PluginInstallCommand = "claude plugin install nightgauge@" + PluginMarketplaceName
)

// ClaudeConfigDirEnv is Claude Code's own override of its ~/.claude directory.
const ClaudeConfigDirEnv = "CLAUDE_CONFIG_DIR"

// skillsDirName is the directory that holds the skill directories in every
// layout the binary searches: the extension bundle, a hand-installed flat
// layout, a workspace checkout and the plugin's marketplace clone.
const skillsDirName = "skills"

// pluginSkillsSubpath is the marketplace clone's skills tree relative to the
// Claude directory; the lookup and the user-facing text both derive from it.
var pluginSkillsSubpath = []string{"plugins", "marketplaces", PluginMarketplaceName, skillsDirName}

// pluginSkillsRootDisplay is PluginSkillsRoot's location as a user reads it.
var pluginSkillsRootDisplay = "~/.claude/" + strings.Join(pluginSkillsSubpath, "/") +
	" (under $" + ClaudeConfigDirEnv + " when set)"

// PluginSkillsRootDisplay returns where PluginSkillsRoot looks, for messages
// that must name the directory whether or not it exists.
func PluginSkillsRootDisplay() string { return pluginSkillsRootDisplay }

// PluginSkillsRoot is the Claude Code marketplace clone's skills tree. It
// returns ("", nil) when there is none, ("", *BundleRefusal) when one exists
// but the bundle trust rule refused it (#4008), and (root, nil) when trusted.
// The Claude directory follows Claude Code's own rule: $CLAUDE_CONFIG_DIR when
// set, else ~/.claude. A found root or a refusal is reused for rootCacheTTL
// per Claude directory and home (#3669); an absent tree is checked every call.
func PluginSkillsRoot() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		home = ""
	}
	claudeConfigDir := os.Getenv(ClaudeConfigDirEnv)
	return pluginRootCache.get(claudeConfigDir+"\x00"+home, func() (string, error) {
		return pluginSkillsRootFn(claudeConfigDir, home)
	})
}

// rootCacheTTL bounds how long a judged skills root is reused. Every stage of
// every run asks for the bundle and plugin roots, and each answer walks and
// trust-checks a whole tree (#3669). The trees change only on an extension or
// plugin update, so a short reuse window removes the repeated walks while a
// replaced tree is judged again within seconds.
const rootCacheTTL = 30 * time.Second

// rootCache memoizes one judged skills root per key, the refusal included.
// "No tree" is not cached: finding that is one stat, and caching it would hide
// a plugin installed moments later.
type rootCache struct {
	mu      sync.Mutex
	entries map[string]rootCacheEntry
}

type rootCacheEntry struct {
	root    string
	err     error
	expires time.Time
}

// rootCacheNow is the clock the caches read; a variable so a test can expire
// an entry without sleeping.
var rootCacheNow = time.Now

func (c *rootCache) get(key string, judge func() (string, error)) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := rootCacheNow()
	if e, ok := c.entries[key]; ok && now.Before(e.expires) {
		return e.root, e.err
	}
	root, err := judge()
	if root == "" && err == nil {
		return root, err
	}
	if c.entries == nil {
		c.entries = map[string]rootCacheEntry{}
	}
	c.entries[key] = rootCacheEntry{root: root, err: err, expires: now.Add(rootCacheTTL)}
	return root, err
}

func (c *rootCache) reset() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}

var (
	bundleRootCache rootCache
	pluginRootCache rootCache
	// bundleSkillsRootFn and pluginSkillsRootFn are the uncached judges; seams
	// so a test can count the walks the caches save.
	bundleSkillsRootFn = bundleSkillsRoot
	pluginSkillsRootFn = pluginSkillsRoot
)

// resetRootCaches drops every cached root, for tests.
func resetRootCaches() {
	bundleRootCache.reset()
	pluginRootCache.reset()
}

// pluginSkillsRoot is PluginSkillsRoot with its environment injected.
// The tree renders into prompts when nothing above it holds a stage, so it
// passes the same trust rule as the bundle (#4008): trustedBundleDir judges
// the symlink chain hop by hop and returns the resolved tree, never a link.
func pluginSkillsRoot(claudeConfigDir, home string) (string, error) {
	claudeDir := strings.TrimSpace(claudeConfigDir)
	if claudeDir == "" {
		if home == "" {
			return "", nil
		}
		claudeDir = filepath.Join(home, ".claude")
	}
	candidate := filepath.Join(append([]string{claudeDir}, pluginSkillsSubpath...)...)
	if info, err := os.Stat(candidate); err != nil || !info.IsDir() {
		return "", nil
	}
	return trustedBundleDir(candidate)
}

// SkillsRootEnv is the environment variable naming an explicit skills tree:
// a directory containing nightgauge-issue-pickup/SKILL.md and its siblings.
const SkillsRootEnv = "NIGHTGAUGE_SKILLS_ROOT"

// RootInputs are the facts a host knows about where skills can live. Hosts
// supply facts and ResolveRoots decides the order, so the order has one
// implementation (#2718, ADR 016 amendment).
type RootInputs struct {
	// Workspace is the checkout the run is rooted at, not its skills/ directory.
	// On a pipeline run that is the issue's worktree. Empty omits the root.
	Workspace string
	// Bundle is a build's own skills tree. Empty omits the root.
	Bundle string
	// Override is the operator's explicit tree, SkillsRootEnv.
	Override string
	// Plugin is the Claude Code marketplace clone's skills tree,
	// PluginSkillsRoot. It is always ranked last. Empty omits the root.
	Plugin string
	// WorkspaceFirst ranks the workspace ahead of the bundle, for an Extension
	// Development or Test host: testing the checkout is why those hosts exist.
	WorkspaceFirst bool
}

// ResolveRoots is the one statement of the skill-root order, first match wins.
//
// THE ORDER IS OVERRIDE, BUNDLE, WORKSPACE (#2718). An explicit choice beats an
// inferred one, and a build runs the skills it shipped: with the workspace
// first, any repository holding skills/nightgauge-<stage>/SKILL.md replaced
// that stage's prompt, and an installed build dogfooding this repository never
// exercised its own bundle. The workspace stays as the last root, so a skill
// the bundle lacks still resolves. A contributor testing a live tree sets
// SkillsRootEnv. The override is listed even when it does not exist, so a typo
// shows in the not-found error.
//
// THE PLUGIN COMES LAST, IN EVERY MODE (#3755). The Claude Code marketplace
// clone tracks `#stable`, not this build, so it only resolves a stage nothing
// above it holds: the terminal install with no bundle and no checkout.
func ResolveRoots(in RootInputs) []string {
	var roots []string
	if override := strings.TrimSpace(in.Override); override != "" {
		roots = append(roots, override)
	}
	workspace := ""
	if in.Workspace != "" {
		workspace = filepath.Join(in.Workspace, skillsDirName)
	}
	inferred := []string{in.Bundle, workspace, in.Plugin}
	if in.WorkspaceFirst {
		inferred = []string{workspace, in.Bundle, in.Plugin}
	}
	for _, root := range inferred {
		if root != "" {
			roots = append(roots, root)
		}
	}
	return roots
}

// ExecutableBundleRoot is the skills tree beside the running binary. It
// returns ("", nil) when there is no bundle, ("", *BundleRefusal) when one
// exists but a trust rule refused it (#3790), and (root, nil) when trusted.
// A found root or a refusal is reused for rootCacheTTL (#3669).
func ExecutableBundleRoot() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", nil
	}
	return bundleRootCache.get(exe, func() (string, error) { return bundleSkillsRootFn(exe) })
}

// defaultRoots is DefaultRoots with the executable path, the override and the
// plugin root injected, so every arm is testable without a real bundle,
// environment or Claude Code install. A refused bundle is omitted.
func defaultRoots(workspaceRoot, exe, override, plugin string) []string {
	bundle, _ := bundleSkillsRoot(exe)
	return ResolveRoots(RootInputs{
		Workspace: workspaceRoot,
		Bundle:    bundle,
		Override:  override,
		Plugin:    plugin,
	})
}

// BundleRefusalKind names which trust rule refused a skills tree: the bundle
// (#3790) or the plugin marketplace clone (#4008).
type BundleRefusalKind string

// The trust rules a bundled or plugin skills tree can fail (#3790, #4008).
const (
	// BundleRefusedWritable: the resolved tree is group- or other-writable.
	BundleRefusedWritable BundleRefusalKind = "writable"
	// BundleRefusedOwner: the resolved tree is owned by neither the current user nor root.
	BundleRefusedOwner BundleRefusalKind = "owner"
	// BundleRefusedSymlink: a link in the chain has an untrusted owner, the
	// chain is unreadable or too deep, or it does not end at a directory.
	BundleRefusedSymlink BundleRefusalKind = "symlink"
	// BundleRefusedContainer: the directory holding the tree or a link is
	// shared-writable or untrusted.
	BundleRefusedContainer BundleRefusalKind = "container"
	// BundleRefusedAncestor: an ancestor directory is shared-writable without
	// the sticky bit, or untrusted.
	BundleRefusedAncestor BundleRefusalKind = "ancestor"
	// BundleRefusedNested: an entry inside the tree is writable or untrusted.
	BundleRefusedNested BundleRefusalKind = "nested"
)

// BundleRefusal reports why a skills tree judged by trustedBundleDir — the
// bundle or the plugin marketplace clone (#4008) — was not trusted.
type BundleRefusal struct {
	Candidate string            // the bundle or marketplace skills path considered
	Path      string            // the exact path the failing rule judged
	Kind      BundleRefusalKind // which rule failed
	Reason    string            // human text, e.g. "group-writable (mode drwxrwxr-x)"
}

// Owner and writable refusals carry these reason texts, so a caller can tell
// which fix applies whatever rule (Kind) failed.
const (
	bundleReasonOwner      = "is owned by neither the current user nor root"
	bundleReasonUnreadable = "cannot be read: "
)

// OwnerRefusal reports whether the judged path failed the owner rule.
func (r *BundleRefusal) OwnerRefusal() bool { return strings.Contains(r.Reason, bundleReasonOwner) }

// WritableRefusal reports whether the judged path failed the shared-write rule.
func (r *BundleRefusal) WritableRefusal() bool { return strings.Contains(r.Reason, "-writable (mode ") }

func (r *BundleRefusal) Error() string {
	return fmt.Sprintf("skills tree %s refused: %s %s", r.Candidate, r.Path, r.Reason)
}

// bundleOwnerTrustedFn is the owner rule the trust walk applies; a variable so
// a test can mark a chosen path untrusted without running as root.
var bundleOwnerTrustedFn = bundleOwnerTrusted

// maxBundleLinkHops bounds the symlink chain the trust walk follows.
const maxBundleLinkHops = 40

// bundleSkillsRoot returns the skills tree shipped alongside this binary.
// ("", nil) means there is not one — a plain `go build` output, or a binary
// installed somewhere without the bundle layout, both of which must keep
// working. ("", *BundleRefusal) means a tree exists but was not trusted.
//
// Two layouts ship a tree, checked in this order:
//
//   - Flat, `<dir>/nightgauge` beside `<dir>/skills/`: a hand install that
//     puts skills/ next to the binary, the same shape internal/shippedfiles
//     reads its payloads from (#3383). Release archives do not ship skills/
//     (#3798).
//   - Prefixed, `<prefix>/bin/nightgauge` beside `<prefix>/skills/`: the
//     extension packages it with prefix `<bundle>/dist`, and a hand install
//     (for example `~/.local/share/<name>/bin` + `~/.local/share/<name>/skills`)
//     uses the same shape. `dist/bin/skills` does not exist, so the flat arm
//     never shadows it.
//
// Symlinks are resolved first — a binary reached through a symlink
// (a PATH shim, Homebrew) would otherwise compute the root from the link's
// directory instead of the real bundle's.
//
// The bundle outranks the workspace, so it must be trusted before it is used
// (#3774). The first candidate that exists decides (a regular file named
// skills is not a tree and is passed over); trustedBundleDir states the rule.
// A refused candidate never falls through to the other layout, so a planted
// tree cannot redirect resolution.
func bundleSkillsRoot(exe string) (string, error) {
	if exe == "" {
		return "", nil
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	dir := filepath.Dir(exe)
	for _, candidate := range []string{
		filepath.Join(dir, skillsDirName),
		filepath.Join(filepath.Dir(dir), skillsDirName),
	} {
		if info, err := os.Stat(candidate); err != nil || !info.IsDir() {
			continue
		}
		resolved, err := trustedBundleDir(candidate)
		if err != nil {
			return "", err
		}
		return resolved, nil
	}
	return "", nil
}

// trustedBundleDir walks path's symlink chain hop by hop and returns the
// directory it resolves to, or a *BundleRefusal naming the rule that failed.
// For every hop, and for the final tree, the directory holding the entry must
// be owned by the current user or root and not group- or other-writable
// (#3793, #3796), and each of that directory's ancestors must be owned by one
// of them and not shared-writable unless sticky (#3791). Each link must have a
// trusted owner. The resolved tree must be private to the current user or root
// (#3774), and so must every non-symlink entry inside it (#3791). The resolved
// path that was judged is returned, never a link. It also gates the plugin
// marketplace tree (#4008), so a change to this rule changes both trees.
func trustedBundleDir(path string) (string, error) {
	refuse := func(judged string, kind BundleRefusalKind, reason string) (string, error) {
		return "", &BundleRefusal{Candidate: path, Path: judged, Kind: kind, Reason: reason}
	}
	cur := path
	for hop := 0; ; hop++ {
		if hop > maxBundleLinkHops {
			return refuse(cur, BundleRefusedSymlink, "has too many symlink hops")
		}
		realDir, err := filepath.EvalSymlinks(filepath.Dir(cur))
		if err != nil {
			return refuse(filepath.Dir(cur), BundleRefusedContainer, "cannot be resolved: "+err.Error())
		}
		if judged, kind, reason := trustedContainer(realDir); kind != "" {
			return refuse(judged, kind, reason)
		}
		cur = filepath.Join(realDir, filepath.Base(cur))
		info, err := os.Lstat(cur)
		if err != nil {
			return refuse(cur, BundleRefusedSymlink, bundleReasonUnreadable+err.Error())
		}
		if info.Mode()&os.ModeSymlink == 0 {
			break
		}
		if !bundleOwnerTrustedFn(info) {
			return refuse(cur, BundleRefusedSymlink, bundleReasonOwner)
		}
		target, err := os.Readlink(cur)
		if err != nil {
			return refuse(cur, BundleRefusedSymlink, bundleReasonUnreadable+err.Error())
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(realDir, target)
		}
		cur = filepath.Clean(target)
	}
	info, err := os.Lstat(cur)
	if err != nil {
		return refuse(cur, BundleRefusedSymlink, bundleReasonUnreadable+err.Error())
	}
	if !info.IsDir() {
		return refuse(cur, BundleRefusedSymlink, "does not resolve to a directory")
	}
	if reason := writableReason(info); reason != "" {
		return refuse(cur, BundleRefusedWritable, reason)
	}
	if !bundleOwnerTrustedFn(info) {
		return refuse(cur, BundleRefusedOwner, bundleReasonOwner)
	}
	// Symlinks inside the tree are not followed or judged (out of scope, #3790).
	var nested *BundleRefusal
	stop := func(p, reason string) error {
		nested = &BundleRefusal{Candidate: path, Path: p, Kind: BundleRefusedNested, Reason: reason}
		return fs.SkipAll
	}
	walkErr := filepath.WalkDir(cur, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return stop(p, bundleReasonUnreadable+err.Error())
		}
		if p == cur || d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		entry, err := d.Info()
		if err != nil {
			return stop(p, bundleReasonUnreadable+err.Error())
		}
		if reason := writableReason(entry); reason != "" {
			return stop(p, reason)
		}
		if !bundleOwnerTrustedFn(entry) {
			return stop(p, bundleReasonOwner)
		}
		return nil
	})
	if nested != nil {
		return "", nested
	}
	if walkErr != nil {
		return refuse(cur, BundleRefusedNested, "cannot be walked: "+walkErr.Error())
	}
	return cur, nil
}

// trustedContainer judges dir, the real directory holding a judged entry, and
// its ancestors. dir itself gets no sticky exemption; an ancestor does,
// because a sticky directory stops other users renaming entries they do not
// own. It returns the failing path, the kind and the reason, or kind "".
func trustedContainer(dir string) (string, BundleRefusalKind, string) {
	info, err := os.Lstat(dir)
	if err != nil {
		return dir, BundleRefusedContainer, bundleReasonUnreadable + err.Error()
	}
	if reason := writableReason(info); reason != "" {
		return dir, BundleRefusedContainer, reason
	}
	if !bundleOwnerTrustedFn(info) {
		return dir, BundleRefusedContainer, bundleReasonOwner
	}
	for anc := filepath.Dir(dir); ; anc = filepath.Dir(anc) {
		info, err := os.Lstat(anc)
		if err != nil {
			return anc, BundleRefusedAncestor, bundleReasonUnreadable + err.Error()
		}
		if info.Mode()&os.ModeSticky == 0 {
			if reason := writableReason(info); reason != "" {
				return anc, BundleRefusedAncestor, reason
			}
		}
		if !bundleOwnerTrustedFn(info) {
			return anc, BundleRefusedAncestor, bundleReasonOwner
		}
		if parent := filepath.Dir(anc); parent == anc {
			break
		}
	}
	return "", "", ""
}

// writableReason describes info's group/other write bits, or "" when neither
// is set.
func writableReason(info fs.FileInfo) string {
	perm := info.Mode().Perm()
	switch {
	case perm&0o022 == 0o022:
		return fmt.Sprintf("is group- and other-writable (mode %s)", info.Mode())
	case perm&0o020 != 0:
		return fmt.Sprintf("is group-writable (mode %s)", info.Mode())
	case perm&0o002 != 0:
		return fmt.Sprintf("is other-writable (mode %s)", info.Mode())
	}
	return ""
}

// BundledClaudePluginDir returns the Claude plugin shipped alongside exe, or ""
// when there is not one (#2723). It uses only bundleSkillsRoot's prefixed
// layout, `<prefix>/bin/nightgauge` beside `<prefix>/claude-plugins/nightgauge`
// (a release archive ships no claude-plugins/), and
// resolves symlinks the same way. A directory counts only when it holds
// hooks/hooks.json: the gates are the reason to load it, and a plugin with no
// hooks would satisfy the init check with none of them running.
//
// A non-empty answer makes a build "bundled", and so does the bundle stamp
// (ClaudePluginBundleStamped): the stage runner stops a bundled build's stage
// when this plugin did not load, and only warns otherwise.
func BundledClaudePluginDir(exe string) string {
	if exe == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	candidate := filepath.Join(filepath.Dir(filepath.Dir(exe)), "claude-plugins", "nightgauge")
	if info, err := os.Stat(filepath.Join(candidate, "hooks", "hooks.json")); err == nil && !info.IsDir() {
		return candidate
	}
	return ""
}

// ClaudePluginBundleStampName is the file the VSIX bundle step writes at
// `<prefix>/claude-plugin-bundled` once the plugin is in place (#2883).
const ClaudePluginBundleStampName = "claude-plugin-bundled"

// ClaudePluginBundleStamped reports whether exe was shipped as a bundle with
// the Claude plugin. Unlike BundledClaudePluginDir it does not depend on the
// plugin being intact, so a bundle that lost hooks/hooks.json still reads as
// bundled and its stages stop instead of warning.
func ClaudePluginBundleStamped(exe string) bool {
	if exe == "" {
		return false
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	info, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(exe)), ClaudePluginBundleStampName))
	return err == nil && !info.IsDir()
}

// phaseMarkerRE matches the literal phase-marker HTML comment the Phase
// Marker Protocol emits (`<!-- phase:start name="..." index=N total=T
// stage="..." -->`) — the orchestrator counts these, so it is the one element
// class in CompactionMarkers with an unambiguous, machine-checkable shape.
var phaseMarkerRE = regexp.MustCompile(`<!-- phase:start name="[^"]*" index=\d+ total=\d+ stage="[^"]*" -->`)

// mustSurviveHeadingRE matches a markdown heading naming a gate, an artifact
// contract or the Completion Checklist — the other three ADR 023 §Q5
// must-survive-compaction element classes, which (unlike the phase marker)
// have no single fixed literal string and are instead identified by their
// heading text. `#{2,4}`, not `#{1,4}`: every skill's bash code fences carry
// single-`#` shell comments ("# Skip CI check gate...", a bypass-tracking
// issue reference in skills/_shared/CI_GATE.md),
// and a level-1 minimum would treat every one that happens to say "gate" as a
// must-survive heading — noise this package's own skills are full of, not a
// real heading.
var mustSurviveHeadingRE = regexp.MustCompile(`(?mi)^#{2,4}[ \t]*.*\b(gate|contract|checklist)\b.*$`)

// denyRuleRE matches a bold deny-rule line — "**NEVER ...**" / "**...MUST
// NOT...**" on a SINGLE markdown line. The shape every deny rule in this
// repo's skills already uses (e.g. `**NEVER** write your own polling loop`).
// Deliberately line-bounded (`[^*\n]*`, no `(?s)`): markdown bold spans are
// used pervasively for plain emphasis (`**Clean state**`), and a multi-line
// variant risks its non-greedy search leaping from one unrelated bold run's
// closing `**` to a much later one, swallowing everything between. A deny
// rule that itself wraps across a markdown line (pr-merge's "NEVER pass
// `--admin`" rule) is not caught by this generic scan — compact_test.go
// checks THAT one directly with `strings.Contains`, verbatim, which is a
// tighter and more honest guarantee than a regex spanning arbitrary bold
// text would be.
var denyRuleRE = regexp.MustCompile(`(?m)\*\*[^*\n]*\b(NEVER|MUST NOT)\b[^*\n]*\*\*`)

// CompactionMarkers extracts the ADR 023 §Q5 must-survive-compaction elements
// from rendered stage content: phase markers, gate/artifact-contract/
// Completion-Checklist headings, and bold deny-rule lines. Sorted and
// deduplicated so two renders' marker sets compare with a plain "is B a
// superset of A" check (compact_test.go's marker-parity table test) instead
// of a line-by-line diff that would be sensitive to reordering that changes
// nothing load-bearing.
func CompactionMarkers(content string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		out = append(out, s)
	}
	for _, m := range phaseMarkerRE.FindAllString(content, -1) {
		add(m)
	}
	for _, m := range mustSurviveHeadingRE.FindAllString(content, -1) {
		add(m)
	}
	for _, m := range denyRuleRE.FindAllString(content, -1) {
		add(m)
	}
	sort.Strings(out)
	return out
}
