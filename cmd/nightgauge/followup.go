package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/nightgauge/nightgauge/internal/cmd/followup"
	"github.com/nightgauge/nightgauge/internal/filing"
	"github.com/nightgauge/nightgauge/internal/layout"
	"github.com/spf13/cobra"
)

// exitCapRefused is the exit code of a filer whose per-run cap refused
// records (#480, Rule 5): loud, and distinct from a failure to run.
const exitCapRefused = 3

// followupCmd is the "followup" command family (#480).
func followupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "followup",
		Short: "File discovered follow-up work as issues (followup-materialize stage)",
	}
	cmd.AddCommand(followupMaterializeCmd())
	return cmd
}

// followupMaterializeCmd implements `nightgauge followup materialize <N>`.
func followupMaterializeCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		workdir       string
		runDirFlag    string
		dryRun        bool
		outputJSON    bool
	)
	cmd := &cobra.Command{
		Use:   "materialize <issue-number>",
		Short: "File the run's discovered-work records as follow-up issues",
		Long: `Reads discovered-work-<N>.json from the pipeline state directory and files each
record as an issue with its type label, Priority, Size, Status=Backlog and a
provenance line, under the follow_up_filing gate (fail closed to report-only,
per-run cap, untrusted-author check). Records already filed are skipped;
records matching an open issue's title become a provenance comment instead.
A record is not filed when it restates a criterion this run's pr-<N>.json holds
unmet or an unchecked criterion in the parent issue's body (tracked-by-parent),
and a review record is not filed when it restates another producer's record for
the same issue and run (duplicate); both are reported. Report-only and
--dry-run runs read that body too, best effort, and write nothing to GitHub.
A review producer's record (producer:*) whose parent is open and is not an
epic, blocked or owner-action is appended to the parent as a new part; any
other record with an open issue in its subsystem is appended to that issue.
A record that would push that issue past GitHub's body limit is filed instead.
A run's remaining records are filed together, at most six per issue, each
further record a part reported as folded; the cap counts each issue once.
Filed, folded, deduped, reported, tracked and duplicate records are removed
from the capture file.

Exit 0: done (including zero records, reported as an empty capture). Exit 3: the per-run
cap refused records; they stay in the capture file. Exit 1: error.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil || number <= 0 {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}
			if workdir == "" {
				if workdir, err = os.Getwd(); err != nil {
					return fmt.Errorf("get working directory: %w", err)
				}
			}
			runDir := runDirFlag
			if runDir == "" {
				if runDir, err = layout.PipelineStateDir(workdir); err != nil {
					return fmt.Errorf("pipeline state dir: %w", err)
				}
			}
			gate := filing.ResolveGate(workdir)
			if dryRun {
				gate.Mode, gate.Reason = filing.ModeReport, "--dry-run"
			}
			// Report and dry-run mode build a filer too, best effort: Materialize
			// only reads the parent's body through it there, so
			// tracked-by-parent holds in the would-file list (#2872).
			newFiler := func(ctx context.Context, gate filing.Gate) (followup.Filer, bool, error) {
				ownerPart, repoPart := splitRepo(owner, repo)
				client, err := clientFromConfig()
				switch {
				case err != nil && gate.Files():
					return nil, false, fmt.Errorf("create GitHub client: %w", err)
				case err != nil:
					fmt.Fprintf(cmd.ErrOrStderr(), "followup materialize: parent body unavailable: %v\n", err)
					return nil, false, nil
				}
				filer := followup.NewGitHubFiler(client, ownerPart, repoPart, projectNumber, getOwnerType(cmd)).
					WithTrustedBots(followup.TrustedBots(workdir))
				trusted := gate.Files() && followup.AuthorTrusted(ctx, client, workdir, ownerPart, repoPart, number)
				return filer, trusted, nil
			}
			res, matErr := followup.RunMaterialize(cmd.Context(), runDir, number, gate, newFiler, dryRun)
			if matErr != nil && !followup.IsCapRefusal(matErr) {
				return enrichError(matErr)
			}
			if res.Empty {
				// Say so explicitly (#2638): a silent no-op cannot be told
				// apart from a materializer that never ran.
				if outputJSON {
					data, err := json.MarshalIndent(res, "", "  ")
					if err != nil {
						return err
					}
					fmt.Fprintln(cmd.OutOrStdout(), string(data))
					return nil
				}
				fmt.Fprintf(cmd.OutOrStdout(), "#%d: no discovered-work records — nothing to file\n", number)
				return nil
			}
			if outputJSON {
				if err := printJSON(res); err != nil {
					return err
				}
			} else {
				renderFollowupHuman(cmd.OutOrStdout(), res)
			}
			if matErr != nil {
				fmt.Fprintf(os.Stderr, "followup materialize: %v\n", matErr)
				return verdictExit{code: exitCapRefused}
			}
			return nil
		},
	}
	ownerFlag(cmd, &owner, "GitHub repository owner (defaults to config)")
	requiredRepoNameFlag(cmd, &repo, "GitHub repository name (defaults to config)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number (defaults to config)")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Working directory (default: cwd)")
	cmd.Flags().StringVar(&runDirFlag, "run-dir", "", "Directory holding discovered-work-<N>.json (default: the pipeline state dir)")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Report the would-file list; only the parent issue's body is read, and the capture is kept")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output result as JSON")
	return cmd
}

func renderFollowupHuman(w io.Writer, res *followup.Result) {
	mode := "file"
	if res.ReportOnly {
		mode = "report-only: " + res.Reason
	}
	fmt.Fprintf(w, "Follow-up materialize (%s) — issue #%d\n", mode, res.Issue)
	for _, it := range res.Items {
		switch it.Outcome {
		case followup.OutcomeFolded:
			// Name the path taken: folded into an open issue, not filed (#3278).
			fmt.Fprintf(w, "  %-14s %s  folded into #%d (%s) %s\n", it.Outcome, it.ID, it.IssueNumber, it.Detail, it.Title)
		case followup.OutcomeFiled:
			fmt.Fprintf(w, "  %-14s %s  filed #%d %s\n", it.Outcome, it.ID, it.IssueNumber, it.Title)
		case followup.OutcomeDeduped:
			fmt.Fprintf(w, "  %-14s %s  %s %s\n", it.Outcome, it.ID, it.Status, it.Title)
		case followup.OutcomeAlreadyExists:
			fmt.Fprintf(w, "  %-14s %s  #%d %s\n", it.Outcome, it.ID, it.IssueNumber, it.Title)
		case followup.OutcomeInvalid, followup.OutcomeTrackedByParent, followup.OutcomeDuplicate:
			fmt.Fprintf(w, "  %-14s %s  %s (%s)\n", it.Outcome, it.ID, it.Title, it.Detail)
		default:
			fmt.Fprintf(w, "  %-14s %s  [%s %s %s] %s\n", it.Outcome, it.ID, it.Type, it.Priority, it.Size, it.Title)
		}
	}
	if res.Refused > 0 {
		fmt.Fprintf(w, "  refused: %d of %d by the per-run cap (kept in the capture file)\n",
			res.Refused, res.Refused+countOutcome(res, followup.OutcomeFiled))
	}
}

func countOutcome(res *followup.Result, outcome string) int {
	n := 0
	for _, it := range res.Items {
		if it.Outcome == outcome {
			n++
		}
	}
	return n
}
