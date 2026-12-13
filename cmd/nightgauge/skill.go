package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/nightgauge/nightgauge/internal/execution"
	"github.com/nightgauge/nightgauge/internal/execution/adapters"
	"github.com/nightgauge/nightgauge/internal/skillrender"
	"github.com/nightgauge/nightgauge/internal/state"
	"github.com/spf13/cobra"
)

// skillCmd groups skill-composition verbs.
func skillCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skill",
		Short: "Compose executable skill text (render) and resolve skill roots (roots)",
		Long: `Skill composition verbs. ` + "`render`" + ` is the single composer for a stage's
executable skill text: frontmatter parsing, _includes expansion, model-overlay
resolution, and absolute-path rewriting (ADR 016). ` + "`roots`" + ` is the one answer to
which skills trees a host searches, and in what order.`,
	}
	cmd.AddCommand(skillRenderCmd())
	cmd.AddCommand(skillRootsCmd())
	return cmd
}

// skillRootsEnvelope is the `skill roots --json` shape. Roots is never null.
type skillRootsEnvelope struct {
	V     int      `json:"v"`
	Roots []string `json:"roots"`
	// IncludeCacheDir is where `skill render` writes rewritten include copies
	// (#2789); a host grants the stage read access to it once it exists.
	IncludeCacheDir string `json:"include_cache_dir,omitempty"`
}

// skillRootsCmd implements `nightgauge skill roots` (#2718): the extension hands
// over what only it knows and takes the order from skillrender.ResolveRoots.
func skillRootsCmd() *cobra.Command {
	var (
		workspace      string
		bundle         string
		workspaceFirst bool
		jsonOutput     bool
	)
	cmd := &cobra.Command{
		Use:          "roots",
		Short:        "List the skills trees a host searches, first match wins",
		SilenceUsage: true,
		Long: `List skills roots in search order: $` + skillrender.SkillsRootEnv + `, then the build's
bundle, then <workspace>/skills, then the Claude Code plugin's marketplace clone
(` + skillrender.PluginSkillsRootDisplay() + `) when it exists.
--workspace-first swaps the bundle and the workspace, for an Extension
Development or Test host.

The tree beside this binary is listed only when it passes the bundle trust
rule; a refused tree is omitted from stdout (and --json) and named on stderr
as "bundle refused: <reason>".

--bundle replaces the tree found beside this binary. The extension passes it
because its self-healed path is a fact the binary cannot see, and its binary
may come from PATH. The override is read only from the environment.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			inputs, refusal, pluginRefusal := defaultSkillRootInputs(workspace, bundle, workspaceFirst)
			reportRootRefusals(cmd.ErrOrStderr(), refusal, pluginRefusal)
			roots := skillrender.ResolveRoots(inputs)
			if roots == nil {
				roots = []string{}
			}
			if jsonOutput {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(skillRootsEnvelope{V: 1, Roots: roots, IncludeCacheDir: skillrender.DefaultIncludeCacheDir()})
			}
			for _, root := range roots {
				fmt.Fprintln(cmd.OutOrStdout(), root)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&workspace, "workspace", "", "Checkout the run is rooted at; its skills/ directory is searched")
	cmd.Flags().StringVar(&bundle, "bundle", "", "Skills tree the build ships; replaces the one found beside this binary")
	cmd.Flags().BoolVar(&workspaceFirst, "workspace-first", false, "Rank the workspace ahead of the bundle (Extension Development and Test hosts)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, `Emit {"v":1,"roots":[...]} instead of one root per line`)
	return cmd
}

// executableBundleRoot is the bundle lookup the root list uses; a variable so a
// test can stand a temp tree in for the one beside the test binary.
var executableBundleRoot = skillrender.ExecutableBundleRoot

// defaultSkillRootInputs gathers the facts `skill roots` and a `skill render`
// with no --skills-root resolve from, so both print and use one list (#3774).
// An empty bundle means the trusted tree beside this binary; refusal is the
// *skillrender.BundleRefusal when that tree exists but was refused (#3790),
// and pluginRefusal is the same for the plugin marketplace tree (#4008).
func defaultSkillRootInputs(workspace, bundle string, workspaceFirst bool) (
	inputs skillrender.RootInputs, refusal, pluginRefusal error,
) {
	if bundle == "" {
		bundle, refusal = executableBundleRoot()
	}
	plugin, pluginRefusal := skillrender.PluginSkillsRoot()
	return skillrender.RootInputs{
		Workspace:      workspace,
		Bundle:         bundle,
		Override:       os.Getenv(skillrender.SkillsRootEnv),
		Plugin:         plugin,
		WorkspaceFirst: workspaceFirst,
	}, refusal, pluginRefusal
}

// reportRootRefusals names on w each skills tree a trust rule kept out of the
// root list: the bundle (#3790) and the plugin marketplace tree (#4008).
func reportRootRefusals(w io.Writer, refusal, pluginRefusal error) {
	if refusal != nil {
		fmt.Fprintf(w, "bundle refused: %v\n", refusal)
	}
	if pluginRefusal != nil {
		fmt.Fprintf(w, "plugin refused: %v\n", pluginRefusal)
	}
}

// cwdGitToplevel is the checkout the current directory belongs to, or "" when
// it is in none (or git is absent): that omits only the workspace root, and the
// not-found error lists the roots that were searched.
func cwdGitToplevel(ctx context.Context) string {
	if ctx == nil {
		ctx = context.Background()
	}
	out, err := exec.CommandContext(ctx, "git", "rev-parse", "--show-toplevel").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// overlayHostAdapter returns the name the scheduler passes to skillrender for
// adapter: the registered runner's own Name(), which an alias resolves to
// (xai and grok-headless are grok; claude-headless is claude). Without it an
// alias and its canonical name key different host overlays, and an alias that
// is also a provider name (xai) lands on the provider's file name (#1773). A
// name the registry does not know passes through, so the debug CLI can still
// render for any host.
func overlayHostAdapter(adapter string) string {
	if strings.TrimSpace(adapter) == "" {
		return adapter
	}
	runner, err := adapters.NewRegistry().Get(adapter)
	if err != nil {
		return adapter
	}
	return runner.Name()
}

// renderEnvelope is the `--json --include-content` shape: the provenance
// envelope with the composed body carried alongside it.
//
// skillrender.Result excludes Content from JSON on purpose — the default
// contract writes the body to stdout, and an envelope that always carried it
// would be unreadable. A host that needs BOTH (the extension's skillRunner
// needs the body to build a prompt AND the frontmatter tool lists to build an
// allowlist — #79) would otherwise have to spawn the binary twice, which is
// not merely wasteful: two renders are two snapshots of the filesystem, so an
// edit landing between them yields tool declarations that describe a different
// document than the body. One spawn, one snapshot.
//
// The embedded pointer's Content field is `json:"-"`; this outer field is at
// depth 0 and is what encodes.
type renderEnvelope struct {
	*skillrender.Result
	Content string                 `json:"content,omitempty"`
	Budget  *skillrender.FitResult `json:"budget,omitempty"`
}

// skillRenderCmd implements `nightgauge skill render` (#78).
func skillRenderCmd() *cobra.Command {
	var (
		stage          string
		model          string
		adapter        string
		roots          []string
		jsonOutput     bool
		includeContent bool
		contextWindow  int
		profile        string
		supplyIncludes bool
		headless       bool
		issue          int
		contextType    string
		contextFile    string
	)
	cmd := &cobra.Command{
		Use:   "render",
		Short: "Compose a stage's skill with includes and model overlays applied",
		// The --context-window verdict path already wrote its own output
		// (content plus a verdict line, or the --json envelope) before
		// returning a non-zero exit via verdictExit; cobra's own "Error:
		// exit status 1" plus a full Usage dump over that output would be
		// noise, not help (main.go's verdictExit doc comment).
		SilenceUsage: true,
		Long: `Compose the executable skill text for a (stage, model) pair.

Resolution is additive and fail-open (ADR 016 §2-§4). Overlay keys are derived
from the model registry, general to specific — provider, then each capability
band, then the concrete id — and every matching fragment is appended in that
order, shared before skill-specific. Missing fragments are skipped silently:
absence is the norm, not an error.

An unknown model, a local provider (ollama/lm-studio, which have no registry
entries by design), or an unreadable fragment all render base-only and exit 0.
A malformed overlay must never take down a pipeline run.

Skill LOCATION: --skills-root (repeatable, first match wins) names the trees to
search. Without it, render searches the list ` + "`nightgauge skill roots`" + ` prints
for the current checkout: $` + skillrender.SkillsRootEnv + `, the trusted tree beside
this binary, <git toplevel>/skills, then the Claude Code plugin's clone.

Composed text goes to stdout. With --json, the provenance envelope goes to
stdout instead — resolved keys, the fragments applied in order, the injection
site, and whether a whole-file override replaced the base. Add --include-content
to carry the composed text in the envelope too, so a host needing both the body
and the frontmatter tool lists renders once rather than twice.`,
		Example: `  # Base-only render (no model): exactly today's behavior
  nightgauge skill render --stage feature-dev --skills-root ./skills

  # Overlay-aware render for a concrete model
  nightgauge skill render --stage feature-dev --model claude-opus-5 --skills-root ./skills

  # What resolved, and why
  nightgauge skill render --stage pr-merge --model opus --skills-root ./skills --json

  # Body and provenance in one spawn (the extension's path — #79)
  nightgauge skill render --stage pr-merge --model opus --skills-root ./skills --json --include-content

  # Context-budget fit check against a model's window (ADR 023, #1645)
  nightgauge skill render --stage pr-merge --skills-root ./skills --context-window 32768

  # Compact profile: stage skeleton + on-demand Read directives (ADR 023 §Q5, #1654)
  nightgauge skill render --stage pr-merge --skills-root ./skills --profile compact`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if stage == "" {
				return fmt.Errorf("--stage is required (one of: %s)", strings.Join(knownStages(), ", "))
			}
			// Refuse rather than silently ignore: without --json the flag has
			// nowhere to put the content, and a flag that no-ops is the Silent
			// No-Op defect class this repo classifies at review.
			if includeContent && !jsonOutput {
				return fmt.Errorf("--include-content requires --json (without it the composed text is already stdout)")
			}
			// Same refusal shape as --include-content above: an unrecognized
			// value silently rendering full (rather than erroring) is exactly
			// the "flag that no-ops" defect class. "" and "full" both mean
			// "no compact" (skillrender.Options.Profile's own contract).
			if profile != "" && profile != "full" && profile != skillrender.ProfileCompact {
				return fmt.Errorf("--profile must be \"full\" or %q (or omitted), got %q", skillrender.ProfileCompact, profile)
			}
			// #3774: no --skills-root searches the `skill roots` list for the
			// checkout the current directory belongs to.
			if len(roots) == 0 {
				inputs, refusal, pluginRefusal := defaultSkillRootInputs(cwdGitToplevel(cmd.Context()), "", false)
				reportRootRefusals(cmd.ErrOrStderr(), refusal, pluginRefusal)
				roots = skillrender.ResolveRoots(inputs)
			}
			// The scheduler keys the host overlay off the running adapter's
			// own name, so an alias must resolve to it first (#1773).
			res, err := skillrender.Render(skillrender.Options{
				Stage:       stage,
				Model:       model,
				Adapter:     overlayHostAdapter(adapter),
				SkillsRoots: roots,
				Profile:     profile,
				// The scheduler sets this for a compact render on a local
				// endpoint when the supplied render still fits (#2234).
				SupplyIncludes: supplyIncludes,
				// A headless dispatcher (the extension's) asks for the tools a
				// non-interactive run is granted, and for the refusal of a
				// skill left with none (#2390).
				Headless: headless,
				// Warnings go to stderr so they never corrupt piped stdout,
				// which is the composed prompt a caller feeds to an agent.
				Warn: func(msg string) { fmt.Fprintln(os.Stderr, "warning:", msg) },
			})
			if err != nil {
				return err
			}

			// --context-window is gated at 0 so the no-flag path below stays
			// byte-identical to today (ADR 023's own AC): Fit runs only when
			// the caller asked for a verdict, never unconditionally.
			var fit *skillrender.FitResult
			if contextWindow > 0 {
				f := skillrender.Fit(stage, res.Content, contextWindow)
				fit = &f
			}

			// --issue wraps the render in the invocation context the
			// scheduler appends before dispatch (execution.BuildPrompt), so
			// stdout is the exact stage prompt: what a stage replay feeds a
			// model. The fit above is computed on the skill alone, as the
			// scheduler computes it.
			if issue > 0 {
				res.Content = execution.BuildPrompt(state.PipelineStage(stage), res.Content, issue,
					filepath.Dir(res.SkillPath), contextType, contextFile)
			}

			if jsonOutput {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				env := renderEnvelope{Result: res, Budget: fit}
				if includeContent {
					env.Content = res.Content
				}
				if err := enc.Encode(env); err != nil {
					return err
				}
			} else {
				if _, err := fmt.Fprint(cmd.OutOrStdout(), res.Content); err != nil {
					return err
				}
				if fit != nil {
					fmt.Fprintf(cmd.ErrOrStderr(),
						"context budget: stage=%s estimated_tokens=%d budget=%d window=%d share=%.2f fits=%v\n",
						stage, fit.EstimatedTokens, fit.Budget, fit.Window, fit.Share, fit.Fits)
				}
			}

			// verdictExit (main.go): the command has already written its
			// output above; this only carries the non-zero exit code a
			// failing fit requires, without cobra printing a second "Error:"
			// line over output that already explains itself.
			if fit != nil && !fit.Fits {
				return verdictExit{code: 1}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&stage, "stage", "", "Pipeline stage to render ("+strings.Join(knownStages(), ", ")+")")
	cmd.Flags().StringVar(&model, "model", "", "Concrete model id or tier band; empty renders base-only")
	cmd.Flags().StringVar(&adapter, "adapter", "", "Execution adapter, selects the provider for tier resolution (claude, codex, gemini, …)")
	cmd.Flags().StringArrayVar(&roots, "skills-root", nil, "Directory containing skill directories (repeatable; first match wins)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Emit the provenance envelope instead of the composed text")
	cmd.Flags().BoolVar(&includeContent, "include-content", false, "With --json, carry the composed text in the envelope's \"content\" field (one spawn instead of two)")
	cmd.Flags().IntVar(&contextWindow, "context-window", 0, "Model context window in tokens; when > 0, checks the render fits the stage's ADR-023 share and exits non-zero when it does not (0: no check, byte-identical to today)")
	cmd.Flags().BoolVar(&supplyIncludes, "supply-includes", false, "Supply a compact render's phase includes inline, as the scheduler does for a local endpoint when the result still fits (full renders always supply them)")
	cmd.Flags().BoolVar(&headless, "headless", false, "Render for a non-interactive run: allowed_tools drops the tools such a run cannot use (AskUserQuestion), and a skill that declares tools but none a headless run can use is refused")
	cmd.Flags().IntVar(&issue, "issue", 0, "Wrap the render in the scheduler's invocation context for this issue (execution.BuildPrompt): stdout is then the exact stage prompt")
	cmd.Flags().StringVar(&contextType, "context-type", "", "With --issue, the stage's input context type (e.g. planning, dev)")
	cmd.Flags().StringVar(&contextFile, "context-file", "", "With --issue, the stage's input context file path")
	cmd.Flags().StringVar(&profile, "profile", "", "Render profile: \"full\" (default, omitting the flag is identical) or \"compact\" (ADR 023 §Q5, #1654). A stage with no compact profile falls back to full, with a warning.")
	return cmd
}

// knownStages lists renderable stages in a stable order for help text.
func knownStages() []string {
	out := make([]string, 0, len(skillrender.StageSkillDirs))
	for stage := range skillrender.StageSkillDirs {
		out = append(out, stage)
	}
	sort.Strings(out)
	return out
}
