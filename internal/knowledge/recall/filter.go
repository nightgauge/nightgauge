package recall

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/config"
	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
)

// DefaultClassificationMax is the highest classification a query returns unless
// it names another: a restricted entry must be asked for.
const DefaultClassificationMax = okf.ClassificationConfidential

// Filter says which entries a query may see. The zero value is the plain query:
// what holds now, in any namespace, up to DefaultClassificationMax.
//
// It is not access control: the files stay readable, and `knowledge get` and
// `knowledge export` do not apply it.
type Filter struct {
	// AsOf asks what was recorded and valid at that time. Nil asks for now.
	AsOf *time.Time
	// Namespace keeps the entries whose scope is this path or below it.
	Namespace string
	// ClassificationMax is the highest classification to keep.
	ClassificationMax string
}

// BuildFilteredIndex is BuildIndex for the entries filter keeps. The others are
// left out before the index statistics are computed, so they have no effect on
// the hits, their scores or any count.
//
// It fails on a ClassificationMax outside the contract, and when filter.AsOf needs
// the history of a repository whose history cannot be read in full: a guess would
// silently return the wrong entries.
func BuildFilteredIndex(workdir string, locations []string, cfg *config.KnowledgeConfig, filter Filter) (*Index, error) {
	return buildFilteredIndex(workdir, locations, cfg, filter, time.Now())
}

func buildFilteredIndex(workdir string, locations []string, cfg *config.KnowledgeConfig, filter Filter, now time.Time) (*Index, error) {
	if filter.ClassificationMax == "" {
		filter.ClassificationMax = DefaultClassificationMax
	}
	if !slices.Contains(okf.Classifications(), filter.ClassificationMax) {
		return nil, fmt.Errorf("unknown classification %q", filter.ClassificationMax)
	}

	k1, b := cfg.RecallBM25K1(), cfg.RecallBM25B()
	docs, scan := loadDocs(workdir, k1, b)
	docs, err := filterDocs(workdir, scan.shared, docs, locations, filter, now)
	if err != nil {
		return nil, err
	}
	idx := buildIndexFromDocs(workdir, docs, k1, b)
	idx.Weights = cfg.ResolveRecallWeights()
	idx.scan = scan
	return idx, nil
}

// filterDocs returns the documents filter and locations keep, in order. docs must
// hold every location, because an entry in one can supersede an entry in another.
func filterDocs(workdir, shared string, docs []*Document, locations []string, filter Filter, now time.Time) ([]*Document, error) {
	// Classification comes first, so that an entry the query may not see cannot
	// show itself by hiding the entries it supersedes.
	var visible []*Document
	for _, d := range docs {
		if okf.ClassificationWithin(d.Classification, filter.ClassificationMax) {
			visible = append(visible, d)
		}
	}

	keys := newEntryKeys(workdir, shared)
	supersededBy := map[entryKey][]*Document{}
	for _, d := range visible {
		own, ok := keys.of(d)
		if !ok {
			continue
		}
		for _, id := range d.Supersedes {
			target := entryKey{base: own.base, id: strings.TrimSpace(id)}
			if target != own {
				supersededBy[target] = append(supersededBy[target], d)
			}
		}
	}
	superseders := func(d *Document) []*Document {
		key, ok := keys.of(d)
		if !ok {
			return nil
		}
		return supersededBy[key]
	}

	at := now
	if filter.AsOf != nil {
		at = *filter.AsOf
	}
	anyLocation := len(locations) == 0 || allLocations(locations)
	var kept []*Document
	for _, d := range visible {
		if (anyLocation || matchesLocation(d, locations)) &&
			inNamespace(d.Scope, filter.Namespace) &&
			validAt(d, at) &&
			lifecycleKept(d.Lifecycle, filter.AsOf != nil) &&
			(filter.AsOf != nil || len(superseders(d)) == 0) {
			kept = append(kept, d)
		}
	}
	if filter.AsOf == nil {
		return kept, nil
	}

	// Only these entries' recorded times can change the result.
	need := slices.Clone(kept)
	for _, d := range kept {
		need = append(need, superseders(d)...)
	}
	committed, err := commitTimes(workdir, need)
	if err != nil {
		return nil, err
	}
	recorded := func(d *Document) bool {
		t, ok := committed[d]
		if !ok {
			t, ok = parseStamp(d.GeneratedAt)
		}
		return !ok || !t.After(at)
	}
	return slices.DeleteFunc(kept, func(d *Document) bool {
		return !recorded(d) || slices.ContainsFunc(superseders(d), recorded)
	}), nil
}

// lifecycleKept reports whether an entry with this stored lifecycle can be
// returned. A query for an earlier time ignores the lifecycle, which only says
// what is true now, except that a tombstoned entry never comes back.
func lifecycleKept(lifecycle string, asOf bool) bool {
	switch lifecycle {
	case okf.LifecycleTombstoned:
		return false
	case okf.LifecycleSuperseded, okf.LifecycleInvalidated:
		return asOf
	}
	return true
}

// inNamespace matches whole path segments: a/b holds a/b/c but not a/bc.
func inNamespace(scope, namespace string) bool {
	return namespace == "" || scope == namespace || strings.HasPrefix(scope, namespace+"/")
}

// validAt reports whether at is in the half-open interval [valid_from, valid_to).
func validAt(d *Document, at time.Time) bool {
	if from, ok := parseStamp(d.ValidFrom); ok && from.After(at) {
		return false
	}
	to, ok := parseStamp(d.ValidTo)
	return !ok || to.After(at)
}

// parseStamp reads an authored time. One that is not RFC 3339 counts as absent,
// as it does for stale_after.
func parseStamp(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339, s)
	return t, err == nil
}

// entryKey identifies an entry across the knowledge bases of one index. The ids
// in ng.supersedes are relative to the knowledge base of the entry that has them.
type entryKey struct{ base, id string }

type entryKeys struct {
	workdir     string
	own, shared string            // workdir and its shared checkout, without symlinks
	bases       map[string]string // path before the knowledge directory → base
}

// newEntryKeys treats workdir and its shared checkout as one knowledge base. From
// a linked worktree the main checkout is indexed too, and its copy of a superseded
// entry would otherwise still be returned.
func newEntryKeys(workdir, shared string) *entryKeys {
	return &entryKeys{workdir: workdir, own: realPath(workdir), shared: realPath(shared), bases: map[string]string{}}
}

// of returns ok false for a document that is in no knowledge base.
func (k *entryKeys) of(d *Document) (key entryKey, ok bool) {
	before, id, ok := splitKnowledgePath(d.Path)
	if !ok {
		return entryKey{}, false
	}
	base, ok := k.bases[before]
	if !ok {
		base = realPath(filepath.Join(k.workdir, filepath.FromSlash(before)))
		if base == k.shared {
			base = k.own
		}
		k.bases[before] = base
	}
	return entryKey{base: base, id: id}, true
}

// splitKnowledgePath splits a document path at its knowledge directory. before is
// empty or ends in a slash.
func splitKnowledgePath(path string) (before, id string, ok bool) {
	slash := filepath.ToSlash(path)
	if id, ok := strings.CutPrefix(slash, okf.KnowledgeDir+"/"); ok {
		return "", id, true
	}
	before, id, ok = strings.Cut(slash, "/"+okf.KnowledgeDir+"/")
	return before + "/", id, ok
}

func realPath(path string) string {
	if real, err := filepath.EvalSymlinks(path); err == nil {
		return real
	}
	return filepath.Clean(path)
}
