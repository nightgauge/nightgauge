package main

import (
	"encoding/json"
	"fmt"
	"path/filepath"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/spf13/cobra"
)

// knowledgeTrackedCmd prints config.KnowledgeTracked's answer. Unlike the
// other knowledge verbs it does not canonicalize to the main checkout: the
// question is about the named checkout's own ignore rules.
func knowledgeTrackedCmd() *cobra.Command {
	var workdir string

	cmd := &cobra.Command{
		Use:   "tracked",
		Short: "Report whether a checkout commits its knowledge base",
		Long: "Print, as JSON, whether the checkout's ignore rules let git track .nightgauge/knowledge/. " +
			"Exits 0 for both answers. A directory outside git, and a repository without the managed " +
			".nightgauge/.gitignore, answer false.",
		Args:         cobra.NoArgs,
		SilenceUsage: true,
		Example: `  nightgauge knowledge tracked
  nightgauge knowledge tracked --workdir /path/to/worktree`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dir, err := filepath.Abs(workdir)
			if err != nil {
				return fmt.Errorf("resolve working directory: %w", err)
			}
			return json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
				Workdir string `json:"workdir"`
				Tracked bool   `json:"tracked"`
			}{dir, config.KnowledgeTracked(dir)})
		},
	}
	cmd.Flags().StringVar(&workdir, "workdir", "", "Checkout to judge (default: current directory)")
	return cmd
}
