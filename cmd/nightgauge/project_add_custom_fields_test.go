package main

import (
	"bytes"
	"encoding/json"
	"fmt"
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
	forge := githubtest.New(t, map[int]githubtest.Issue{42: {Labels: labels}})
	return projectAddRun(t, customFieldsYAML, forge, append([]string{"42"}, args...)...)
}

// projectAddRun runs `project add <args>` against forge from a workspace
// whose config.yaml carries customFieldsYAML under project.custom_fields.
func projectAddRun(t *testing.T, customFieldsYAML string, forge *githubtest.Forge, args ...string) (string, string, *githubtest.Forge, error) {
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

	forge.ProjectFields = []githubtest.ProjectField{
		{ID: "PVTSSF_component", Name: "Component", Type: "single_select", Options: []string{"Frontend", "Backend"}},
		{ID: "PVTF_points", Name: "Points", Type: "number"},
	}
	stubFollowupClient(t, forge.Client(), nil)

	cmd := rootCmd()
	var stderr bytes.Buffer
	cmd.SetOut(&stderr)
	cmd.SetErr(&stderr)
	cmd.SetArgs(append([]string{"project", "add", "--repo", "acme/widgets", "--project", "7"}, args...))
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
		CustomFields []map[string]interface{} `json:"customFields"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json stdout: %v\n%s", err, stdout)
	}
	// Points has no label, so it is cleared after Component is set (#4079).
	if len(out.CustomFields) != 2 || out.CustomFields[0]["field"] != "Component" || out.CustomFields[0]["value"] != "Frontend" ||
		out.CustomFields[1]["field"] != "Points" || out.CustomFields[1]["cleared"] != true {
		t.Fatalf("customFields = %v, want [{Component Frontend} {Points cleared}]", out.CustomFields)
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

// componentWrites returns the single-select writes in order, as
// "<itemId>=<optionId>".
func componentWrites(forge *githubtest.Forge) []string {
	var out []string
	for i, m := range forge.Mutations() {
		if m != "updateProjectV2ItemFieldValue" {
			continue
		}
		input, _ := forge.MutationInputs()[i]["input"].(map[string]interface{})
		value, _ := input["value"].(map[string]interface{})
		if id, ok := value["singleSelectOptionId"].(string); ok {
			out = append(out, fmt.Sprint(input["itemId"])+"="+id)
		}
	}
	return out
}

type bulkJSON struct {
	Added, Failed int
	Items         []struct {
		IssueNumber  int                      `json:"issueNumber"`
		Result       string                   `json:"result"`
		CustomFields []map[string]interface{} `json:"customFields"`
		Error        string                   `json:"error"`
	} `json:"items"`
}

// TestProjectAddBulkSetsCustomFieldsPerIssue: --bulk applies each issue's
// mapping and --json reports it under items[].customFields (#4079).
func TestProjectAddBulkSetsCustomFieldsPerIssue(t *testing.T) {
	forge := githubtest.New(t, map[int]githubtest.Issue{
		1: {Labels: []string{"component:frontend"}},
		2: {Labels: []string{"component:backend"}},
	})
	stdout, stderr, _, err := projectAddRun(t, componentFieldYAML, forge, "--bulk", "--json")
	if err != nil {
		t.Fatalf("project add --bulk: %v\nstderr: %s", err, stderr)
	}
	if got, want := componentWrites(forge), []string{"PVTI_I_1=PVTSSF_component_Frontend", "PVTI_I_2=PVTSSF_component_Backend"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("writes = %q, want %q", got, want)
	}
	var out bulkJSON
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json stdout: %v\n%s", err, stdout)
	}
	if out.Added != 2 || len(out.Items) != 2 || len(out.Items[0].CustomFields) != 2 || len(out.Items[1].CustomFields) != 2 ||
		out.Items[0].CustomFields[0]["value"] != "Frontend" || out.Items[1].CustomFields[0]["value"] != "Backend" ||
		out.Items[0].CustomFields[1]["field"] != "Points" || out.Items[0].CustomFields[1]["cleared"] != true ||
		out.Items[1].CustomFields[1]["field"] != "Points" || out.Items[1].CustomFields[1]["cleared"] != true {
		t.Fatalf("bulk JSON = %+v", out)
	}
}

// TestProjectAddBulkFailedFieldFailsIssue: an unknown option fails that issue
// only, and the verb exits non-zero.
func TestProjectAddBulkFailedFieldFailsIssue(t *testing.T) {
	forge := githubtest.New(t, map[int]githubtest.Issue{
		1: {Labels: []string{"component:frontend"}},
		2: {Labels: []string{"component:infra"}},
	})
	stdout, _, _, err := projectAddRun(t, componentFieldYAML, forge, "--bulk", "--json")
	if err == nil || !strings.Contains(err.Error(), "1 issue(s) failed") {
		t.Fatalf("err = %v, want a one-failure error", err)
	}
	var out bulkJSON
	if jerr := json.Unmarshal([]byte(stdout), &out); jerr != nil {
		t.Fatalf("--json stdout: %v\n%s", jerr, stdout)
	}
	if out.Added != 1 || out.Failed != 1 || len(out.Items) != 2 || out.Items[0].Result != "added" ||
		out.Items[1].Result != "failed" || !strings.Contains(out.Items[1].Error, "infra") {
		t.Fatalf("bulk JSON = %+v", out)
	}
}

// TestProjectAddResyncsChangedLabel: re-running project add on an issue
// already on the board writes the value for its changed label (#4079).
func TestProjectAddResyncsChangedLabel(t *testing.T) {
	issues := map[int]githubtest.Issue{42: {Labels: []string{"component:frontend"}}}
	forge := githubtest.New(t, issues)
	if _, stderr, _, err := projectAddRun(t, componentFieldYAML, forge, "42"); err != nil {
		t.Fatalf("first add: %v\nstderr: %s", err, stderr)
	}
	issues[42] = githubtest.Issue{Labels: []string{"component:backend"}}
	if _, stderr, _, err := projectAddRun(t, componentFieldYAML, forge, "42"); err != nil {
		t.Fatalf("re-sync add: %v\nstderr: %s", err, stderr)
	}
	if got, want := componentWrites(forge), []string{"PVTI_I_42=PVTSSF_component_Frontend", "PVTI_I_42=PVTSSF_component_Backend"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("writes = %q, want %q", got, want)
	}
}

// TestProjectAddBulkTextOutput: without --json, bulk prints a field line per
// issue on stderr and a failed write exits non-zero.
func TestProjectAddBulkTextOutput(t *testing.T) {
	forge := githubtest.New(t, map[int]githubtest.Issue{
		1: {Labels: []string{"component:frontend"}},
		2: {Labels: []string{"component:infra"}},
	})
	_, stderr, _, err := projectAddRun(t, componentFieldYAML, forge, "--bulk")
	if err == nil || !strings.Contains(err.Error(), "1 issue(s) failed") {
		t.Fatalf("err = %v, want a one-failure error", err)
	}
	if !strings.Contains(stderr, "Set Component = Frontend on #1") || !strings.Contains(stderr, "Cleared Points on #1") {
		t.Fatalf("no set and clear lines for #1 on stderr: %q", stderr)
	}
}

// fieldClears returns the clear mutations in order, as "<itemId>/<fieldId>".
func fieldClears(forge *githubtest.Forge) []string {
	var out []string
	for i, m := range forge.Mutations() {
		if m != "clearProjectV2ItemFieldValue" {
			continue
		}
		input, _ := forge.MutationInputs()[i]["input"].(map[string]interface{})
		out = append(out, fmt.Sprint(input["itemId"])+"/"+fmt.Sprint(input["fieldId"]))
	}
	return out
}

// TestProjectAddResyncClearsRemovedLabelField: removing a mapped label and
// re-running project add clears the field, and --json reports it (#4079).
func TestProjectAddResyncClearsRemovedLabelField(t *testing.T) {
	issues := map[int]githubtest.Issue{42: {Labels: []string{"component:frontend", "points:3"}}}
	forge := githubtest.New(t, issues)
	if _, stderr, _, err := projectAddRun(t, componentFieldYAML, forge, "42"); err != nil {
		t.Fatalf("first add: %v\nstderr: %s", err, stderr)
	}
	if got := fieldClears(forge); len(got) != 0 {
		t.Fatalf("first add cleared %q, want nothing: both fields are labelled", got)
	}
	issues[42] = githubtest.Issue{Labels: []string{"points:3"}}
	stdout, stderr, _, err := projectAddRun(t, componentFieldYAML, forge, "42", "--json")
	if err != nil {
		t.Fatalf("re-sync add: %v\nstderr: %s", err, stderr)
	}
	if got, want := fieldClears(forge), []string{"PVTI_I_42/PVTSSF_component"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("clears = %q, want %q; mutations %q", got, want, forge.Mutations())
	}
	var out struct {
		CustomFields []map[string]interface{} `json:"customFields"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("--json stdout: %v\n%s", err, stdout)
	}
	if len(out.CustomFields) != 2 || out.CustomFields[0]["field"] != "Points" || out.CustomFields[0]["cleared"] != nil ||
		out.CustomFields[1]["field"] != "Component" || out.CustomFields[1]["cleared"] != true {
		t.Fatalf("customFields = %v, want Points set then Component cleared", out.CustomFields)
	}
}

// TestProjectAddClearsUnlabeledFieldAndPrintsIt: a first add with no mapped
// label clears every mapped field, which keeps re-sync stateless; text mode
// reports each clear on stderr.
func TestProjectAddClearsUnlabeledFieldAndPrintsIt(t *testing.T) {
	_, stderr, forge, err := projectAddCustomFieldsRun(t, componentFieldYAML, []string{"type:bug"})
	if err != nil {
		t.Fatalf("project add: %v\nstderr: %s", err, stderr)
	}
	if got, want := fieldClears(forge), []string{"PVTI_I_42/PVTSSF_component", "PVTI_I_42/PVTF_points"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("clears = %q, want %q", got, want)
	}
	if !strings.Contains(stderr, "Cleared Component on #42") || !strings.Contains(stderr, "Cleared Points on #42") {
		t.Fatalf("no clear lines on stderr: %q", stderr)
	}
}

// TestProjectAddUnusableNumberLabelWarnsWithoutClearing: a matching label
// whose value is not a number warns, and the field is neither set nor cleared.
func TestProjectAddUnusableNumberLabelWarnsWithoutClearing(t *testing.T) {
	_, stderr, forge, err := projectAddCustomFieldsRun(t, componentFieldYAML, []string{"component:frontend", "points:lots"})
	if err != nil {
		t.Fatalf("project add: %v\nstderr: %s", err, stderr)
	}
	if got := fieldClears(forge); len(got) != 0 {
		t.Fatalf("clears = %q, want none", got)
	}
	if !strings.Contains(stderr, "not a number") {
		t.Fatalf("no non-number warning: %q", stderr)
	}
}

// missingFieldYAML maps a Team field the fake board does not have, so its
// clear fails.
const missingFieldYAML = componentFieldYAML + `    - name: Team
      field_id: PVTF_team
      label_prefix: team
      type: text
`

// TestProjectAddFailedClearFails: a clear that fails exits non-zero in single
// mode and marks the issue failed in bulk --json (#4079).
func TestProjectAddFailedClearFails(t *testing.T) {
	_, stderr, _, err := projectAddCustomFieldsRun(t, missingFieldYAML, []string{"component:frontend", "points:1"})
	if err == nil || !strings.Contains(err.Error(), "clear custom field Team on #42") {
		t.Fatalf("err = %v, want a Team clear error\nstderr: %s", err, stderr)
	}

	forge := githubtest.New(t, map[int]githubtest.Issue{
		1: {Labels: []string{"component:frontend", "points:1", "team:core"}},
		2: {Labels: []string{"component:backend", "points:2"}},
	})
	// Team is missing from the board, so #1 fails setting it and #2 fails
	// clearing it.
	stdout, _, _, err := projectAddRun(t, missingFieldYAML, forge, "--bulk", "--json")
	if err == nil || !strings.Contains(err.Error(), "2 issue(s) failed") {
		t.Fatalf("err = %v, want a two-failure error", err)
	}
	var out bulkJSON
	if jerr := json.Unmarshal([]byte(stdout), &out); jerr != nil {
		t.Fatalf("--json stdout: %v\n%s", jerr, stdout)
	}
	if len(out.Items) != 2 || out.Items[0].Result != "failed" || out.Items[1].Result != "failed" ||
		!strings.Contains(out.Items[1].Error, "clear custom field Team on #2") {
		t.Fatalf("bulk JSON = %+v", out)
	}
}
