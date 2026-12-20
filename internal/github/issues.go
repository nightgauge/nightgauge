package github

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/nightgauge/nightgauge/internal/trust"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/forge"
	"github.com/nightgauge/nightgauge/pkg/types"
	"github.com/shurcooL/graphql"
)

// Pipeline label constants used by autonomous scheduling and refinement commands.
const (
	// LabelRefined marks issues that have been refined by the AI agent.
	LabelRefined = "pipeline:refined"
	// LabelAutoProcess marks issues for automatic processing by the autonomous scheduler.
	LabelAutoProcess = "auto-process"
	// LabelEpic identifies epic issues that group related sub-issues.
	LabelEpic = "type:epic"
)

// UnrefinedIssue is a lightweight issue result for list-unrefined output.
type UnrefinedIssue struct {
	Number      int      `json:"number"`
	Title       string   `json:"title"`
	Labels      []string `json:"labels"`
	CreatedAt   string   `json:"created_at"`
	AuthorLogin string   `json:"author_login"`
}

// dependabotLabels is the set of labels applied by Dependabot to its issues and PRs.
var dependabotLabels = map[string]bool{
	"dependencies":   true,
	"security":       true,
	"go":             true,
	"javascript":     true,
	"python":         true,
	"rust":           true,
	"java":           true,
	"ruby":           true,
	"php":            true,
	"dotnet":         true,
	"docker":         true,
	"github-actions": true,
	"npm":            true,
}

// IsDependabotIssue reports whether an issue is a Dependabot dependency update.
// Detection is label-based: presence of any known Dependabot label qualifies the issue.
func IsDependabotIssue(labels []string) bool {
	for _, l := range labels {
		if dependabotLabels[l] {
			return true
		}
	}
	return false
}

// IsSpikeIssue reports whether an issue is a research/investigation spike.
// Detection is label-based: presence of `type:spike` qualifies the issue.
func IsSpikeIssue(labels []string) bool {
	for _, l := range labels {
		if l == "type:spike" {
			return true
		}
	}
	return false
}

// DetectDependabotType classifies a Dependabot issue as "security" or "dependency".
// Returns an empty string when the issue is not a Dependabot issue.
func DetectDependabotType(labels []string) string {
	if !IsDependabotIssue(labels) {
		return ""
	}
	for _, l := range labels {
		if l == "security" {
			return "security"
		}
	}
	return "dependency"
}

// IssueService provides issue CRUD and sub-issue operations.
type IssueService struct {
	client *Client
	// repoLabelsCache caches repo label name→nodeID maps per "owner/repo" key.
	// Labels rarely change within a session, so caching avoids a redundant API
	// call on every SyncStatusLabel / MarkRefined invocation.
	repoLabelsCache map[string]map[string]string
}

// NewIssueService creates an issue service.
func NewIssueService(client *Client) *IssueService {
	return &IssueService{
		client:          client,
		repoLabelsCache: make(map[string]map[string]string),
	}
}

// IssueRelations names the relationship connections of an issue that a read
// returns: one issue (GetIssueWithRelations) or every issue on a board
// (BoardService.ListItemsWithRelations, ListOpenItemsWithRelations). Each
// named connection is read to its end, and one that cannot be is
// forge.ErrConnectionTruncated. A connection that is not named is returned empty
// and none of its later pages is read, so a long list the caller would
// discard can neither cost it requests nor fail it.
type IssueRelations uint8

const (
	// RelationSubIssues is the issue's subIssues connection.
	RelationSubIssues IssueRelations = 1 << iota
	// RelationBlockedBy is the issue's blockedBy connection.
	RelationBlockedBy
	// RelationBlocking is the issue's blocking connection.
	RelationBlocking
)

const (
	// NoRelations reads an issue's own fields and none of its relationships.
	NoRelations IssueRelations = 0
	// AllRelations reads every relationship connection, as GetIssue does.
	AllRelations = RelationSubIssues | RelationBlockedBy | RelationBlocking
)

// relationPages returns the pages of the connections r names and nil for the
// others: watchIssueRelations leaves a nil page alone, and a reader returns
// only the lists it was given a page for.
func relationPages[S subIssueNodeType](r IssueRelations, subIssues *relationPage[S], blockedBy, blocking *blockingPage) (*relationPage[S], *blockingPage, *blockingPage) {
	if r&RelationSubIssues == 0 {
		subIssues = nil
	}
	if r&RelationBlockedBy == 0 {
		blockedBy = nil
	}
	if r&RelationBlocking == 0 {
		blocking = nil
	}
	return subIssues, blockedBy, blocking
}

// GetIssue fetches a single issue with its sub-issues and blocking
// relationships, each read to its end, and fails when any one of them cannot
// be. It is the read for callers that return the whole issue, such as
// `issue view`, `forge issue view` and the IPC issue.view method; a caller
// that uses only some of the lists, or none, reads through
// GetIssueWithRelations so a list it would discard cannot fail it.
func (s *IssueService) GetIssue(ctx context.Context, owner, repo string, number int) (*types.Issue, error) {
	return s.GetIssueWithRelations(ctx, owner, repo, number, AllRelations)
}

// GetIssueState reads one issue's state with a single REST call
// (GET /repos/{owner}/{repo}/issues/{number}) and returns it normalised to
// "OPEN" or "CLOSED", the GraphQL spelling every other caller compares
// against. The orchestrator calls it at each stage boundary (#3151), so it
// stays on the REST quota and reads no relationship lists. A non-2xx status,
// an undecodable body or a state that is neither open nor closed is an error,
// never a guessed state.
func (s *IssueService) GetIssueState(ctx context.Context, owner, repo string, number int) (string, error) {
	if owner == "" || repo == "" || number <= 0 {
		return "", fmt.Errorf("get issue state: owner, repo and a positive number are required")
	}
	path := fmt.Sprintf("/repos/%s/%s/issues/%d", url.PathEscape(owner), url.PathEscape(repo), number)
	body, status, err := s.client.restDoStatus(ctx, http.MethodGet, path, nil)
	if err != nil {
		return "", fmt.Errorf("get issue state for %s/%s#%d: %w", owner, repo, number, err)
	}
	if status < 200 || status >= 300 {
		return "", fmt.Errorf("get issue state for %s/%s#%d: %w", owner, repo, number, restStatusErr(status, body))
	}
	var resp struct {
		State string `json:"state"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return "", fmt.Errorf("get issue state for %s/%s#%d: decode: %w", owner, repo, number, err)
	}
	switch strings.ToLower(resp.State) {
	case "open":
		return "OPEN", nil
	case "closed":
		return "CLOSED", nil
	}
	return "", fmt.Errorf("get issue state for %s/%s#%d: unexpected state %q", owner, repo, number, resp.State)
}

// NewIssueStateLookupForRoot builds an issue-state lookup for the repository
// whose origin is repoRoot's `origin` remote, mirroring
// NewMergedPRLookupForRoot. It returns nil, the closed door, when there is no
// client or the origin is not a GitHub remote.
func NewIssueStateLookupForRoot(ctx context.Context, clientFn func() (*Client, error), repoRoot string) func(issue int) (string, error) {
	if clientFn == nil || repoRoot == "" {
		return nil
	}
	owner, repo, ok := originSlug(repoRoot)
	if !ok {
		return nil
	}
	client, err := clientFn()
	if err != nil || client == nil {
		return nil
	}
	svc := NewIssueService(client)
	return func(issue int) (string, error) {
		return svc.GetIssueState(ctx, owner, repo, issue)
	}
}

// GetIssueWithRelations is GetIssue for a caller that uses only some of an
// issue's relationships. Only the connections in rels are read to their end
// and returned. SubIssues, BlockedBy and Blocking are empty for the others,
// never a first page passed off as the whole list. IsEpic reports whether the
// issue has sub-issues whatever rels holds, because the first page, which
// every read selects, is enough to tell.
func (s *IssueService) GetIssueWithRelations(ctx context.Context, owner, repo string, number int, rels IssueRelations) (*types.Issue, error) {
	graphQLNumber, err := checkedGraphQLInt("issue number", number)
	if err != nil {
		return nil, err
	}
	var q issueQuery
	vars := map[string]interface{}{
		"owner":  graphql.String(owner),
		"name":   graphql.String(repo),
		"number": graphQLNumber,
	}

	if err := s.client.query(ctx, &q, vars); err != nil {
		return nil, fmt.Errorf("fetch issue #%d: %w", number, err)
	}
	qi := &q.Repository.Issue
	// A 200 can still carry a null or partial issue. GitHub requires every
	// issue to have a title, so an empty one (or a missing id, or another
	// issue's number) means the response is incomplete, not that the issue
	// is untitled. Returned as a zero-valued struct, it became a branch named
	// `fix/1911-` during a quota exhaustion (#1915).
	if nodeIDString(qi.ID) == "" || int(qi.Number) != number || string(qi.Title) == "" {
		return nil, fmt.Errorf("fetch issue #%d: incomplete response from GitHub "+
			"(id %q, number %d, title %q); refusing to use a partial issue",
			number, nodeIDString(qi.ID), int(qi.Number), string(qi.Title))
	}
	subIssues, blockedBy, blocking := relationPages(rels, &qi.SubIssues, &qi.BlockedBy, &qi.Blocking)
	label := fmt.Sprintf("%s/%s#%d", owner, repo, number)
	if err := s.client.completeIssueRelations(ctx, nodeIDString(qi.ID), label, subIssues, blockedBy, blocking); err != nil {
		return nil, fmt.Errorf("fetch issue #%d: %w", number, err)
	}

	issue := &types.Issue{
		NodeID:      fmt.Sprintf("%v", q.Repository.Issue.ID),
		Number:      int(q.Repository.Issue.Number),
		Title:       string(q.Repository.Issue.Title),
		Body:        string(q.Repository.Issue.Body),
		State:       string(q.Repository.Issue.State),
		StateReason: string(q.Repository.Issue.StateReason),
		Repo:        owner + "/" + repo,
		URL:         string(q.Repository.Issue.URL),
	}

	if parentNumber := int(q.Repository.Issue.Parent.Number); parentNumber != 0 {
		issue.ParentIssueID = fmt.Sprintf("%v", q.Repository.Issue.Parent.ID)
		issue.ParentIssueNumber = parentNumber
		// The parent's own repository, not this issue's (#1181).
		issue.ParentIssueRepo = string(q.Repository.Issue.Parent.Repository.NameWithOwner)
	}

	for _, l := range q.Repository.Issue.Labels.Nodes {
		issue.Labels = append(issue.Labels, string(l.Name))
	}
	for _, a := range q.Repository.Issue.Assignees.Nodes {
		issue.Assignees = append(issue.Assignees, string(a.Login))
	}

	issue.IsEpic = len(qi.SubIssues.Nodes) > 0

	// Relationships, only those read whole.
	if subIssues != nil {
		for _, si := range subIssues.Nodes {
			siRef := subIssueRef(si.boardSubIssueNode)
			for _, l := range si.Labels.Nodes {
				siRef.Labels = append(siRef.Labels, string(l.Name))
			}
			issue.SubIssues = append(issue.SubIssues, siRef)
		}
	}
	if blockedBy != nil {
		for _, b := range blockedBy.Nodes {
			issue.BlockedBy = append(issue.BlockedBy, blockingRef(b))
		}
	}
	if blocking != nil {
		for _, b := range blocking.Nodes {
			issue.Blocking = append(issue.Blocking, blockingRef(b))
		}
	}

	return issue, nil
}

// GetIssuesByNumbers fetches multiple issues from a single repository in one
// GraphQL request using query aliases. Returns a map of issue number →
// *types.Issue. Issues that GitHub reports as null (deleted, inaccessible) are
// silently omitted from the result.
//
// This avoids the per-issue round-trip pattern (N GetIssue calls). It is the
// batch read for callers that return whole issues; a caller that needs only
// bodies, states, titles or labels uses GetIssuesByNumbersWithoutRelations.
//
// The returned issues populate the same fields as GetIssue: Labels, Assignees,
// SubIssues, BlockedBy, Blocking, Parent. Numbers are deduplicated. Every
// relationship connection larger than the fragment's first page is read to
// its end by follow-up queries shared across the batch; one that cannot be is
// a forge.ErrConnectionTruncated error for the whole call, never a short list.
func (s *IssueService) GetIssuesByNumbers(ctx context.Context, owner, repo string, numbers []int) (map[int]*types.Issue, error) {
	return s.getIssuesByNumbers(ctx, owner, repo, numbers, AllRelations)
}

// GetIssuesByNumbersWithoutRelations is GetIssuesByNumbers for callers that
// read an issue's body, state, labels, assignees or parent and never its
// relationships, such as the scheduler's blocker-state refresh, the
// dependency graph's body fetch and the IPC issue.viewMany method. It does
// not select the subIssues, blockedBy or blocking connections, so SubIssues,
// BlockedBy and Blocking are empty and IsEpic is false. Selecting none, it
// reads no follow-up pages: it neither spends requests on relationships it
// would discard nor fails because one of them could not be read.
func (s *IssueService) GetIssuesByNumbersWithoutRelations(ctx context.Context, owner, repo string, numbers []int) (map[int]*types.Issue, error) {
	return s.getIssuesByNumbers(ctx, owner, repo, numbers, NoRelations)
}

// getIssuesByNumbers is the aliased batch read behind GetIssuesByNumbers and
// GetIssuesByNumbersWithoutRelations. It selects only the connections in rels,
// reads each of those to its end, and leaves the others empty. IsEpic is set
// only when rels names the sub-issue list.
func (s *IssueService) getIssuesByNumbers(ctx context.Context, owner, repo string, numbers []int, rels IssueRelations) (map[int]*types.Issue, error) {
	if len(numbers) == 0 {
		return map[int]*types.Issue{}, nil
	}

	// Deduplicate while preserving determinism for tests.
	seen := make(map[int]struct{}, len(numbers))
	ordered := make([]int, 0, len(numbers))
	for _, n := range numbers {
		if n <= 0 {
			continue
		}
		if _, ok := seen[n]; ok {
			continue
		}
		seen[n] = struct{}{}
		ordered = append(ordered, n)
	}
	if len(ordered) == 0 {
		return map[int]*types.Issue{}, nil
	}
	sort.Ints(ordered)

	// Build aliased GraphQL: i100: issue(number: 100) { ...IssueFields }
	var sb strings.Builder
	sb.WriteString("query($owner: String!, $name: String!) {\n")
	sb.WriteString("  repository(owner: $owner, name: $name) {\n")
	for _, n := range ordered {
		fmt.Fprintf(&sb, "    i%d: issue(number: %d) { ...IssueFields }\n", n, n)
	}
	sb.WriteString("  }\n}\n")
	// nested-first values mirror issueQuery in types.go — kept in sync because
	// this batched aliased query is invoked once per repo from depgraph body
	// fetching and aliases multiply per-issue cost by N. See #3587 for the
	// cost-reduction rationale. The relationship sizes are first pages; the
	// pageInfo on each is what tells completeRelations to read on.
	sb.WriteString(`fragment IssueFields on Issue {
  id
  number
  title
  body
  state
  url
  parent { id number title repository { nameWithOwner } }
  labels(first: 10) { nodes { name } }
  assignees(first: 5) { nodes { login } }
`)
	if rels&RelationSubIssues != 0 {
		sb.WriteString(`  subIssues(first: 25) { pageInfo { hasNextPage endCursor } nodes { id number title state repository { nameWithOwner } } }
`)
	}
	if rels&RelationBlockedBy != 0 {
		sb.WriteString(`  blockedBy(first: 5) { pageInfo { hasNextPage endCursor } nodes { id number title state repository { nameWithOwner } } }
`)
	}
	if rels&RelationBlocking != 0 {
		sb.WriteString(`  blocking(first: 5) { pageInfo { hasNextPage endCursor } nodes { id number title state repository { nameWithOwner } } }
`)
	}
	sb.WriteString("}\n")

	vars := map[string]interface{}{
		"owner": owner,
		"name":  repo,
	}

	raw, err := s.client.queryRaw(ctx, sb.String(), vars)
	if err != nil {
		return nil, fmt.Errorf("batch fetch issues: %w", err)
	}

	// Decode the aliased response. Each alias becomes a key like "i100".
	type rawNode struct {
		ID     string `json:"id"`
		Number int    `json:"number"`
		Title  string `json:"title"`
		Body   string `json:"body"`
		State  string `json:"state"`
		URL    string `json:"url"`
		Parent *struct {
			ID         string `json:"id"`
			Number     int    `json:"number"`
			Title      string `json:"title"`
			Repository struct {
				NameWithOwner string `json:"nameWithOwner"`
			} `json:"repository"`
		} `json:"parent"`
		Labels struct {
			Nodes []struct {
				Name string `json:"name"`
			} `json:"nodes"`
		} `json:"labels"`
		Assignees struct {
			Nodes []struct {
				Login string `json:"login"`
			} `json:"nodes"`
		} `json:"assignees"`
		// The relationship pages decode into the same types the struct
		// queries use, so completeRelations can read on from them.
		SubIssues subIssuePage `json:"subIssues"`
		BlockedBy blockingPage `json:"blockedBy"`
		Blocking  blockingPage `json:"blocking"`
	}

	type envelope struct {
		Data struct {
			Repository map[string]*rawNode `json:"repository"`
		} `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}

	var env envelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, fmt.Errorf("decode batch response: %w", err)
	}
	// GraphQL may return partial data alongside errors (e.g., one alias 404s
	// while others succeed). Surface as a non-fatal warning by logging only
	// when there is no data at all.
	if len(env.Data.Repository) == 0 && len(env.Errors) > 0 {
		return nil, fmt.Errorf("batch fetch issues: %s", env.Errors[0].Message)
	}

	// Read every oversized connection in the batch to its end before any
	// issue is built, sharing follow-up requests across the batch. A
	// connection the fragment did not select decodes as an empty, final page,
	// so it is never read on.
	var walk relationWalk
	for _, node := range env.Data.Repository {
		if node == nil || node.Number == 0 {
			continue
		}
		watchIssueRelations(&walk, node.ID, fmt.Sprintf("%s/%s#%d", owner, repo, node.Number), &node.SubIssues, &node.BlockedBy, &node.Blocking)
	}
	if err := s.client.completeRelations(ctx, &walk); err != nil {
		return nil, fmt.Errorf("batch fetch issues: %w", err)
	}

	out := make(map[int]*types.Issue, len(ordered))
	for _, node := range env.Data.Repository {
		if node == nil || node.Number == 0 {
			continue
		}
		issue := &types.Issue{
			NodeID: node.ID,
			Number: node.Number,
			Title:  node.Title,
			Body:   node.Body,
			State:  node.State,
			Repo:   owner + "/" + repo,
			URL:    node.URL,
		}
		if node.Parent != nil && node.Parent.Number != 0 {
			issue.ParentIssueID = node.Parent.ID
			issue.ParentIssueNumber = node.Parent.Number
			issue.ParentIssueRepo = node.Parent.Repository.NameWithOwner
		}
		for _, l := range node.Labels.Nodes {
			issue.Labels = append(issue.Labels, l.Name)
		}
		for _, a := range node.Assignees.Nodes {
			issue.Assignees = append(issue.Assignees, a.Login)
		}
		for _, si := range node.SubIssues.Nodes {
			issue.SubIssues = append(issue.SubIssues, subIssueRef(si.boardSubIssueNode))
		}
		issue.IsEpic = len(issue.SubIssues) > 0
		for _, b := range node.BlockedBy.Nodes {
			issue.BlockedBy = append(issue.BlockedBy, blockingRef(b))
		}
		for _, b := range node.Blocking.Nodes {
			issue.Blocking = append(issue.Blocking, blockingRef(b))
		}
		out[issue.Number] = issue
	}
	return out, nil
}

// ListIssuesByLabel lists every issue in a repository that carries label,
// OPEN and CLOSED, with its close reason, reading every page. A program's
// status counts its whole issue set (#2573), so a partial read would report
// a program as further along — or less — than it is; a page that cannot be
// read fails the call rather than returning what was read so far.
func (s *IssueService) ListIssuesByLabel(ctx context.Context, owner, repo, label string) ([]types.Issue, error) {
	type issueNode struct {
		ID          graphql.ID
		Number      graphql.Int
		Title       graphql.String
		State       graphql.String
		StateReason graphql.String
		URL         graphql.String
		Labels      labelPage `graphql:"labels(first: 20)"`
	}
	var q struct {
		Repository struct {
			Issues struct {
				PageInfo pageInfo
				Nodes    []issueNode
			} `graphql:"issues(first: 100, after: $after, states: [OPEN, CLOSED], labels: $labels)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}
	vars := map[string]interface{}{
		"owner":  graphql.String(owner),
		"name":   graphql.String(repo),
		"labels": []graphql.String{graphql.String(label)},
		"after":  (*graphql.String)(nil),
	}

	var issues []types.Issue
	for {
		if err := s.client.query(ctx, &q, vars); err != nil {
			return nil, fmt.Errorf("list issues labelled %q in %s/%s: %w", label, owner, repo, err)
		}
		for _, n := range q.Repository.Issues.Nodes {
			issues = append(issues, types.Issue{
				NodeID:          fmt.Sprintf("%v", n.ID),
				Number:          int(n.Number),
				Title:           string(n.Title),
				State:           string(n.State),
				StateReason:     string(n.StateReason),
				Repo:            owner + "/" + repo,
				URL:             string(n.URL),
				Labels:          n.Labels.names(),
				LabelsTruncated: n.Labels.truncated(),
			})
		}
		if !q.Repository.Issues.PageInfo.HasNextPage {
			return issues, nil
		}
		cursor := q.Repository.Issues.PageInfo.EndCursor
		vars["after"] = &cursor
	}
}

// ListIssues lists open issues for a repository.
// When labels is nil or empty, all open issues are returned (no label filter).
func (s *IssueService) ListIssues(ctx context.Context, owner, repo string, labels []string) ([]types.Issue, error) {
	// labels(first: 8) — issues rarely carry more than the canonical
	// type:/component:/priority:/size: set. Was 20 before #3587 follow-up;
	// paginated query at first: 100 makes labels-per-item the dominant
	// nested cost. Read as a labelPage so an issue with more than 8 labels
	// is flagged LabelsTruncated instead of silently losing the rest (#998).
	type issueNode struct {
		ID        graphql.ID
		Number    graphql.Int
		Title     graphql.String
		State     graphql.String
		URL       graphql.String
		Labels    labelPage `graphql:"labels(first: 8)"`
		Milestone struct {
			Title graphql.String
		}
	}

	vars := map[string]interface{}{
		"owner": graphql.String(owner),
		"name":  graphql.String(repo),
	}

	var nodes []issueNode

	if len(labels) > 0 {
		// Filtered query — labels: $labels requires [String!]!
		var q struct {
			Repository struct {
				Issues struct {
					PageInfo pageInfo
					Nodes    []issueNode
				} `graphql:"issues(first: 100, states: OPEN, labels: $labels)"`
			} `graphql:"repository(owner: $owner, name: $name)"`
		}
		var labelArgs []graphql.String
		for _, l := range labels {
			labelArgs = append(labelArgs, graphql.String(l))
		}
		vars["labels"] = labelArgs
		if err := s.client.query(ctx, &q, vars); err != nil {
			return nil, fmt.Errorf("list issues: %w", err)
		}
		nodes = q.Repository.Issues.Nodes
	} else {
		// Unfiltered query — no labels parameter to avoid null [String!]! error
		var q struct {
			Repository struct {
				Issues struct {
					PageInfo pageInfo
					Nodes    []issueNode
				} `graphql:"issues(first: 100, states: OPEN)"`
			} `graphql:"repository(owner: $owner, name: $name)"`
		}
		if err := s.client.query(ctx, &q, vars); err != nil {
			return nil, fmt.Errorf("list issues: %w", err)
		}
		nodes = q.Repository.Issues.Nodes
	}

	var issues []types.Issue
	for _, n := range nodes {
		issue := types.Issue{
			NodeID:    fmt.Sprintf("%v", n.ID),
			Number:    int(n.Number),
			Title:     string(n.Title),
			State:     string(n.State),
			Repo:      owner + "/" + repo,
			URL:       string(n.URL),
			Milestone: string(n.Milestone.Title),
		}
		issue.Labels = n.Labels.names()
		issue.LabelsTruncated = n.Labels.truncated()
		issues = append(issues, issue)
	}

	return issues, nil
}

// CreateIssue creates a new issue in the given repository.
func (s *IssueService) CreateIssue(ctx context.Context, repoID, title, body string, labelIDs []string) (*types.Issue, error) {
	var m createIssueMutation

	labelGraphIDs := make([]graphql.ID, len(labelIDs))
	for i, id := range labelIDs {
		labelGraphIDs[i] = graphql.ID(id)
	}

	input := map[string]interface{}{
		"input": CreateIssueInput{
			RepositoryID: graphql.ID(repoID),
			Title:        graphql.String(title),
			Body:         graphql.String(body),
			LabelIds:     labelGraphIDs,
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return nil, fmt.Errorf("create issue: %w", err)
	}

	return &types.Issue{
		NodeID: fmt.Sprintf("%v", m.CreateIssue.Issue.ID),
		Number: int(m.CreateIssue.Issue.Number),
		URL:    string(m.CreateIssue.Issue.URL),
		Title:  title,
	}, nil
}

// CloseIssue closes an issue by node ID.
func (s *IssueService) CloseIssue(ctx context.Context, issueID string) error {
	var m closeIssueMutation
	input := map[string]interface{}{
		"input": CloseIssueInput{
			IssueID: graphql.ID(issueID),
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("close issue: %w", err)
	}
	return nil
}

// ReopenIssue reopens a closed issue by node ID.
func (s *IssueService) ReopenIssue(ctx context.Context, issueID string) error {
	var m reopenIssueMutation
	input := map[string]interface{}{
		"input": ReopenIssueInput{
			IssueID: graphql.ID(issueID),
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("reopen issue: %w", err)
	}
	return nil
}

// AddComment adds a comment to an issue or PR by node ID.
func (s *IssueService) AddComment(ctx context.Context, subjectID, body string) error {
	var m addCommentMutation
	input := map[string]interface{}{
		"input": AddCommentInput{
			SubjectID: graphql.ID(subjectID),
			Body:      graphql.String(body),
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("add comment: %w", err)
	}
	return nil
}

// resolveLinkTarget reads the database id of the issue on the REFERENCED side
// of a link. Only that side needs one: the endpoints put the subject's number
// in the path and the referenced issue's database id in the body (or, for
// remove-blocked-by, in the trailing path segment).
func (s *IssueService) resolveLinkTarget(ctx context.Context, ref forge.IssueRef) (int64, error) {
	got, err := resolveIssueRef(ctx, s.client, ref.Owner, ref.Repo, ref.Number)
	if err != nil {
		return 0, err
	}
	return got.DatabaseID, nil
}

// linkPath builds a link-endpoint path rooted at one issue.
func linkPath(subject forge.IssueRef, suffix string) (string, error) {
	if subject.Owner == "" || subject.Repo == "" {
		return "", fmt.Errorf("issue #%d: owner and repo are required", subject.Number)
	}
	if subject.Number <= 0 {
		return "", fmt.Errorf("issue number must be positive, got %d", subject.Number)
	}
	return fmt.Sprintf("/repos/%s/%s/issues/%d%s",
		url.PathEscape(subject.Owner), url.PathEscape(subject.Repo), subject.Number, suffix), nil
}

// doLinkWrite issues one link mutation and classifies its status.
//
// A 404 from these routes means the REFERENCED issue is absent, not that the
// route is — GitHub matched the route or it would not have reached the
// handler. Saying so at the call site matters because the alternative reading
// ("this endpoint does not exist") would invite a fallback to the GraphQL path
// that this change deletes.
func (s *IssueService) doLinkWrite(ctx context.Context, method, path string, body interface{}, subject, referenced forge.IssueRef, op string) error {
	respBody, status, err := s.client.restDoStatus(ctx, method, path, body)
	if err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if status == http.StatusNotFound {
		return fmt.Errorf("%s: %s or %s is absent (REST 404: %s)",
			op, subject, referenced, restErrorSummary(respBody))
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("%s: %w", op, restStatusErr(status, respBody))
	}
	return nil
}

// AddSubIssue links child under parent using GitHub's REST sub-issue API.
//
// The endpoint takes the child's DATABASE id, not its node ID, which is why
// this moved off GraphQL: the id arrives in the same REST read that used to
// supply the node ID, so the coupling that kept the mutation on GraphQL
// dissolved rather than moving. See docs/GITHUB_GRAPHQL_SCHEMA.md
// § Sub-issue and dependency links.
func (s *IssueService) AddSubIssue(ctx context.Context, parent, child forge.IssueRef) error {
	childID, err := s.resolveLinkTarget(ctx, child)
	if err != nil {
		return fmt.Errorf("add sub-issue: resolve child %s: %w", child, err)
	}
	return s.addSubIssueResolved(ctx, parent, child, childID)
}

// addSubIssueResolved is AddSubIssue with the child's database id already in
// hand, for callers that resolved it for another reason and must not pay a
// second read. One write path, two entry points -- not two write paths.
func (s *IssueService) addSubIssueResolved(ctx context.Context, parent, child forge.IssueRef, childDatabaseID int64) error {
	path, err := linkPath(parent, "/sub_issues")
	if err != nil {
		return fmt.Errorf("add sub-issue: %w", err)
	}
	body := map[string]int64{"sub_issue_id": childDatabaseID}
	return s.doLinkWrite(ctx, http.MethodPost, path, body, parent, child, "add sub-issue")
}

// RemoveSubIssue unlinks a sub-issue from its parent.
//
// Note the path is `sub_issue` SINGULAR here where AddSubIssue uses
// `sub_issues` plural. That asymmetry is GitHub's, verified against the live
// API; it is not a typo to be tidied.
//
// This method has no production caller today. It exists for parity with
// AddSubIssue and because the GitLab adapter implements it, so its REST path
// is exercised by tests alone -- said plainly here rather than implied by its
// presence.
func (s *IssueService) RemoveSubIssue(ctx context.Context, parent, child forge.IssueRef) error {
	childID, err := s.resolveLinkTarget(ctx, child)
	if err != nil {
		return fmt.Errorf("remove sub-issue: resolve child %s: %w", child, err)
	}
	path, err := linkPath(parent, "/sub_issue")
	if err != nil {
		return fmt.Errorf("remove sub-issue: %w", err)
	}
	body := map[string]int64{"sub_issue_id": childID}
	return s.doLinkWrite(ctx, http.MethodDelete, path, body, parent, child, "remove sub-issue")
}

// AddBlockedBy records that `blocked` is blocked by `blocker`.
func (s *IssueService) AddBlockedBy(ctx context.Context, blocked, blocker forge.IssueRef) error {
	blockerID, err := s.resolveLinkTarget(ctx, blocker)
	if err != nil {
		return fmt.Errorf("add blockedBy: resolve blocker %s: %w", blocker, err)
	}
	return s.addBlockedByResolved(ctx, blocked, blocker, blockerID)
}

// addBlockedByResolved is AddBlockedBy with the blocker's database id already
// resolved. ProjectService.AddBlockedByNumber resolves both ends anyway, for
// the circular-dependency guard, and would otherwise pay a third read.
func (s *IssueService) addBlockedByResolved(ctx context.Context, blocked, blocker forge.IssueRef, blockerDatabaseID int64) error {
	path, err := linkPath(blocked, "/dependencies/blocked_by")
	if err != nil {
		return fmt.Errorf("add blockedBy: %w", err)
	}
	body := map[string]int64{"issue_id": blockerDatabaseID}
	return s.doLinkWrite(ctx, http.MethodPost, path, body, blocked, blocker, "add blockedBy")
}

// RemoveBlockedBy removes a blocking relationship between issues.
func (s *IssueService) RemoveBlockedBy(ctx context.Context, blocked, blocker forge.IssueRef) error {
	blockerID, err := s.resolveLinkTarget(ctx, blocker)
	if err != nil {
		return fmt.Errorf("remove blockedBy: resolve blocker %s: %w", blocker, err)
	}
	return s.removeBlockedByResolved(ctx, blocked, blocker, blockerID)
}

// removeBlockedByResolved is RemoveBlockedBy with the blocker's database id in
// hand. Unlike the other three, this endpoint takes the id in the PATH and
// sends no body.
func (s *IssueService) removeBlockedByResolved(ctx context.Context, blocked, blocker forge.IssueRef, blockerDatabaseID int64) error {
	path, err := linkPath(blocked, fmt.Sprintf("/dependencies/blocked_by/%d", blockerDatabaseID))
	if err != nil {
		return fmt.Errorf("remove blockedBy: %w", err)
	}
	return s.doLinkWrite(ctx, http.MethodDelete, path, nil, blocked, blocker, "remove blockedBy")
}

// AddLabels adds labels to an issue by node IDs.
//
// It refuses the approval label (#2130). This is defense in depth, not the
// boundary: a stage can write a label by other paths (`gh`, raw GraphQL or
// REST). The boundary is the eligibility gate, which never counts a label
// applied by the identity the stages act as (internal/trust). The ids are
// resolved to names first; a resolution that fails refuses the write.
func (s *IssueService) AddLabels(ctx context.Context, issueID string, labelIDs []string) error {
	if err := s.refuseApprovalLabel(ctx, labelIDs); err != nil {
		return err
	}
	return s.addLabelIDs(ctx, issueID, labelIDs)
}

// addKnownLabel adds one label this package resolved by name itself, so the
// name is checked directly instead of resolved again.
func (s *IssueService) addKnownLabel(ctx context.Context, issueID, name, labelID string) error {
	if strings.EqualFold(strings.TrimSpace(name), trust.ApprovedLabel) {
		return fmt.Errorf("add labels: refusing to apply %s: a user with write access applies it on GitHub, never the pipeline", trust.ApprovedLabel)
	}
	return s.addLabelIDs(ctx, issueID, []string{labelID})
}

// addLabelIDs is the mutation itself. Callers check the approval label first.
func (s *IssueService) addLabelIDs(ctx context.Context, issueID string, labelIDs []string) error {
	var m addLabelsMutation
	gqlLabelIDs := make([]graphql.ID, len(labelIDs))
	for i, id := range labelIDs {
		gqlLabelIDs[i] = graphql.ID(id)
	}

	input := map[string]interface{}{
		"input": AddLabelsToLabelableInput{
			LabelableID: graphql.ID(issueID),
			LabelIDs:    gqlLabelIDs,
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("add labels: %w", err)
	}
	return nil
}

// refuseApprovalLabel resolves label node ids to names and refuses the
// approval label among them.
func (s *IssueService) refuseApprovalLabel(ctx context.Context, labelIDs []string) error {
	if len(labelIDs) == 0 {
		return nil
	}
	ids := make([]graphql.ID, len(labelIDs))
	for i, id := range labelIDs {
		ids[i] = graphql.ID(id)
	}
	var q struct {
		Nodes []struct {
			Label struct {
				Name graphql.String
			} `graphql:"... on Label"`
		} `graphql:"nodes(ids: $ids)"`
	}
	if err := s.client.query(ctx, &q, map[string]interface{}{"ids": ids}); err != nil {
		return fmt.Errorf("add labels: cannot confirm none of them is %s: %w", trust.ApprovedLabel, err)
	}
	for _, n := range q.Nodes {
		if strings.EqualFold(strings.TrimSpace(string(n.Label.Name)), trust.ApprovedLabel) {
			return fmt.Errorf("add labels: refusing to apply %s: a user with write access applies it on GitHub, never the pipeline", trust.ApprovedLabel)
		}
	}
	return nil
}

// RemoveLabels removes labels from an issue by node IDs.
func (s *IssueService) RemoveLabels(ctx context.Context, issueID string, labelIDs []string) error {
	var m removeLabelsMutation
	gqlLabelIDs := make([]graphql.ID, len(labelIDs))
	for i, id := range labelIDs {
		gqlLabelIDs[i] = graphql.ID(id)
	}

	input := map[string]interface{}{
		"input": RemoveLabelsFromLabelableInput{
			LabelableID: graphql.ID(issueID),
			LabelIDs:    gqlLabelIDs,
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("remove labels: %w", err)
	}
	return nil
}

// SyncStatusLabel atomically swaps the status label on an issue.
// Removes all status:* labels and adds the specified one.
func (s *IssueService) SyncStatusLabel(ctx context.Context, owner, repo string, number int, newStatus string) error {
	issue, err := s.GetIssueWithRelations(ctx, owner, repo, number, NoRelations)
	if err != nil {
		return err
	}

	// Get all label node IDs for the repo
	repoLabels, err := s.GetRepoLabels(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("fetch repo labels: %w", err)
	}

	// Find status:* label IDs to remove
	var removeIDs []string
	for _, label := range issue.Labels {
		if strings.HasPrefix(label, "status:") {
			if id, ok := repoLabels[label]; ok {
				removeIDs = append(removeIDs, id)
			}
		}
	}

	// Remove old status labels
	if len(removeIDs) > 0 {
		if err := s.RemoveLabels(ctx, issue.NodeID, removeIDs); err != nil {
			return fmt.Errorf("remove old status labels: %w", err)
		}
	}

	// Add new status label
	newLabel := "status:" + newStatus
	if id, ok := repoLabels[newLabel]; ok {
		if err := s.addKnownLabel(ctx, issue.NodeID, newLabel, id); err != nil {
			return fmt.Errorf("add new status label: %w", err)
		}
	} else {
		return fmt.Errorf("label %q not found in repo %s/%s", newLabel, owner, repo)
	}

	return nil
}

// CreateSubIssue creates a new issue and links it as a sub-issue to the parent.
// If projectSvc is non-nil, the new issue is also added to the project board and
// its labels are synced to board fields. Board sync failure is non-fatal: the
// returned error wraps the sync error but the issue and link are preserved.
func (s *IssueService) CreateSubIssue(ctx context.Context, owner, repo string, parentNumber int, title, body string, labelIDs []string, projectSvc *ProjectService) (*types.Issue, error) {
	// Get repo ID for issue creation
	repoID, err := s.client.GetRepositoryID(ctx, owner, repo)
	if err != nil {
		return nil, err
	}

	// Add "Part of #N" to body
	bodyWithRef := body
	if bodyWithRef != "" {
		bodyWithRef += "\n\n"
	}
	bodyWithRef += fmt.Sprintf("Part of #%d", parentNumber)

	// Create the issue
	newIssue, err := s.CreateIssue(ctx, repoID, title, bodyWithRef, labelIDs)
	if err != nil {
		return nil, err
	}

	// Link as sub-issue. The parent needs no read at all now: the REST
	// endpoint addresses it by number, and only the child's database id has
	// to be resolved -- which AddSubIssue does. The GraphQL GetIssue that used
	// to sit here existed solely to turn parentNumber into a node ID.
	if err := s.AddSubIssue(ctx,
		forge.IssueRef{Owner: owner, Repo: repo, Number: parentNumber},
		forge.IssueRef{Owner: owner, Repo: repo, Number: newIssue.Number},
	); err != nil {
		return newIssue, fmt.Errorf("issue created (#%d) but failed to link: %w", newIssue.Number, err)
	}

	// Board sync (best-effort)
	if projectSvc != nil {
		if _, syncErr := projectSvc.AddIssueByNumber(ctx, owner, repo, newIssue.Number); syncErr != nil {
			return newIssue, fmt.Errorf("issue #%d created and linked but board sync failed: %w", newIssue.Number, syncErr)
		}
	}

	return newIssue, nil
}

// LinkSubIssue links an existing issue as a sub-issue of a parent.
//
// Both GraphQL GetIssue reads that used to open this method are gone: they
// existed only to turn two numbers into two node IDs, and the REST endpoint
// takes a number and a database id. This is the largest single saving in the
// migration -- two GraphQL documents and a GraphQL mutation became one REST
// GET and one REST POST, on the idle `core` bucket.
func (s *IssueService) LinkSubIssue(ctx context.Context, owner, repo string, parentNumber, childNumber int) error {
	return s.AddSubIssue(ctx,
		forge.IssueRef{Owner: owner, Repo: repo, Number: parentNumber},
		forge.IssueRef{Owner: owner, Repo: repo, Number: childNumber},
	)
}

// ListIssuesExcludingLabels lists open issues that do NOT have any of the given labels.
// Issues are fetched without a label filter (up to 100 per call), then filtered client-side.
// Note: only the first 100 open issues are fetched; repos with more than 100 open issues
// may return incomplete results when the pre-filter population exceeds this cap.
// limit caps the number of returned results after filtering (0 = no limit).
func (s *IssueService) ListIssuesExcludingLabels(ctx context.Context, owner, repo string, excludeLabels []string, limit int) ([]UnrefinedIssue, error) {
	// The exclusion below is computed from the labels this query returns, so a
	// TRUNCATED label list is not a smaller answer — it is a wrong one, and it
	// is wrong in the destructive direction. If `pipeline:refined` falls outside
	// the page, the issue reads as unrefined and refinement rewrites a
	// human-reviewed body again, every cycle, forever (#993).
	//
	// This used to fetch `first: 8` with the note "rare to have >8 labels on a
	// single issue". Rare is not never, and nothing detected the miss. The page
	// is sized to reality with margin — the busiest repo in this workspace tops
	// out at 4 labels per issue — and `totalCount` makes an overflow SAFE rather
	// than silent: an issue whose labels did not all fit is excluded below,
	// because a false "already refined" costs one skipped refinement that a
	// human can see, while a false "unrefined" costs an unbounded rewrite loop.
	type issueNode struct {
		Number    graphql.Int
		Title     graphql.String
		CreatedAt graphql.String
		Author    *trustActor
		Labels    labelPage `graphql:"labels(first: 20)"`
	}

	var q struct {
		Repository struct {
			Issues struct {
				PageInfo pageInfo
				Nodes    []issueNode
			} `graphql:"issues(first: 100, states: OPEN)"`
		} `graphql:"repository(owner: $owner, name: $name)"`
	}

	vars := map[string]interface{}{
		"owner": graphql.String(owner),
		"name":  graphql.String(repo),
	}

	if err := s.client.query(ctx, &q, vars); err != nil {
		return nil, fmt.Errorf("list issues: %w", err)
	}

	excludeSet := make(map[string]bool, len(excludeLabels))
	for _, l := range excludeLabels {
		excludeSet[l] = true
	}

	var results []UnrefinedIssue
	for _, n := range q.Repository.Issues.Nodes {
		labels := n.Labels.names()

		// Fail closed on a truncated label list: we cannot prove the issue
		// lacks an excluded label, so we must not assert that it does. Same
		// polarity as the board scan's LabelsTruncated (#998).
		if n.Labels.truncated() {
			log.Printf("issues: #%d in %s/%s carries %d labels but only %d were returned — "+
				"excluding it from the candidate set rather than risk re-processing an already-labelled issue",
				int(n.Number), owner, repo, int(n.Labels.TotalCount), len(n.Labels.Nodes))
			continue
		}

		skip := false
		for _, l := range labels {
			if excludeSet[l] {
				skip = true
				break
			}
		}
		if skip {
			continue
		}

		results = append(results, UnrefinedIssue{
			Number:      int(n.Number),
			Title:       string(n.Title),
			Labels:      labels,
			CreatedAt:   string(n.CreatedAt),
			AuthorLogin: actorLogin(n.Author),
		})

		if limit > 0 && len(results) >= limit {
			break
		}
	}

	return results, nil
}

// HasLabel reports whether a specific issue has a given label by name.
func (s *IssueService) HasLabel(ctx context.Context, owner, repo string, number int, label string) (bool, error) {
	issue, err := s.GetIssueWithRelations(ctx, owner, repo, number, NoRelations)
	if err != nil {
		return false, err
	}
	for _, l := range issue.Labels {
		if l == label {
			return true, nil
		}
	}
	return false, nil
}

// MarkRefined adds the pipeline:refined label to an issue.
// Idempotent: GitHub's addLabelsToLabelable mutation silently ignores duplicate label additions,
// so calling this on an already-refined issue is safe and produces no error.
func (s *IssueService) MarkRefined(ctx context.Context, owner, repo string, number int) error {
	issue, err := s.GetIssueWithRelations(ctx, owner, repo, number, NoRelations)
	if err != nil {
		return err
	}

	repoLabels, err := s.GetRepoLabels(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("fetch repo labels: %w", err)
	}

	labelID, ok := repoLabels[LabelRefined]
	if !ok {
		return fmt.Errorf("label %q not found in repo %s/%s — run repo-init to create labels", LabelRefined, owner, repo)
	}

	return s.addKnownLabel(ctx, issue.NodeID, LabelRefined, labelID)
}

// GetRepoLabels fetches all labels for a repo, returning name → nodeID map.
// Results are cached per "owner/repo" key for the lifetime of the IssueService
// instance. Labels rarely change, so this avoids a redundant API call on every
// SyncStatusLabel / MarkRefined invocation.
//
// REST since #849 — see listRepoLabels. The node IDs this returns still feed
// GraphQL label mutations unchanged, because REST reports `node_id` itself.
func (s *IssueService) GetRepoLabels(ctx context.Context, owner, repo string) (map[string]string, error) {
	cacheKey := owner + "/" + repo
	if cached, ok := s.repoLabelsCache[cacheKey]; ok {
		return cached, nil
	}

	nodes, err := listRepoLabels(ctx, s.client, owner, repo)
	if err != nil {
		return nil, err
	}

	labels := make(map[string]string, len(nodes))
	for _, l := range nodes {
		labels[l.Name] = l.NodeID
	}
	s.repoLabelsCache[cacheKey] = labels
	return labels, nil
}

// SearchIssues searches a repository's open issues by keyword using GitHub's
// top-level search query. Results are capped by limit (max 100, GitHub API
// enforced).
//
// The search reaches owner/repo's open issues and nothing else, whatever
// query holds. GitHub ORs repeated scope qualifiers, so a `repo:`, `org:`,
// `user:`, `owner:`, `is:`, `type:`, `state:` or `archived:` term in the
// caller's text would widen the search past the repository and state pinned
// here rather than narrow it; every such term is removed (confineSearchQuery),
// and a result from another repository, or one that is not open, is dropped.
// Narrowing qualifiers (`label:`, `in:`, `author:` …) are kept. An owner or
// repo that is not a valid name is refused: it is part of the query too.
func (s *IssueService) SearchIssues(ctx context.Context, owner, repo, query string, limit int) ([]types.Issue, error) {
	return s.searchIssues(ctx, owner, repo, query, limit, true)
}

// SearchIssuesAnyState is SearchIssues over open and closed issues, with the
// same repository confinement. Each result keeps its State.
func (s *IssueService) SearchIssuesAnyState(ctx context.Context, owner, repo, query string, limit int) ([]types.Issue, error) {
	return s.searchIssues(ctx, owner, repo, query, limit, false)
}

// CountOpenMatching returns how many open issues in owner/repo match query,
// confined as SearchIssues confines it.
func (s *IssueService) CountOpenMatching(ctx context.Context, owner, repo, query string) (int, error) {
	if !searchOwnerPattern.MatchString(owner) || !searchRepoPattern.MatchString(repo) || repo == "." || repo == ".." {
		return 0, fmt.Errorf("count issues: %q/%q is not a repository name", owner, repo)
	}
	var q searchIssuesQuery
	vars := map[string]interface{}{
		"q":     graphql.String(strings.TrimSpace(fmt.Sprintf("type:issue repo:%s/%s is:open %s", owner, repo, confineSearchQuery(query)))),
		"limit": graphql.Int(1),
	}
	if err := s.client.query(ctx, &q, vars); err != nil {
		return 0, fmt.Errorf("count issues: %w", err)
	}
	return int(q.Search.IssueCount), nil
}

func (s *IssueService) searchIssues(ctx context.Context, owner, repo, query string, limit int, openOnly bool) ([]types.Issue, error) {
	if !searchOwnerPattern.MatchString(owner) || !searchRepoPattern.MatchString(repo) || repo == "." || repo == ".." {
		return nil, fmt.Errorf("search issues: %q/%q is not a repository name", owner, repo)
	}
	if limit <= 0 {
		limit = 10
	} else if limit > 100 {
		limit = 100
	}
	state := "is:open "
	if !openOnly {
		state = ""
	}
	fullQuery := fmt.Sprintf("type:issue repo:%s/%s %s%s", owner, repo, state, confineSearchQuery(query))

	var q searchIssuesQuery
	vars := map[string]interface{}{
		"q":     graphql.String(fullQuery),
		"limit": graphql.Int(limit),
	}

	if err := s.client.query(ctx, &q, vars); err != nil {
		return nil, fmt.Errorf("search issues: %w", err)
	}

	var issues []types.Issue
	want := owner + "/" + repo
	for _, n := range q.Search.Nodes {
		if n.TypeName != "Issue" {
			continue
		}
		f := n.IssueFields
		if !strings.EqualFold(string(f.Repository.NameWithOwner), want) || (openOnly && !strings.EqualFold(string(f.State), "OPEN")) {
			continue // outside the scope pinned above, however it was reached
		}
		issue := types.Issue{
			NodeID: fmt.Sprintf("%v", f.ID),
			Number: int(f.Number),
			Title:  string(f.Title),
			Body:   string(f.Body),
			State:  string(f.State),
			Repo:   string(f.Repository.NameWithOwner),
			URL:    string(f.URL),

			AuthorLogin: actorLogin(f.Author),
		}
		for _, l := range f.Labels.Nodes {
			issue.Labels = append(issue.Labels, string(l.Name))
		}
		issues = append(issues, issue)
	}

	return issues, nil
}

// searchScopeQualifier matches a search term that sets which repositories,
// owners, item types or states a search reaches, also when it is negated,
// quoted or glued to other text.
var searchScopeQualifier = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_])(?:repo|repository|org|user|owner|is|type|state|archived)\s*:`)

var (
	searchOwnerPattern = regexp.MustCompile(`^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$`)
	searchRepoPattern  = regexp.MustCompile(`^[A-Za-z0-9._-]{1,100}$`)
)

// confineSearchQuery removes every scope-setting term from caller-supplied
// search text, so it can only narrow the search SearchIssues pins.
func confineSearchQuery(query string) string {
	var kept []string
	for _, term := range strings.Fields(query) {
		if !searchScopeQualifier.MatchString(term) {
			kept = append(kept, term)
		}
	}
	return strings.Join(kept, " ")
}

// EditIssue updates an issue's body by node ID (GraphQL node ID from GetIssue,
// not an issue number) using the updateIssue mutation.
func (s *IssueService) EditIssue(ctx context.Context, nodeID, body string) (*types.Issue, error) {
	if nodIDErr := requireNodeID(nodeID, "edit issue"); nodIDErr != nil {
		return nil, nodIDErr
	}
	b := graphql.String(body)
	var m updateIssueMutation
	input := map[string]interface{}{
		"input": UpdateIssueInput{
			ID:   graphql.ID(nodeID),
			Body: &b,
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return nil, fmt.Errorf("edit issue: %w", err)
	}

	return &types.Issue{
		NodeID: fmt.Sprintf("%v", m.UpdateIssue.Issue.ID),
		Number: int(m.UpdateIssue.Issue.Number),
		Title:  string(m.UpdateIssue.Issue.Title),
		Body:   string(m.UpdateIssue.Issue.Body),
	}, nil
}

// requireNodeID returns a sentinel-style error when nodeID is empty.
func requireNodeID(nodeID, op string) error {
	if nodeID == "" {
		return fmt.Errorf("%s: nodeID is required", op)
	}
	return nil
}

// UpdateIssue patches the documented attributes of an issue identified by
// node ID. Title/Body/MilestoneID/LabelIDs/AssigneeIDs flow through the
// updateIssue GraphQL mutation in a single round-trip; State changes are
// dispatched through closeIssue/reopenIssue because GitHub's updateIssue
// rejects the state argument when other fields are also patched.
//
// Forge-agnostic state values are normalised:
//   - "opened" / "OPEN"   → reopenIssue
//   - "closed" / "CLOSED" → closeIssue
//
// Labels and Assignees in the forge.UpdateIssueOptions are GitHub node IDs
// (LabelIDs / AssigneeIDs); the github adapter does not perform name → ID
// resolution here. Callers needing label-by-name should look up the IDs
// via GetRepoLabels and pass the resulting node IDs.
func (s *IssueService) UpdateIssue(ctx context.Context, nodeID string, opts forge.UpdateIssueOptions) (*types.Issue, error) {
	if err := requireNodeID(nodeID, "update issue"); err != nil {
		return nil, err
	}

	in := UpdateIssueInput{ID: graphql.ID(nodeID)}
	hasField := false
	if opts.Title != nil {
		t := graphql.String(*opts.Title)
		in.Title = &t
		hasField = true
	}
	if opts.Body != nil {
		b := graphql.String(*opts.Body)
		in.Body = &b
		hasField = true
	}
	if opts.Labels != nil {
		ids := make([]graphql.ID, 0, len(*opts.Labels))
		for _, l := range *opts.Labels {
			ids = append(ids, graphql.ID(l))
		}
		in.LabelIDs = &ids
		hasField = true
	}
	if opts.Assignees != nil {
		ids := make([]graphql.ID, 0, len(*opts.Assignees))
		for _, a := range *opts.Assignees {
			ids = append(ids, graphql.ID(a))
		}
		in.AssigneeIDs = &ids
		hasField = true
	}
	if opts.Milestone != nil && *opts.Milestone != "" {
		mid := graphql.ID(*opts.Milestone)
		in.MilestoneID = &mid
		hasField = true
	}

	var result *types.Issue
	if hasField {
		var m updateIssueMutation
		input := map[string]interface{}{"input": in}
		if err := s.client.mutate(ctx, &m, input); err != nil {
			return nil, fmt.Errorf("update issue: %w", err)
		}
		result = &types.Issue{
			NodeID: fmt.Sprintf("%v", m.UpdateIssue.Issue.ID),
			Number: int(m.UpdateIssue.Issue.Number),
			Title:  string(m.UpdateIssue.Issue.Title),
			Body:   string(m.UpdateIssue.Issue.Body),
			State:  string(m.UpdateIssue.Issue.State),
		}
	}

	if opts.State != nil {
		switch strings.ToLower(*opts.State) {
		case "opened", "open":
			if err := s.ReopenIssue(ctx, nodeID); err != nil {
				return nil, fmt.Errorf("update issue (reopen): %w", err)
			}
			if result != nil {
				result.State = "OPEN"
			}
		case "closed", "close":
			if err := s.CloseIssue(ctx, nodeID); err != nil {
				return nil, fmt.Errorf("update issue (close): %w", err)
			}
			if result != nil {
				result.State = "CLOSED"
			}
		default:
			return nil, fmt.Errorf("update issue: unknown state %q (want opened|closed)", *opts.State)
		}
	}

	if result == nil {
		// Caller passed only State; return a minimal Issue with NodeID so
		// the contract method has a non-nil return on success.
		state := ""
		if opts.State != nil {
			state = strings.ToUpper(*opts.State)
			if state == "OPENED" {
				state = "OPEN"
			}
		}
		result = &types.Issue{NodeID: nodeID, State: state}
	}
	return result, nil
}

// IterateIssues returns an iterator over the issues matching the given
// labels. The current implementation is slice-backed: it eagerly fetches
// the result set via ListIssues and yields entries one at a time. Cursor-
// driven streaming will replace this in a follow-up — the surface stays
// the same.
func (s *IssueService) IterateIssues(ctx context.Context, owner, repo string, labels []string) forge.Iterator[types.Issue] {
	issues, err := s.ListIssues(ctx, owner, repo, labels)
	return newSliceIterator(issues, err)
}

// GetEpicProgress fetches an epic by node ID and aggregates sub-issue progress
// across repos using the node query (cross-repo safe).
func (s *IssueService) GetEpicProgress(ctx context.Context, epicNodeID string) (*types.EpicProgress, error) {
	var q nodeQuery
	vars := map[string]interface{}{
		"id": graphql.ID(epicNodeID),
	}

	if err := s.client.query(ctx, &q, vars); err != nil {
		return nil, fmt.Errorf("fetch epic node: %w", err)
	}

	if q.Node.TypeName != "Issue" {
		return nil, fmt.Errorf("node %s is not an Issue (got %s)", epicNodeID, q.Node.TypeName)
	}
	label := fmt.Sprintf("%s#%d", q.Node.Issue.Repository.NameWithOwner, q.Node.Issue.Number)
	if err := s.client.completeIssueRelations(ctx, epicNodeID, label, &q.Node.Issue.SubIssues, nil, nil); err != nil {
		return nil, fmt.Errorf("fetch epic node: %w", err)
	}

	epic := &types.EpicProgress{
		EpicNodeID: epicNodeID,
		Number:     int(q.Node.Issue.Number),
		Title:      string(q.Node.Issue.Title),
		Repo:       string(q.Node.Issue.Repository.NameWithOwner),
	}

	for _, si := range q.Node.Issue.SubIssues.Nodes {
		ref := subIssueRef(si.boardSubIssueNode)
		for _, l := range si.Labels.Nodes {
			ref.Labels = append(ref.Labels, string(l.Name))
		}
		epic.SubIssues = append(epic.SubIssues, ref)
		epic.Total++
		if strings.EqualFold(ref.State, "CLOSED") {
			epic.Closed++
		} else {
			epic.Open++
		}
	}

	if epic.Total > 0 {
		epic.PercentComplete = float64(epic.Closed) / float64(epic.Total) * 100
	}

	return epic, nil
}

// GetEpicProgressByNumber fetches an epic by owner/repo/number and returns progress.
func (s *IssueService) GetEpicProgressByNumber(ctx context.Context, owner, repo string, number int) (*types.EpicProgress, error) {
	issue, err := s.GetIssueWithRelations(ctx, owner, repo, number, RelationSubIssues)
	if err != nil {
		return nil, err
	}

	epic := &types.EpicProgress{
		EpicNodeID: issue.NodeID,
		Number:     issue.Number,
		Title:      issue.Title,
		Repo:       issue.Repo,
	}

	for _, si := range issue.SubIssues {
		epic.SubIssues = append(epic.SubIssues, si)
		epic.Total++
		if strings.EqualFold(si.State, "CLOSED") {
			epic.Closed++
		} else {
			epic.Open++
		}
	}

	if epic.Total > 0 {
		epic.PercentComplete = float64(epic.Closed) / float64(epic.Total) * 100
	}

	return epic, nil
}

// HasCommentSince reports whether an issue or PR has a comment whose whole
// body is body, created at or after since. It is how a write whose response
// was lost is read back (#3477).
func (s *IssueService) HasCommentSince(ctx context.Context, owner, repo string, number int, body string, since time.Time) (bool, error) {
	const perPage, maxPages = 100, 20
	for page := 1; page <= maxPages; page++ {
		path := fmt.Sprintf("/repos/%s/%s/issues/%d/comments?since=%s&per_page=%d&page=%d",
			url.PathEscape(owner), url.PathEscape(repo), number, since.UTC().Format(time.RFC3339), perPage, page)
		raw, status, _, err := s.client.restDoURL(ctx, http.MethodGet, s.client.restBaseURL()+path, path, nil, nil)
		if err != nil {
			return false, fmt.Errorf("list comments of #%d: %w", number, err)
		}
		if status != http.StatusOK {
			return false, fmt.Errorf("list comments of #%d: %w", number, restStatusErr(status, raw))
		}
		var comments []struct {
			Body      string    `json:"body"`
			CreatedAt time.Time `json:"created_at"`
		}
		if err := json.Unmarshal(raw, &comments); err != nil {
			return false, fmt.Errorf("decode comments of #%d: %w", number, err)
		}
		for _, c := range comments {
			// GitHub's clock has second resolution.
			if strings.TrimSpace(c.Body) == body && !c.CreatedAt.Before(since.Truncate(time.Second)) {
				return true, nil
			}
		}
		if len(comments) < perPage {
			return false, nil
		}
	}
	return false, fmt.Errorf("list comments of #%d: more than %d pages", number, maxPages)
}
