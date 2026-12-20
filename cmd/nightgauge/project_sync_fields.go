package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/customfields"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/spf13/cobra"
)

// Results of project sync-fields.
const (
	syncFieldsSynced     = "synced"
	syncFieldsNotOnBoard = "not-on-board"
	syncFieldsNoFields   = "no-fields"
	// syncFieldsOtherBoard: the resolved board is not the one whose field IDs
	// project.custom_fields names, so writing them would corrupt that board.
	syncFieldsOtherBoard = "other-board"
)

// itemLookup finds an issue's board item without adding it.
type itemLookup interface {
	FindItemID(ctx context.Context, owner, repo string, issueNumber int) (string, error)
}

// syncCustomFields re-syncs the project.custom_fields of an issue already on
// the board from its current labels (#4091). An issue not on the board is
// left alone: nothing is added and nothing is written. The writes are those
// project add makes, through the same applyCustomFields.
func syncCustomFields(ctx context.Context, lookup itemLookup, readLabels func(context.Context) ([]string, error),
	w customfields.Writer, fields []config.CustomFieldConfig, owner, repo string, number int,
	stderr io.Writer) (string, []forgetypes.AppliedField, error) {
	if len(fields) == 0 {
		return syncFieldsNoFields, []forgetypes.AppliedField{}, nil
	}
	itemID, err := lookup.FindItemID(ctx, owner, repo, number)
	if errors.Is(err, gh.ErrIssueNotOnBoard) {
		return syncFieldsNotOnBoard, []forgetypes.AppliedField{}, nil
	}
	if err != nil {
		return "", nil, err
	}
	labels, err := readLabels(ctx)
	if err != nil {
		return "", nil, fmt.Errorf("read labels of #%d: %w", number, err)
	}
	applied, err := applyCustomFields(ctx, w, fields, itemID, number, labels, stderr)
	if err != nil {
		return "", applied, err
	}
	return syncFieldsSynced, applied, nil
}

func projectSyncFieldsCmd() *cobra.Command {
	var (
		owner         string
		repo          string
		projectNumber int
		outputJSON    bool
	)

	cmd := &cobra.Command{
		Use:   "sync-fields <issue-number>",
		Short: "Re-sync project.custom_fields from an issue's current labels",
		Long: `Re-sync the project.custom_fields board fields of an issue from its current
labels, exactly as project add does, without ever adding the issue.

An issue not on the board is left alone (result "not-on-board", exit 0). With
no project.custom_fields configured nothing is read or written (result
"no-fields"). A mapped field with no matching label is cleared. A failed write
exits non-zero naming the field and the issue. The VS Code extension runs this
verb when a labeled or unlabeled event arrives (see docs/CUSTOM_FIELDS.md).`,
		Args: cobra.ExactArgs(1),
		Example: `  nightgauge project sync-fields 42
  nightgauge project sync-fields 42 --repo acme/platform --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			number, err := strconv.Atoi(args[0])
			if err != nil || number <= 0 {
				return fmt.Errorf("invalid issue number: %s", args[0])
			}

			// Board and config resolve before any network call — see projectAddCmd.
			ownerPart, repoPart := splitRepo(owner, repo)
			var customFields []config.CustomFieldConfig
			configBoard := 0
			if workdir, wdErr := os.Getwd(); wdErr == nil {
				cfg, cfgErr := config.Load(workdir)
				// Unlike project add, fields are this verb's whole purpose: an
				// unreadable config must not pass as "no-fields".
				if cfgErr != nil {
					return fmt.Errorf("load config: %w", cfgErr)
				}
				if cfg != nil {
					resolved, resolveErr := resolveProjectNumber(cfg, cmd.Flags().Changed("project"), projectNumber, ownerPart, repoPart, workdir)
					if resolveErr != nil {
						return resolveErr
					}
					projectNumber = resolved
					customFields = cfg.CustomFields
					configBoard = cfg.ProjectNumber
				}
			}
			if err := customfields.Validate(customFields); err != nil {
				return err
			}

			report := func(result string, applied []forgetypes.AppliedField) error {
				if outputJSON {
					return printJSON(map[string]interface{}{
						"issueNumber":   number,
						"repo":          ownerPart + "/" + repoPart,
						"projectNumber": projectNumber,
						"result":        result,
						"customFields":  applied,
					})
				}
				for _, a := range applied {
					printAppliedField(cmd.ErrOrStderr(), a, number)
				}
				fmt.Printf("project sync-fields #%d: %s\n", number, result)
				return nil
			}

			if len(customFields) == 0 {
				return report(syncFieldsNoFields, []forgetypes.AppliedField{})
			}
			if fieldsBelongToOtherBoard(configBoard, projectNumber) {
				return report(syncFieldsOtherBoard, []forgetypes.AppliedField{})
			}
			if err := boardResolvedHook("project sync-fields", projectNumber); err != nil {
				return err
			}

			client, err := clientFromConfig()
			if err != nil {
				return err
			}
			svc := gh.NewProjectService(client, ownerPart, projectNumber)
			issueSvc := gh.NewIssueService(client)
			readLabels := func(ctx context.Context) ([]string, error) {
				issue, err := issueSvc.GetIssue(ctx, ownerPart, repoPart, number)
				if err != nil {
					return nil, err
				}
				return issue.Labels, nil
			}
			result, applied, err := syncCustomFields(cmd.Context(), svc, readLabels, svc, customFields,
				ownerPart, repoPart, number, cmd.ErrOrStderr())
			if err != nil {
				return err
			}
			return report(result, applied)
		},
	}

	ownerFlag(cmd, &owner, "GitHub organization")
	requiredRepoNameFlag(cmd, &repo, "Repository (owner/name or name)")
	cmd.Flags().IntVar(&projectNumber, "project", 0, "Project board number")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output as JSON")
	return cmd
}

// fieldsBelongToOtherBoard reports whether project.custom_fields, whose field
// IDs belong to the config's own board, would be written to a different board
// resolved for --repo. Field IDs are board-specific, so that write is refused.
func fieldsBelongToOtherBoard(configBoard, resolvedBoard int) bool {
	return configBoard > 0 && resolvedBoard != configBoard
}
