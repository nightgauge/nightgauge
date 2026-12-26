package knowledge

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

// issueCategories are the knowledge categories with one directory per issue, in
// lookup order. New directories go to the first.
var issueCategories = []string{"features", "epics"}

// knowledgeRel is the knowledge base relative to its checkout.
var knowledgeRel = filepath.Join(".nightgauge", "knowledge")

// freshnessFiles are the entries whose provenance and mtime decide which of
// several same-numbered issue directories is current.
var freshnessFiles = []string{"PRD.md", "decisions.md"}

// resolveIssueDir returns the directory under catDir that holds issueNumber's
// knowledge, or "" when none matches. A directory matches when its name starts
// with "<N>-" and filter (nil accepts all) returns true for its path.
//
// Several directories can share a number when an issue was re-scaffolded under
// a new title slug, leaving a stale one behind (#2898). The current one wins
// by, in order: newest frontmatter generated.at across freshnessFiles (missing
// or unparseable frontmatter counts as zero, so a legacy directory loses to a
// stamped one), newest file modification time, lexically greatest name.
func resolveIssueDir(catDir string, issueNumber int, filter func(dir string) bool) (string, error) {
	entries, err := os.ReadDir(catDir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read %s: %w", catDir, err)
	}
	prefix := fmt.Sprintf("%d-", issueNumber)
	var best string
	var bestFresh freshness
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), prefix) {
			continue
		}
		dir := filepath.Join(catDir, e.Name())
		if filter != nil && !filter(dir) {
			continue
		}
		if fresh := dirFreshness(dir); best == "" || fresh.compare(bestFresh) > 0 {
			best, bestFresh = dir, fresh
		}
	}
	return best, nil
}

// findIssueDir returns the issue's knowledge directory in the checkout at root,
// looking under features/ and then epics/, or "" when it has none.
func findIssueDir(root string, issueNumber int) (string, error) {
	for _, category := range issueCategories {
		dir, err := resolveIssueDir(filepath.Join(root, knowledgeRel, category), issueNumber, nil)
		if err != nil || dir != "" {
			return dir, err
		}
	}
	return "", nil
}

// freshness orders same-numbered directories; see resolveIssueDir.
type freshness struct {
	generated, modified time.Time
	name                string
}

// compare is positive when f is the more current of the two.
func (f freshness) compare(other freshness) int {
	return cmp.Or(
		f.generated.Compare(other.generated),
		f.modified.Compare(other.modified),
		strings.Compare(f.name, other.name),
	)
}

// dirFreshness returns the newest generated.at and the newest modification
// time across dir's freshnessFiles. Absent or unreadable data is zero time.
func dirFreshness(dir string) freshness {
	fresh := freshness{name: filepath.Base(dir)}
	for _, name := range freshnessFiles {
		path := filepath.Join(dir, name)
		info, err := os.Stat(path)
		if err != nil {
			continue
		}
		if info.ModTime().After(fresh.modified) {
			fresh.modified = info.ModTime()
		}
		block, err := okf.ParseFrontmatterFile(path)
		if err != nil || block == nil || block.Generated == nil {
			continue
		}
		at, err := time.Parse(time.RFC3339, block.Generated.At)
		if err == nil && at.After(fresh.generated) {
			fresh.generated = at
		}
	}
	return fresh
}
