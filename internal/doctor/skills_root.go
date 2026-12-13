package doctor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nightgauge/nightgauge/internal/skillrender"
)

// skillsRootFindings reports whether THIS binary, run from startDir's repository,
// can locate every stage's SKILL.md through skillrender.DefaultRoots — the
// same roots `nightgauge run` and the scheduler render from (#2220). It is
// offline: a stat per candidate plus a walk of the bundled and plugin trees. A miss is a blocker (ADR-025 NGD002) naming the
// roots searched and runnable remedies (#3755), because a run fails in seconds on it.
// A bundled or plugin tree a trust rule refused is named in the finding or the
// detail (#3790, #4008).
func skillsRootFindings(startDir string) ([]Finding, string) {
	bundle, refusal := executableBundleRoot()
	plugin, pluginRefusal := pluginSkillsRoot()
	roots := skillrender.ResolveRoots(skillrender.RootInputs{
		Workspace: repoRootOf(startDir),
		Bundle:    bundle,
		Override:  os.Getenv(skillrender.SkillsRootEnv),
		Plugin:    plugin,
	})
	return skillsRootFindingsIn(roots, refusal, pluginRefusal)
}

// executableBundleRoot is the bundle lookup; a variable so a test can stand a
// refusal in for the tree beside the test binary.
var executableBundleRoot = skillrender.ExecutableBundleRoot

// pluginSkillsRoot is the plugin marketplace lookup; a variable so a test can
// stand a refusal in for the user's real Claude Code install (#4008).
var pluginSkillsRoot = skillrender.PluginSkillsRoot

// skillsRootFindingsIn judges roots. refusalErr is ExecutableBundleRoot's
// error: nil, or the *skillrender.BundleRefusal naming why the bundled tree
// is not among roots (#3790). pluginErr is PluginSkillsRoot's error, the same
// for the plugin marketplace tree (#4008).
func skillsRootFindingsIn(roots []string, refusalErr, pluginErr error) ([]Finding, string) {
	var refusal, pluginRefusal *skillrender.BundleRefusal
	errors.As(refusalErr, &refusal)
	errors.As(pluginErr, &pluginRefusal)
	stages := make([]string, 0, len(skillrender.StageSkillDirs))
	for stage := range skillrender.StageSkillDirs {
		stages = append(stages, stage)
	}
	sort.Strings(stages)

	var missing []string
	found := map[string]bool{}
	for _, stage := range stages {
		path, err := skillrender.Locate(stage, roots)
		if err != nil {
			missing = append(missing, stage)
			continue
		}
		for _, root := range roots {
			if abs, err := filepath.Abs(root); err == nil && strings.HasPrefix(path, abs+string(filepath.Separator)) {
				found[abs] = true
				break
			}
		}
	}
	searched := strings.Join(roots, ", ")
	if len(missing) == 0 {
		var used []string
		for r := range found {
			used = append(used, r)
		}
		sort.Strings(used)
		detail := fmt.Sprintf("all %d stage skills located (resolved from %s; searched %s)",
			len(stages), strings.Join(used, ", "), searched)
		if refusal != nil {
			detail += fmt.Sprintf("; bundled tree %s refused: %s %s", refusal.Candidate, refusal.Path, refusal.Reason)
		}
		if pluginRefusal != nil {
			detail += fmt.Sprintf("; plugin tree %s refused: %s %s",
				pluginRefusal.Candidate, pluginRefusal.Path, pluginRefusal.Reason)
		}
		return nil, detail
	}
	const check, code = "skills", "NGD002"
	example, ok := skillrender.StageSkillDirs["issue-pickup"]
	if !ok {
		example = "nightgauge-<stage>"
	}
	detail := fmt.Sprintf("searched %s. A run needing these stages fails before dispatch", searched)
	evidence := map[string]string{"missing": strings.Join(missing, ", "), "searched": searched}
	var steps []string
	if refusal != nil {
		detail += fmt.Sprintf(". The bundled skills tree %s was refused: %s %s",
			refusal.Candidate, refusal.Path, refusal.Reason)
		evidence["bundle_refused"] = refusal.Reason
		evidence["bundle_refused_path"] = refusal.Path
		evidence["bundle_refused_kind"] = string(refusal.Kind)
		steps = append(steps, refusalStep(refusal))
	}
	if pluginRefusal != nil {
		detail += fmt.Sprintf(". The plugin marketplace skills tree %s was refused: %s %s",
			pluginRefusal.Candidate, pluginRefusal.Path, pluginRefusal.Reason)
		evidence["plugin_refused"] = pluginRefusal.Reason
		evidence["plugin_refused_path"] = pluginRefusal.Path
		evidence["plugin_refused_kind"] = string(pluginRefusal.Kind)
		steps = append(steps, refusalStep(pluginRefusal))
	}
	steps = append(steps,
		"Run `"+skillrender.PluginMarketplaceAddCommand+"`, then `"+skillrender.PluginInstallCommand+
			"`; this binary then searches "+skillrender.PluginSkillsRootDisplay(),
		"Or run `export "+skillrender.SkillsRootEnv+"=<dir>`, where <dir> contains "+
			example+"/SKILL.md and its sibling stage skills",
		"Or put skills/ beside its nightgauge binary",
		"Or install the bundle layout <prefix>/bin/nightgauge beside <prefix>/skills/")
	return []Finding{newFinding(check, code, SeverityBlocker,
		"skills: this binary cannot locate SKILL.md for "+strings.Join(missing, ", "),
		detail, evidence, []string{"skills-root"},
		manualRemedy("install", "Install the Claude Code plugin, or run `export "+skillrender.SkillsRootEnv+"=<dir>`", check,
			steps...))}, "stage skills missing"
}

// refusalStep is the runnable fix for a refused skills tree: take ownership,
// drop shared write, or repair what the reason names.
func refusalStep(r *skillrender.BundleRefusal) string {
	quoted := "'" + strings.ReplaceAll(r.Path, "'", `'\''`) + "'"
	switch {
	case r.OwnerRefusal():
		return "Run `chown $(id -un) " + quoted + "` so you own it, or set " +
			skillrender.SkillsRootEnv
	case r.WritableRefusal():
		return "Run `chmod go-w " + quoted + "` so other users cannot write it, or set " +
			skillrender.SkillsRootEnv
	default:
		return "Repair " + quoted + " (" + r.Reason + "), or set " + skillrender.SkillsRootEnv
	}
}

// repoRootOf walks up from dir to the nearest directory holding .git (a
// directory or a worktree's file); dir itself when there is none. Runs render
// against the repository root, so the doctor must too.
func repoRootOf(dir string) string {
	for d := dir; d != ""; {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}
		parent := filepath.Dir(d)
		if parent == d {
			break
		}
		d = parent
	}
	return dir
}
