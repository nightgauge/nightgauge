package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/github/githubtest"
)

// projectAddCustomFieldsRun runs `project add` from a workspace whose
// config.yaml carries customFieldsYAML under project.custom_fields, against a
// fake forge holding #42 with labels and a board with a Component field.
func projectAddCustomFieldsRun(t *testing.T, customFieldsYAML string, labels []string, args ...string) (string, string, *githubtest.Forge, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	work := t.TempDir()
	if err := os.MkdirAll(filepath.Join(work, ".nightgauge"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "owner: acme\nrepo: widgets\nproject:\n  number: 7\n  custom_fields:\n" + customFieldsYAML
	if err := os.WriteFile(filepath.Join(work, ".nightgauge", "config.yaml"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	forge := githubtest.New(t, map[int]githubtest.Issue{42: {Labels: labels}})
	forge.ProjectFields = []githubtest.ProjectField{
		{ID: "PVTSSF_component", Name: "Component", Type: "single_select", Options: []string{"Frontend", "Backend"}},
		{ID: "PVTF_points", Name: "Points", Type: "number"},
	}
	stubFollowupClient(t, forge.Client(), nil)

	cmd := rootCmd()
	var stderr bytes.Buffer
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"project", "add", "42", "--repo", "acme/widgets", "--project", "7"}, args...))
	var runErr error
	stdout := captureStdout(t, func() { runErr = cmd.Execute() })
	return stdout, stderr.String(), forge, runErr
}

const componentFieldYAML = `    - name: Component
      field_id: PVTSSF_component
      label_prefix: component
      type: single_select
      mappings:
        frontend: Frontend
        backend: Backend
    - name: Points
      field_id: PVTF_points
      label_prefix: points
      type: number
`

// TestProjectAddSetsCustomFieldFromLabel: a component:frontend label sets the
// Component field to its mapped option, Frontend (#3965).
func TestProjectAddSetsCustomFieldFromLabel(t *testing.T) {
	stdout, stderr, forge, err := projectAddCustomFieldsRun(t, componentFieldYAML,
		[]string{"type:feature", "component:frontend"}, "--json")
	if err != nil {
		t.Fatalf("project add: %v\nstderr: %s", err, stderr)
	}
	var setOptions []string
	for i, m := range forge.Mutations() {
		if m != "updateProjectV2ItemFieldValue" {
			continue
		}
		input, _ := forge.MutationInputs()[i]["input"].(map[string]interface{})
		value, _ := input["value"].(map[string]interface{})
		setOptions = append(setOptions, input["fieldId"].(string)+"="+value["singleSelectOptionId"].(string))
	}
	if want := []string{"PVTSSF_component=PVTSSF_component_Frontend"}; strings.Join(setOptions, "|") != strings.Join(want, "|") {
		t.Fatalf("field writes = %q, want %q; mutations %q", setOptions, want, forge.Mutations())
	}
	var out struct {
		CustomFields []map[string]string `json:"customFields"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json stdout: %v\n%s", err, stdout)
	}
	if len(out.CustomFields) != 1 || out.CustomFields[0]["field"] != "Component" || out.CustomFields[0]["value"] != "Frontend" {
		t.Fatalf("customFields = %v, want [{Component Frontend}]", out.CustomFields)
	}
}

// TestProjectAddWithoutMatchingLabelSetsNoCustomField: no matching label, no
// field write.
func TestProjectAddWithoutMatchingLabelSetsNoCustomField(t *testing.T) {
	_, stderr, forge, err := projectAddCustomFieldsRun(t, componentFieldYAML, []string{"type:bug"})
	if err != nil {
		t.Fatalf("project add: %v\nstderr: %s", err, stderr)
	}
	for _, m := range forge.Mutations() {
		if m == "updateProjectV2ItemFieldValue" {
			t.Fatalf("a field was written with no matching label: %q", forge.Mutations())
		}
	}
}

// TestProjectAddUnknownOptionFails: a label whose value is not an option of
// the board field fails the verb, as a failed --status write does.
func TestProjectAddUnknownOptionFails(t *testing.T) {
	_, stderr, _, err := projectAddCustomFieldsRun(t, componentFieldYAML, []string{"component:infra"})
	if err == nil || !strings.Contains(err.Error(), "Component") || !strings.Contains(err.Error(), "infra") {
		t.Fatalf("err = %v, want a Component/infra field error\nstderr: %s", err, stderr)
	}
}

// TestProjectAddRejectsBadCustomFieldsBeforeNetwork: a duplicate prefix is a
// config error reported before any API call.
func TestProjectAddRejectsBadCustomFieldsBeforeNetwork(t *testing.T) {
	dup := componentFieldYAML + `    - name: Area
      field_id: PVTF_area
      label_prefix: Component
      type: text
`
	_, _, forge, err := projectAddCustomFieldsRun(t, dup, []string{"component:frontend"})
	if err == nil || !strings.Contains(err.Error(), "already mapped") {
		t.Fatalf("err = %v, want a duplicate label_prefix error", err)
	}
	if got := forge.Requests(); got != 0 {
		t.Fatalf("%d request(s) before the config error; mutations %q", got, forge.Mutations())
	}
}

// TestProjectAddSetsNumberFieldAndNamesFailedLabel: a points:3 label writes
// the number 3. With several labels on one field the byte-order first wins
// with a warning, and a value that is not a board option fails the verb
// naming the label and the issue.
func TestProjectAddSetsNumberFieldAndNamesFailedLabel(t *testing.T) {
	_, stderr, forge, err := projectAddCustomFieldsRun(t, componentFieldYAML,
		[]string{"points:3"})
	if err != nil {
		t.Fatalf("project add: %v\nstderr: %s", err, stderr)
	}
	var numbers []float64
	for i, m := range forge.Mutations() {
		if m != "updateProjectV2ItemFieldValue" {
			continue
		}
		input, _ := forge.MutationInputs()[i]["input"].(map[string]interface{})
		value, _ := input["value"].(map[string]interface{})
		if n, ok := value["number"].(float64); ok && input["fieldId"] == "PVTF_points" {
			numbers = append(numbers, n)
		}
	}
	if len(numbers) != 1 || numbers[0] != 3 {
		t.Fatalf("Points writes = %v, want [3]; mutations %q", numbers, forge.Mutations())
	}
	if !strings.Contains(stderr, "Set Points = 3 on #42") {
		t.Fatalf("no human-mode field line on stderr: %q", stderr)
	}

	_, stderr, _, err = projectAddCustomFieldsRun(t, componentFieldYAML,
		[]string{"component:frontend", "Component:infra"})
	if err == nil || !strings.Contains(err.Error(), `from label "Component:infra" on #42`) {
		t.Fatalf("err = %v, want the byte-order first label's write to fail naming label and issue", err)
	}
	if !strings.Contains(stderr, `using "Component:infra"`) {
		t.Fatalf("no multiple-match warning: %q", stderr)
	}
}
