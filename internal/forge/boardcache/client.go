package boardcache

import (
	"context"
	"strings"

	"github.com/nightgauge/nightgauge/internal/forge"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
)

// WrapClient returns a forge.ForgeClient whose Board() reads through the cache
// and whose Project() invalidates that board on every mutation it issues.
//
// Both halves are required for the cache to be correct rather than merely
// cheap. A read-through cache alone would let this process write a status and
// then read its own stale snapshot back — the board would appear not to have
// changed, which for a surface like the Action Center means showing an operator
// a card they just resolved.
func WrapClient(c *Cache, inner forge.ForgeClient, owner string, project int) forge.ForgeClient {
	if c == nil || inner == nil {
		return inner
	}
	return &cachedClient{
		ForgeClient: inner,
		board:       c.Wrap(inner.Board(), owner, project),
		project:     WrapProject(c, inner.Project(), owner, project),
		cache:       c,
	}
}

var _ forge.GraphQLService = (*cachedClient)(nil)

// cachedClient embeds the inner client so every service it does not override is
// passed through untouched.
type cachedClient struct {
	forge.ForgeClient
	board   forge.BoardService
	project forge.ProjectService
	cache   *Cache
}

func (c *cachedClient) Board() forge.BoardService     { return c.board }
func (c *cachedClient) Project() forge.ProjectService { return c.project }

// ExecuteGraphQL forwards the inner client's optional forge.GraphQLService,
// which embedding only forge.ForgeClient would hide from every wrapper above
// this one (#2684).
//
// A raw document can write anything a ProjectService method can, and nothing in
// its text says which board that is, so it gets the discipline of a call that
// cannot name its board: unless the document is a read, every board is dropped
// after the call returns, on success or failure. One Cache holds several boards
// (the attention sweep wraps each repository's against the same one), so
// dropping only the bound board would leave the one actually written stale.
// A document counts as a read only when every operation in it is a `query` or
// the `{ ... }` shorthand (fragments may sit beside them): the server runs the
// operation operationName selects, which this wrapper cannot see, so one
// mutation anywhere makes the call a write (#2732). A document that cannot be
// classified is treated as a write. Misclassifying a read costs one refetch;
// letting a write through would serve this process a board it has already
// changed.
func (c *cachedClient) ExecuteGraphQL(ctx context.Context, query string, variables map[string]interface{}) ([]byte, error) {
	if !isReadDocument(query) {
		defer c.cache.InvalidateAll()
	}
	return forge.ForwardGraphQL(ctx, c.ForgeClient, query, variables)
}

// isReadDocument reports whether every top-level definition of a GraphQL
// document is a query operation (the `query` keyword or the `{` shorthand) or
// a fragment. A mutation, a subscription, any other definition, an empty
// document, or one the scan cannot follow (an unterminated string, unbalanced
// brackets, a stray token) is not a read. The scan is lexical: it skips the
// ignored tokens the spec allows (whitespace, commas, a BOM, `#` comments) and
// string and block-string literals, so a bracket or keyword inside one does
// not change the classification.
func isReadDocument(doc string) bool {
	defs := 0
	i := skipIgnored(doc, 0)
	for i < len(doc) {
		if doc[i] != '{' {
			j := i
			for j < len(doc) && isNameChar(doc[j]) {
				j++
			}
			if kw := doc[i:j]; kw != "query" && kw != "fragment" {
				return false
			}
			var ok bool
			if i, ok = skipHeader(doc, j); !ok {
				return false
			}
		}
		end, ok := skipBalanced(doc, i)
		if !ok {
			return false
		}
		defs++
		i = skipIgnored(doc, end)
	}
	return defs > 0
}

// skipIgnored returns the index of the first byte at or after i that is not
// whitespace, a comma, a BOM or part of a `#` comment.
func skipIgnored(doc string, i int) int {
	for i < len(doc) {
		switch c := doc[i]; {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ',':
			i++
		case strings.HasPrefix(doc[i:], "\ufeff"):
			i += len("\ufeff")
		case c == '#':
			for i < len(doc) && doc[i] != '\n' && doc[i] != '\r' {
				i++
			}
		default:
			return i
		}
	}
	return i
}

// skipHeader skips an operation or fragment header (name, variable
// definitions, `on Type`, directives) and returns the index of the `{` that
// opens its selection set.
func skipHeader(doc string, i int) (int, bool) {
	for {
		i = skipIgnored(doc, i)
		if i >= len(doc) {
			return 0, false
		}
		switch c := doc[i]; {
		case c == '{':
			return i, true
		case c == '(':
			end, ok := skipBalanced(doc, i)
			if !ok {
				return 0, false
			}
			i = end
		case isNameChar(c) || c == '@':
			i++
		default:
			return 0, false
		}
	}
}

// skipBalanced takes the index of a `{` or `(` and returns the index just past
// its matching closer, skipping strings and comments on the way.
func skipBalanced(doc string, i int) (int, bool) {
	var stack []byte
	for i < len(doc) {
		i = skipIgnored(doc, i)
		if i >= len(doc) {
			break
		}
		switch c := doc[i]; c {
		case '{', '(', '[':
			stack = append(stack, c)
			i++
		case '}', ')', ']':
			if len(stack) == 0 || closerOf(stack[len(stack)-1]) != c {
				return 0, false
			}
			stack = stack[:len(stack)-1]
			i++
			if len(stack) == 0 {
				return i, true
			}
		case '"':
			end, ok := skipString(doc, i)
			if !ok {
				return 0, false
			}
			i = end
		default:
			i++
		}
	}
	return 0, false
}

// closerOf returns the byte that closes the bracket open.
func closerOf(open byte) byte {
	switch open {
	case '{':
		return '}'
	case '(':
		return ')'
	}
	return ']'
}

const (
	blockQuote        = `"""`
	escapedBlockQuote = `\"""`
)

// skipString takes the index of a `"` and returns the index just past the
// string or block string it opens.
func skipString(doc string, i int) (int, bool) {
	if strings.HasPrefix(doc[i:], blockQuote) {
		for j := i + len(blockQuote); j < len(doc); {
			switch {
			case strings.HasPrefix(doc[j:], escapedBlockQuote):
				j += len(escapedBlockQuote)
			case strings.HasPrefix(doc[j:], blockQuote):
				return j + len(blockQuote), true
			default:
				j++
			}
		}
		return 0, false
	}
	for j := i + 1; j < len(doc); j++ {
		switch doc[j] {
		case '\\':
			j++
		case '"':
			return j + 1, true
		case '\n', '\r':
			return 0, false
		}
	}
	return 0, false
}

func isNameChar(b byte) bool {
	return b == '_' || ('a' <= b && b <= 'z') || ('A' <= b && b <= 'Z') || ('0' <= b && b <= '9')
}

// WrapProject returns a ProjectService that drops the board's snapshots after
// any call that can change what a board read would return.
//
// It is exported because not every caller has a whole forge.ForgeClient to hand
// to WrapClient. The IPC daemon builds services directly from an
// identity-scoped client, and needs the same interception under them — see
// internal/ipc's board service accessor (#848).
//
// A nil inner service yields nil so the caller's own nil check
// (`Forge.Project() == nil`) keeps working — several producers branch on it.
//
// **A project number of 0 means the caller could not name a board.** That is
// not an error and must not silently skip invalidation: `BoardItem` carries
// `BlockedBy`, so a blocked-by mutation issued against an unbound service still
// changes what a board read returns. Such a call invalidates every board rather
// than none — see invalidatingProject.invalidate.
func WrapProject(c *Cache, inner forge.ProjectService, owner string, project int) forge.ProjectService {
	if c == nil || inner == nil {
		return inner
	}
	return &invalidatingProject{ProjectService: inner, cache: c, owner: owner, project: project}
}

// invalidatingProject drops the board's snapshots after any call that can
// change what a board read would return.
//
// It embeds ProjectService rather than listing all ~25 methods, so read-only
// and schema-inspection calls pass straight through. The risk that buys — a
// mutating method added to the interface later would silently bypass
// invalidation — is not left to vigilance: TestEveryMutatingProjectMethodIsIntercepted
// enumerates the interface by reflection and fails when a method is neither
// overridden here nor named in the read-only allowlist.
type invalidatingProject struct {
	forge.ProjectService
	cache   *Cache
	owner   string
	project int
}

// invalidate is called after the inner call returns, on success OR failure. A
// failed mutation is exactly the case where the board's true state is least
// certain — the write may have landed before the error — so keeping a snapshot
// across it is the wrong bet.
// A project number of 0 is a service that was never bound to a board (the
// blocked-by verbs construct one that way, because a dependency edge is not a
// board concept). It still mutates a field board reads return, so the honest
// move is to drop everything: a cold cache costs one refetch, a confidently
// wrong one costs an operator acting on a board that has already changed.
func (p *invalidatingProject) invalidate() {
	invalidateBoard(p.cache, p.owner, p.project)
}

// invalidateBoard drops owner's board, or every board when project <= 0.
func invalidateBoard(c *Cache, owner string, project int) {
	if project <= 0 {
		c.InvalidateAll()
		return
	}
	c.Invalidate(owner, project)
}

func (p *invalidatingProject) AddItem(ctx context.Context, contentNodeID string) (string, error) {
	defer p.invalidate()
	return p.ProjectService.AddItem(ctx, contentNodeID)
}

func (p *invalidatingProject) AddIssueByNumber(ctx context.Context, owner, repo string, number int) (string, error) {
	defer p.invalidate()
	return p.ProjectService.AddIssueByNumber(ctx, owner, repo, number)
}

func (p *invalidatingProject) BulkAddIssues(ctx context.Context, owner, repo string, issues []forgetypes.Issue, afterAdd forgetypes.AfterAddFunc) forgetypes.BulkAddResult {
	defer p.invalidate()
	return p.ProjectService.BulkAddIssues(ctx, owner, repo, issues, afterAdd)
}

func (p *invalidatingProject) SyncStatus(ctx context.Context, owner, repo string, issueNumber int, status string) error {
	defer p.invalidate()
	return p.ProjectService.SyncStatus(ctx, owner, repo, issueNumber, status)
}

func (p *invalidatingProject) MoveStatus(ctx context.Context, owner, repo string, issueNumber int, newStatus string) error {
	defer p.invalidate()
	return p.ProjectService.MoveStatus(ctx, owner, repo, issueNumber, newStatus)
}

func (p *invalidatingProject) SyncIteration(ctx context.Context, owner, repo string, issueNumber int, iteration string) error {
	defer p.invalidate()
	return p.ProjectService.SyncIteration(ctx, owner, repo, issueNumber, iteration)
}

func (p *invalidatingProject) SetSingleSelectField(ctx context.Context, itemID, fieldName, optionName string) error {
	defer p.invalidate()
	return p.ProjectService.SetSingleSelectField(ctx, itemID, fieldName, optionName)
}

func (p *invalidatingProject) SetNumberField(ctx context.Context, itemID, fieldName string, value float64) error {
	defer p.invalidate()
	return p.ProjectService.SetNumberField(ctx, itemID, fieldName, value)
}

func (p *invalidatingProject) SetTextField(ctx context.Context, itemID, fieldName, value string) error {
	defer p.invalidate()
	return p.ProjectService.SetTextField(ctx, itemID, fieldName, value)
}

func (p *invalidatingProject) SetTextFieldOptional(ctx context.Context, itemID, fieldName, value string) error {
	defer p.invalidate()
	return p.ProjectService.SetTextFieldOptional(ctx, itemID, fieldName, value)
}

func (p *invalidatingProject) SetDateField(ctx context.Context, itemID, fieldName, dateValue string) error {
	defer p.invalidate()
	return p.ProjectService.SetDateField(ctx, itemID, fieldName, dateValue)
}

func (p *invalidatingProject) SetDateFieldOptional(ctx context.Context, itemID, fieldName, dateValue string) error {
	defer p.invalidate()
	return p.ProjectService.SetDateFieldOptional(ctx, itemID, fieldName, dateValue)
}

func (p *invalidatingProject) SetIterationField(ctx context.Context, itemID, fieldName, iterationTitle string) error {
	defer p.invalidate()
	return p.ProjectService.SetIterationField(ctx, itemID, fieldName, iterationTitle)
}

func (p *invalidatingProject) SetFields(ctx context.Context, owner, repo string, issueNumber int, fields map[string]string) error {
	defer p.invalidate()
	return p.ProjectService.SetFields(ctx, owner, repo, issueNumber, fields)
}

func (p *invalidatingProject) SetHours(ctx context.Context, owner, repo string, issueNumber int, hours float64) error {
	defer p.invalidate()
	return p.ProjectService.SetHours(ctx, owner, repo, issueNumber, hours)
}

func (p *invalidatingProject) SetDateFieldByNumber(ctx context.Context, owner, repo string, issueNumber int, fieldName, dateValue string) error {
	defer p.invalidate()
	return p.ProjectService.SetDateFieldByNumber(ctx, owner, repo, issueNumber, fieldName, dateValue)
}

func (p *invalidatingProject) SetEstimateFromLabels(ctx context.Context, owner, repo string, issueNumber int, labels []string, mapping map[string]float64) error {
	defer p.invalidate()
	return p.ProjectService.SetEstimateFromLabels(ctx, owner, repo, issueNumber, labels, mapping)
}

func (p *invalidatingProject) AddBlockedByNumber(ctx context.Context, blocked, blocker forge.IssueRef) error {
	defer p.invalidateEdge(blocked, blocker)
	return p.ProjectService.AddBlockedByNumber(ctx, blocked, blocker)
}

func (p *invalidatingProject) RemoveBlockedByNumber(ctx context.Context, blocked, blocker forge.IssueRef) error {
	defer p.invalidateEdge(blocked, blocker)
	return p.ProjectService.RemoveBlockedByNumber(ctx, blocked, blocker)
}

// invalidateEdge is invalidate for a blocked-by edge. The edge changes
// BlockedBy on the blocked issue's board item and Blocking on the blocker's.
// When the two ends are in different repositories (#1508) the blocker's item
// can sit on a board this service is not bound to, and which one is not
// knowable here, so every board is dropped.
func (p *invalidatingProject) invalidateEdge(blocked, blocker forge.IssueRef) {
	if !strings.EqualFold(blocked.Owner, blocker.Owner) || !strings.EqualFold(blocked.Repo, blocker.Repo) {
		p.cache.InvalidateAll()
		return
	}
	p.invalidate()
}

func (p *invalidatingProject) UpdateEpicEstimates(ctx context.Context, owner, repo string, epicNumber int) (float64, error) {
	defer p.invalidate()
	return p.ProjectService.UpdateEpicEstimates(ctx, owner, repo, epicNumber)
}

func (p *invalidatingProject) EnsureFields(ctx context.Context, schema forgetypes.FieldSchema) (*forgetypes.EnsureFieldsResult, error) {
	defer p.invalidate()
	return p.ProjectService.EnsureFields(ctx, schema)
}

func (p *invalidatingProject) DriftFix(ctx context.Context) ([]forgetypes.FieldDrift, error) {
	defer p.invalidate()
	return p.ProjectService.DriftFix(ctx)
}
