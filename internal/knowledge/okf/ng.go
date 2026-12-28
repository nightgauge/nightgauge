package okf

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Memory types: the kind of long-term memory an entry holds.
const (
	MemoryTypeSemantic   = "semantic"
	MemoryTypeEpisodic   = "episodic"
	MemoryTypeProcedural = "procedural"
	MemoryTypeDecision   = "decision"

	// DefaultMemoryType applies when ng.memory_type is absent.
	DefaultMemoryType = MemoryTypeSemantic
)

// Classifications: how sensitive an entry is, lowest first. Recall filters on the
// value, but it is not access control: `knowledge get` and export ignore it.
const (
	ClassificationPublic       = "public"
	ClassificationInternal     = "internal"
	ClassificationConfidential = "confidential"
	ClassificationRestricted   = "restricted"

	// DefaultClassification applies when ng.classification is absent.
	DefaultClassification = ClassificationInternal
)

// Stored lifecycles. Computed states such as `stale` and `premise-suspect` are
// deliberately not among them: they are derived, never authored.
const (
	LifecycleDraft       = "draft"
	LifecycleCurrent     = "current"
	LifecycleSuperseded  = "superseded"
	LifecycleInvalidated = "invalidated"
	LifecycleArchived    = "archived"
	LifecycleTombstoned  = "tombstoned"
)

// MemoryTypes returns the values ng.memory_type accepts.
func MemoryTypes() []string {
	return []string{MemoryTypeSemantic, MemoryTypeEpisodic, MemoryTypeProcedural, MemoryTypeDecision}
}

// Classifications returns the values ng.classification accepts, least sensitive
// first.
func Classifications() []string {
	return []string{ClassificationPublic, ClassificationInternal, ClassificationConfidential, ClassificationRestricted}
}

// ClassificationWithin reports whether value is at or below max, one of
// Classifications. A value outside the contract counts as restricted, so a typo
// never makes an entry less protected.
func ClassificationWithin(value, max string) bool {
	order := Classifications()
	rank := slices.Index(order, value)
	if rank < 0 {
		rank = len(order) - 1
	}
	return rank <= slices.Index(order, max)
}

// Lifecycles returns the values ng.lifecycle accepts.
func Lifecycles() []string {
	return []string{
		LifecycleDraft, LifecycleCurrent, LifecycleSuperseded,
		LifecycleInvalidated, LifecycleArchived, LifecycleTombstoned,
	}
}

// NGBlock is the optional `ng:` mapping: the memory metadata the Open Knowledge
// Format has no field for. The fields hold what was authored; read defaults
// through FrontmatterBlock.EffectiveNG.
//
// Parsing checks YAML types only. Whether a value is one the contract lists is
// the conformance check's question.
//
// A parsed block is read-only for rendering: RenderFrontmatter writes back what
// was authored, not changes made to these fields. A block built in Go renders the
// fields that are set; Raw is not rendered.
type NGBlock struct {
	// MemoryType is the kind of memory the entry holds; see MemoryTypes.
	MemoryType string `yaml:"memory_type" json:"memory_type,omitempty"`
	// Scope is the slash path of the area the entry applies to.
	Scope string `yaml:"scope" json:"scope,omitempty"`
	// Classification is how sensitive the entry is; see Classifications.
	Classification string `yaml:"classification" json:"classification,omitempty"`
	// HistoryOnly marks an entry kept as a record, not as current guidance.
	HistoryOnly bool `yaml:"history_only" json:"history_only,omitempty"`

	// ValidFrom and ValidTo bound when the entry's content holds true. They
	// carry the authored text, not a decoded time, so a value that is not RFC 3339
	// stays visible.
	ValidFrom string `yaml:"valid_from" json:"valid_from,omitempty"`
	ValidTo   string `yaml:"valid_to" json:"valid_to,omitempty"`

	// Supersedes lists the entries this one replaces.
	Supersedes []string `yaml:"supersedes" json:"supersedes,omitempty"`
	// Capability is the capabilities.yaml id the entry is about.
	Capability string `yaml:"capability" json:"capability,omitempty"`
	// Lifecycle is the stored state, which must agree with the OKF status; see
	// StatusForLifecycle.
	Lifecycle string `yaml:"lifecycle" json:"lifecycle,omitempty"`

	// Raw holds every authored string key, unknown ones included, so a caller
	// can tell an absent key from an empty one.
	Raw map[string]interface{} `yaml:"-" json:"-"`

	// source is the frontmatter the block was parsed from. Rendering re-reads
	// the block from it as nodes, so a stamp keeps the order, comments and scalar
	// text; most readers never need that and do not pay for it.
	source string
}

// Authored reports whether key is present with a non-null value.
func (n *NGBlock) Authored(key string) bool {
	return n != nil && n.Raw[key] != nil
}

// EffectiveNG returns the entry's memory metadata with every default applied.
// It is safe on a nil block and on an entry without an `ng:` mapping.
func (b *FrontmatterBlock) EffectiveNG() NGBlock {
	var ng NGBlock
	if b != nil && b.NG != nil {
		ng = *b.NG
	}
	if ng.MemoryType == "" {
		ng.MemoryType = DefaultMemoryType
	}
	if ng.Classification == "" {
		ng.Classification = DefaultClassification
	}
	if ng.Lifecycle == "" {
		ng.Lifecycle = lifecycleForStatus(b.EffectiveStatus())
	}
	return ng
}

// StatusForLifecycle maps a stored lifecycle to the OKF status an entry with it
// must have. ok is false for a value that is not a stored lifecycle.
func StatusForLifecycle(lifecycle string) (status string, ok bool) {
	switch lifecycle {
	case LifecycleDraft:
		return StatusDraft, true
	case LifecycleCurrent:
		return StatusStable, true
	case LifecycleSuperseded, LifecycleInvalidated, LifecycleArchived, LifecycleTombstoned:
		return StatusDeprecated, true
	}
	return "", false
}

// lifecycleForStatus is the default lifecycle of an entry that stores none. A
// status a foreign producer invented reads as current: recall does not demote
// it either.
func lifecycleForStatus(status string) string {
	switch status {
	case StatusDraft:
		return LifecycleDraft
	case StatusDeprecated:
		return LifecycleArchived
	default:
		return LifecycleCurrent
	}
}

// ValidScope reports whether s is a slash path: segments joined by `/`, none of
// them empty, `.` or `..`.
func ValidScope(s string) bool {
	for _, seg := range strings.Split(s, "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}

// parseNG reads the `ng:` value. v is its decoded form; yamlContent is the whole
// frontmatter, kept because decoding loses the authored text of a time.
func parseNG(v interface{}, yamlContent string) (*NGBlock, error) {
	ng := &NGBlock{Raw: map[string]interface{}{}, source: yamlContent}
	switch m := v.(type) {
	case map[string]interface{}:
		for k, val := range m {
			ng.Raw[k] = val
		}
	case map[interface{}]interface{}:
		// yaml.v3 decodes to this when any key is not a string. Such a key is
		// unknown, so it is tolerated; the node still renders it.
		for k, val := range m {
			if s, ok := k.(string); ok {
				ng.Raw[s] = val
			}
		}
	default:
		return nil, fmt.Errorf("frontmatter: ng must be a mapping, got %T", v)
	}

	for _, f := range []struct {
		key string
		dst *string
	}{
		{"memory_type", &ng.MemoryType},
		{"scope", &ng.Scope},
		{"classification", &ng.Classification},
		{"capability", &ng.Capability},
		{"lifecycle", &ng.Lifecycle},
	} {
		if !ng.Authored(f.key) {
			continue
		}
		s, ok := ng.Raw[f.key].(string)
		if !ok {
			return nil, fmt.Errorf("frontmatter: ng.%s must be a string, got %T", f.key, ng.Raw[f.key])
		}
		*f.dst = s
	}

	if ng.Authored("history_only") {
		b, ok := ng.Raw["history_only"].(bool)
		if !ok {
			return nil, fmt.Errorf("frontmatter: ng.history_only must be a boolean, got %T", ng.Raw["history_only"])
		}
		ng.HistoryOnly = b
	}

	decodedTime := false
	for _, f := range []struct {
		key string
		dst *string
	}{
		{"valid_from", &ng.ValidFrom},
		{"valid_to", &ng.ValidTo},
	} {
		if !ng.Authored(f.key) {
			continue
		}
		switch t := ng.Raw[f.key].(type) {
		case string:
			*f.dst = t
		case time.Time:
			decodedTime = true
		default:
			return nil, fmt.Errorf("frontmatter: ng.%s must be a time string, got %T", f.key, t)
		}
	}
	if decodedTime {
		// An unquoted date decodes to a time. Decoding into strings gives what was
		// written, so `2027-01-01` is not mistaken for an RFC 3339 time.
		var authored struct {
			NG struct {
				ValidFrom string `yaml:"valid_from"`
				ValidTo   string `yaml:"valid_to"`
			} `yaml:"ng"`
		}
		if err := yaml.Unmarshal([]byte(yamlContent), &authored); err != nil {
			return nil, fmt.Errorf("frontmatter: malformed YAML: %w", err)
		}
		ng.ValidFrom, ng.ValidTo = authored.NG.ValidFrom, authored.NG.ValidTo
	}

	if ng.Authored("supersedes") {
		items, ok := ng.Raw["supersedes"].([]interface{})
		if !ok {
			return nil, fmt.Errorf("frontmatter: ng.supersedes must be a list of strings, got %T", ng.Raw["supersedes"])
		}
		for i, item := range items {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("frontmatter: ng.supersedes[%d] must be a string, got %T", i, item)
			}
			ng.Supersedes = append(ng.Supersedes, s)
		}
	}

	return ng, nil
}

// yamlNode returns the node a render emits for the block.
func (n *NGBlock) yamlNode() (*yaml.Node, error) {
	if n.source == "" {
		return n.builtNode()
	}
	var authored struct {
		NG yaml.Node `yaml:"ng"`
	}
	if err := yaml.Unmarshal([]byte(n.source), &authored); err != nil {
		return nil, fmt.Errorf("malformed YAML: %w", err)
	}
	return (&aliasExpander{open: map[*yaml.Node]bool{}}).expand(&authored.NG, false)
}

// builtNode renders a block that Go code built: the fields that are set, in the
// contract's order. A zero value is left out, because every key is optional.
func (n *NGBlock) builtNode() (*yaml.Node, error) {
	var items []MapItem
	add := func(key string, value interface{}, set bool) {
		if set {
			items = append(items, MapItem{Key: key, Value: value})
		}
	}
	add("memory_type", n.MemoryType, n.MemoryType != "")
	add("scope", n.Scope, n.Scope != "")
	add("classification", n.Classification, n.Classification != "")
	add("history_only", n.HistoryOnly, n.HistoryOnly)
	add("valid_from", n.ValidFrom, n.ValidFrom != "")
	add("valid_to", n.ValidTo, n.ValidTo != "")
	add("supersedes", n.Supersedes, len(n.Supersedes) > 0)
	add("capability", n.Capability, n.Capability != "")
	add("lifecycle", n.Lifecycle, n.Lifecycle != "")
	return nestedNode(items, nil)
}

func resolveAlias(n *yaml.Node) *yaml.Node {
	for n.Kind == yaml.AliasNode {
		n = n.Alias
	}
	return n
}

// isMergeKey mirrors yaml.v3's own test. Node.ShortTag is no substitute: it
// reads an untagged `<<` as a string.
func isMergeKey(n *yaml.Node) bool {
	if n.Kind != yaml.ScalarNode || n.Value != "<<" {
		return false
	}
	return n.Tag == "" || n.Tag == "!" || n.ShortTag() == "!!merge"
}

// maxExpandedNodes bounds how many nodes aliases may add to a rendered block. A
// real entry adds a handful.
const maxExpandedNodes = 10_000

// aliasExpander copies a node with every alias replaced by its target and every
// anchor dropped. The rest of the frontmatter is rendered from decoded values, so
// an anchor defined outside the block would not survive to be referenced.
//
// It checks for cycles and size itself. The decoder does too, but it never looks
// at a merged value the mapping overrides, as in `{a: 1, <<: {a: &x [*x]}}`.
type aliasExpander struct {
	open  map[*yaml.Node]bool // nodes on the current path
	added int                 // nodes copied from an alias target
}

func (e *aliasExpander) expand(n *yaml.Node, aliased bool) (*yaml.Node, error) {
	src := resolveAlias(n)
	if e.open[src] {
		return nil, errors.New("ng holds an alias that contains itself")
	}
	e.open[src] = true
	defer delete(e.open, src)

	aliased = aliased || n.Kind == yaml.AliasNode
	if aliased {
		if e.added++; e.added > maxExpandedNodes {
			return nil, errors.New("ng holds aliases that expand too far")
		}
	}

	out := *src
	out.Anchor = ""
	if isMergeKey(src) {
		// The encoder would otherwise spell the tag out as `!!merge <<`.
		out.Tag = ""
		if n.Kind == yaml.AliasNode {
			// Only a literal `<<` merges; written through an alias it is an
			// ordinary string, and must stay one once the alias is gone.
			out.Tag, out.Style = "!!str", yaml.DoubleQuotedStyle
		}
	}
	out.Content = make([]*yaml.Node, len(src.Content))
	for i, c := range src.Content {
		child, err := e.expand(c, aliased)
		if err != nil {
			return nil, err
		}
		out.Content[i] = child
	}
	return &out, nil
}
