package adapters

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nightgauge/nightgauge/internal/models"
	"github.com/nightgauge/nightgauge/internal/opencodeallow"
)

// ClaudeAdapter implements SkillRunner for Claude Code CLI.
type ClaudeAdapter struct{}

// NewClaudeAdapter creates a Claude CLI adapter.
func NewClaudeAdapter() *ClaudeAdapter {
	return &ClaudeAdapter{}
}

// Name returns "claude".
func (a *ClaudeAdapter) Name() string {
	return "claude"
}

// Agentic reports true.
// Claude Code CLI — full agentic tool loop.
func (a *ClaudeAdapter) Agentic() bool {
	return true
}

// UsesStdin returns true — Claude receives the prompt via stdin.
func (a *ClaudeAdapter) UsesStdin() bool {
	return true
}

// BuildCommand constructs the claude CLI command for running a skill.
// The prompt is passed via stdin (not --prompt-file) to match the TypeScript
// skillRunner implementation. Use RunOptions.Prompt for the stdin content.
func (a *ClaudeAdapter) BuildCommand(opts RunOptions) (string, []string, map[string]string) {
	cmd := "claude"

	args := []string{
		"-p",                             // Print mode (read prompt from stdin)
		"--no-session-persistence",       // Don't persist sessions
		"--output-format", "stream-json", // NDJSON stream for token tracking
		"--verbose", // Include detailed events in stream
	}

	// Allowed tools from SKILL.md frontmatter
	if len(opts.AllowedTools) > 0 {
		args = append(args, "--allowedTools", strings.Join(opts.AllowedTools, ","))
	}

	args = append(args, claudeKnowledgeDirArgs(opts)...)
	args = append(args, claudeSkillsDirArgs(opts)...)
	args = append(args, claudePluginDirArgs(opts)...)
	args = withClaudeOwnTools(args, opts)

	if opts.Model != "" {
		args = append(args, "--model", opts.Model)
	}
	args = append(args, claudeEffortArgs(opts)...)

	// opts.MaxTokens is not mapped: Claude Code has no --max-tokens option and
	// exits 1 on one (#1716). The run's bounds are --max-turns and
	// --max-budget-usd below.
	if opts.MaxTurns > 0 {
		args = append(args, "--max-turns", fmt.Sprintf("%d", opts.MaxTurns))
	} else {
		args = append(args, "--max-turns", "200") // Default
	}

	if opts.CostBudget > 0 {
		args = append(args, "--max-budget-usd", fmt.Sprintf("%.2f", opts.CostBudget))
	}

	env := map[string]string{
		"NIGHTGAUGE_ISSUE_NUMBER":  fmt.Sprintf("%d", opts.IssueNumber),
		"NIGHTGAUGE_REPO":          opts.Repo,
		"NIGHTGAUGE_STAGE":         opts.Stage,
		"NIGHTGAUGE_OUTPUT_FORMAT": "stream-json",
		"NIGHTGAUGE_ADAPTER":       "claude",
	}
	// NIGHTGAUGE_DISPATCH_MODEL is the model this stage was dispatched to run
	// on. It is what `knowledge stamp --stage` builds the provenance actor
	// from: the SERVED model is only observable after the stage exits, so it
	// cannot be an input to a stamp the stage itself makes.
	if opts.Model != "" {
		env["NIGHTGAUGE_DISPATCH_MODEL"] = opts.Model
	}
	// Thinking is deliberately NOT disabled here. The forced
	// CLAUDE_CODE_DISABLE_THINKING=1 workaround for #3801 (thinking-block
	// replay 400 on claude CLI 2.1.154) was removed after the bug stopped
	// reproducing on CLI 2.1.186 — three multi-turn replay runs with thinking
	// enabled (up to 26 turns / 9 replayed blocks) completed without a 400;
	// see docs/PIPELINE_EXECUTION.md § Spawn Environment Inheritance. The spawn
	// env is built on os.Environ() (manager.go), so an operator on an older
	// CLI can restore the workaround without a rebuild: export
	// CLAUDE_CODE_DISABLE_THINKING=1.

	if opts.ContextFile != "" {
		env["NIGHTGAUGE_CONTEXT_FILE"] = opts.ContextFile
	}
	if opts.OutputFile != "" {
		env["NIGHTGAUGE_OUTPUT_FILE"] = opts.OutputFile
	}
	if opts.KnowledgeDir != "" {
		env[KnowledgeDirEnvVar] = opts.KnowledgeDir
	}
	if opts.TargetRepo != "" {
		env["NIGHTGAUGE_TARGET_REPO"] = opts.TargetRepo
	}
	if opts.RunID != "" {
		env[RunIDEnvVar] = opts.RunID
	}

	// Pass through GITHUB_TOKEN
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		env["GITHUB_TOKEN"] = token
	}

	maps.Copy(env, claudeOwnToolsEnv)
	return cmd, args, env
}

// KnowledgeDirEnvVar is the variable every stage is handed the run's
// canonical knowledge base in (RunOptions.KnowledgeDir, #2194).
const KnowledgeDirEnvVar = "NIGHTGAUGE_KNOWLEDGE_DIR"

// claudeKnowledgeDirArgs makes the run's knowledge base a Claude Code working
// directory (#2194). A stage runs in a worktree, and Claude Code confines
// edits to its working directories, so the PRD/decisions/lessons writes into
// the main checkout's .nightgauge/knowledge need it added.
func claudeKnowledgeDirArgs(opts RunOptions) []string {
	if opts.KnowledgeDir == "" {
		return nil
	}
	return []string{"--add-dir", opts.KnowledgeDir}
}

// IsClaudeCLI reports whether the adapter spawns the claude CLI, whose stage
// loads the Nightgauge plugin (#2723).
func IsClaudeCLI(adapterName string) bool {
	return adapterName == "claude" || adapterName == "claude-sdk"
}

// claudeEffortArgs passes the dispatch envelope's effort to the CLI (#4569).
// Without the flag the CLI runs at the user's own Claude Code setting, so a
// configured stage effort would have no effect.
func claudeEffortArgs(opts RunOptions) []string {
	if opts.Effort == "" {
		return nil
	}
	return []string{"--effort", opts.Effort}
}

// validateClaudeEffort refuses an effort the model does not declare (#75),
// before the spawn: the CLI itself ignores one silently. A model the registry
// does not know cannot be checked, and passes.
func validateClaudeEffort(model, effort string) error {
	if effort == "" {
		return nil
	}
	desc, ok := models.Resolve(models.ProviderForAdapter("claude"), strings.TrimSpace(model))
	if !ok || slices.Contains(desc.SupportedEfforts, effort) {
		return nil
	}
	supported := strings.Join(desc.SupportedEfforts, ", ")
	if supported == "" {
		supported = "no effort levels"
	}
	return fmt.Errorf("effort %q is not supported by model %q (supports: %s); "+
		"set model_routing.stage_efforts or model_routing.default_effort to a supported level", effort, desc.ID, supported)
}

// ValidateEffort implements the execution manager's effort preflight.
func (a *ClaudeAdapter) ValidateEffort(model, effort string) error {
	return validateClaudeEffort(model, effort)
}

// ValidateEffort implements the execution manager's effort preflight.
func (a *ClaudeSdkAdapter) ValidateEffort(model, effort string) error {
	return validateClaudeEffort(model, effort)
}

// claudePluginDirArgs names the plugin the stage loads (#2723). The CLI replaces
// a same-named user-level install with it, reporting one `nightgauge` entry whose
// source is `nightgauge@inline`, so a gate does not fire twice.
func claudePluginDirArgs(opts RunOptions) []string {
	if opts.ClaudePluginDir == "" {
		return nil
	}
	return []string{"--plugin-dir", opts.ClaudePluginDir}
}

// claudeSkillsDirArgs makes the skills tree the stage rendered from readable
// under a default user's permissions (#2718): over-budget includes are read
// from that tree at run time, and it lies outside the worktree. --add-dir also
// makes it a working directory, so file-tool writes are denied explicitly;
// deny rules hold under bypassPermissions too. The deny is one Edit rule for
// every form a tool call can use (openCodePathForms): given, resolved, and a
// system alias such as /tmp. Among the file-write tools, Edit is the only one
// the CLI matches a path rule against, and an Edit rule stops Write too: on
// Claude Code 2.1.316 a Write(path) rule alone let the write through.
// TestClaudeSkillsTreeLive re-proves that against the installed CLI. Bash can
// still write there, the limit ADR-022 records for OpenCode.
//
// A tree inside the worktree gets neither flag. It is already reachable, and
// it is the checkout the stage was dispatched to change: a deny there would
// stop a stage editing the repository's own skills/.
func claudeSkillsDirArgs(opts RunOptions) []string {
	var dirs []string
	if root := opencodeallow.SkillsRootOf(opts.SkillPath); filepath.IsAbs(root) && !pathWithin(root, opts.WorktreeDir) {
		dirs = append(dirs, root)
	}
	// The render's rewritten include copies (#2789) are read at run time too.
	if cache := opencodeallow.GrantedIncludeCacheRoot(); cache != "" && !pathWithin(cache, opts.WorktreeDir) {
		dirs = append(dirs, cache)
	}
	if len(dirs) == 0 {
		return nil
	}
	var args, deny []string
	for _, dir := range dirs {
		args = append(args, "--add-dir", dir)
		for _, form := range openCodePathForms(dir) {
			deny = append(deny, "Edit(//"+strings.TrimLeft(filepath.ToSlash(form), "/")+"/**)")
		}
	}
	return append(args, "--disallowedTools", strings.Join(deny, ","))
}

// pathWithin reports whether path is dir or lies under it, comparing resolved
// paths so a symlinked temp or home directory does not read as outside.
func pathWithin(path, dir string) bool {
	if dir == "" {
		return false
	}
	rel, err := filepath.Rel(resolvedPath(dir), resolvedPath(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func resolvedPath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return path
}
