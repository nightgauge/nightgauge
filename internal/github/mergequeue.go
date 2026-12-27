package github

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"
)

// Merge-queue support (#2214).
//
// On a base branch whose ruleset requires GitHub's merge queue, a PR cannot be
// merged directly: GraphQL `mergePullRequest` is rejected, and `gh pr merge`
// silently ENQUEUES instead of merging. The PR only reaches MERGED once the
// merge group's required checks pass, which takes a full CI run; a failed
// group removes the PR from the queue and leaves it OPEN with no other signal.
//
// This file is the one implementation of "detect, enqueue, wait, classify".
// It is transport-agnostic: PRService drives it over the in-process GraphQL
// client and the deterministic pr-merge stage drives it over `gh api graphql`,
// so both paths classify a queue outcome identically.
//
// Enqueueing happens here, in deterministic Go. Agents stay barred from
// `gh pr merge --auto` (stage_gate.go, skill_anti_patterns.go): the queue is
// entered only by code that also waits for, and classifies, the outcome.

// GraphQLDoer executes one GraphQL document and returns the raw response body
// (`{"data": …, "errors": […]}`).
type GraphQLDoer func(ctx context.Context, query string, variables map[string]any) ([]byte, error)

// Merge-queue wait defaults. The budget is sized for a full CI run on the
// merge-group commit, not for eventual consistency: a queue wait that expires
// before CI does would report a failure on a PR that is about to merge.
const (
	DefaultMergeQueueWaitTimeout  = 90 * time.Minute
	DefaultMergeQueuePollInterval = 30 * time.Second
	// DefaultMergeQueueDequeueGrace is how many consecutive polls may show an
	// OPEN PR outside the queue, before its entry was ever observed, before
	// that is read as a removal. enqueuePullRequest returns the entry
	// synchronously, so this only absorbs read-after-write lag.
	DefaultMergeQueueDequeueGrace = 3
)

// mergeQueueDequeueConfirmPolls is how many consecutive polls must show an
// OPEN PR outside the queue, after its entry was observed, before that is read
// as a removal (#3219). GitHub records merged, closed and
// removed_from_merge_queue in the same second, yet the PR's state can still
// read OPEN for one read after the entry is gone; a single read would book a
// merged PR as dequeued. A removal with failed merge-group checks is reported
// on the first read by Wait, so only a check-less removal pays the extra poll.
const mergeQueueDequeueConfirmPolls = 2

// mergeQueueLandedWait is how long Wait keeps polling for MERGED once a
// check-less removal's merge-group commit is on the base branch (#3253). On PR
// #3526 the commit was already the base head and every merge-group check had
// passed, yet the PR read MERGED only 104 s after its entry was gone. The base
// branch's ancestry, not the PR's eventually consistent state, decides the
// outcome; this bound only gives the state a chance to catch up.
const mergeQueueLandedWait = 5 * time.Minute

// MergeableUnknown is GitHub's "I have not computed this yet" answer for a
// pull request's `mergeable` field. It is returned for the first seconds after
// a push or a PR creation.
const MergeableUnknown = "UNKNOWN"

// DefaultMergeabilityPolls / DefaultMergeabilityPollInterval bound the
// pr-merge stage's wait for GitHub to compute mergeability (#1933).
//
// Its own budget, deliberately short: mergeability resolves in seconds, unlike
// CI, which takes minutes and gets the far larger CI budget below. A long
// budget would delay the punt on a PR whose mergeability never resolves.
const (
	DefaultMergeabilityPolls        = 10
	DefaultMergeabilityPollInterval = 2 * time.Second
	// DefaultMergeabilityBackoffCap caps the doubling mergeability delay
	// (#2730). With DefaultMergeabilityPolls that budgets 2+4+8+16x7 =
	// 126 s. The old flat 20 s was shorter than GitHub takes to recompute after
	// the base branch moves, so the wait expired on a PR that had no problem.
	DefaultMergeabilityBackoffCap = 16 * time.Second
)

// MergeSettlePasses bounds how many CI waits one pr-merge Run may spend. A CI
// wait can end on UNKNOWN, and that verdict can land as pending CI again, so
// the two waits alternate; the bound stops a PR whose base keeps moving from
// holding the path indefinitely. A Run therefore spends at most
// MergeSettlePasses CI waits and MergeSettlePasses+1 mergeability waits, and
// config.ResolvePRMergeTimeout budgets exactly that (#3063), plus the waits of
// each branch update (MaxBranchUpdates).
const MergeSettlePasses = 3

// MaxBranchUpdates bounds how many times one pr-merge stage run merges the base
// into a PR that is only BEHIND it (#4362). Each update adds one CI wait and
// three mergeability-sized waits to the Run: one for the new head to appear and
// two around the extra CI wait.
const MaxBranchUpdates = 3

// MergeabilityWaitsPerUpdate is how many mergeability-sized waits one branch
// update can add to a Run (see MaxBranchUpdates).
const MergeabilityWaitsPerUpdate = 3

// MergeabilityWaitBudget is the longest one mergeability wait can sleep: the
// sum of the doubling, capped delays over DefaultMergeabilityPolls polls. It
// mirrors stages.(*DeterministicRunner).mergeabilityDelay, and a test in that
// package pins the two together (#2835).
func MergeabilityWaitBudget() time.Duration {
	var total time.Duration
	d := DefaultMergeabilityPollInterval
	for i := 0; i < DefaultMergeabilityPolls; i++ {
		total += min(d, DefaultMergeabilityBackoffCap)
		if d < DefaultMergeabilityBackoffCap {
			d *= 2
		}
	}
	return total
}

// DefaultCIPollInterval / DefaultCIPollMax are the CI-wait budget (#297):
// 30 × 30s = 15 min. The pr-merge stage waits on CI with it, and the merge
// queue's readiness wait (#2584) is bounded by the same total.
const (
	DefaultCIPollInterval = 30 * time.Second
	DefaultCIPollMax      = 30
)

// MergeQueueWaitOptions bounds WaitForMergeQueue. Zero fields take defaults.
type MergeQueueWaitOptions struct {
	Timeout      time.Duration
	PollInterval time.Duration
	DequeueGrace int
	// ReadyTimeout and ReadyPollInterval bound the pre-enqueue readiness wait
	// (#2584). ReadyTimeout defaults to DefaultCIPollInterval x
	// DefaultCIPollMax; ReadyPollInterval, the poll spacing once mergeability
	// is known, defaults to DefaultCIPollInterval. While mergeability is
	// UNKNOWN the wait polls at the shorter of it and
	// DefaultMergeabilityPollInterval.
	ReadyTimeout      time.Duration
	ReadyPollInterval time.Duration
	// OnQueued, when set, is called once per wait with the status of a PR
	// that reached the queue: after its enqueue succeeded, or on the first
	// poll that observes its entry (#2770). It never fires for a PR that left
	// OPEN, failed readiness or was never enqueued, so a caller timing the
	// queue wait starts its clock only once the queue owns the PR.
	OnQueued func(MergeQueueStatus)
	// OnPoll, when set, is called on every wait poll that observes the PR in
	// the queue (#2834). A non-nil return holds the merge: Wait dequeues the
	// PR and returns a MergeQueueHeld error whose Cause is the returned error.
	// When the dequeue itself fails the wait keeps polling and asks again, so
	// a group that merges meanwhile still reads MERGED.
	OnPoll func(ctx context.Context, st MergeQueueStatus) error
	// CheckSquashDefaults, when set, runs before an enqueue and reports
	// whether the repository's squash defaults are PR_TITLE/PR_BODY (#2728).
	// The queue takes no headline, so these defaults decide the squash subject
	// on the base branch. It reads only; it never changes repository settings.
	CheckSquashDefaults func(ctx context.Context) (prTitled bool, err error)
	// CreateCommit, when set, creates a commit object in owner/repo with the
	// given message, tree and parents and returns its OID (#2988). The guard
	// uses it to collapse a WIP-carrying PR to one commit (#3124); the commit is then moved onto the
	// PR head branch by compare-and-swap. It writes the PR branch only, never
	// repository settings. Nil keeps the refusal.
	CreateCommit func(ctx context.Context, owner, repo, message, tree string, parents []string) (oid string, err error)
	// MergeBase, when set, returns the merge base of base and head in
	// owner/repo, read from the REST compare endpoint's merge_base_commit
	// (#4099). The guard collapses a WIP-carrying PR with one merge commit
	// onto it. It reads only. Nil keeps the refusal for merge histories.
	MergeBase func(ctx context.Context, owner, repo, base, head string) (sha string, err error)
}

// onQueuedOnce wraps o.OnQueued so it fires at most once.
func (o MergeQueueWaitOptions) onQueuedOnce() MergeQueueWaitOptions {
	if o.OnQueued == nil {
		return o
	}
	fire, fired := o.OnQueued, false
	o.OnQueued = func(st MergeQueueStatus) {
		if !fired {
			fired = true
			fire(st)
		}
	}
	return o
}

func (o MergeQueueWaitOptions) withDefaults() MergeQueueWaitOptions {
	if o.Timeout <= 0 {
		o.Timeout = DefaultMergeQueueWaitTimeout
	}
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultMergeQueuePollInterval
	}
	if o.DequeueGrace <= 0 {
		o.DequeueGrace = DefaultMergeQueueDequeueGrace
	}
	if o.ReadyTimeout <= 0 {
		o.ReadyTimeout = DefaultCIPollInterval * DefaultCIPollMax
	}
	if o.ReadyPollInterval <= 0 {
		o.ReadyPollInterval = DefaultCIPollInterval
	}
	return o
}

// MergeQueueStatus is one observation of a PR's merge-queue position.
type MergeQueueStatus struct {
	PRID    string
	Number  int
	State   string // OPEN | MERGED | CLOSED
	BaseRef string
	// QueueRequired is true when the PR's base branch has a merge queue
	// (PullRequest.isMergeQueueEnabled). A direct merge is then rejected.
	QueueRequired  bool
	InQueue        bool
	MergeCommitOID string
	// EntryState is the MergeQueueEntryState (QUEUED, AWAITING_CHECKS,
	// MERGEABLE, UNMERGEABLE, LOCKED) while the PR has an entry, else "".
	EntryState    string
	EntryPosition int
	// EntryHeadOID is the merge-group commit the queue is testing. Kept after
	// the entry disappears so the failing checks can still be fetched.
	EntryHeadOID string
	// Mergeable is the PR's mergeability (MERGEABLE, CONFLICTING, UNKNOWN),
	// MergeStateStatus its merge state (CLEAN, BLOCKED, …), HeadOID its head
	// commit, and ChecksState the head commit's check rollup state (SUCCESS,
	// PENDING, FAILURE, …; "" when no check has been created).
	Mergeable        string
	MergeStateStatus string
	HeadOID          string
	ChecksState      string
	// LandedOnBase is true when the merge-group commit (EntryHeadOID) is on
	// the base branch though the PR has not yet read MERGED (#3253). The
	// merge happened; MergeCommitOID then names the merge-group commit.
	LandedOnBase bool
}

// Merge-queue failure kinds carried on MergeQueueError.
const (
	MergeQueueDequeued    = "dequeued"
	MergeQueueUnmergeable = "unmergeable"
	MergeQueueClosed      = "closed"
	MergeQueueTimeout     = "timeout"
	// MergeQueueNotReady: the PR never became ready to enqueue (mergeability
	// or its checks still pending) within the readiness budget (#2584).
	MergeQueueNotReady = "not_ready"
	// MergeQueueChecksFailed: the PR's own checks are red, so it was not
	// enqueued (#2584).
	MergeQueueChecksFailed = "checks_failed"
	// MergeQueueSquashDefaults: the repository's squash defaults are not
	// PR_TITLE/PR_BODY (or could not be read) and the PR carries a WIP-preservation commit
	// that could not be collapsed, so it was not enqueued (#2728, #3124).
	MergeQueueSquashDefaults = "squash_defaults"
	// MergeQueueHeld: the wait's OnPoll hook held the merge and the PR was
	// dequeued (#2834). The hook's reason is the error's Cause.
	MergeQueueHeld = "held"
)

// MergeQueueError is the classified failure of a queued merge. It names the
// failing merge-group checks, when they could be read, so the pipeline's
// CI-failure handling and retro have something concrete to act on.
type MergeQueueError struct {
	PRNumber     int
	Kind         string
	EntryHeadOID string
	FailedChecks []string
	// FailedJobs carries the GitHub Actions job behind each failed CheckRun in
	// FailedChecks, when the rollup exposed its job and run ids (#3198).
	// StatusContext failures have no job and never appear here.
	FailedJobs []MergeGroupJob
	Cause      error
	// Detail qualifies a MergeQueueNotReady error: what was still pending.
	Detail string
}

func (e *MergeQueueError) Error() string {
	var b strings.Builder
	switch e.Kind {
	case MergeQueueNotReady:
		fmt.Fprintf(&b, "merge queue: PR #%d not ready to enqueue", e.PRNumber)
		if e.Detail != "" {
			fmt.Fprintf(&b, " (%s)", e.Detail)
		}
	case MergeQueueChecksFailed:
		fmt.Fprintf(&b, "merge queue: PR #%d checks failed; not enqueued", e.PRNumber)
	case MergeQueueSquashDefaults:
		fmt.Fprintf(&b, "merge queue: PR #%d carries a WIP-preservation commit that could not be collapsed and the "+
			"repository squash defaults are not PR_TITLE/PR_BODY; not enqueued (an admin sets squash_merge_commit_title=PR_TITLE and "+
			"squash_merge_commit_message=PR_BODY: gh api -X PATCH repos/{owner}/{repo} "+
			"-f squash_merge_commit_title=PR_TITLE -f squash_merge_commit_message=PR_BODY)", e.PRNumber)
	case MergeQueueHeld:
		fmt.Fprintf(&b, "merge queue: PR #%d held and dequeued", e.PRNumber)
	case MergeQueueTimeout:
		fmt.Fprintf(&b, "merge queue: PR #%d not merged before the queue wait budget expired", e.PRNumber)
	case MergeQueueClosed:
		fmt.Fprintf(&b, "merge queue: PR #%d was closed while queued", e.PRNumber)
	case MergeQueueUnmergeable:
		fmt.Fprintf(&b, "merge queue: PR #%d merge group is unmergeable", e.PRNumber)
	default:
		fmt.Fprintf(&b, "merge queue: PR #%d was removed from the queue", e.PRNumber)
	}
	if e.EntryHeadOID != "" && e.Kind != MergeQueueChecksFailed {
		fmt.Fprintf(&b, " (merge-group commit %s)", shortOID(e.EntryHeadOID))
	}
	if len(e.FailedChecks) > 0 {
		label := "merge-group checks"
		if e.Kind == MergeQueueChecksFailed {
			label = "checks"
		}
		// %q each name (#4288): a check name is PR-authored, and ReasonHead
		// trusts only the text before the first double quote.
		quoted := make([]string, len(e.FailedChecks))
		for i, c := range e.FailedChecks {
			quoted[i] = fmt.Sprintf("%q", c)
		}
		fmt.Fprintf(&b, "; failed %s: %s", label, strings.Join(quoted, ", "))
	}
	if e.Cause != nil {
		fmt.Fprintf(&b, ": %v", e.Cause)
	}
	return b.String()
}

func (e *MergeQueueError) Unwrap() error { return e.Cause }

// MergeGroupJob identifies the GitHub Actions job behind one failed
// merge-group CheckRun (#3198). JobID is the CheckRun's databaseId, which is
// the Actions job id; RunID is its workflow run's databaseId (0 when the
// check suite has no workflow run).
type MergeGroupJob struct {
	Name  string
	JobID int64
	RunID int64
}

func shortOID(oid string) string {
	if len(oid) > 12 {
		return oid[:12]
	}
	return oid
}

// MergeQueue drives the detect/enqueue/wait cycle over a GraphQLDoer.
type MergeQueue struct {
	do    GraphQLDoer
	sleep func(ctx context.Context, d time.Duration) error
	now   func() time.Time
}

// NewMergeQueue builds a MergeQueue over the given transport.
func NewMergeQueue(do GraphQLDoer) *MergeQueue {
	return &MergeQueue{do: do, sleep: sleepCtx, now: time.Now}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

const mergeQueuePRFields = `id number state baseRefName isMergeQueueEnabled isInMergeQueue
mergeable mergeStateStatus headRefOid
commits(last: 1) { nodes { commit { statusCheckRollup { state } } } }
mergeCommit { oid }
mergeQueueEntry { state position headCommit { oid } }`

const mergeQueueStatusByIDQuery = `query($id: ID!) { node(id: $id) { ... on PullRequest { ` + mergeQueuePRFields + ` } } }`

const mergeQueueStatusByNumberQuery = `query($owner: String!, $repo: String!, $number: Int!) { repository(owner: $owner, name: $repo) { pullRequest(number: $number) { ` + mergeQueuePRFields + ` } } }`

const dequeuePullRequestMutation = `mutation($id: ID!) { dequeuePullRequest(input: {id: $id}) { mergeQueueEntry { state } } }`

const enqueuePullRequestMutation = `mutation($id: ID!) { enqueuePullRequest(input: {pullRequestId: $id}) { mergeQueueEntry { state position } } }`

const mergeGroupChecksQuery = `query($id: ID!, $oid: GitObjectID!) { node(id: $id) { ... on PullRequest { baseRepository { object(oid: $oid) { ... on Commit { statusCheckRollup { contexts(first: 100) { nodes { __typename ... on CheckRun { name status conclusion databaseId checkSuite { workflowRun { databaseId } } } ... on StatusContext { context state } } } } } } } } } }`

// mergeGroupCompareQuery compares the PR's base branch with a merge-group
// commit (#3253). Comparison status is base...oid: IDENTICAL or BEHIND means
// oid is the base head or one of its ancestors, that is, it landed.
const mergeGroupCompareQuery = `query($id: ID!, $oid: String!) { node(id: $id) { ... on PullRequest { baseRef { compare(headRef: $oid) { status } } } } }`

type mqPRNode struct {
	ID                  string `json:"id"`
	Number              int    `json:"number"`
	State               string `json:"state"`
	BaseRefName         string `json:"baseRefName"`
	IsMergeQueueEnabled bool   `json:"isMergeQueueEnabled"`
	IsInMergeQueue      bool   `json:"isInMergeQueue"`
	Mergeable           string `json:"mergeable"`
	MergeStateStatus    string `json:"mergeStateStatus"`
	HeadRefOID          string `json:"headRefOid"`
	Commits             *struct {
		Nodes []struct {
			Commit struct {
				StatusCheckRollup *struct {
					State string `json:"state"`
				} `json:"statusCheckRollup"`
			} `json:"commit"`
		} `json:"nodes"`
	} `json:"commits"`
	MergeCommit *struct {
		OID string `json:"oid"`
	} `json:"mergeCommit"`
	MergeQueueEntry *struct {
		State      string `json:"state"`
		Position   int    `json:"position"`
		HeadCommit *struct {
			OID string `json:"oid"`
		} `json:"headCommit"`
	} `json:"mergeQueueEntry"`
}

func (n *mqPRNode) status() MergeQueueStatus {
	st := MergeQueueStatus{
		PRID:          n.ID,
		Number:        n.Number,
		State:         n.State,
		BaseRef:       n.BaseRefName,
		QueueRequired: n.IsMergeQueueEnabled,
		InQueue:       n.IsInMergeQueue,

		Mergeable:        n.Mergeable,
		MergeStateStatus: n.MergeStateStatus,
		HeadOID:          n.HeadRefOID,
	}
	if n.Commits != nil && len(n.Commits.Nodes) > 0 {
		if r := n.Commits.Nodes[len(n.Commits.Nodes)-1].Commit.StatusCheckRollup; r != nil {
			st.ChecksState = r.State
		}
	}
	if n.MergeCommit != nil {
		st.MergeCommitOID = n.MergeCommit.OID
	}
	if e := n.MergeQueueEntry; e != nil {
		st.InQueue = true
		st.EntryState = e.State
		st.EntryPosition = e.Position
		if e.HeadCommit != nil {
			st.EntryHeadOID = e.HeadCommit.OID
		}
	}
	return st
}

// decodeGraphQL unwraps a GraphQL response body into out, turning a non-empty
// `errors` array into an error.
func decodeGraphQL(body []byte, out any) error {
	var resp struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return fmt.Errorf("decode graphql response: %w", err)
	}
	if len(resp.Errors) > 0 {
		msgs := make([]string, 0, len(resp.Errors))
		for _, e := range resp.Errors {
			msgs = append(msgs, e.Message)
		}
		return fmt.Errorf("graphql: %s", strings.Join(msgs, "; "))
	}
	if len(resp.Data) == 0 || string(resp.Data) == "null" {
		return errors.New("graphql: empty data")
	}
	return json.Unmarshal(resp.Data, out)
}

// StatusByID reads the queue status of the PR with the given node ID.
func (q *MergeQueue) StatusByID(ctx context.Context, prID string) (MergeQueueStatus, error) {
	body, err := q.do(ctx, mergeQueueStatusByIDQuery, map[string]any{"id": prID})
	if err != nil {
		return MergeQueueStatus{}, fmt.Errorf("merge queue status: %w", err)
	}
	var data struct {
		Node *mqPRNode `json:"node"`
	}
	if err := decodeGraphQL(body, &data); err != nil {
		return MergeQueueStatus{}, fmt.Errorf("merge queue status: %w", err)
	}
	if data.Node == nil || data.Node.ID == "" {
		return MergeQueueStatus{}, fmt.Errorf("merge queue status: pull request %s not found", prID)
	}
	return data.Node.status(), nil
}

// StatusByNumber reads the queue status of owner/repo#number. The gh
// transport accepts the literal placeholders "{owner}" and "{repo}", which
// `gh api` resolves from the working directory's repository.
func (q *MergeQueue) StatusByNumber(ctx context.Context, owner, repo string, number int) (MergeQueueStatus, error) {
	body, err := q.do(ctx, mergeQueueStatusByNumberQuery, map[string]any{"owner": owner, "repo": repo, "number": number})
	if err != nil {
		return MergeQueueStatus{}, fmt.Errorf("merge queue status: %w", err)
	}
	var data struct {
		Repository *struct {
			PullRequest *mqPRNode `json:"pullRequest"`
		} `json:"repository"`
	}
	if err := decodeGraphQL(body, &data); err != nil {
		return MergeQueueStatus{}, fmt.Errorf("merge queue status: %w", err)
	}
	if data.Repository == nil || data.Repository.PullRequest == nil {
		return MergeQueueStatus{}, fmt.Errorf("merge queue status: pull request #%d not found", number)
	}
	return data.Repository.PullRequest.status(), nil
}

// Enqueue adds the PR to its base branch's merge queue.
func (q *MergeQueue) Enqueue(ctx context.Context, prID string) error {
	body, err := q.do(ctx, enqueuePullRequestMutation, map[string]any{"id": prID})
	if err != nil {
		return fmt.Errorf("enqueue pull request: %w", err)
	}
	var data struct {
		EnqueuePullRequest *struct{} `json:"enqueuePullRequest"`
	}
	if err := decodeGraphQL(body, &data); err != nil {
		return fmt.Errorf("enqueue pull request: %w", err)
	}
	return nil
}

// Dequeue removes the PR from its base branch's merge queue (#2834).
func (q *MergeQueue) Dequeue(ctx context.Context, prID string) error {
	body, err := q.do(ctx, dequeuePullRequestMutation, map[string]any{"id": prID})
	if err != nil {
		return fmt.Errorf("dequeue pull request: %w", err)
	}
	var data struct {
		DequeuePullRequest *struct{} `json:"dequeuePullRequest"`
	}
	if err := decodeGraphQL(body, &data); err != nil {
		return fmt.Errorf("dequeue pull request: %w", err)
	}
	return nil
}

// ErrEnqueueRetriesExhausted marks an enqueue that still failed transiently
// after every retry (#2729). pr-merge maps only this error to the non-fault
// merge_queue_enqueue_failed kind; a permanent rejection keeps its own path.
var ErrEnqueueRetriesExhausted = errors.New("enqueue retries exhausted")

// maxEnqueueRetries bounds the retries of a transient enqueue failure (#2729).
const maxEnqueueRetries = 3

// enqueueRetryBase is the first backoff delay; each retry doubles it.
const enqueueRetryBase = 2 * time.Second

// isTransientForgeErr reports whether err is a forge-side hiccup worth
// retrying: a gateway status, GitHub's generic GraphQL failure, or a dropped
// connection. Rate limits are excluded (the client and pr-merge handle them),
// as is the not-ready rejection (#2584 waits for readiness instead).
func isTransientForgeErr(err error) bool {
	if err == nil || isRateLimited(err) {
		return false
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, enqueueNotReadyMessage) {
		return false
	}
	for _, s := range []string{
		"502", "503", "504", "bad gateway", "service unavailable", "gateway timeout",
		"something went wrong while executing your query",
		"timeout", "timed out", "connection reset", "connection refused", "eof",
	} {
		if strings.Contains(msg, s) {
			return true
		}
	}
	return false
}

// enqueueRetrying enqueues st's PR, retrying a transient failure with
// exponential backoff (#2729). Before each retry it re-reads the PR: a write
// can land behind a dropped response, so a PR already queued or merged counts
// as enqueued and no second mutation is sent.
func (q *MergeQueue) enqueueRetrying(ctx context.Context, st MergeQueueStatus) error {
	err := q.Enqueue(ctx, st.PRID)
	delay := enqueueRetryBase
	for attempt := 1; err != nil && isTransientForgeErr(err) && attempt <= maxEnqueueRetries; attempt++ {
		log.Printf("merge queue: transient enqueue failure for PR #%d (attempt %d/%d), retrying in %s: %v",
			st.Number, attempt, maxEnqueueRetries+1, delay, err)
		if serr := q.sleep(ctx, delay); serr != nil {
			return err
		}
		delay *= 2
		if cur, serr := q.StatusByID(ctx, st.PRID); serr == nil && (cur.InQueue || cur.State == "MERGED") {
			return nil
		}
		err = q.Enqueue(ctx, st.PRID)
		if err != nil && attempt == maxEnqueueRetries && isTransientForgeErr(err) {
			return fmt.Errorf("enqueue pull request: failed after %d attempts: %w: %w", maxEnqueueRetries+1, ErrEnqueueRetriesExhausted, err)
		}
	}
	return err
}

// enqueueNotReadyMessage is GitHub's rejection of an enqueue issued before
// the PR's mergeability was computed (#2584).
const enqueueNotReadyMessage = "mergeability check has not yet completed"

// ClassifyEnqueueReadiness reports whether a PR may be enqueued now. When it
// may not, kind names a terminal failure (MergeQueueUnmergeable,
// MergeQueueChecksFailed), or is "" while mergeability or checks are pending.
// A PR with no checks at all is ready only when GitHub reports it CLEAN: a
// missing rollup is otherwise read as checks not created yet (#1027).
//
// A green PR that is BEHIND is ready: the queue tests it on top of its base.
// pr-merge relies on this to skip the branch update for such a PR (#4366).
func ClassifyEnqueueReadiness(st MergeQueueStatus) (ready bool, kind string) {
	switch st.Mergeable {
	case MergeableUnknown, "":
		return false, ""
	case "CONFLICTING":
		return false, MergeQueueUnmergeable
	}
	switch st.ChecksState {
	case "FAILURE", "ERROR":
		return false, MergeQueueChecksFailed
	case "SUCCESS":
		return st.Mergeable == "MERGEABLE", ""
	case "":
		return st.Mergeable == "MERGEABLE" && st.MergeStateStatus == "CLEAN", ""
	}
	return false, ""
}

// WaitReady polls the PR until it may be enqueued (returns its status), its
// checks fail or it conflicts (*MergeQueueError with MergeQueueChecksFailed or
// MergeQueueUnmergeable), or the readiness budget expires (MergeQueueNotReady).
// A PR that leaves OPEN or enters the queue meanwhile is returned as is.
// initial is checked first, so a ready PR costs no extra read.
func (q *MergeQueue) WaitReady(ctx context.Context, initial MergeQueueStatus, opts MergeQueueWaitOptions) (MergeQueueStatus, error) {
	opts = opts.withDefaults()
	deadline := q.now().Add(opts.ReadyTimeout)
	st := initial
	for {
		if st.State != "OPEN" || st.InQueue {
			return st, nil
		}
		ready, kind := ClassifyEnqueueReadiness(st)
		if ready {
			return st, nil
		}
		if kind != "" {
			e := &MergeQueueError{PRNumber: st.Number, Kind: kind}
			if kind == MergeQueueChecksFailed && st.HeadOID != "" {
				failed, err := q.FailedMergeGroupChecks(ctx, st.PRID, st.HeadOID)
				if err != nil {
					log.Printf("merge queue: could not read checks for PR #%d at %s: %v", st.Number, shortOID(st.HeadOID), err)
				}
				e.FailedChecks = failed
			}
			return st, e
		}
		interval := opts.ReadyPollInterval
		if (st.Mergeable == MergeableUnknown || st.Mergeable == "") && DefaultMergeabilityPollInterval < interval {
			interval = DefaultMergeabilityPollInterval
		}
		if !q.now().Add(interval).Before(deadline) {
			return st, &MergeQueueError{PRNumber: st.Number, Kind: MergeQueueNotReady, Detail: notReadyDetail(st)}
		}
		if err := q.sleep(ctx, interval); err != nil {
			return st, &MergeQueueError{PRNumber: st.Number, Kind: MergeQueueNotReady, Detail: notReadyDetail(st), Cause: err}
		}
		next, err := q.StatusByID(ctx, st.PRID)
		if err != nil {
			if isRateLimited(err) || ctx.Err() != nil {
				return st, err
			}
			continue
		}
		st = next
	}
}

func notReadyDetail(st MergeQueueStatus) string {
	if st.Mergeable == MergeableUnknown || st.Mergeable == "" {
		return "mergeability not yet computed"
	}
	if st.ChecksState == "" {
		return "no checks reported yet"
	}
	return "checks " + strings.ToLower(st.ChecksState)
}

// MergeGroupOnBase reports whether the merge-group commit oid is on the PR's
// base branch: the base head or one of its ancestors (#3253). A read error or
// a missing base ref returns false with the error, so a caller that cannot
// decide keeps treating the removal as a dequeue.
func (q *MergeQueue) MergeGroupOnBase(ctx context.Context, prID, oid string) (bool, error) {
	body, err := q.do(ctx, mergeGroupCompareQuery, map[string]any{"id": prID, "oid": oid})
	if err != nil {
		return false, fmt.Errorf("merge-group compare: %w", err)
	}
	var data struct {
		Node *struct {
			BaseRef *struct {
				Compare *struct {
					Status string `json:"status"`
				} `json:"compare"`
			} `json:"baseRef"`
		} `json:"node"`
	}
	if err := decodeGraphQL(body, &data); err != nil {
		return false, fmt.Errorf("merge-group compare: %w", err)
	}
	if data.Node == nil || data.Node.BaseRef == nil || data.Node.BaseRef.Compare == nil {
		return false, fmt.Errorf("merge-group compare: no base ref comparison for %s", shortOID(oid))
	}
	switch data.Node.BaseRef.Compare.Status {
	case "IDENTICAL", "BEHIND":
		return true, nil
	}
	return false, nil
}

// FailedMergeGroupChecks returns the names of the checks that failed on the
// merge-group commit oid, sorted. Pending and passing checks are omitted.
func (q *MergeQueue) FailedMergeGroupChecks(ctx context.Context, prID, oid string) ([]string, error) {
	names, _, err := q.failedMergeGroupContexts(ctx, prID, oid)
	return names, err
}

// failedMergeGroupContexts returns the sorted names of the failed checks on
// oid and, for each failed CheckRun that carries a job id, its Actions job.
func (q *MergeQueue) failedMergeGroupContexts(ctx context.Context, prID, oid string) ([]string, []MergeGroupJob, error) {
	body, err := q.do(ctx, mergeGroupChecksQuery, map[string]any{"id": prID, "oid": oid})
	if err != nil {
		return nil, nil, fmt.Errorf("merge-group checks: %w", err)
	}
	var data struct {
		Node *struct {
			BaseRepository *struct {
				Object *struct {
					StatusCheckRollup *struct {
						Contexts struct {
							Nodes []struct {
								Typename   string `json:"__typename"`
								Name       string `json:"name"`
								Conclusion string `json:"conclusion"`
								DatabaseID int64  `json:"databaseId"`
								CheckSuite *struct {
									WorkflowRun *struct {
										DatabaseID int64 `json:"databaseId"`
									} `json:"workflowRun"`
								} `json:"checkSuite"`
								Context string `json:"context"`
								State   string `json:"state"`
							} `json:"nodes"`
						} `json:"contexts"`
					} `json:"statusCheckRollup"`
				} `json:"object"`
			} `json:"baseRepository"`
		} `json:"node"`
	}
	if err := decodeGraphQL(body, &data); err != nil {
		return nil, nil, fmt.Errorf("merge-group checks: %w", err)
	}
	if data.Node == nil || data.Node.BaseRepository == nil || data.Node.BaseRepository.Object == nil ||
		data.Node.BaseRepository.Object.StatusCheckRollup == nil {
		return nil, nil, nil
	}
	var failed []string
	var jobs []MergeGroupJob
	for _, n := range data.Node.BaseRepository.Object.StatusCheckRollup.Contexts.Nodes {
		switch n.Typename {
		case "CheckRun":
			switch n.Conclusion {
			case "FAILURE", "TIMED_OUT", "CANCELLED", "ACTION_REQUIRED", "STARTUP_FAILURE":
				failed = append(failed, n.Name)
				if n.DatabaseID > 0 {
					job := MergeGroupJob{Name: n.Name, JobID: n.DatabaseID}
					if n.CheckSuite != nil && n.CheckSuite.WorkflowRun != nil {
						job.RunID = n.CheckSuite.WorkflowRun.DatabaseID
					}
					jobs = append(jobs, job)
				}
			}
		case "StatusContext":
			if n.State == "FAILURE" || n.State == "ERROR" {
				failed = append(failed, n.Context)
			}
		}
	}
	sort.Strings(failed)
	sort.Slice(jobs, func(i, j int) bool { return jobs[i].Name < jobs[j].Name })
	return failed, jobs, nil
}

// MergeQueueOutcome is the pure classification of one queue observation.
type MergeQueueOutcome int

const (
	MergeQueuePending MergeQueueOutcome = iota
	MergeQueueMerged
	MergeQueueFailed
)

// ClassifyMergeQueue maps one observation to an outcome. absentPolls is the
// number of consecutive polls (including this one) that saw the PR OPEN and
// outside the queue; seenEntry is whether an entry was ever observed. A
// removal after an entry was seen needs mergeQueueDequeueConfirmPolls absent
// reads (#3219); before one was seen it needs grace.
//
// An UNMERGEABLE entry is terminal only when the PR itself reads CONFLICTING
// (#2611). On a still-mergeable PR it means the entry is blocked behind an
// entry ahead (or the read is stale), so it stays pending and Wait handles it.
func ClassifyMergeQueue(st MergeQueueStatus, seenEntry bool, absentPolls, grace int) (MergeQueueOutcome, string) {
	switch st.State {
	case "MERGED":
		return MergeQueueMerged, ""
	case "CLOSED":
		return MergeQueueFailed, MergeQueueClosed
	}
	if st.EntryState == "UNMERGEABLE" {
		if st.Mergeable == "CONFLICTING" {
			return MergeQueueFailed, MergeQueueUnmergeable
		}
		return MergeQueuePending, ""
	}
	if st.InQueue {
		return MergeQueuePending, ""
	}
	if (seenEntry && absentPolls >= mergeQueueDequeueConfirmPolls) || absentPolls >= grace {
		return MergeQueueFailed, MergeQueueDequeued
	}
	return MergeQueuePending, ""
}

// Wait polls the PR until it is MERGED (returns the final status) or the
// queue outcome is a failure / the budget expires (returns *MergeQueueError).
// initial may carry the status observed before the wait (its entry head is
// remembered); pass a zero value when there is none. Rate-limit errors are
// returned immediately; other read errors are retried until the budget ends.
//
// An entry last seen UNMERGEABLE on a non-conflicting PR is waited out
// (#2611): when GitHub removes it, a CONFLICTING PR fails with
// MergeQueueUnmergeable, a MERGEABLE PR is re-enqueued, and an UNKNOWN one
// stays pending. The deadline bounds the whole wait.
//
// A check-less removal whose merge-group commit is on the base branch is a
// merge, not a dequeue (#3253): Wait keeps polling up to mergeQueueLandedWait
// for MERGED and then returns the status with LandedOnBase and a nil error.
func (q *MergeQueue) Wait(ctx context.Context, prID string, initial MergeQueueStatus, opts MergeQueueWaitOptions) (MergeQueueStatus, error) {
	opts = opts.withDefaults().onQueuedOnce()
	deadline := q.now().Add(opts.Timeout)
	last := initial
	seenEntry := initial.InQueue
	if initial.InQueue && opts.OnQueued != nil {
		opts.OnQueued(initial)
	}
	headOID := initial.EntryHeadOID
	absent := 0
	blockedUnmergeable := false
	var lastErr error
	// onBaseOID is the merge-group commit found on the base branch; landedSince
	// is when that was first seen. A commit on the base cannot leave it without
	// a force push, so the compare is not repeated for the same commit.
	onBaseOID := ""
	var landedSince time.Time
	landed := func(st MergeQueueStatus) MergeQueueStatus {
		st.LandedOnBase = true
		st.MergeCommitOID = onBaseOID
		st.EntryHeadOID = onBaseOID
		log.Printf("merge queue: PR #%d reads %s outside the queue, but merge-group commit %s is on %s; booking the merge",
			st.Number, st.State, shortOID(onBaseOID), st.BaseRef)
		return st
	}
	for {
		st, err := q.StatusByID(ctx, prID)
		if err != nil {
			if isRateLimited(err) || ctx.Err() != nil {
				return last, err
			}
			lastErr = err
		} else {
			lastErr = nil
			last = st
			if st.EntryHeadOID != "" {
				headOID = st.EntryHeadOID
			}
			if !st.InQueue && st.State == "OPEN" && blockedUnmergeable {
				switch st.Mergeable {
				case "CONFLICTING":
					return st, q.failure(ctx, prID, st.Number, MergeQueueUnmergeable, headOID, nil)
				case "MERGEABLE":
					if err := q.Enqueue(ctx, prID); err != nil {
						if isRateLimited(err) {
							return st, err
						}
						log.Printf("merge queue: re-enqueue of PR #%d failed, retrying next poll: %v", st.Number, err)
					} else {
						seenEntry = false
						absent = 0
						blockedUnmergeable = false
					}
				}
			} else {
				if st.InQueue {
					if opts.OnQueued != nil {
						opts.OnQueued(st)
					}
					seenEntry = true
					absent = 0
					// Back in the queue: a re-queue, not a merge.
					landedSince = time.Time{}
					blockedUnmergeable = st.EntryState == "UNMERGEABLE" && st.Mergeable != "CONFLICTING"
					if opts.OnPoll != nil {
						if hold := opts.OnPoll(ctx, st); hold != nil {
							derr := q.Dequeue(ctx, prID)
							if derr == nil {
								return st, &MergeQueueError{PRNumber: st.Number, Kind: MergeQueueHeld, EntryHeadOID: headOID, Cause: hold}
							}
							if isRateLimited(derr) {
								return st, derr
							}
							log.Printf("merge queue: dequeue of held PR #%d failed, asking again next poll: %v", st.Number, derr)
						}
					}
				} else if st.State == "OPEN" {
					absent++
					// A removal for failed merge-group checks is real: report it now
					// rather than waiting out the dequeue confirmation (#3219).
					if seenEntry && absent == 1 && headOID != "" {
						failed, jobs, ferr := q.failedMergeGroupContexts(ctx, prID, headOID)
						if ferr != nil {
							log.Printf("merge queue: could not read merge-group checks for PR #%d at %s: %v", st.Number, shortOID(headOID), ferr)
						} else if len(failed) > 0 {
							return st, &MergeQueueError{PRNumber: st.Number, Kind: MergeQueueDequeued,
								EntryHeadOID: headOID, FailedChecks: failed, FailedJobs: jobs}
						}
					}
				}
				outcome, kind := ClassifyMergeQueue(st, seenEntry, absent, opts.DequeueGrace)
				if outcome == MergeQueueFailed && kind == MergeQueueDequeued && seenEntry && headOID != "" &&
					q.mergeGroupLanded(ctx, prID, st.Number, headOID, &onBaseOID) {
					if landedSince.IsZero() {
						landedSince = q.now()
					}
					if !q.now().Before(landedSince.Add(mergeQueueLandedWait)) {
						return landed(st), nil
					}
					outcome = MergeQueuePending
				}
				switch outcome {
				case MergeQueueMerged:
					return st, nil
				case MergeQueueFailed:
					return st, q.failure(ctx, prID, st.Number, kind, headOID, nil)
				}
			}
		}
		if !q.now().Add(opts.PollInterval).Before(deadline) {
			if !landedSince.IsZero() {
				return landed(last), nil
			}
			return last, q.failure(ctx, prID, last.Number, MergeQueueTimeout, headOID, lastErr)
		}
		if err := q.sleep(ctx, opts.PollInterval); err != nil {
			return last, &MergeQueueError{PRNumber: last.Number, Kind: MergeQueueTimeout, EntryHeadOID: headOID, Cause: err}
		}
	}
}

// mergeGroupLanded reports whether oid is on the PR's base branch, recording
// it in *onBaseOID once it is. A read error is logged and reads as not landed,
// which keeps the dequeue verdict.
func (q *MergeQueue) mergeGroupLanded(ctx context.Context, prID string, number int, oid string, onBaseOID *string) bool {
	if *onBaseOID == oid {
		return true
	}
	on, err := q.MergeGroupOnBase(ctx, prID, oid)
	if err != nil {
		log.Printf("merge queue: could not compare merge-group commit %s of PR #%d with its base: %v", shortOID(oid), number, err)
		return false
	}
	if on {
		*onBaseOID = oid
	}
	return on
}

func (q *MergeQueue) failure(ctx context.Context, prID string, number int, kind, headOID string, cause error) error {
	e := &MergeQueueError{PRNumber: number, Kind: kind, EntryHeadOID: headOID, Cause: cause}
	if headOID != "" && kind != MergeQueueTimeout {
		failed, jobs, err := q.failedMergeGroupContexts(ctx, prID, headOID)
		if err != nil {
			log.Printf("merge queue: could not read merge-group checks for PR #%d at %s: %v", number, shortOID(headOID), err)
		}
		e.FailedChecks = failed
		e.FailedJobs = jobs
	}
	return e
}

// collapsedReady re-reads a PR whose head was collapsed to oid until the PR
// reports oid as its head, waits for it to be ready again and re-runs the
// squash guard once (#2988). GitHub syncs a PR's head after a ref move
// asynchronously; guarding or waiting on the stale head would retry a collapse
// whose compare-and-swap must fail, or accept the old head's checks.
func (q *MergeQueue) collapsedReady(ctx context.Context, status MergeQueueStatus, oid string, opts MergeQueueWaitOptions) (MergeQueueStatus, error) {
	opts = opts.withDefaults()
	deadline := time.Now().Add(opts.ReadyTimeout)
	var cur MergeQueueStatus
	for {
		var err error
		cur, err = q.StatusByID(ctx, status.PRID)
		if err != nil {
			return status, fmt.Errorf("re-read PR #%d after collapse: %w", status.Number, err)
		}
		if cur.InQueue || cur.State != "OPEN" || cur.HeadOID == oid {
			break
		}
		if !time.Now().Before(deadline) {
			return cur, &MergeQueueError{PRNumber: cur.Number, Kind: MergeQueueSquashDefaults,
				Cause: fmt.Errorf("PR head is %s, not collapsed commit %s, after %s", cur.HeadOID, oid, opts.ReadyTimeout)}
		}
		if err := q.sleep(ctx, opts.ReadyPollInterval); err != nil {
			return cur, err
		}
	}
	if cur.InQueue || cur.State != "OPEN" {
		return cur, nil
	}
	ready, err := q.WaitReady(ctx, cur, opts)
	if err != nil || ready.InQueue || ready.State != "OPEN" {
		return ready, err
	}
	again, err := q.guardSquashDefaults(ctx, ready, opts)
	if err != nil {
		return ready, err
	}
	if again != "" {
		return ready, &MergeQueueError{PRNumber: ready.Number, Kind: MergeQueueSquashDefaults,
			Cause: fmt.Errorf("WIP commit still present after collapse")}
	}
	return ready, nil
}

// EnqueueAndWait enqueues the PR when it is not already queued and waits for
// the outcome. status is the observation that established QueueRequired.
// Before enqueueing it waits for the PR to be ready (#2584): GitHub rejects an
// enqueue issued before mergeability is computed, and a PR whose checks are
// still running would only be enqueued to fail.
func (q *MergeQueue) EnqueueAndWait(ctx context.Context, status MergeQueueStatus, opts MergeQueueWaitOptions) (MergeQueueStatus, error) {
	if status.State == "MERGED" {
		return status, nil
	}
	opts = opts.onQueuedOnce()
	if !status.InQueue {
		ready, err := q.WaitReady(ctx, status, opts)
		if err != nil {
			return ready, err
		}
		status = ready
		if status.State == "MERGED" {
			return status, nil
		}
	}
	if !status.InQueue && status.State == "OPEN" {
		collapsedOID, err := q.guardSquashDefaults(ctx, status, opts)
		if err != nil {
			return status, err
		}
		if collapsedOID != "" {
			// The head moved to the collapsed commit (#2988, #3124): wait for the PR to
			// report it and for its
			// checks, then guard again, which now passes through.
			if status, err = q.collapsedReady(ctx, status, collapsedOID, opts); err != nil || status.State == "MERGED" {
				return status, err
			}
			if status.InQueue || status.State != "OPEN" {
				return q.Wait(ctx, status.PRID, status, opts)
			}
		}
		if err := q.enqueueRetrying(ctx, status); err != nil {
			if strings.Contains(err.Error(), enqueueNotReadyMessage) {
				return status, &MergeQueueError{PRNumber: status.Number, Kind: MergeQueueNotReady, Detail: "mergeability not yet computed", Cause: err}
			}
			return status, err
		}
		if opts.OnQueued != nil {
			opts.OnQueued(status)
		}
	}
	return q.Wait(ctx, status.PRID, status, opts)
}

// MergeGroupOnBase is MergeQueue.MergeGroupOnBase over this service's client.
// The scheduler uses it to re-check a queue merge the pr-merge stage booked
// while the PR still read OPEN (#3253), rather than trusting the stage.
func (s *PRService) MergeGroupOnBase(ctx context.Context, prID, oid string) (bool, error) {
	return NewMergeQueue(s.client.queryRaw).MergeGroupOnBase(ctx, prID, oid)
}
