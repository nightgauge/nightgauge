package github

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// projectItemsClient serves an issue whose projectItems nodes are nodes.
// issueFields is the JSON of the other issue fields the query selects, each with
// a trailing comma: the decoder rejects a field that was not selected. It fails
// the test when the query does not select isArchived, because a stub returns the
// field either way.
func projectItemsClient(t *testing.T, issueFields string, nodes ...string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "isArchived") {
			t.Errorf("query does not select isArchived: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"data":{"repository":{"issue":{%s"projectItems":{"nodes":[%s]}}}}}`, issueFields, strings.Join(nodes, ","))
	}))
	t.Cleanup(srv.Close)
	return NewClientWithURL("test-token", srv.URL)
}

// placementItemJSON is one projectItems node with a Status and a Priority.
func placementItemJSON(project int, archived bool, status, priority string) string {
	value := func(field, name string) string {
		return fmt.Sprintf(`{"__typename":"ProjectV2ItemFieldSingleSelectValue","name":%q,"field":{"name":%q}}`, name, field)
	}
	return fmt.Sprintf(`{"isArchived":%t,"project":{"number":%d},"fieldValues":{"nodes":[%s,%s]}}`,
		archived, project, value("Status", status), value("Priority", priority))
}

// An archived item is not board membership, and its field values are never
// reported (#4532).
func TestIssueBoardPlacement_ArchivedItems(t *testing.T) {
	archived := placementItemJSON(3, true, "Done", "P0")
	active := placementItemJSON(3, false, "Ready", "P2")
	issueFields := `"author":{"login":"octocat"},"labels":{"nodes":[{"name":"type:bug"}]},`
	onBoard := BoardPlacement{OnBoard: true, Status: "Ready", Priority: "P2"}
	for _, tc := range []struct {
		name  string
		nodes []string
		want  BoardPlacement
	}{
		{"archived only", []string{archived}, BoardPlacement{Archived: true}},
		{"archived then active", []string{archived, active}, onBoard},
		{"active then archived", []string{active, archived}, onBoard},
		{"archived on another project", []string{placementItemJSON(9, true, "Done", "P0")}, BoardPlacement{}},
		{"no item", nil, BoardPlacement{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := IssueBoardPlacement(context.Background(), projectItemsClient(t, issueFields, tc.nodes...), "acme", "app", 7, 3)
			if err != nil {
				t.Fatal(err)
			}
			// The issue's own labels and author are read whatever its items are.
			tc.want.Author, tc.want.Labels = "octocat", []string{"type:bug"}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("placement = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// A project whose only item for the issue is archived is omitted; one that also
// has an active item is kept (#4532).
func TestProjectNumbersForIssue_ArchivedItems(t *testing.T) {
	client := projectItemsClient(t, "",
		`{"id":"PVTI_1","isArchived":true,"project":{"number":9}}`,
		`{"id":"PVTI_2","isArchived":true,"project":{"number":5}}`,
		`{"id":"PVTI_3","isArchived":false,"project":{"number":5}}`,
		`{"id":"PVTI_4","isArchived":false,"project":{"number":3}}`)
	got, err := ProjectNumbersForIssue(context.Background(), client, "acme", "app", 7)
	if err != nil {
		t.Fatal(err)
	}
	if fmt.Sprint(got) != "[3 5]" {
		t.Errorf("projects = %v, want [3 5]", got)
	}
}
