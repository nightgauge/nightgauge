package okf_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/knowledge/okf"
	"gopkg.in/yaml.v3"
)

func parseNGDoc(t *testing.T, frontmatter string) *okf.FrontmatterBlock {
	t.Helper()
	block, err := okf.ParseFrontmatter("---\n" + frontmatter + "---\n\n# Body\n")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	return block
}

func TestParseFrontmatter_NGReadsEveryKey(t *testing.T) {
	block := parseNGDoc(t, `type: decisions
status: deprecated
ng:
  memory_type: decision
  scope: nightgauge/knowledge
  classification: restricted
  history_only: true
  valid_from: 2027-01-01T00:00:00+02:00
  valid_to: "2028-01-01T00:00:00Z"
  supersedes: [entry-a, entry-b]
  capability: knowledge-base
  lifecycle: superseded
`)
	ng := block.NG
	if ng == nil {
		t.Fatal("NG is nil")
	}
	got := okf.NGBlock{
		MemoryType: ng.MemoryType, Scope: ng.Scope, Classification: ng.Classification,
		HistoryOnly: ng.HistoryOnly, ValidFrom: ng.ValidFrom, ValidTo: ng.ValidTo,
		Supersedes: ng.Supersedes, Capability: ng.Capability, Lifecycle: ng.Lifecycle,
	}
	want := okf.NGBlock{
		MemoryType: "decision", Scope: "nightgauge/knowledge", Classification: "restricted",
		HistoryOnly: true,
		// The authored offset survives: the text is kept, not a decoded time.
		ValidFrom: "2027-01-01T00:00:00+02:00", ValidTo: "2028-01-01T00:00:00Z",
		Supersedes: []string{"entry-a", "entry-b"}, Capability: "knowledge-base",
		Lifecycle: "superseded",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("NG = %+v\nwant %+v", got, want)
	}
	if eff := block.EffectiveNG(); eff.MemoryType != "decision" || eff.Lifecycle != "superseded" ||
		eff.Classification != "restricted" {
		t.Errorf("EffectiveNG replaced authored values: %+v", eff)
	}
}

func TestEffectiveNG_DefaultsWithoutABlock(t *testing.T) {
	for _, tc := range []struct {
		name, frontmatter, lifecycle string
	}{
		{"no status", "type: prd\n", "current"},
		{"draft", "type: prd\nstatus: draft\n", "draft"},
		{"stable", "type: prd\nstatus: stable\n", "current"},
		{"deprecated", "type: prd\nstatus: deprecated\n", "archived"},
		{"foreign status", "type: prd\nstatus: reviewed\n", "current"},
		{"null block", "type: prd\nng: null\n", "current"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := parseNGDoc(t, tc.frontmatter)
			if block.NG != nil {
				t.Fatalf("NG = %+v, want nil", block.NG)
			}
			want := okf.NGBlock{MemoryType: "semantic", Classification: "internal", Lifecycle: tc.lifecycle}
			if got := block.EffectiveNG(); !reflect.DeepEqual(got, want) {
				t.Errorf("EffectiveNG = %+v\nwant %+v", got, want)
			}
		})
	}

	var none *okf.FrontmatterBlock
	if got := none.EffectiveNG().Lifecycle; got != "current" {
		t.Errorf("nil block lifecycle = %q, want current", got)
	}
}

func TestEffectiveNG_FillsOnlyWhatIsMissing(t *testing.T) {
	eff := parseNGDoc(t, "type: prd\nstatus: deprecated\nng: {scope: a/b}\n").EffectiveNG()
	if eff.Scope != "a/b" || eff.MemoryType != "semantic" || eff.Classification != "internal" ||
		eff.Lifecycle != "archived" {
		t.Errorf("EffectiveNG = %+v", eff)
	}
}

// TestParseFrontmatter_NGAliasesTheDecoderNeverSees covers a merged value the
// mapping overrides: yaml.v3 skips it, so neither its cycle check nor its alias
// limit applies. Reading such an entry must work and stamping it must fail
// cleanly; unbounded expansion is a stack overflow no caller can recover from.
func TestParseFrontmatter_NGAliasesTheDecoderNeverSees(t *testing.T) {
	bomb := "&a0 [x, x, x, x, x, x, x, x, x, x]"
	levels := []string{bomb}
	for i := 1; i <= 7; i++ {
		ref := "*a" + string(rune('0'+i-1))
		levels = append(levels, "&a"+string(rune('0'+i))+" ["+strings.Repeat(ref+", ", 9)+ref+"]")
	}
	for name, tc := range map[string]struct{ ng, want string }{
		"cycle in a value":        {"ng: {scope: a, <<: {scope: &x [*x]}}\n", "contains itself"},
		"cycle through the block": {"ng: &x {scope: a, <<: {scope: *x}}\n", "contains itself"},
		"alias bomb":              {"ng: {scope: a, <<: {scope: [" + strings.Join(levels, ", ") + "]}}\n", "expand too far"},
	} {
		t.Run(name, func(t *testing.T) {
			block := parseNGDoc(t, "type: prd\n"+tc.ng)
			if block.NG == nil || block.NG.Scope != "a" {
				t.Fatalf("NG = %+v", block.NG)
			}
			if _, err := okf.RenderFrontmatter(block); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("render err = %v, want %q", err, tc.want)
			}
		})
	}
}

// An aliased `<<` key is a plain string to yaml.v3, so a walk that followed it as
// a merge would recurse where the decoder does not.
func TestParseFrontmatter_NGAliasedMergeKeyIsNotAMerge(t *testing.T) {
	block := parseNGDoc(t, "type: prd\nfoo: &m <<\nng: {<<: [&y {*m : *y}, {valid_from: 2027-01-01}]}\n")
	if block.NG.ValidFrom != "2027-01-01" {
		t.Errorf("ValidFrom = %q", block.NG.ValidFrom)
	}

	block = parseNGDoc(t, "type: prd\nfoo: &m <<\nng: {*m : {scope: b}, scope: a}\n")
	out, err := okf.RenderFrontmatter(block)
	if err != nil {
		t.Fatal(err)
	}
	if again, err := okf.ParseFrontmatter(out); err != nil || !reflect.DeepEqual(again.NG.Raw, block.NG.Raw) {
		t.Errorf("round trip: err=%v\n%s", err, out)
	}
}

func TestParseFrontmatter_NGWrongTypeNamesTheKey(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{"ng: text\n", "ng must be a mapping"},
		{"ng: [a]\n", "ng must be a mapping"},
		{"ng:\n  memory_type: 7\n", "ng.memory_type must be a string"},
		{"ng:\n  scope: [a]\n", "ng.scope must be a string"},
		{"ng:\n  classification: true\n", "ng.classification must be a string"},
		{"ng:\n  history_only: \"yes\"\n", "ng.history_only must be a boolean"},
		{"ng:\n  valid_from: 2027\n", "ng.valid_from must be a time string"},
		{"ng:\n  valid_to: {a: b}\n", "ng.valid_to must be a time string"},
		{"ng:\n  supersedes: entry-a\n", "ng.supersedes must be a list of strings"},
		{"ng:\n  supersedes: [entry-a, 4]\n", "ng.supersedes[1] must be a string"},
		{"ng:\n  capability: 1.5\n", "ng.capability must be a string"},
		{"ng:\n  lifecycle: [draft]\n", "ng.lifecycle must be a string"},
	} {
		_, err := okf.ParseFrontmatter("---\ntype: prd\n" + tc.body + "---\n")
		if err == nil || !strings.Contains(err.Error(), "frontmatter: "+tc.want) {
			t.Errorf("%q: err = %v, want it to contain %q", tc.body, err, tc.want)
		}
	}
}

func TestParseFrontmatter_NGToleratesUnknownAndNullKeys(t *testing.T) {
	block := parseNGDoc(t, "type: prd\nng:\n  future: {a: 1}\n  7: seven\n  scope: a/b\n  valid_to: null\n  lifecycle:\n")
	if block.NG == nil || block.NG.Scope != "a/b" {
		t.Fatalf("NG = %+v", block.NG)
	}
	if !block.NG.Authored("future") {
		t.Error("the unknown key was dropped")
	}
	if block.NG.Authored("valid_to") || block.NG.Authored("lifecycle") || block.NG.Authored("capability") {
		t.Error("a null or absent key counts as authored")
	}
}

func TestParseFrontmatter_NGKeepsAuthoredTimeText(t *testing.T) {
	for name, src := range map[string]string{
		"unquoted date":    "type: prd\nng:\n  valid_from: 2027-01-01\n",
		"alias":            "type: prd\nstart: &s 2027-01-01\nng:\n  valid_from: *s\n",
		"merged":           "type: prd\nbase: &b {valid_from: 2027-01-01}\nng:\n  <<: *b\n  scope: a\n",
		"whole block":      "type: prd\nbase: &b {valid_from: 2027-01-01}\nng: *b\n",
		"overridden merge": "type: prd\nbase: &b {valid_from: 2026-06-06}\nng:\n  <<: *b\n  valid_from: 2027-01-01\n",
		"first merge wins": "type: prd\na: &a {valid_from: 2027-01-01}\nb: &b {valid_from: 2026-06-06}\nng:\n  <<: [*a, *b]\n",
	} {
		t.Run(name, func(t *testing.T) {
			// yaml.v3 decodes the bare date to a time; formatting that would make
			// it look like an RFC 3339 value nobody wrote.
			if got := parseNGDoc(t, src).NG.ValidFrom; got != "2027-01-01" {
				t.Errorf("ValidFrom = %q, want the authored 2027-01-01", got)
			}
		})
	}
}

func TestStatusForLifecycle(t *testing.T) {
	want := map[string]string{
		"draft":       "draft",
		"current":     "stable",
		"superseded":  "deprecated",
		"invalidated": "deprecated",
		"archived":    "deprecated",
		"tombstoned":  "deprecated",
	}
	if len(okf.Lifecycles()) != len(want) {
		t.Errorf("Lifecycles() = %v, want the %d stored values", okf.Lifecycles(), len(want))
	}
	for lifecycle, status := range want {
		if got, ok := okf.StatusForLifecycle(lifecycle); !ok || got != status {
			t.Errorf("StatusForLifecycle(%q) = %q, %v, want %q", lifecycle, got, ok, status)
		}
	}
	for _, computed := range []string{"", "stale", "premise-suspect", "stable"} {
		if got, ok := okf.StatusForLifecycle(computed); ok {
			t.Errorf("StatusForLifecycle(%q) = %q, want not ok", computed, got)
		}
	}
}

func TestValidScope(t *testing.T) {
	for scope, want := range map[string]bool{
		"nightgauge": true, "nightgauge/knowledge/okf": true, "a/...": true, "a/.b": true,
		"": false, "/": false, "/a": false, "a/": false, "a//b": false,
		".": false, "a/./b": false, "a/..": false, "../a": false,
	} {
		if got := okf.ValidScope(scope); got != want {
			t.Errorf("ValidScope(%q) = %v, want %v", scope, got, want)
		}
	}
}

// ngScalars flattens the decoded `ng:` value of a file, reading every scalar as
// its source text so a rewritten time is a difference, in document order.
func ngScalars(t *testing.T, content string) []string {
	t.Helper()
	fm, _ := okf.SplitFrontmatter(content)
	var doc struct {
		NG yaml.Node `yaml:"ng"`
	}
	if err := yaml.Unmarshal([]byte(fm), &doc); err != nil {
		t.Fatalf("decode %q: %v", fm, err)
	}
	var out []string
	var walk func(prefix string, n *yaml.Node)
	walk = func(prefix string, n *yaml.Node) {
		for n.Kind == yaml.AliasNode {
			n = n.Alias
		}
		switch n.Kind {
		case yaml.MappingNode:
			for i := 0; i+1 < len(n.Content); i += 2 {
				key := n.Content[i].Value
				if key == "<<" {
					walk(prefix, n.Content[i+1])
					continue
				}
				walk(prefix+"."+key, n.Content[i+1])
			}
		case yaml.SequenceNode:
			for _, item := range n.Content {
				walk(prefix+"[]", item)
			}
		default:
			out = append(out, prefix+" = "+n.ShortTag()+" "+n.Value)
		}
	}
	walk("ng", &doc.NG)
	return out
}

// sameNG compares the contract's fields and the authored keys.
func sameNG(a, b okf.NGBlock) bool {
	return a.MemoryType == b.MemoryType && a.Scope == b.Scope && a.Classification == b.Classification &&
		a.HistoryOnly == b.HistoryOnly && a.ValidFrom == b.ValidFrom && a.ValidTo == b.ValidTo &&
		reflect.DeepEqual(a.Supersedes, b.Supersedes) && a.Capability == b.Capability &&
		a.Lifecycle == b.Lifecycle && reflect.DeepEqual(a.Raw, b.Raw)
}

func TestStamp_VerifiedKeepsTheNGBlock(t *testing.T) {
	for name, fm := range map[string]string{
		"every key": `type: decisions
status: stable
ng:
  # why this one is a decision
  memory_type: decision
  scope: nightgauge/knowledge
  classification: internal
  history_only: false
  valid_from: 2027-01-01
  valid_to: null
  supersedes: ["01", entry-b]
  capability: knowledge-base
  lifecycle: current
  future_key: {nested: [1, 2.50, 0x1F]}
  7: seven
`,
		"aliases into the rest of the block": `type: decisions
tags: &t [a, b]
base: &b {valid_from: 2027-01-01, scope: x/y}
ng:
  <<: *b
  supersedes: *t
  future: &f [1]
  again: *f
  lifecycle: current
`,
		"block is an alias": "type: decisions\nbase: &b {valid_from: 2027-01-01}\nng: *b\n",
		"empty block":       "type: decisions\nng: {}\n",
		"null block":        "type: decisions\nng: null\n",
	} {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "decisions.md")
			before := "---\n" + fm + "---\n\n# Decisions\n"
			if err := os.WriteFile(p, []byte(before), 0o644); err != nil {
				t.Fatal(err)
			}
			block, changed, err := okf.Stamp(p, okf.StampInput{VerifiedBy: "process:retro"})
			if err != nil || !changed || len(block.Verified) != 1 {
				t.Fatalf("stamp: changed=%v err=%v", changed, err)
			}
			after, err := os.ReadFile(p)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(after), "by: process:retro") {
				t.Fatalf("no verified event in:\n%s", after)
			}
			if got, want := ngScalars(t, string(after)), ngScalars(t, before); !reflect.DeepEqual(got, want) {
				t.Errorf("ng block changed:\n got %v\nwant %v\nfile:\n%s", got, want, after)
			}
			if _, ng, _ := strings.Cut(string(after), "\nng:"); strings.Contains(ng, "!!merge") || strings.ContainsAny(ng, "&*") {
				t.Errorf("the ng block still holds a merge tag, an anchor or an alias:\n%s", after)
			}
			if strings.Contains(fm, "# why") && !strings.Contains(string(after), "# why this one is a decision") {
				t.Errorf("the comment was lost:\n%s", after)
			}
			// The stamped file must still parse to the same values.
			if reparsed, err := okf.ParseFrontmatter(string(after)); err != nil {
				t.Errorf("reparse: %v\n%s", err, after)
			} else if got, want := reparsed.EffectiveNG(), block.EffectiveNG(); !sameNG(got, want) {
				t.Errorf("reparsed NG = %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestRenderFrontmatter_NGBlockBuiltInGo(t *testing.T) {
	built := okf.NGBlock{
		MemoryType: okf.MemoryTypeDecision, Scope: "a/b", Classification: okf.ClassificationPublic,
		HistoryOnly: true, ValidFrom: "2027-01-01T00:00:00Z", ValidTo: "2027-06-01T00:00:00Z",
		Supersedes: []string{"features/1-x/PRD.md"}, Capability: "cap", Lifecycle: okf.LifecycleCurrent,
	}
	out, err := okf.RenderFrontmatter(&okf.FrontmatterBlock{Type: "prd", NG: &built})
	if err != nil {
		t.Fatal(err)
	}
	block, err := okf.ParseFrontmatter(out)
	if err != nil {
		t.Fatalf("reparse: %v\n%s", err, out)
	}
	parsed := *block.NG
	parsed.Raw = nil // the parser fills it; a built block has none
	if !sameNG(parsed, built) {
		t.Errorf("NG = %+v\nwant %+v", parsed, built)
	}

	out, err = okf.RenderFrontmatter(&okf.FrontmatterBlock{Type: "prd", NG: &okf.NGBlock{MemoryType: okf.MemoryTypeEpisodic}})
	if want := "---\ntype: prd\nng:\n  memory_type: episodic\n---\n"; err != nil || out != want {
		t.Errorf("render = %q, %v, want unset fields left out: %q", out, err, want)
	}
}
