package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/knowledge"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
	"github.com/nightgauge/nightgauge/internal/knowledge/telemetry"
	"github.com/spf13/cobra"
)

// observeActor is the provenance of an observation: the stage actor inside a
// pipeline stage, else this command's process actor. A stage without a
// dispatched model is an error, because the process actor would record
// model-written text as a deterministic writer's.
func observeActor() (string, error) {
	if stage := strings.TrimSpace(os.Getenv(stageEnvVar)); stage != "" {
		return stageActorFromEnv(stage)
	}
	return okf.ProcessActor("knowledge-observe")
}

func knowledgeObserveCmd() *cobra.Command {
	var (
		title      string
		issue      int
		sources    []string
		workdir    string
		outputJSON bool
	)

	cmd := &cobra.Command{
		Use:          "observe",
		Short:        "Record an append-only observation, with the body from standard input",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		Long: `Write one new entry to
.nightgauge/knowledge/observations/<YYYY-MM-DD>[-<issue>]-<slug>.md. The body is
read from standard input, and the date is UTC.

Observations are append-only. When the entry already exists the command fails,
names it and leaves it unchanged; use a different title.

The binary builds generated.by, and there is no flag for it: inside a pipeline
stage it is the actor "knowledge stamp --stage" builds from NIGHTGAUGE_STAGE and
NIGHTGAUGE_DISPATCH_MODEL, and otherwise process:knowledge-observe. A stage
without a dispatched model fails.

The title and the body are stored as text. Frontmatter inside either of them has
no effect.

A --source takes the same values as in "knowledge stamp". An invalid one, an
empty title, an empty body or one over 64 KiB fails, and nothing is written.`,
		Example: `  echo "The suite needs Docker running." | nightgauge knowledge observe \
    --title "Integration tests need Docker" --issue 42

  nightgauge knowledge observe --title "Rate limit seen on the board query" \
    --source internal/github/board.go --json < notes.md`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if cmd.Flags().Changed("issue") && issue <= 0 {
				return fmt.Errorf("--issue must be a positive integer, got %d", issue)
			}
			if workdir == "" {
				wd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("get working directory: %w", err)
				}
				workdir = wd
			}
			workdir = canonicalKnowledgeRoot(workdir)

			actor, err := observeActor()
			if err != nil {
				return err
			}
			// One byte over the limit is enough for WriteObservation to refuse it.
			body, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), knowledge.MaxObservationBytes+1))
			if err != nil {
				return fmt.Errorf("read body from standard input: %w", err)
			}

			start := time.Now()
			result, err := knowledge.WriteObservation(workdir, knowledge.ObservationInput{
				Title:       title,
				Body:        string(body),
				IssueNumber: issue,
				Sources:     sources,
				Actor:       actor,
			})
			if err != nil {
				return err
			}

			emitKnowledgeTelemetry(workdir, telemetry.Event{
				Type:        telemetry.EventWrite,
				Scope:       "observe",
				IssueNumber: issue,
				Path:        okf.KnowledgeDir + "/" + result.ID,
				DurationMs:  time.Since(start).Milliseconds(),
				Status:      "success",
			})

			if outputJSON {
				enc := json.NewEncoder(os.Stdout)
				enc.SetIndent("", "  ")
				return enc.Encode(result)
			}
			fmt.Printf("Observed: %s\n", result.Path)
			return nil
		},
	}

	cmd.Flags().StringVar(&title, "title", "", "One-line title; also names the entry (required)")
	cmd.Flags().IntVar(&issue, "issue", 0, "Issue the observation was made on")
	cmd.Flags().StringArrayVar(&sources, "source", nil, "Material the observation was derived from; repeatable")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace root (default: cwd)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output the entry's id, path and actor as JSON")
	_ = cmd.MarkFlagRequired("title")

	return cmd
}
