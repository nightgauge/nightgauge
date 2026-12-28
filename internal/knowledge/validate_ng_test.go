package knowledge_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/capabilities"
	"github.com/nightgauge/nightgauge/internal/knowledge"
)

const ngTestRegistry = `schema_version: 1
capabilities:
  - id: knowledge-base
    title: Knowledge base
    status: ga
    disposition: core
    surfaces: [cli]
    docs: [docs/KNOWLEDGE_BASE.md]
    owns: [internal/knowledge/**]
`

// conformance validates one entry whose frontmatter is `type: note` plus extra.
// registry is written as capabilities.yaml unless empty.
func conformance(t *testing.T, extra, registry string) *knowledge.ConformanceResult {
	t.Helper()
	workspace := t.TempDir()
	if registry != "" {
		if err := os.WriteFile(filepath.Join(workspace, capabilities.FileName), []byte(registry), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	root := filepath.Join(workspace, "kb")
	writeEntry(t, root, "architecture/a.md", "---\ntype: note\n"+extra+"---\n\n# A\n")
	res, err := knowledge.ValidateConformance(root, workspace)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range res.Violations {
		if v.Path != "architecture/a.md" {
			t.Errorf("path = %q", v.Path)
		}
		if v.Key != "" && !strings.HasPrefix(v.Detail, v.Key+" ") {
			t.Errorf("detail %q does not name the key %q", v.Detail, v.Key)
		}
		if strings.Contains(v.Detail, workspace) {
			t.Errorf("detail leaks the local path: %q", v.Detail)
		}
	}
	return res
}

func TestValidateConformance_NGViolations(t *testing.T) {
	type found struct{ reason, key string }
	for _, tc := range []struct {
		name, extra string
		want        []found
	}{
		{"valid block", "ng:\n  memory_type: episodic\n  scope: a/b\n  classification: public\n" +
			"  valid_from: 2027-01-01T00:00:00Z\n  valid_to: 2027-01-01T00:00:00Z\n  lifecycle: current\n", nil},
		{"empty and null", "ng:\n  scope: \"\"\n  capability: \"\"\n  valid_from: null\n  memory_type: null\n", nil},
		{"unknown key", "ng:\n  future: 1\n", nil},

		{"recorded, top level", "recorded_from: 2027-01-01T00:00:00Z\nrecorded_to: null\n",
			[]found{{"ng_recorded_time", "recorded_from"}, {"ng_recorded_time", "recorded_to"}}},
		{"recorded, in ng", "ng:\n  recorded_from: null\n  recorded_to: x\n",
			[]found{{"ng_recorded_time", "ng.recorded_from"}, {"ng_recorded_time", "ng.recorded_to"}}},

		{"memory_type", "ng: {memory_type: working}\n", []found{{"ng_unknown_value", "ng.memory_type"}}},
		{"memory_type empty", "ng: {memory_type: \"\"}\n", []found{{"ng_unknown_value", "ng.memory_type"}}},
		{"classification", "ng: {classification: secret}\n", []found{{"ng_unknown_value", "ng.classification"}}},
		{"lifecycle", "ng: {lifecycle: active}\n", []found{{"ng_unknown_value", "ng.lifecycle"}}},
		{"lifecycle stale", "ng: {lifecycle: stale}\n", []found{{"ng_unknown_value", "ng.lifecycle"}}},
		{"lifecycle premise-suspect", "ng: {lifecycle: premise-suspect}\n",
			[]found{{"ng_unknown_value", "ng.lifecycle"}}},

		{"scope", "ng: {scope: a/../b}\n", []found{{"ng_invalid_scope", "ng.scope"}}},

		{"valid_from unquoted date", "ng:\n  valid_from: 2027-01-01\n",
			[]found{{"ng_invalid_time", "ng.valid_from"}}},
		{"valid_to text", "ng: {valid_to: soon}\n", []found{{"ng_invalid_time", "ng.valid_to"}}},
		{"valid_to empty", "ng: {valid_to: \"\"}\n", []found{{"ng_invalid_time", "ng.valid_to"}}},
		{"one-digit hour", "ng: {valid_to: \"2027-01-01T1:00:00Z\"}\n",
			[]found{{"ng_invalid_time", "ng.valid_to"}}},
		{"comma fraction", "ng: {valid_to: \"2027-01-01T00:00:00,25Z\"}\n",
			[]found{{"ng_invalid_time", "ng.valid_to"}}},
		{"month out of range", "ng: {valid_from: \"2027-13-01T00:00:00Z\"}\n",
			[]found{{"ng_invalid_time", "ng.valid_from"}}},
		{"fraction", "ng: {valid_from: \"2027-01-01T00:00:00.25Z\"}\n", nil},
		{"inverted", "ng:\n  valid_from: 2027-01-02T00:00:00Z\n  valid_to: 2027-01-01T00:00:00Z\n",
			[]found{{"ng_inverted_validity", "ng.valid_to"}}},
		// Later on the clock face, earlier in time.
		{"inverted across offsets", "ng:\n  valid_from: 2027-01-01T00:00:00Z\n  valid_to: 2027-01-01T01:00:00+02:00\n",
			[]found{{"ng_inverted_validity", "ng.valid_to"}}},

		{"lifecycle against default status", "ng: {lifecycle: archived}\n",
			[]found{{"ng_lifecycle_status_mismatch", "ng.lifecycle"}}},
		{"lifecycle against status", "status: draft\nng: {lifecycle: current}\n",
			[]found{{"ng_lifecycle_status_mismatch", "ng.lifecycle"}}},
		{"lifecycle agrees", "status: deprecated\nng: {lifecycle: tombstoned}\n", nil},

		{"several", "ng: {memory_type: x, scope: /a}\n",
			[]found{{"ng_unknown_value", "ng.memory_type"}, {"ng_invalid_scope", "ng.scope"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := conformance(t, tc.extra, "")
			var got []found
			for _, v := range res.Violations {
				got = append(got, found{v.Reason, v.Key})
				if v.Repairable() {
					t.Errorf("%s is repairable; --fix would replace the entry's provenance", v.Reason)
				}
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("violations = %+v, want %+v", res.Violations, tc.want)
			}
			if res.Valid != (len(tc.want) == 0) {
				t.Errorf("valid = %v", res.Valid)
			}
			if !res.Valid && res.Message != "1 of 1 entry do not conform to the frontmatter contract" {
				t.Errorf("message = %q", res.Message)
			}
		})
	}
}

func TestValidateConformance_NGCapability(t *testing.T) {
	for _, tc := range []struct {
		name, id, registry string
		wantDetail         string // empty means conformant
	}{
		{"defined", "knowledge-base", ngTestRegistry, ""},
		{"undefined", "no-such-thing", ngTestRegistry, `"no-such-thing" is not defined in capabilities.yaml`},
		{"empty", `""`, ngTestRegistry, ""},
		{"no registry", "no-such-thing", "", ""},
		// An error here would be ignored by the pre-merge gate, so a registry
		// that does not load has to be a violation.
		{"broken registry", "knowledge-base", "schema_version: [\n", "cannot be checked: capabilities: parse capabilities.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := conformance(t, "ng: {capability: "+tc.id+"}\n", tc.registry)
			if tc.wantDetail == "" {
				if !res.Valid {
					t.Errorf("violations = %+v, want none", res.Violations)
				}
				return
			}
			if len(res.Violations) != 1 || res.Violations[0].Reason != knowledge.ReasonNGUnknownCapability ||
				res.Violations[0].Key != "ng.capability" || !strings.Contains(res.Violations[0].Detail, tc.wantDetail) {
				t.Errorf("violations = %+v, want one naming %q", res.Violations, tc.wantDetail)
			}
		})
	}

	t.Run("broken registry nobody names", func(t *testing.T) {
		if res := conformance(t, "ng: {scope: a}\n", "schema_version: [\n"); !res.Valid {
			t.Errorf("violations = %+v, want none", res.Violations)
		}
	})
}

// TestValidateConformance_WithoutNGIsUnchanged pins the whole result for entries
// that carry no `ng:` block, message included, to what the check returned before
// the block existed.
func TestValidateConformance_WithoutNGIsUnchanged(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, capabilities.FileName), []byte("broken: [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(workspace, "kb")
	writeEntry(t, root, "a/ok.md", "---\ntype: future-kind\nstatus: reviewed\ncapability: x\nlifecycle: stale\nscope: /\n---\n")
	writeEntry(t, root, "b/bare.md", "# Bare\n")
	writeEntry(t, root, "c/untyped.md", "---\ntags: [a]\n---\n")
	writeEntry(t, root, "d/open.md", "---\ntype: prd\n")
	writeEntry(t, root, "index.md", "# Index\n")

	res, err := knowledge.ValidateConformance(root, workspace)
	if err != nil {
		t.Fatal(err)
	}
	want := &knowledge.ConformanceResult{
		Root:         root,
		FilesChecked: 4,
		Skipped:      1,
		Violations: []knowledge.ConformanceViolation{
			{Path: "b/bare.md", Reason: "no_frontmatter"},
			{Path: "c/untyped.md", Reason: "missing_type"},
			{Path: "d/open.md", Reason: "unparseable_frontmatter", Detail: "frontmatter: missing closing '---' sentinel"},
		},
		Message: "3 of 4 entries do not carry a parseable frontmatter block with a type",
	}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v\nwant %+v", res, want)
	}
}

func TestValidateConformanceForIssue_ChecksCapabilityAgainstItsWorkspace(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, capabilities.FileName), []byte(ngTestRegistry), 0o644); err != nil {
		t.Fatal(err)
	}
	writeEntry(t, workspace, ".nightgauge/knowledge/features/7-x/PRD.md",
		"---\ntype: prd\nng: {capability: gone}\n---\n")
	res, err := knowledge.ValidateConformanceForIssue(workspace, 7)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Violations) != 1 || res.Violations[0].Reason != knowledge.ReasonNGUnknownCapability {
		t.Errorf("violations = %+v", res.Violations)
	}
}

func TestValidateConformance_NGAcceptsEveryListedValue(t *testing.T) {
	for key, values := range map[string][]string{
		"memory_type":    {"semantic", "episodic", "procedural", "decision"},
		"classification": {"public", "internal", "confidential", "restricted"},
	} {
		for _, v := range values {
			if res := conformance(t, "ng: {"+key+": "+v+"}\n", ""); !res.Valid {
				t.Errorf("%s %s: %+v", key, v, res.Violations)
			}
		}
	}
	for lifecycle, status := range map[string]string{
		"draft": "draft", "current": "stable", "superseded": "deprecated",
		"invalidated": "deprecated", "archived": "deprecated", "tombstoned": "deprecated",
	} {
		if res := conformance(t, "status: "+status+"\nng: {lifecycle: "+lifecycle+"}\n", ""); !res.Valid {
			t.Errorf("lifecycle %s: %+v", lifecycle, res.Violations)
		}
	}
}

// The walk visits `a/` before `a-/`, but `a-/e.md` sorts first, so the sort has
// real work to do and an unstable one would shuffle an entry's own violations.
func TestValidateConformance_NGOrderWithinAnEntryIsStable(t *testing.T) {
	root := t.TempDir()
	keys := []string{"memory_type", "classification", "lifecycle", "scope", "valid_from"}
	var want []string
	for _, letter := range strings.Split("abcdefghij", "") {
		for _, dir := range []string{letter + "-", letter} {
			writeEntry(t, root, dir+"/e.md",
				"---\ntype: note\nng: {memory_type: x, classification: x, lifecycle: x, scope: /, valid_from: x}\n---\n")
			for _, key := range keys {
				want = append(want, dir+"/e.md ng."+key)
			}
		}
	}
	res, err := knowledge.ValidateConformance(root, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range res.Violations {
		got = append(got, v.Path+" "+v.Key)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("order = %v", got)
	}
	if !strings.HasPrefix(res.Message, "20 of 20 entries ") {
		t.Errorf("message = %q, want entries counted rather than violations", res.Message)
	}
}

func TestValidateConformance_UntypedEntryAlsoReportsItsNGViolations(t *testing.T) {
	root := t.TempDir()
	writeEntry(t, root, "a.md", "---\nng: {lifecycle: stale}\n---\n")
	writeEntry(t, root, "b.md", "# Bare\n")
	res, err := knowledge.ValidateConformance(root, "")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, v := range res.Violations {
		got = append(got, v.Path+" "+v.Reason)
	}
	want := []string{"a.md missing_type", "a.md ng_unknown_value", "b.md no_frontmatter"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("violations = %v, want %v", got, want)
	}
	if res.Message != "2 of 2 entries do not conform to the frontmatter contract" {
		t.Errorf("message = %q", res.Message)
	}
}
