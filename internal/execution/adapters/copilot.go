package adapters

import (
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/models"
)

// CopilotAdapter implements SkillRunner for GitHub Copilot CLI.
// Prompts are delivered via stdin; auth uses env var cascade:
// COPILOT_GITHUB_TOKEN → GH_TOKEN → GITHUB_TOKEN.
type CopilotAdapter struct{}

// NewCopilotAdapter creates a GitHub Copilot CLI adapter.
func NewCopilotAdapter() *CopilotAdapter {
	return &CopilotAdapter{}
}

// Name returns "copilot".
func (a *CopilotAdapter) Name() string {
	return "copilot"
}

// Agentic reports true.
// copilot CLI — agentic coding-agent tool loop.
func (a *CopilotAdapter) Agentic() bool {
	return true
}

// UsesStdin returns true — Copilot CLI receives the prompt via stdin.
func (a *CopilotAdapter) UsesStdin() bool {
	return true
}

// resolveCopilotModel maps Claude-style routing tiers and Claude model ids to a
// concrete Copilot model id via the embedded model registry (internal/models —
// the same data the SDK modelPreflight copilot policy resolves through, giving
// automatic Go↔SDK parity like codex #56). The Go scheduler emits Claude tiers
// ("sonnet"/"opus"/…) and escalation ids ("claude-sonnet-4-6"); the Copilot CLI
// `--model` flag wants a concrete id it hosts (e.g. "gpt-4o", "claude-sonnet-4.5").
// Concrete ids and unknown values pass through unchanged (copilot is an OPEN set
// — its live catalog is larger than the registry band assignments and the CLI
// validates server-side), so an operator can pin any model copilot supports via
// NIGHTGAUGE_COPILOT_MODEL. Deprecated registry ids remap to their replacement.
func resolveCopilotModel(model string) string {
	m := strings.TrimSpace(model)
	// Claude-id PREFIX matching (not registry-exact) so future dated ids like
	// "claude-sonnet-9" still land on the matching band — mirrors
	// resolveCodexModel and the SDK resolver.
	tier := m
	if band, ok := models.ClaudeIDTier(m); ok {
		tier = band
	}
	if resolved, ok := models.Resolve("copilot", tier); ok && resolved.Provider == "copilot" {
		if !resolved.Deprecated {
			return resolved.ID
		}
		if resolved.Replacement != "" {
			return resolved.Replacement
		}
	}
	return m
}

// BuildCommand constructs the copilot CLI command for running a skill.
//
// Contract (verified against the GitHub Copilot CLI command reference,
// https://docs.github.com/en/copilot/reference/copilot-cli-reference):
//   - prompt delivered via stdin (UsesStdin() == true)
//   - tool permissions come from copilotToolPolicy: with no allowed-tools
//     list, `--allow-all-tools` (the autonomous default, mirroring codex's
//     bypass-sandbox default); with a list, per-tool `--allow-tool` / URL
//     flags only, and entries with no Copilot equivalent are denied and
//     warn-logged (#1).
//   - `--model <id>` selects the AI model; Claude-style tiers/ids from the
//     scheduler are translated to a concrete copilot model id by
//     resolveCopilotModel. Omitted when no model override is set (CLI default).
//   - the default (non-`-s`) output carries a stats footer with the real
//     premium-request count, which ParseCopilotStreamLine reads for accounting;
//     `-s` is deliberately NOT passed so that footer is available.
func (a *CopilotAdapter) BuildCommand(opts RunOptions) (string, []string, map[string]string) {
	cmd := "copilot"

	args, dropped := copilotToolPolicy(opts.AllowedTools)
	if len(dropped) > 0 {
		log.Print(copilotDroppedToolsWarning(opts.Stage, dropped))
	}

	// Inject model routing — the scheduler emits Claude tiers/ids that copilot
	// would reject, so translate to a concrete hosted model id (#52). An empty
	// model omits --model and the CLI uses its own default.
	if opts.Model != "" {
		args = append(args, "--model", resolveCopilotModel(opts.Model))
	}

	env := map[string]string{
		"NIGHTGAUGE_ISSUE_NUMBER":  fmt.Sprintf("%d", opts.IssueNumber),
		"NIGHTGAUGE_REPO":          opts.Repo,
		"NIGHTGAUGE_STAGE":         opts.Stage,
		"NIGHTGAUGE_OUTPUT_FORMAT": "stream-json",
		"NIGHTGAUGE_ADAPTER":       "copilot",
	}
	// NIGHTGAUGE_DISPATCH_MODEL is the model this stage was dispatched to run
	// on. It is what `knowledge stamp --stage` builds the provenance actor
	// from: the SERVED model is only observable after the stage exits, so it
	// cannot be an input to a stamp the stage itself makes.
	if opts.Model != "" {
		env["NIGHTGAUGE_DISPATCH_MODEL"] = opts.Model
	}

	if opts.ContextFile != "" {
		env["NIGHTGAUGE_CONTEXT_FILE"] = opts.ContextFile
	}
	if opts.OutputFile != "" {
		env["NIGHTGAUGE_OUTPUT_FILE"] = opts.OutputFile
	}
	if opts.TargetRepo != "" {
		env["NIGHTGAUGE_TARGET_REPO"] = opts.TargetRepo
	}
	if opts.RunID != "" {
		env[RunIDEnvVar] = opts.RunID
	}

	// Pass through all Copilot auth tokens independently.
	// The TypeScript CopilotCliAdapter checks these in order: GH_TOKEN → GITHUB_TOKEN → COPILOT_GITHUB_TOKEN.
	// Passing all available tokens preserves the TypeScript side's priority logic.
	if token := os.Getenv("GH_TOKEN"); token != "" {
		env["GH_TOKEN"] = token
	}
	if token := os.Getenv("GITHUB_TOKEN"); token != "" {
		env["GITHUB_TOKEN"] = token
	}
	if token := os.Getenv("COPILOT_GITHUB_TOKEN"); token != "" {
		env["COPILOT_GITHUB_TOKEN"] = token
	}

	return cmd, args, env
}

// copilotDroppedToolsMsg is the message of the denied allowed-tools warning.
const copilotDroppedToolsMsg = "copilot: allowed-tools entries have no Copilot equivalent and are denied"

// copilotDroppedToolsWarning renders the line slog.Warn's default handler
// wrote for denied allowed-tools entries, byte for byte, so the release CLI
// need not link log/slog (#4197). log.Print adds the same prefix and flags
// the default handler did; copilot_warn_test.go pins parity with slog.
func copilotDroppedToolsWarning(stage string, dropped []string) string {
	return "WARN " + copilotDroppedToolsMsg + " stage=" +
		slogTextValue(stage) + " dropped=" + slogTextValue(fmt.Sprintf("%+v", dropped))
}

// slogTextValue quotes s exactly when slog's text handler would: when it is
// empty or holds a space, '=', '"', a byte below 0x20, invalid UTF-8, or
// a non-ASCII rune that is a space or not printable.
func slogTextValue(s string) string {
	if slogNeedsQuoting(s) {
		return strconv.Quote(s)
	}
	return s
}

// slogNeedsQuoting ports log/slog's text-handler needsQuoting. DEL (0x7f) and
// backslash are left unquoted, as slog leaves them.
func slogNeedsQuoting(s string) bool {
	if s == "" {
		return true
	}
	for i := 0; i < len(s); {
		b := s[i]
		if b < utf8.RuneSelf {
			if b == ' ' || b == '=' || b == '"' || b < ' ' {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return true
		}
		i += size
	}
	return false
}
