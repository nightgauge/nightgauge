package knowledge

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
	"github.com/nightgauge/nightgauge/internal/knowledge/workspace"
)

// MaxObservationBytes bounds the body of an observation. An entry cannot be
// changed once written, and recall reads and caches every entry, so a build log
// piped in by mistake must not become one.
const MaxObservationBytes = 64 << 10

// ObservationInput is one observation to record.
type ObservationInput struct {
	Title string
	Body  string
	// IssueNumber is the issue the observation was made on; 0 means none.
	IssueNumber int
	// Sources are unvalidated `sources[].resource` values.
	Sources []string
	// Actor becomes generated.by. The caller builds it; it must never come from
	// model output.
	Actor string
}

// ObservationResult names a written observation.
type ObservationResult struct {
	// ID is the entry's slash path relative to the knowledge root.
	ID string `json:"id"`
	// Path is absolute when the workdir was.
	Path  string `json:"path"`
	Actor string `json:"actor"`
}

// WriteObservation records an observation as a new episodic entry under
// workdir's knowledge base. Observations are append-only: an existing entry is
// never changed, and a second write to its path is an error. Nothing is written
// unless every input is valid.
func WriteObservation(workdir string, in ObservationInput) (ObservationResult, error) {
	var none ObservationResult

	// Before the UTF-8 check: a caller that stops reading at the limit can cut a
	// character in half.
	if len(in.Body) > MaxObservationBytes {
		return none, fmt.Errorf("observation: body is larger than %d bytes", MaxObservationBytes)
	}
	if !utf8.ValidString(in.Title) || !utf8.ValidString(in.Body) {
		return none, errors.New("observation: title and body must be valid UTF-8")
	}
	// One line: the title is also the H1 and the filename.
	title := strings.Join(strings.Fields(in.Title), " ")
	if title == "" {
		return none, errors.New("observation: empty title")
	}
	if strings.TrimSpace(in.Body) == "" {
		return none, errors.New("observation: empty body")
	}
	if in.IssueNumber < 0 {
		return none, fmt.Errorf("observation: invalid issue number %d", in.IssueNumber)
	}
	slug := workspace.GenerateSlug(title)
	if slug == "" {
		return none, fmt.Errorf("observation: title %q has no ASCII letter or digit to name the entry by", title)
	}
	if err := okf.ValidateActor(in.Actor); err != nil {
		return none, fmt.Errorf("observation: %w", err)
	}

	block := &okf.FrontmatterBlock{
		Type:  okf.TypeObservation,
		Title: title,
		NG:    &okf.NGBlock{MemoryType: okf.MemoryTypeEpisodic},
	}
	for _, raw := range in.Sources {
		resource, err := okf.ValidateSource(raw, workdir)
		if err != nil {
			return none, err
		}
		if !slices.ContainsFunc(block.Sources, func(s okf.Source) bool { return s.Resource == resource }) {
			block.Sources = append(block.Sources, okf.Source{Resource: resource})
		}
	}

	// One provenance stamp dates both the entry and its filename.
	generated, err := okf.NewProvenance(in.Actor)
	if err != nil {
		return none, err
	}
	block.Generated = &generated
	name := generated.At[:len("2006-01-02")]
	if in.IssueNumber > 0 {
		block.Related = []string{fmt.Sprintf("#%d", in.IssueNumber)}
		name += fmt.Sprintf("-%d", in.IssueNumber)
	}
	name += "-" + slug + ".md"

	// The H1 comes between the frontmatter and the body, so a body that opens
	// with its own `---` block stays text.
	content, err := okf.WithFrontmatter(block, "# "+title+"\n\n"+strings.Trim(in.Body, "\r\n")+"\n")
	if err != nil {
		return none, err
	}

	kbRoot := filepath.Join(workdir, knowledgeRel)
	if err := os.MkdirAll(kbRoot, 0o755); err != nil {
		return none, fmt.Errorf("create knowledge root: %w", err)
	}
	root, err := os.OpenRoot(kbRoot)
	if err != nil {
		return none, fmt.Errorf("open knowledge root: %w", err)
	}
	defer root.Close()
	if err := root.MkdirAll(okf.ObservationsDir, 0o755); err != nil {
		return none, fmt.Errorf("create %s directory: %w", okf.ObservationsDir, err)
	}

	rel := filepath.Join(okf.ObservationsDir, name)
	result := ObservationResult{
		ID:    filepath.ToSlash(rel),
		Path:  filepath.Join(kbRoot, rel),
		Actor: in.Actor,
	}
	// The exclusive create is the only existence check: a Stat first would race.
	if err := createFile(root, rel, []byte(content), 0o644); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return none, fmt.Errorf("observation already exists: %s; observations are append-only, so use a different title", result.Path)
		}
		return none, fmt.Errorf("write observation: %w", err)
	}
	return result, nil
}
