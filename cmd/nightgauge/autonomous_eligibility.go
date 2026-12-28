package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/spf13/cobra"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/depgraph"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/orchestrator"
	"github.com/nightgauge/nightgauge/internal/trust"
)

// eligibilityRow is one issue's verdict in `autonomous eligibility`.
type eligibilityRow struct {
	Number      int    `json:"number"`
	Author      string `json:"author"`
	Eligible    bool   `json:"eligible"`
	Via         string `json:"via,omitempty"`
	AuthorLevel string `json:"author_level,omitempty"`
	Approver    string `json:"approver,omitempty"`
	Reason      string `json:"reason,omitempty"`
	// Board readiness (#3278): eligible also requires that the scheduler
	// would not skip the issue.
	Trusted     bool                      `json:"trusted"`
	OnBoard     bool                      `json:"on_board"`
	BoardStatus string                    `json:"board_status,omitempty"`
	Refined     bool                      `json:"refined"`
	SkipReasons []orchestrator.SkipReason `json:"skip_reasons,omitempty"`
}

type eligibilityReport struct {
	Repo       string           `json:"repo"`
	Total      int              `json:"total"`
	Eligible   int              `json:"eligible"`
	Ineligible int              `json:"ineligible"`
	Issues     []eligibilityRow `json:"issues"`
}

// openIssueLister is the read `--all-open` makes.
type openIssueLister interface {
	OpenIssues(ctx context.Context, owner, repo string) ([]gh.OpenIssue, error)
}

// buildEligibilityReport decides each issue with one gate, so the report
// costs one permission call per distinct author (#2130, #842). An issue is
// eligible only when the gate trusts it AND the scheduler would not skip it:
// the trust gate alone said "eligible" for issues stranded off the board
// (#3278). A dependency the scheduler holds an issue for is a skip reason too,
// judged only for issues on the board, because an off-board issue is already
// not eligible (#4501). A graph or an issue text
// that cannot be read returns an error; a blocker whose state cannot be read
// holds the issue. Neither is ever "eligible".
func buildEligibilityReport(ctx context.Context, gate *trust.Gate, lister openIssueLister, ready readinessChecker, deps dependencyChecker, owner, repo string, numbers []int, allOpen bool) (eligibilityReport, error) {
	rep := eligibilityReport{Repo: owner + "/" + repo, Issues: []eligibilityRow{}}
	var subjects []trust.Subject
	if allOpen {
		open, err := lister.OpenIssues(ctx, owner, repo)
		if err != nil {
			return rep, err
		}
		for _, oi := range open {
			subjects = append(subjects, trust.Subject{Owner: owner, Repo: repo, Number: oi.Number,
				Author: oi.Author, Labels: oi.Labels, LabelsComplete: true})
		}
	}
	for _, n := range numbers {
		subjects = append(subjects, trust.Subject{Owner: owner, Repo: repo, Number: n})
	}
	for _, s := range subjects {
		d := gate.Decide(ctx, s)
		row := eligibilityRow{Number: s.Number, Author: d.Author, Eligible: d.Eligible,
			Via: d.Via, AuthorLevel: string(d.AuthorLevel), Approver: d.Approver, Reason: d.Reason}
		res, err := ready.check(ctx, owner, repo, s.Number)
		if err != nil {
			return rep, err
		}
		row.Trusted = d.Eligible
		row.OnBoard = res.Placement.OnBoard
		row.BoardStatus = res.Placement.Status
		row.Refined = hasLabelFold(res.Placement.Labels, gh.LabelRefined)
		row.SkipReasons = res.Reasons
		if row.OnBoard {
			held, err := deps.hold(ctx, owner, repo, s.Number)
			if err != nil {
				return rep, err
			}
			if held != nil {
				row.SkipReasons = append(row.SkipReasons, *held)
			}
		}
		if len(row.SkipReasons) > 0 {
			row.Eligible = false
		}
		rep.Issues = append(rep.Issues, row)
		if row.Eligible {
			rep.Eligible++
		} else {
			rep.Ineligible++
		}
	}
	rep.Total = len(rep.Issues)
	return rep, nil
}

func autonomousEligibilityCmd() *cobra.Command {
	var (
		owner      string
		repo       string
		allOpen    bool
		outputJSON bool
	)
	cmd := &cobra.Command{
		Use:   "eligibility [issue-number...]",
		Short: "Report whether the pipeline may work issues: who vouched for each, or why not",
		Long: `Runs the eligibility gate (#2130) without dispatching anything. An issue is
eligible when a user with write access (or higher) to the repository authored
it, or applied ` + "`pipeline:approved`" + ` after its last edit, or a bot listed in
autonomous.trusted_bots authored it. Exit status 0 means every issue reported
is eligible; 1 means at least one is not, or that a read failed and there is no
report.

It also checks what the scheduler checks before dispatch: board membership
on the repository's board, a dispatchable Status, human-only labels, and the
refined gate. An issue the scheduler would skip is reported NOT eligible with
each skip reason and what clears it.

For an issue on the board, dependencies are checked with the scheduler's own
rules. An unsatisfied dependency of the issue, or of its open parent epic, makes
it NOT eligible: one that is open, undelivered, nonexistent or cannot be
confirmed, or a closed program issue without its post-merge validation marker. The reason names
the blocking issue and where the dependency comes from: a blocked-by link, the
issue's own text, or its epic. When an issue's dependencies cannot be read, the
command fails and prints no report.

It does not check concurrency limits, retry back-off, or open pull requests.
Nor does it check the scheduler's own holds, such as a pending human decision,
an unresolved blocked finding, or the self-repo guard. An eligible issue can still
wait on any of these.`,
		Example: `  nightgauge autonomous eligibility --all-open --json
  nightgauge autonomous eligibility 2130 2131 --repo nightgauge/nightgauge`,
		RunE: func(cmd *cobra.Command, args []string) error {
			var numbers []int
			for _, a := range args {
				n, err := strconv.Atoi(a)
				if err != nil || n <= 0 {
					return fmt.Errorf("invalid issue number: %s", a)
				}
				numbers = append(numbers, n)
			}
			if !allOpen && len(numbers) == 0 {
				return errors.New("name issue numbers or pass --all-open")
			}
			ownerPart, repoPart := splitRepo(owner, repo)
			client, err := clientFromConfigForOwner(ownerPart)
			if err != nil {
				return err
			}
			var cfg *config.Config
			if wd, err := os.Getwd(); err == nil {
				if c, err := config.Load(wd); err == nil {
					cfg = c
				}
			}
			forge := gh.NewTrustForge(client)
			gate := newConfiguredTrustGate(forge, cfg)
			if !gate.LabelApprovalAvailable(ownerPart) {
				fmt.Fprintf(os.Stderr, "note: label approval (%s) is unavailable for %s: no GitHub App installation is "+
					"configured there, so only issues opened by users with write access are eligible\n", trust.ApprovedLabel, ownerPart)
			}
			project := 0
			if cfg != nil {
				wd, _ := os.Getwd()
				n, err := resolveProjectNumber(cfg, false, cfg.ProjectNumber, ownerPart, repoPart, wd)
				if err != nil {
					fmt.Fprintf(os.Stderr, "note: no board resolved for %s/%s (%v); the scheduler dispatches only board items\n", ownerPart, repoPart, err)
				}
				project = n
			}
			ready := newReadinessChecker(cfg, ghPlacementReader{client: client}, project)
			scope := numbers
			if allOpen {
				scope = nil
			}
			deps := newGraphDependencyChecker(client, gate, cfg, depgraph.RepoConfig{
				Owner: ownerPart, OwnerType: getOwnerType(cmd), Name: repoPart, Project: project}, scope)
			rep, err := buildEligibilityReport(cmd.Context(), gate, forge, ready, deps, ownerPart, repoPart, numbers, allOpen)
			if err != nil {
				return err
			}
			if outputJSON {
				if err := printJSON(rep); err != nil {
					return err
				}
			} else {
				for _, r := range rep.Issues {
					switch {
					case r.Eligible:
						fmt.Printf("#%d  eligible  (%s, @%s)\n", r.Number, r.Via, r.Author)
					case !r.Trusted:
						fmt.Printf("#%d  NOT eligible  %s\n", r.Number, r.Reason)
					}
					if !r.Eligible {
						for _, sr := range r.SkipReasons {
							fmt.Printf("#%d  NOT eligible  %s\n", r.Number, formatSkipReason(sr))
						}
					}
				}
				fmt.Printf("%s: %d issue(s), %d eligible, %d not\n", rep.Repo, rep.Total, rep.Eligible, rep.Ineligible)
			}
			if rep.Ineligible > 0 {
				cmd.SilenceUsage = true
				return fmt.Errorf("%d of %d issue(s) in %s are not eligible", rep.Ineligible, rep.Total, rep.Repo)
			}
			return nil
		},
	}
	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().BoolVar(&allOpen, "all-open", false, "Report every open issue in the repository")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}
