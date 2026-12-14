package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	forgecmd "github.com/nightgauge/nightgauge/cmd/nightgauge/forge"
	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	"github.com/nightgauge/nightgauge/internal/config"
	docspkg "github.com/nightgauge/nightgauge/internal/docs"
	"github.com/nightgauge/nightgauge/internal/execution/codexprovision"
	gitpkg "github.com/nightgauge/nightgauge/internal/git"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/nightgauge/nightgauge/internal/preflight"
	"github.com/nightgauge/nightgauge/internal/scan"
	"github.com/spf13/cobra"
)

// preflightCmd is the top-level "preflight" command. It groups deterministic
// pre-submission gate verbs that replace the bash + grep + python3 + sed
// chains in skills/pr-preflight/SKILL.md (audit row B40, skill-survey rows
// 57-60).
//
// Exit-code semantics differ from sibling `scan` and `docs` verbs by design:
// preflight is a gate. When findings exist, the verb exits 1 so a CI step
// like `nightgauge preflight links --root . || exit 1` does the right
// thing. The underlying `scan` verbs return counts (always exit 0) because
// they're scoring inputs to a rubric, not blocking submission.
func preflightCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "preflight",
		Short: "Pre-submission gates (links, syntax, secrets, skill-includes, skill-no-direct-gh, skill-anti-patterns, skill-shell-state, skill-overlays, skill-portability, dependency-guard, mitigation-rule, managed-steering)",
		Long: `Deterministic pre-submission validation gates. Each subcommand inspects the
working tree for a specific class of defect and exits non-zero when findings
exist, so they can be chained in CI or git pre-push hooks. Replaces the
fragile bash + python3 + sed chains in skills/pr-preflight/SKILL.md
(audit row B40).`,
	}
	cmd.AddCommand(preflightLinksCmd())
	cmd.AddCommand(preflightSyntaxCmd())
	cmd.AddCommand(preflightSecretsCmd())
	cmd.AddCommand(preflightSkillIncludesCmd())
	cmd.AddCommand(preflightSkillBundleCmd())
	cmd.AddCommand(preflightSkillNoDirectGHCmd())
	cmd.AddCommand(preflightPlatformRawHTTPCmd())
	cmd.AddCommand(preflightSkillAntiPatternsCmd())
	cmd.AddCommand(preflightSkillShellStateCmd())
	cmd.AddCommand(preflightSkillOverlaysCmd())
	cmd.AddCommand(preflightSkillPortabilityCmd())
	cmd.AddCommand(preflightDependencyGuardCmd())
	cmd.AddCommand(preflightACReconcileCmd())
	cmd.AddCommand(preflightACFingerprintCmd())
	cmd.AddCommand(preflightThinkingEffortCmd())
	cmd.AddCommand(preflightMitigationRuleCmd())
	cmd.AddCommand(preflightManagedSteeringCmd())
	cmd.AddCommand(preflightEnvironmentCmd())
	return cmd
}

// preflightManagedSteeringCmd implements `nightgauge preflight managed-steering`
// (issue 1675): fail when an AGENTS.md committed at HEAD carries the pipeline's
// managed Codex steering block, which is generated per stage and must never be
// committed.
func preflightManagedSteeringCmd() *cobra.Command {
	var (
		jsonOutput bool
		root       string
		fix        bool
	)
	cmd := &cobra.Command{
		Use:   "managed-steering",
		Short: "Fail when a committed AGENTS.md carries generated Nightgauge steering",
		Long: `Check every AGENTS.md tracked at HEAD for the pipeline's managed steering
markers (<!-- BEGIN NIGHTGAUGE MANAGED STEERING --> ... END ...). The block is
written into AGENTS.md for a Codex stage and removed afterwards; finding it in
a commit means it leaked.

--fix rewrites each offending working-tree AGENTS.md without the block (deleting
it when nothing else remains) and leaves the change uncommitted, so it lands
through the repository's normal review.

Schema version 1 — field names (v, root, files_checked, findings, fixed) are
stable and consumed by callers via fixed jq paths.

Exit codes:
  0  no committed AGENTS.md carries the block (or --fix removed it)
  1  one or more committed AGENTS.md files carry the block
  2  hard error (e.g. not a git repository)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if root == "" {
				wd, err := os.Getwd()
				if err != nil {
					fmt.Fprintf(os.Stderr, "preflight managed-steering: %v\n", err)
					os.Exit(2)
				}
				root = wd
			}
			result, err := codexprovision.FindCommittedSteering(cmd.Context(), root, fix)
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight managed-steering: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightManagedSteeringHuman(result)
			}
			if len(result.Findings) > len(result.Fixed) {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	cmd.Flags().BoolVar(&fix, "fix", false, "Remove the block from each offending working-tree AGENTS.md (left uncommitted)")
	return cmd
}

func printPreflightManagedSteeringHuman(r codexprovision.CommittedSteeringResult) {
	fmt.Printf("nightgauge preflight managed-steering — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("AGENTS.md files checked: %d  findings: %d\n", r.FilesChecked, len(r.Findings))
	fixed := map[string]bool{}
	for _, p := range r.Fixed {
		fixed[p] = true
	}
	for _, p := range r.Findings {
		if fixed[p] {
			fmt.Printf("  ~ %s  generated steering removed from the working tree; commit the change\n", p)
		} else {
			fmt.Printf("  ✗ %s  committed with generated Nightgauge steering (re-run with --fix)\n", p)
		}
	}
	if len(r.Findings) == 0 {
		fmt.Println("no committed AGENTS.md carries generated steering ✓")
	}
}

// preflightThinkingEffortCmd implements `nightgauge preflight thinking-effort`
// — the Opus 5 interlock gate (#76).
func preflightThinkingEffortCmd() *cobra.Command {
	var (
		jsonOutput bool
		model      string
		effort     string
		stage      string
	)
	cmd := &cobra.Command{
		Use:   "thinking-effort",
		Short: "Fail when disabled thinking is paired with an effort the model rejects",
		Long: `Validate a resolved (model, effort) pair against the registry's
thinking/effort constraint before a stage is dispatched.

Opus 5 made two previously independent settings interdependent: disabling
thinking is accepted only at effort ` + "`high`" + ` or below, and the pairing returns
HTTP 400 at ` + "`xhigh`" + `/` + "`max`" + `. Before this gate the failure surfaced mid-stage as
an opaque provider error, which the pipeline classified as a generic stage
failure and retried into the same wall.

The gate is inert unless CLAUDE_CODE_DISABLE_THINKING is truthy in the
environment — with thinking on (the default) there is nothing to conflict
with. Models that declare no constraint, and unknown/local models with no
registry entry, never produce a finding.

The rule is registry data (behavior.thinking_disable_max_effort), so a future
model with different limits is a JSON edit, not a code change.

Exit codes:
  0  the pair is valid (or the gate is inert)
  1  the pair would be rejected by the provider
  2  hard error`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if model == "" || effort == "" {
				fmt.Fprintln(os.Stderr, "preflight thinking-effort: --model and --effort are required")
				os.Exit(2)
			}
			source := "resolved"
			if stage != "" {
				source = "stage_efforts." + stage
			}
			result := preflight.RunThinkingEffortCheck(preflight.ThinkingEffortOptions{
				Efforts: map[string]preflight.ModelEffort{source: {Model: model, Effort: effort}},
			})
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				fmt.Printf("nightgauge preflight thinking-effort — schema v%d\n", result.V)
				if !result.ThinkingDisabled {
					fmt.Printf("%s not set — thinking is enabled, nothing to check ✓\n", preflight.DisableThinkingEnvVar)
				}
				for _, f := range result.Findings {
					fmt.Printf("  ✗ %s\n", f.Message)
				}
				if result.ThinkingDisabled && len(result.Findings) == 0 {
					fmt.Printf("%s=%s with thinking disabled is within %s's limit ✓\n", source, effort, model)
				}
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&model, "model", "", "Resolved model id or tier band (required)")
	cmd.Flags().StringVar(&effort, "effort", "", "Resolved effort level (required)")
	cmd.Flags().StringVar(&stage, "stage", "", "Stage name, for a more specific finding source label")
	return cmd
}

// preflightACReconcileCmd implements `nightgauge preflight ac-reconcile
// <issue-number> --body-file <path> [--workdir <dir>] [--out <path>] [--json]`
// (#193 / Issue #3003). Parses Markdown checkbox acceptance criteria from the
// issue body and classifies each against the working tree via the
// deterministic rule library, writing the ac-reconcile-{N}.json report that
// drives feature-planning's verify-and-close / narrow-scope routing.
//
// Unlike sibling preflight gates this verb is ADVISORY, not blocking: it
// exits 0 whenever the reconciliation ran, regardless of aggregate status —
// the planner consumes the report; an unsatisfied AC is not a submission
// defect. Non-zero exits are reserved for operational errors (unreadable
// body file, unwritable output).
func preflightACReconcileCmd() *cobra.Command {
	var (
		workdir     string
		bodyFile    string
		outPath     string
		jsonOutput  bool
		notifyEmpty bool
		repoSlug    string
	)
	cmd := &cobra.Command{
		Use:   "ac-reconcile <issue-number>",
		Short: "Deterministically reconcile issue acceptance criteria against the working tree",
		Long: `Parse Markdown checkbox acceptance criteria from the issue body (--body-file)
and classify each against the working tree using the deterministic rule
library (workflow-job-named, npm-script-defined, doc-section-present,
grep-for-symbol, file-exists). Writes the ac-reconcile-{N}.json report
(schema v1.0 — see docs/CONTEXT_ARCHITECTURE.md) whose aggregate_status
drives feature-planning's verify-and-close short-circuit and focus_acs
scope narrowing. Consumes zero LLM tokens.

--notify-empty posts one comment on the issue when no acceptance criteria
were found (aggregate no-acs-detected), so the gap surfaces before
development rather than as a Refs line at pr-create (#2906). A hidden marker
keeps it to one comment per issue; a forge failure warns and exits 0.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issueNumber, err := strconv.Atoi(args[0])
			if err != nil {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			if bodyFile == "" {
				return fmt.Errorf("--body-file is required")
			}
			body, err := os.ReadFile(bodyFile)
			if err != nil {
				return fmt.Errorf("read body file: %w", err)
			}
			dir := workdir
			if dir == "" {
				dir, err = os.Getwd()
				if err != nil {
					return fmt.Errorf("resolve workdir: %w", err)
				}
			}

			result := preflight.ReconcileACs(dir, issueNumber, string(body))

			if outPath != "" {
				if err := preflight.WriteACReconcile(result, outPath); err != nil {
					return err
				}
			}
			if jsonOutput || outPath == "" {
				if err := printJSON(result); err != nil {
					return err
				}
			} else {
				fmt.Printf("ac-reconcile: %d criteria, aggregate=%s approach=%s (report: %s)\n",
					len(result.AcceptanceCriteria), result.AggregateStatus,
					result.SuggestedRoute.Approach, outPath)
			}
			if notifyEmpty && result.AggregateStatus == "no-acs-detected" {
				notifyNoACs(cmd.Context(), cmd.ErrOrStderr(), dir, repoSlug, issueNumber)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working tree to evaluate against (default: cwd)")
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "Path to a file containing the issue body (required)")
	cmd.Flags().StringVar(&outPath, "out", "", "Write the ac-reconcile-{N}.json report to this path")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print the report JSON to stdout")
	cmd.Flags().BoolVar(&notifyEmpty, "notify-empty", false,
		"Comment on the issue once when no acceptance criteria were found")
	cmd.Flags().StringVar(&repoSlug, "repo", "",
		"owner/name of the issue's repository for --notify-empty (default: the workdir's origin)")
	return cmd
}

// acEmptyNotifier reads and posts issue comments for --notify-empty.
// followup.GitHubFiler satisfies it.
type acEmptyNotifier interface {
	HasComment(ctx context.Context, number int, marker string) (bool, error)
	AddComment(ctx context.Context, number int, body string) error
}

// newACEmptyNotifier builds the live notifier for the issue's repository:
// an explicit owner/name, else the workdir's origin remote. Swapped in tests.
var newACEmptyNotifier = func(workdir, repoSlug string) (acEmptyNotifier, error) {
	if repoSlug == "" {
		svc, err := gitpkg.NewService(workdir)
		if err != nil {
			return nil, fmt.Errorf("open repository: %w", err)
		}
		if repoSlug, err = svc.RemoteRepoSlug(); err != nil {
			return nil, fmt.Errorf("resolve repository: %w", err)
		}
	}
	owner, name, ok := strings.Cut(repoSlug, "/")
	if !ok || owner == "" || name == "" {
		return nil, fmt.Errorf("repository %q is not owner/name", repoSlug)
	}
	client, err := clientFromConfigForOwner(owner)
	if err != nil {
		return nil, fmt.Errorf("create GitHub client: %w", err)
	}
	return followup.NewGitHubFiler(client, owner, name, 0, gh.OwnerType("")), nil
}

// notifyNoACs posts the zero-criteria note once. It is best-effort: every
// failure is a warning, so planning never fails on it.
func notifyNoACs(ctx context.Context, stderr io.Writer, workdir, repoSlug string, issueNumber int) {
	n, err := newACEmptyNotifier(workdir, repoSlug)
	if err != nil {
		fmt.Fprintf(stderr, "Warning: ac-reconcile --notify-empty: %v — no note posted\n", err)
		return
	}
	posted, err := n.HasComment(ctx, issueNumber, preflight.NoACsMarker)
	if err != nil {
		fmt.Fprintf(stderr, "Warning: ac-reconcile --notify-empty: read #%d's comments: %v — no note posted\n", issueNumber, err)
		return
	}
	if posted {
		return
	}
	if err := n.AddComment(ctx, issueNumber, preflight.NoACsComment(issueNumber)); err != nil {
		fmt.Fprintf(stderr, "Warning: ac-reconcile --notify-empty: comment on #%d: %v\n", issueNumber, err)
		return
	}
	fmt.Fprintf(stderr, "ac-reconcile: no acceptance criteria — noted on #%d\n", issueNumber)
}

// acFingerprintReport is the `preflight ac-fingerprint --json` output.
type acFingerprintReport struct {
	IssueNumber   int    `json:"issue_number"`
	ACFingerprint string `json:"ac_fingerprint"`
	CriteriaCount int    `json:"criteria_count"`
}

// readIssueBodyForFingerprint reads the issue body from the forge. The
// fingerprint is only compared, never shown to a model, and a mismatch makes
// the caller re-plan, where planning reads the issue through the vouched path.
var readIssueBodyForFingerprint = func(cmd *cobra.Command, repoSpec string, number int) (string, error) {
	router, err := forgecmd.BuildRouter("", 0, "")
	if err != nil {
		return "", err
	}
	client, err := router.For("", repoSpec)
	if err != nil {
		return "", err
	}
	owner, repo := "", ""
	if parts := strings.SplitN(repoSpec, "/", 2); len(parts) == 2 {
		owner, repo = parts[0], parts[1]
	}
	issue, err := client.Issues().GetIssue(cmd.Context(), owner, repo, number)
	if err != nil {
		return "", err
	}
	return issue.Body, nil
}

// preflightACFingerprintCmd implements `nightgauge preflight ac-fingerprint
// <issue-number> [--body-file F|-] [--repo owner/repo] [--json]` (#2623).
// It prints the fingerprint of the issue's checkbox acceptance criteria, the
// same value ac-reconcile records, so a resumed run can tell whether the
// criteria changed after the PR opened.
func preflightACFingerprintCmd() *cobra.Command {
	var (
		bodyFile   string
		repoSpec   string
		jsonOutput bool
	)
	cmd := &cobra.Command{
		Use:   "ac-fingerprint <issue-number>",
		Short: "Print the fingerprint of an issue's acceptance criteria",
		Long: `Fingerprint the Markdown checkbox acceptance criteria of an issue body: sha256
over the ordered criteria texts with whitespace collapsed, checkbox state
excluded. The body comes from --body-file ('-' reads stdin), or from the forge
when the flag is absent. ac-reconcile records the same value as ac_fingerprint.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			issueNumber, err := strconv.Atoi(args[0])
			if err != nil || issueNumber <= 0 {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			var body string
			switch bodyFile {
			case "":
				body, err = readIssueBodyForFingerprint(cmd, repoSpec, issueNumber)
				if err != nil {
					return fmt.Errorf("read issue #%d: %w", issueNumber, err)
				}
			case "-":
				data, readErr := io.ReadAll(cmd.InOrStdin())
				if readErr != nil {
					return fmt.Errorf("read body from stdin: %w", readErr)
				}
				body = string(data)
			default:
				data, readErr := os.ReadFile(bodyFile)
				if readErr != nil {
					return fmt.Errorf("read body file: %w", readErr)
				}
				body = string(data)
			}
			report := acFingerprintReport{
				IssueNumber:   issueNumber,
				ACFingerprint: preflight.ACFingerprint(body),
				CriteriaCount: preflight.ACCount(body),
			}
			if jsonOutput {
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(report)
			}
			fmt.Fprintln(cmd.OutOrStdout(), report.ACFingerprint)
			return nil
		},
	}
	cmd.Flags().StringVar(&bodyFile, "body-file", "", "File holding the issue body ('-' for stdin; default: read from the forge)")
	cmd.Flags().StringVar(&repoSpec, "repo", "", "Repository as owner/repo (default: the current repository)")
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Print a JSON report")
	return cmd
}

// preflightSkillIncludesCmd wraps `internal/preflight.RunSkillIncludesCheck`
// and exits 1 when any shipped skill carries an `<!-- include: ... -->`
// directive whose target does not resolve (#337). Include expansion is
// fail-open by design, so a dead include is silent: the model receives the
// literal HTML comment where the shared content should have been.
func preflightSkillIncludesCmd() *cobra.Command {
	var (
		jsonOutput bool
		root       string
		trees      []string
	)
	cmd := &cobra.Command{
		Use:   "skill-includes",
		Short: "Fail when a skill include directive points at a file that does not exist",
		Long: `Walk the skill trees and emit a finding for each '<!-- include: path -->'
directive whose target does not resolve to an existing file (#337).

Render fails on a dead include, but only for the files one render composes and
only when a stage runs. A host that loads SKILL.md directly never renders it, so
the model gets the literal HTML comment. This gate finds a dead include before
merge, in every file.

Targets are resolved with the composer's own regex, so the captured path is
exactly what expansion would try to open, and the finding echoes it VERBATIM.
That is what makes a malformed directive obvious: a trailing annotation inside
the comment, as in '<!-- include: ../_shared/EPIC_HANDLING.md (sub-issue fetch
section) -->', becomes part of the path even though the file it names exists.

Scope is SKILL.md plus supporting files under _includes/, _shared/, _profiles/
and _overlays/, across both skills/ and the generated claude-plugins/nightgauge/skills/ mirror.
README files are NOT scanned — they document the directive shape rather than
using it.

Schema version 1 — field names (v, root, trees, files_checked, findings,
warnings) are stable and consumed by callers via fixed jq paths.

Exit codes:
  0  every include target resolves
  1  one or more dead includes (gate fails)
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunSkillIncludesCheck(cmd.Context(), preflight.SkillIncludesOptions{
				Root:  root,
				Trees: trees,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight skill-includes: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSkillIncludesHuman(result)
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	cmd.Flags().StringSliceVar(&trees, "tree", nil, "Root-relative skill tree to scan (repeatable; default: skills, claude-plugins/nightgauge/skills)")
	return cmd
}

func printPreflightSkillIncludesHuman(r *preflight.SkillIncludesResult) {
	fmt.Printf("nightgauge preflight skill-includes — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("trees: %s\n", strings.Join(r.Trees, ", "))
	fmt.Printf("files checked: %d  dead includes: %d\n", r.FilesChecked, len(r.Findings))
	for _, f := range r.Findings {
		fmt.Printf("  ✗ %s:%d  %s\n", f.File, f.Line, f.Directive)
		fmt.Printf("      captured path: %s\n", f.Target)
		fmt.Printf("      resolves to:   %s (does not exist)\n", f.Resolved)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if len(r.Findings) == 0 {
		fmt.Println("every include target resolves ✓")
	}
}

// preflightSkillAntiPatternsCmd wraps `internal/preflight.RunSkillAntiPatternsCheck`
// and exits 1 when any skill/supporting file contains one of the three
// mechanically-detectable authoring anti-patterns (nested references,
// backslash paths, missing TOC on long supporting files). Mirrors
// scripts/lint-skills/anti-patterns.sh — same scope, same checks, same
// exit-code semantics. Wired into .github/workflows/lint.yml so CI guards
// against skill-layer regressions (#3813, epic #3808).
func preflightSkillAntiPatternsCmd() *cobra.Command {
	var (
		jsonOutput bool
		root       string
	)
	cmd := &cobra.Command{
		Use:   "skill-anti-patterns",
		Short: "Fail when a skill file hits a mechanical authoring anti-pattern",
		Long: `Walk the skills/ tree and emit a finding for each occurrence of the three
mechanically-detectable authoring anti-patterns Anthropic warns against
(#3813, epic #3808):

  nested_reference  a supporting file (_includes/, _shared/) directs the agent
                    to read a *further* supporting file — references must be
                    one level deep (Anthropic guidance).
  backslash_path    a path token using Windows '\' separators — skills must be
                    cross-platform and use '/'.
  missing_toc       a supporting file over the line threshold lacks a
                    '## Contents' heading (the established _includes/ convention).
  literal_arguments_in_prose
                    a backticked $ARGUMENTS outside a fenced block in a
                    SKILL.md, supporting file or render profile. Claude Code
                    substitutes it at load, so with no arguments the prose
                    reads as an empty code span (#2207).

The four judgment-based anti-patterns (time-sensitive info, inconsistent
terminology, options-without-default, magic numbers) are NOT mechanizable
without high false-positive rates — they are covered by the manual sweep in
docs/skills-anti-pattern-sweep.md, not this gate.

Schema version 1 — field names (v, root, files_checked, findings, warnings)
and the check enum are stable and consumed by callers via fixed jq paths.

Exit codes:
  0  no anti-pattern occurrences
  1  one or more findings (gate fails)
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunSkillAntiPatternsCheck(cmd.Context(), preflight.SkillAntiPatternsOptions{
				Root: root,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight skill-anti-patterns: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSkillAntiPatternsHuman(result)
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	return cmd
}

func printPreflightSkillAntiPatternsHuman(r *preflight.SkillAntiPatternsResult) {
	fmt.Printf("nightgauge preflight skill-anti-patterns — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("files checked: %d  findings: %d\n", r.FilesChecked, len(r.Findings))
	for _, f := range r.Findings {
		if f.Line > 0 {
			fmt.Printf("  ✗ [%s] %s:%d  %s\n", f.Check, f.File, f.Line, f.Match)
		} else {
			fmt.Printf("  ✗ [%s] %s  %s\n", f.Check, f.File, f.Match)
		}
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if len(r.Findings) == 0 {
		fmt.Println("no skill anti-patterns found ✓")
	}
}

// preflightSkillShellStateCmd wraps `internal/preflight.RunSkillShellStateCheck`
// and exits 1 when a stage skill's shell block reads a pipeline identifier it
// did not derive (#1932). CI runs the same check ungated through
// TestSkillShellState_RealTreeIsClean.
func preflightSkillShellStateCmd() *cobra.Command {
	var (
		jsonOutput bool
		root       string
	)
	cmd := &cobra.Command{
		Use:   "skill-shell-state",
		Short: "Fail when a stage skill's shell block reads an identifier it did not derive",
		Long: `Walk the stage skills and skills/_shared/ and fail each fenced shell block
that reads a pipeline identifier ($ISSUE_NUMBER, $BRANCH, $BRANCH_NAME, $REPO)
without deriving it in that same block (#1932). Each Bash tool call is a fresh
process, so a variable assigned in an earlier block is empty in a later one.

  underived_identifier  the block reads the identifier before assigning it.
  blank_fallback        the block expands it with an empty default
                        (${ISSUE_NUMBER:-}), turning a missing value into a blank.

Derive from a source that survives a new process: NIGHTGAUGE_ISSUE_NUMBER and
NIGHTGAUGE_REPO from the environment, or git for the branch. The pattern is in
skills/README.md.

Schema version 1 — field names (v, root, files_checked, findings, warnings)
and the check enum are stable and consumed by callers via fixed jq paths.

Exit codes:
  0  every block derives what it reads
  1  one or more findings (gate fails)
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunSkillShellStateCheck(cmd.Context(), preflight.SkillShellStateOptions{
				Root: root,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight skill-shell-state: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSkillShellStateHuman(result)
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	return cmd
}

func printPreflightSkillShellStateHuman(r *preflight.SkillShellStateResult) {
	fmt.Printf("nightgauge preflight skill-shell-state — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("files checked: %d  findings: %d\n", r.FilesChecked, len(r.Findings))
	for _, f := range r.Findings {
		fmt.Printf("  ✗ [%s] %s:%d  $%s  %s\n", f.Check, f.File, f.Line, f.Identifier, f.Match)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if len(r.Findings) == 0 {
		fmt.Println("every stage-skill shell block derives the identifiers it reads ✓")
	}
}

// preflightPlatformRawHTTPCmd wraps `internal/preflight.RunPlatformRawHTTPCheck`
// and exits 1 when internal/platform builds a request against the platform base
// URL outside Client.newRequest (#750).
func preflightPlatformRawHTTPCmd() *cobra.Command {
	var (
		jsonOutput bool
		root       string
		dir        string
	)
	cmd := &cobra.Command{
		Use:   "platform-raw-http",
		Short: "Fail when internal/platform hand-rolls a request to the platform base URL",
		Long: `Parse every non-test .go file in internal/platform and emit a finding for
each http.NewRequest* call and each read of the platform Client's base
field outside request.go.

internal/platform reaches the platform through exactly two doors: the
oapi-codegen client in api/generated/go/platform, or Client.newRequest,
which builds the URL from the operation contract in
api/platform-operations.yaml and enforces the credential requirement that
contract declares. A hand-rolled request is a third door with no contract
behind it — which is how the license-key/JWT mismatch in #741 went
undetected across twenty-odd endpoints.

Schema version 1 — field names (v, root, dir, files_checked, findings,
warnings) are stable and consumed by callers via fixed jq paths.

Exit codes:
  0  no hand-rolled platform request found
  1  one or more findings (gate fails)
  2  hard error (e.g. unresolvable root, missing scan directory)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunPlatformRawHTTPCheck(cmd.Context(), preflight.PlatformRawHTTPOptions{
				Root: root,
				Dir:  dir,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight platform-raw-http: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightPlatformRawHTTPHuman(result)
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	cmd.Flags().StringVar(&dir, "dir", "", "Directory to scan, relative to root (default: internal/platform)")
	return cmd
}

func printPreflightPlatformRawHTTPHuman(r *preflight.PlatformRawHTTPResult) {
	fmt.Printf("nightgauge preflight platform-raw-http — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("dir: %s  files checked: %d  findings: %d\n", r.Dir, r.FilesChecked, len(r.Findings))
	for _, f := range r.Findings {
		fmt.Printf("  ✗ [%s] %s:%d  %s\n      → %s\n", f.Kind, f.File, f.Line, f.Match, f.Detail)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if len(r.Findings) == 0 {
		fmt.Println("no hand-rolled platform requests found ✓")
	}
}

// preflightSkillNoDirectGHCmd wraps `internal/preflight.RunSkillNoDirectGHCheck`
// and exits 1 when any skills/*/SKILL.md contains a direct `gh ` token.
// Mirrors scripts/lint-skills/no-direct-gh.sh — same scope, same regex,
// same exit-code semantics. Wired into .github/workflows/lint.yml so CI
// guards against skill-layer regressions across the forge migration
// (#3363, ADR-008).
func preflightSkillNoDirectGHCmd() *cobra.Command {
	var (
		jsonOutput    bool
		root          string
		allowlistPath string
	)
	cmd := &cobra.Command{
		Use:   "skill-no-direct-gh",
		Short: "Fail when any skill SKILL.md contains a direct `gh ` call",
		Long: `Walk skills/*/SKILL.md and emit a finding for each line containing the
\bgh  pattern. Skills target the 'nightgauge forge' abstraction
(ADR-008) — direct gh calls bypass the cross-forge boundary and break
the GitLab slot of the .nightgauge/skill-smoke/ harness.

Schema version 1 — field names (v, root, skills_checked, skills_exempted,
findings, warnings) are stable and consumed by callers via fixed jq paths.

The allowlist (default: scripts/lint-skills/allowlist.txt) lists skill
directory names exempted from the gate — used to track the un-migrated
tail (≤4 gh calls each) from the Wave 4 forge migration. Each entry
MUST eventually be migrated and removed from the allowlist.

Exit codes:
  0  no skill contains a direct gh call (after allowlist filtering)
  1  one or more skills regressed (gate fails)
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunSkillNoDirectGHCheck(cmd.Context(), preflight.SkillNoDirectGHOptions{
				Root:          root,
				AllowlistPath: allowlistPath,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight skill-no-direct-gh: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSkillNoDirectGHHuman(result)
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	cmd.Flags().StringVar(&allowlistPath, "allowlist", "", "Path to allowlist file (default: <root>/scripts/lint-skills/allowlist.txt)")
	return cmd
}

func printPreflightSkillNoDirectGHHuman(r *preflight.SkillNoDirectGHResult) {
	fmt.Printf("nightgauge preflight skill-no-direct-gh — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("skills checked: %d  findings: %d  exempted: %d\n",
		r.SkillsChecked, len(r.Findings), len(r.SkillsExempted))
	for _, f := range r.Findings {
		fmt.Printf("  ✗ %s:%d  %s\n", f.SkillFile, f.Line, f.Match)
	}
	for _, name := range r.SkillsExempted {
		fmt.Printf("  · exempted (allowlist): %s\n", name)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if len(r.Findings) == 0 {
		fmt.Println("no direct gh calls found in non-allowlisted skills ✓")
	}
}

// preflightSkillBundleCmd wraps `internal/preflight.RunSkillBundleCheck`, the
// package-time check on a built skills tree (#2761). release.yml and staging.yml
// run it on the skills extracted from each VSIX; ci-local.sh runs it on dist/.
func preflightSkillBundleCmd() *cobra.Command {
	var (
		jsonOutput bool
		skillsRoot string
		sourceRoot string
	)
	cmd := &cobra.Command{
		Use:   "skill-bundle",
		Short: "Fail when a built skills tree would not render every stage completely",
		Long: `Validate a built skills tree, such as dist/skills or the tree inside a VSIX
(#2761). Scans it for dead includes, renders every stage for the full and compact
profiles under each overlay the tree carries, and requires every skill path a
render names to exist under the tree. With --source-root, also compares the
tree's file set with the source, the only way to see a dropped overlay: overlay
absence is normal at render time.

An empty tree is a failure, never a pass: every stage must render.

Schema version 1 — field names (v, skills_root, source_root, files_checked,
renders_checked, findings, warnings) are stable.

Exit codes:
  0  the tree is complete
  1  one or more findings (gate fails)
  2  the check could not run (e.g. the tree does not exist)`,
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunSkillBundleCheck(cmd.Context(), preflight.SkillBundleOptions{
				SkillsRoot: skillsRoot,
				SourceRoot: sourceRoot,
			})
			if err != nil {
				return err
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					return err
				}
			} else {
				printPreflightSkillBundleHuman(cmd.OutOrStdout(), result)
			}
			if len(result.Findings) > 0 {
				return verdictExit{code: 1}
			}
			return nil
		},
	}
	markCouldNotRunExit(cmd)
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&skillsRoot, "skills-root", "", "Built skills tree to validate (required)")
	cmd.Flags().StringVar(&sourceRoot, "source-root", "", "Source skills tree; compares file sets when set")
	_ = cmd.MarkFlagRequired("skills-root")
	return cmd
}

func printPreflightSkillBundleHuman(w io.Writer, r *preflight.SkillBundleResult) {
	fmt.Fprintf(w, "nightgauge preflight skill-bundle — schema v%d\n", r.V)
	fmt.Fprintf(w, "skills root: %s\n", r.SkillsRoot)
	if r.SourceRoot != "" {
		fmt.Fprintf(w, "source root: %s\n", r.SourceRoot)
	}
	fmt.Fprintf(w, "files checked: %d  renders checked: %d  findings: %d\n", r.FilesChecked, r.RendersChecked, len(r.Findings))
	for _, f := range r.Findings {
		fmt.Fprintf(w, "  ✗ [%s] %s: %s", f.Rule, f.Path, f.Detail)
		if f.Render != "" {
			fmt.Fprintf(w, " (%s)", f.Render)
		}
		fmt.Fprintln(w)
	}
	for _, warning := range r.Warnings {
		fmt.Fprintf(w, "  ! %s\n", warning)
	}
	if len(r.Findings) == 0 {
		fmt.Fprintln(w, "the skills tree is complete ✓")
	}
}

// preflightSkillPortabilityCmd wraps `internal/preflight.RunSkillPortabilityCheck`
// and exits 1 when any skill Markdown file embeds a hardcoded VSCode-extension
// binary path. Mirrors scripts/lint-skills/portability.sh. Wired into
// .github/workflows/lint.yml so CI guards skill cross-adapter portability
// (#4029) — skills must resolve the nightgauge binary provider-neutrally
// ($NIGHTGAUGE_BIN → PATH → repo bin → canonical bin → ~/go/bin), never via
// a VSCode-only path that silently fails under Codex/Gemini/etc.
func preflightSkillPortabilityCmd() *cobra.Command {
	var (
		jsonOutput bool
		root       string
		skillsRoot string
	)
	cmd := &cobra.Command{
		Use:   "skill-portability",
		Short: "Fail when any skill embeds a non-portable (VSCode-extension) binary path",
		Long: `Walk every Markdown file under skills/ (SKILL.md plus _includes/ and
_shared/ supporting files) and emit a finding for each line embedding a
hardcoded VSCode-extension binary path
(.vscode/extensions/nightgauge…). Such paths break portability across
the Codex, Gemini, Copilot and Cursor adapters, which never populate the
VSCode extensions directory. Provider-neutral discovery
($NIGHTGAUGE_BIN → PATH → per-user shim → repo bin → canonical-repo bin →
~/go/bin) is
the contract — see skills/_shared/PREFLIGHT.md (#4029).

It also fails a $HOOKS_DIR/<file> call naming a file the plugin's hooks
directory lacks, a packages/nightgauge[-sdk]/ path (absent from every
repository but this one), and the nonexistent "claude --skill" flag (#2764).
--skills-root scans a built bundle such as packages/nightgauge/dist/skills.

The Claude-only claude-plugins/.../guard.sh is not a skill and is NOT
scanned by this gate; it carries no extensions-directory path either (#2929).

Schema version 1 — field names (v, root, files_checked, findings, warnings)
are stable and consumed by callers via fixed jq paths.

Exit codes:
  0  no skill embeds a non-portable binary path
  1  one or more skills regressed (gate fails)
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunSkillPortabilityCheck(cmd.Context(), preflight.SkillPortabilityOptions{
				Root:      root,
				SkillsDir: skillsRoot,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight skill-portability: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSkillPortabilityHuman(result)
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	cmd.Flags().StringVar(&skillsRoot, "skills-root", "", "Skill tree to scan, relative to --root (default: skills)")
	return cmd
}

func printPreflightSkillPortabilityHuman(r *preflight.SkillPortabilityResult) {
	fmt.Printf("nightgauge preflight skill-portability — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("files checked: %d  findings: %d\n", r.FilesChecked, len(r.Findings))
	for _, f := range r.Findings {
		fmt.Printf("  ✗ %s:%d  [%s]  %s\n", f.SkillFile, f.Line, f.Check, f.Match)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if len(r.Findings) == 0 {
		fmt.Println("all skills use provider-neutral binary discovery ✓")
	}
}

// preflightLinksCmd wraps `internal/docs.Run` and exits 1 when broken links
// are found. The JSON shape is identical to `docs check-links` so consumers
// that already parse that schema can switch verbs without re-parsing.
func preflightLinksCmd() *cobra.Command {
	var (
		jsonOutput       bool
		root             string
		target           string
		section          string
		excludeTemplates bool
	)
	cmd := &cobra.Command{
		Use:   "links",
		Short: "Validate relative markdown links resolve to real files",
		Long: `Walk --root for *.md files and verify every relative link resolves to an
existing path. Wraps the same walker used by 'docs check-links' (audit row B6)
and shares its stable v1 JSON schema — only exit-code semantics differ.

Exit codes:
  0  scan completed, no broken links
  1  one or more broken links found (gate fails)
  2  hard error (e.g. unresolvable root, target outside root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := docspkg.Run(cmd.Context(), docspkg.CheckLinksOptions{
				Root:             root,
				Target:           target,
				Section:          section,
				ExcludeTemplates: excludeTemplates,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight links: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightLinksHuman(result)
			}
			if result.LinksBroken > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Directory tree to scan (default: current working directory)")
	cmd.Flags().StringVar(&target, "target", "", "Restrict validation to a single markdown file (relative to --root, or absolute)")
	cmd.Flags().StringVar(&section, "section", "", "Restrict validation to links inside the named heading subtree (case-insensitive)")
	cmd.Flags().BoolVar(&excludeTemplates, "exclude-templates", false, "Skip skill (*/skills/*/SKILL.md) and command (*/claude-plugins/*/commands/*) files")
	return cmd
}

func printPreflightLinksHuman(r *docspkg.CheckLinksResult) {
	fmt.Printf("nightgauge preflight links — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("files: %d  links: %d  broken: %d\n", r.FilesScanned, r.LinksTotal, r.LinksBroken)
	for _, f := range r.Findings {
		fmt.Printf("  ✗ %s:%d  %s  (%s)\n", f.File, f.Line, f.Link, f.Reason)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

// preflightSyntaxCmd validates *.json|*.yaml|*.yml files in --workdir.
func preflightSyntaxCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "syntax",
		Short: "Validate JSON and YAML file syntax",
		Long: `Walk --workdir and parse every *.json, *.yaml, and *.yml file. Replaces the
'python3 -m json.tool' and 'python3 -c "import yaml"' chains in
skills/pr-preflight/SKILL.md Checks 2 and 3 (audit row B40, skill-survey
row 58).

Schema version 1 — field names (v, workdir, files_scanned, files_invalid,
findings, warnings) and the format enum (json, yaml) are stable. Skills
parse output via fixed jq paths; any breaking change requires bumping v.

Excluded directories: .git, node_modules, vendor, dist, build, coverage,
.next, out. Files larger than 5 MiB are skipped with a warning.

Exit codes:
  0  all files parsed cleanly
  1  one or more files failed to parse (gate fails)
  2  hard error (e.g. unresolvable workdir)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := preflight.RunSyntaxCheck(cmd.Context(), preflight.SyntaxOptions{
				Workdir: workdir,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight syntax: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSyntaxHuman(result)
			}
			if result.FilesInvalid > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	return cmd
}

func printPreflightSyntaxHuman(r *preflight.SyntaxCheckResult) {
	fmt.Printf("nightgauge preflight syntax — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n", r.Workdir)
	fmt.Printf("scanned: %d  invalid: %d\n", r.FilesScanned, r.FilesInvalid)
	for _, f := range r.Findings {
		if f.Line > 0 {
			fmt.Printf("  ✗ [%s] %s:%d  %s\n", f.Format, f.File, f.Line, f.Error)
		} else {
			fmt.Printf("  ✗ [%s] %s  %s\n", f.Format, f.File, f.Error)
		}
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

// preflightSecretsCmd wraps `internal/scan.RunSecretsScan` and exits 1 when
// any pattern matched. The scan verb itself exits 0 even with matches because
// it's a counter; preflight is a gate — different audiences, divergent exit
// codes, identical JSON shape (so consumers can re-parse one schema either way).
func preflightSecretsCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "secrets",
		Short: "Detect committed secrets (gate semantics)",
		Long: `Walk --workdir for the six fixed secret patterns from 'scan secrets'
(generic key/value, PEM private key, AWS access key, JWT/bearer, embedded
connection string, committed .env file). Replaces the inline grep+wc -l
chain in skills/pr-preflight/SKILL.md Check 5 (audit row B40, skill-survey
row 59).

Reuses the v1 schema from 'scan secrets' (audit row B41) — same field names,
same six pattern keys, same regex bank. Only exit code differs:

  scan secrets    — counts matches (exits 0 even when total > 0)
  preflight secrets — gates submission (exits 1 when total > 0)

Exit codes:
  0  no secrets detected
  1  one or more secret-pattern matches found (gate fails)
  2  hard error (e.g. unresolvable workdir)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			result, err := scan.RunSecretsScan(cmd.Context(), scan.SecretsOptions{
				Workdir: workdir,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight secrets: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSecretsHuman(result)
			}
			if result.Total > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory to scan (default: current working directory)")
	return cmd
}

func printPreflightSecretsHuman(r *scan.SecretsScanResult) {
	fmt.Printf("nightgauge preflight secrets — schema v%d\n", r.V)
	fmt.Printf("workdir: %s\n", r.Workdir)
	patternLabels := []struct{ key, label string }{
		{"generic_kv", "generic key/value"},
		{"pem_private_key", "PEM private key"},
		{"aws_access_key", "AWS access key"},
		{"jwt_bearer", "JWT / bearer token"},
		{"connection_string", "connection string"},
		{"dotenv_files", "committed .env files"},
	}
	for _, p := range patternLabels {
		fmt.Printf("  %-20s %d\n", p.label, r.Patterns[p.key])
	}
	fmt.Printf("\ntotal: %d\n", r.Total)
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
}

// preflightMitigationRuleCmd wraps `internal/preflight.RunMitigationRuleCheck`
// and exits 1 when a required skill has lost the UNOBSERVED-MECHANISM RULE, or
// when a deliberate mitigation marker names no tracking issue (#1263).
//
// The rule itself is judgement — no linter can tell an observed mechanism from
// a confident guess. What this refuses is the two silent failures around it:
// the guidance quietly disappearing from a skill during an edit, and an
// intentional mitigation shipping with an undertaking to come back that nothing
// records. Both are how the redelivery retry and the misreporting probe
// survived review the first time.
func preflightMitigationRuleCmd() *cobra.Command {
	var (
		jsonOutput bool
		root       string
	)
	cmd := &cobra.Command{
		Use:   "mitigation-rule",
		Short: "Fail when the unobserved-mechanism rule is missing, or a mitigation marker is untracked",
		Long: `Enforce the two mechanical halves of the unobserved-mechanism rule (#1263):

  rule_missing      a skill that must state the UNOBSERVED-MECHANISM RULE does
                    not — a rule nobody can find is a rule nobody follows.
  marker_untracked  a NIGHTGAUGE-MITIGATION marker names no issue= — prose in a
                    doc comment cannot be swept, counted, or found again by
                    anyone who does not already know it is there.

Whether a given retry was justified is not mechanizable and is not attempted
here. Deliberate mitigation is allowed; it just has to be recorded somewhere
that outlives the session that shipped it.

Schema version 1 — field names (v, root, skills_checked, files_scanned,
findings, warnings) and the check enum are stable.

Exit codes:
  0  no findings
  1  one or more findings (gate fails)
  2  hard error (e.g. unresolvable root)`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			result, err := preflight.RunMitigationRuleCheck(cmd.Context(), preflight.MitigationRuleOptions{
				Root: root,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "preflight mitigation-rule: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightMitigationRuleHuman(result)
			}
			if len(result.Findings) > 0 {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&root, "root", "", "Repository root (default: current working directory)")
	return cmd
}

func printPreflightMitigationRuleHuman(r *preflight.MitigationRuleResult) {
	fmt.Printf("nightgauge preflight mitigation-rule — schema v%d\n", r.V)
	fmt.Printf("root: %s\n", r.Root)
	fmt.Printf("skills checked: %d  files scanned: %d  findings: %d\n",
		r.SkillsChecked, r.FilesScanned, len(r.Findings))
	for _, f := range r.Findings {
		if f.Line > 0 {
			fmt.Printf("  ✗ [%s] %s:%d  %s\n", f.Check, f.File, f.Line, f.Match)
		} else {
			fmt.Printf("  ✗ [%s] %s  %s\n", f.Check, f.File, f.Match)
		}
		fmt.Printf("      %s\n", f.Message)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if len(r.Findings) == 0 {
		fmt.Println("the unobserved-mechanism rule is stated where it must be, and every mitigation marker is tracked ✓")
	}
}

// environmentHaltMarker prefixes every stderr line that halts a stage on a
// project environment check. The terminal-kind classifier keys on it (#101).
const environmentHaltMarker = "[environment-halt]"

func preflightEnvironmentCmd() *cobra.Command {
	var (
		jsonOutput bool
		workdir    string
	)
	cmd := &cobra.Command{
		Use:   "environment",
		Short: "Run the project-declared preflight.environment checks",
		Long: `Run the checks declared under preflight.environment in the workspace's
.nightgauge/config.yaml (#101). Every stage runs this as Layer 3 of its Phase 0
preflight, so a broken local environment halts the stage with the declared
remedy instead of failing mid-stage as an apparent code defect.

Config is read only from the main checkout root, never from a worktree, so a
branch cannot change what preflight runs. Commands run as argv, without a
shell; remedies are printed, never executed. With no checks declared the verb
prints {"ok":true,"checks":[]} under --json and nothing otherwise.

Exit codes:
  0  every check passed, or none are declared
  1  one or more checks failed
  2  the preflight.environment declaration could not be loaded or is invalid`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir := workdir
			if dir == "" {
				wd, err := os.Getwd()
				if err != nil {
					fmt.Fprintf(os.Stderr, "%s preflight environment: %v\n", environmentHaltMarker, err)
					os.Exit(2)
				}
				dir = wd
			}
			cfg, err := config.Load(environmentConfigRoot(dir))
			if err != nil {
				fmt.Fprintf(os.Stderr, "%s preflight environment: invalid config: %v\n", environmentHaltMarker, err)
				os.Exit(2)
			}
			var checks []config.EnvironmentCheck
			if cfg.Preflight != nil {
				checks = cfg.Preflight.Environment
			}
			result := preflight.RunEnvironmentChecks(cmd.Context(), checks, dir)
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				for _, c := range result.Checks {
					mark := "✓"
					if c.Status != "ok" {
						mark = "✗"
					}
					if c.Message == "" {
						fmt.Printf("  %s %s\n", mark, c.Name)
					} else {
						fmt.Printf("  %s %s: %s\n", mark, c.Name, c.Message)
					}
				}
			}
			for _, c := range result.Checks {
				if c.Status != "ok" {
					fmt.Fprintf(os.Stderr, "%s %s: %s — remedy: %s\n", environmentHaltMarker, c.Name, c.Message, c.Remedy)
				}
			}
			if !result.OK {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON (parsed by skills)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Directory checks run in (default: current working directory)")
	return cmd
}

// environmentConfigRoot returns the main checkout root for dir: the parent of
// its git common dir. Config is never read from a linked worktree, so a branch
// cannot alter its own Phase 0. Outside git, dir itself is the root.
func environmentConfigRoot(dir string) string {
	common, err := layout.GitCommonDir(dir)
	if err != nil {
		return dir
	}
	return filepath.Dir(common)
}

// preflightSkillOverlaysCmd enforces the ADR 016 base-skill/overlay split (#80).
func preflightSkillOverlaysCmd() *cobra.Command {
	var (
		jsonOutput bool
		skillsRoot string
	)
	cmd := &cobra.Command{
		Use:   "skill-overlays",
		Short: "Fail on dead, oversized or fact-restating overlays and invalid thinking/effort pairs",
		Long: `Check every _overlays/ fragment and pipeline-stage SKILL.md (ADR 016):

  overlay-key            fragment key is a registry provider, a live id, or (hosts/) an adapter
  overlay-budget         fragment is at most the byte budget
  overlay-registry-fact  fragment does not restate a registry behavior fact
  thinking-effort        configured stage (model, effort) pairs pass the thinking interlock
  base-skill-purity      stage SKILL.md has no model-conditional prose (warn until #82)
  overlay-override       whole-file <key>.SKILL.md overrides are listed (warn)

Exempt a base-skill line with <!-- overlay-exempt: <reason> --> on it or the line above.

Exit codes:
  0  no blocking findings (warnings allowed)
  1  one or more blocking findings
  2  the check could not run`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				fmt.Fprintf(os.Stderr, "HARNESS ERROR: preflight skill-overlays: %v\n", err)
				os.Exit(2)
			}
			cfg, err := config.Load(cwd)
			if err != nil {
				fmt.Fprintf(os.Stderr, "HARNESS ERROR: preflight skill-overlays: load config: %v\n", err)
				os.Exit(2)
			}
			efforts := skillOverlayEfforts(cfg)
			result, err := preflight.RunSkillOverlaysCheck(cmd.Context(), preflight.SkillOverlaysOptions{
				SkillsRoot: skillsRoot,
				Efforts:    efforts,
			})
			if err != nil {
				fmt.Fprintf(os.Stderr, "HARNESS ERROR: preflight skill-overlays: %v\n", err)
				os.Exit(2)
			}
			if jsonOutput {
				if err := printJSON(result); err != nil {
					fmt.Fprintf(os.Stderr, "warning: failed to encode JSON output: %v\n", err)
				}
			} else {
				printPreflightSkillOverlaysHuman(result)
			}
			if result.Blocking() {
				os.Exit(1)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&jsonOutput, "json", false, "Output result as JSON")
	cmd.Flags().StringVar(&skillsRoot, "skills-root", "skills", "Skill tree to scan")
	return cmd
}

// skillOverlayEfforts pairs each configured stage effort with the stage's
// pinned model, falling back to the default effort for pinned stages.
func skillOverlayEfforts(cfg *config.Config) map[string]preflight.ModelEffort {
	out := map[string]preflight.ModelEffort{}
	if cfg == nil || cfg.Pipeline == nil || cfg.ModelRouting == nil {
		return out
	}
	for stage, model := range cfg.Pipeline.StageModels {
		effort := cfg.ModelRouting.StageEfforts[stage]
		source := "model_routing.stage_efforts." + stage
		if effort == "" {
			effort, source = cfg.ModelRouting.DefaultEffort, "model_routing.default_effort ("+stage+")"
		}
		if effort != "" && model != "" {
			out[source] = preflight.ModelEffort{Model: model, Effort: effort}
		}
	}
	return out
}

func printPreflightSkillOverlaysHuman(r *preflight.SkillOverlaysResult) {
	fmt.Printf("nightgauge preflight skill-overlays — schema v%d\n", r.V)
	fmt.Printf("skills root: %s  files checked: %d  budget: %d B  findings: %d\n",
		r.SkillsRoot, r.FilesChecked, r.BudgetBytes, len(r.Findings))
	for _, f := range r.Findings {
		mark := "✗"
		if f.Severity != preflight.OverlaySeverityFail {
			mark = "!"
		}
		fmt.Printf("  %s %s:%d  [%s]  %s\n      fix: %s\n", mark, f.File, f.Line, f.Rule, f.Message, f.Fix)
	}
	for _, e := range r.Exempt {
		fmt.Printf("  exempt %s:%d  %s\n", e.File, e.Line, e.Reason)
	}
	for _, o := range r.Overrides {
		fmt.Printf("  override %s\n", o)
	}
	for _, w := range r.Warnings {
		fmt.Printf("  ! %s\n", w)
	}
	if !r.Blocking() {
		fmt.Println("no blocking overlay findings ✓")
	}
}
