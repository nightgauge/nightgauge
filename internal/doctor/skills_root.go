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
// offline: a stat per candidate plus one walk of a bundled tree. A miss is a blocker (ADR-025 NGD002) naming the
// roots searched and runnable remedies (#3755), because a run fails in seconds on it.
// A bundled tree a trust rule refused is named in the finding or the detail (#3790).
func skillsRootFindings(startDir string) ([]Finding, string) {
	bundle, refusal := executableBundleRoot()
	roots := skillrender.ResolveRoots(skillrender.RootInputs{
		Workspace: repoRootOf(startDir),
		Bundle:    bundle,
		Override:  os.Getenv(skillrender.SkillsRootEnv),
		Plugin:    skillrender.PluginSkillsRoot(),
	})
	return skillsRootFindingsIn(roots, refusal)
}

// executableBundleRoot is the bundle lookup; a variable so a test can stand a
// refusal in for the tree beside the test binary.
var executableBundleRoot = skillrender.ExecutableBundleRoot

// skillsRootFindingsIn judges roots. refusalErr is ExecutableBundleRoot's
// error: nil, or the *skillrender.BundleRefusal naming why the bundled tree
// is not among roots (#3790).
func skillsRootFindingsIn(roots []string, refusalErr error) ([]Finding, string) {
	var refusal *skillrender.BundleRefusal
	errors.As(refusalErr, &refusal)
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
		quoted := "'" + strings.ReplaceAll(refusal.Path, "'", `'\''`) + "'"
		switch {
		case refusal.OwnerRefusal():
			steps = append(steps, "Run `chown $(id -un) "+quoted+"` so you own it, or set "+skillrender.SkillsRootEnv)
		case refusal.WritableRefusal():
			steps = append(steps, "Run `chmod go-w "+quoted+"` so other users cannot write it, or set "+skillrender.SkillsRootEnv)
		default:
			steps = append(steps, "Repair "+quoted+" ("+refusal.Reason+"), or set "+skillrender.SkillsRootEnv)
		}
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
