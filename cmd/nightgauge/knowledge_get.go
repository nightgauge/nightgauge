package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/knowledge"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
	"github.com/nightgauge/nightgauge/internal/knowledge/recall"
	"github.com/nightgauge/nightgauge/internal/knowledge/telemetry"
	"github.com/spf13/cobra"
)

// knowledgeGetResult is the --json output. Sources is nil without --sources, and
// an empty list for an entry that has none.
type knowledgeGetResult struct {
	ID      string        `json:"id"`
	Body    string        `json:"body"`
	Sources *[]okf.Source `json:"sources,omitempty"`
}

func knowledgeGetCmd() *cobra.Command {
	var (
		withSources bool
		workdir     string
		outputJSON  bool
	)

	cmd := &cobra.Command{
		Use:          "get <id>",
		Short:        "Print one knowledge entry's body",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Long: `Print the body of one knowledge entry, without its frontmatter.

<id> is the id on a card from "knowledge recall --budget-tokens", or the id
"knowledge observe --json" prints. A path relative to the workspace root and an
absolute path work too.

The entry must be in the knowledge base of this checkout, of the shared main
checkout, or of a sibling repository in the workspace config. Any other file, and
an id that does not exist, fails and prints nothing to standard output.`,
		Example: `  nightgauge knowledge get features/42-login/decisions.md
  nightgauge knowledge get ../platform/.nightgauge/knowledge/glossary/terms.md --sources
  nightgauge knowledge get observations/2026-03-05-tests-need-docker.md --sources --json`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if workdir == "" {
				wd, err := os.Getwd()
				if err != nil {
					return fmt.Errorf("get working directory: %w", err)
				}
				workdir = wd
			}
			workdir = canonicalKnowledgeRoot(workdir)

			start := time.Now()
			entry, err := recall.ResolveEntry(workdir, args[0])
			if err != nil {
				return err
			}
			content, err := entry.Read()
			if err != nil {
				return err
			}
			_, body := knowledge.SplitFrontmatter(content)
			result := knowledgeGetResult{ID: entry.ID, Body: body}
			if withSources {
				fm, err := knowledge.ParseFrontmatter(content)
				if err != nil {
					return fmt.Errorf("read the sources of %s: %w", entry.ID, err)
				}
				sources := []okf.Source{}
				if fm != nil {
					sources = append(sources, fm.Sources...)
				}
				result.Sources = &sources
			}

			var out bytes.Buffer
			if outputJSON {
				enc := json.NewEncoder(&out)
				enc.SetEscapeHTML(false)
				enc.SetIndent("", "  ")
				if err := enc.Encode(result); err != nil {
					return err
				}
			} else {
				out.WriteString(result.text())
			}
			if _, err := os.Stdout.Write(out.Bytes()); err != nil {
				return err
			}

			emitKnowledgeTelemetry(workdir, telemetry.Event{
				Type:       telemetry.EventRead,
				Scope:      "get",
				Path:       entry.RelPath,
				DurationMs: time.Since(start).Milliseconds(),
				Status:     "success",
			})
			return nil
		},
	}

	cmd.Flags().BoolVar(&withSources, "sources", false, "Also print the entry's list of sources")
	cmd.Flags().StringVar(&workdir, "workdir", "", "Workspace root (default: cwd)")
	cmd.Flags().BoolVar(&outputJSON, "json", false, "Output the id, the body and, with --sources, the sources as JSON")

	return cmd
}

// text is the body unchanged, followed by the sources when they were asked for.
func (r knowledgeGetResult) text() string {
	if r.Sources == nil {
		return r.Body
	}
	var b strings.Builder
	b.WriteString(r.Body)
	if r.Body != "" {
		if !strings.HasSuffix(r.Body, "\n") {
			b.WriteByte('\n')
		}
		b.WriteByte('\n')
	}
	if len(*r.Sources) == 0 {
		b.WriteString("Sources: none\n")
		return b.String()
	}
	b.WriteString("Sources:\n")
	for _, s := range *r.Sources {
		fmt.Fprintf(&b, "- %s", strings.Join(strings.Fields(s.Resource), " "))
		if title := strings.Join(strings.Fields(s.Title), " "); title != "" {
			fmt.Fprintf(&b, " (%s)", title)
		}
		b.WriteByte('\n')
	}
	return b.String()
}
