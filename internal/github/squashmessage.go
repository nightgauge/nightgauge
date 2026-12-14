package github

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
)

// WIPCommitTrailer is the trailer key a WIP-preservation commit carries
// (#2728). It mirrors wipCommitTrailer in internal/reclaim/wip.go and
// WIP_COMMIT_TRAILER in packages/nightgauge/src/utils/preserveWorkInProgress.ts;
// the three must not drift.
const WIPCommitTrailer = "Nightgauge-WIP"

// IsWIPPreservationMessage reports whether a commit message is a
// machine-authored WIP-preservation commit: one of its lines is the
// `Nightgauge-WIP:` trailer.
func IsWIPPreservationMessage(msg string) bool {
	for _, line := range strings.Split(msg, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), WIPCommitTrailer+":") {
			return true
		}
	}
	return false
}

// SquashCommitMessage builds the squash commit for a PR (#2728). The headline
// is always `<title> (#<number>)`, so a WIP-preservation commit can never
// become the subject on the base branch. The body follows GitHub's
// COMMIT_MESSAGES shape over the commits that are not WIP preservation: one
// remaining commit contributes its body, several contribute `* <headline>`
// plus body each, and none leaves the body empty. Any stray `Nightgauge-WIP:`
// line is removed last, so the trailer never reaches the base branch.
func SquashCommitMessage(title string, number int, commitMessages []string) (headline, body string) {
	headline = fmt.Sprintf("%s (#%d)", strings.TrimSpace(title), number)
	var kept []string
	for _, m := range commitMessages {
		if !IsWIPPreservationMessage(m) {
			kept = append(kept, strings.TrimSpace(m))
		}
	}
	switch len(kept) {
	case 0:
		body = ""
	case 1:
		_, rest, _ := strings.Cut(kept[0], "\n")
		body = rest
	default:
		parts := make([]string, 0, len(kept))
		for _, m := range kept {
			h, rest, _ := strings.Cut(m, "\n")
			entry := "* " + h
			if r := strings.TrimSpace(rest); r != "" {
				entry += "\n\n" + r
			}
			parts = append(parts, entry)
		}
		body = strings.Join(parts, "\n\n")
	}
	return headline, stripWIPTrailer(body)
}

func stripWIPTrailer(body string) string {
	lines := strings.Split(body, "\n")
	out := lines[:0]
	for _, line := range lines {
		if strings.HasPrefix(strings.TrimSpace(line), WIPCommitTrailer+":") {
			continue
		}
		out = append(out, line)
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// PRSquashSource is what a squash message is built from: the PR's number and
// title, its base repository, and its commits (first page of 250 — pipeline
// PRs are far below it; TotalCommits says whether the page is complete). The
// head and commit-graph fields let a WIP-carrying PR be collapsed to one
// commit before an enqueue (#2988, #3124).
type PRSquashSource struct {
	Number   int
	Title    string
	Owner    string
	Repo     string
	Messages []string
	// RepoID is the base repository's node ID; HeadRefName and HeadRefOid
	// name the PR head; CrossRepository is true for a head in a fork.
	RepoID          string
	HeadRefName     string
	HeadRefOid      string
	CrossRepository bool
	// BaseRefName is the PR's base branch; a history with one merge commit
	// collapses onto the merge base of BaseRefName and the head (#4099).
	BaseRefName string
	Commits     []PRSquashCommit
	// TotalCommits is the PR's commit count as GitHub reports it; when it
	// exceeds len(Commits) the history read is truncated.
	TotalCommits int
}

// PRSquashCommit is one PR commit: its OID, tree, parents and message.
type PRSquashCommit struct {
	OID     string
	Tree    string
	Parents []string
	Message string
}

// HasWIPPreservation reports whether any commit on the PR is a
// WIP-preservation commit.
func (s PRSquashSource) HasWIPPreservation() bool {
	for _, m := range s.Messages {
		if IsWIPPreservationMessage(m) {
			return true
		}
	}
	return false
}

// WIPCollapse is the one commit a WIP-carrying PR collapses to (#3124): the
// head commit's tree on the fork point, replacing the PR history at HeadOID.
// MergeCommit, when set, names the one merge commit in the history (#4099):
// Parent is then empty and the caller must resolve the merge base, because
// the head tree already holds the merged base changes and the old fork point
// would re-introduce them as PR changes.
type WIPCollapse struct {
	Tree        string
	Parent      string
	HeadOID     string
	CommitCount int
	MergeCommit string
}

// WIPCollapse validates that the PR's history can be collapsed to one commit
// and returns its tree, parent and the head it replaces. For a history with
// one merge commit Parent is empty and MergeCommit set: resolve it with
// collapseParent before collapsing. Only a complete,
// same-repository first-parent chain from the fork point to HeadRefOid with
// at most one two-parent (merge) commit qualifies (#4099); every other shape
// returns an error naming the cause, so the guard refuses instead of guessing
// a fork point.
func (s PRSquashSource) WIPCollapse() (WIPCollapse, error) {
	if s.CrossRepository {
		return WIPCollapse{}, fmt.Errorf("head branch is in a fork; the PR cannot be collapsed")
	}
	if len(s.Commits) == 0 {
		return WIPCollapse{}, fmt.Errorf("no commits read; the PR cannot be collapsed")
	}
	if s.TotalCommits > len(s.Commits) {
		return WIPCollapse{}, fmt.Errorf("PR has %d commits, only %d read; the history cannot be collapsed",
			s.TotalCommits, len(s.Commits))
	}
	var merges []string
	for i, c := range s.Commits {
		if c.OID == "" {
			return WIPCollapse{}, fmt.Errorf("commit %d has no OID; the history cannot be collapsed", i+1)
		}
		if len(c.Parents) < 1 || len(c.Parents) > 2 {
			return WIPCollapse{}, fmt.Errorf("commit %s has %d parents; the history cannot be collapsed",
				shortOID(c.OID), len(c.Parents))
		}
		if len(c.Parents) == 2 {
			merges = append(merges, c.OID)
		}
		if i > 0 && c.Parents[0] != s.Commits[i-1].OID {
			return WIPCollapse{}, fmt.Errorf("commit %s does not follow %s; the history cannot be collapsed",
				shortOID(c.OID), shortOID(s.Commits[i-1].OID))
		}
	}
	head := s.Commits[len(s.Commits)-1]
	if head.OID != s.HeadRefOid {
		return WIPCollapse{}, fmt.Errorf("commit history does not reach head %s", shortOID(s.HeadRefOid))
	}
	if head.Tree == "" {
		return WIPCollapse{}, fmt.Errorf("head %s has no tree; the PR cannot be collapsed", shortOID(head.OID))
	}
	if len(merges) > 1 {
		return WIPCollapse{}, fmt.Errorf("PR has %d merge commits; only one merge from the base can be collapsed",
			len(merges))
	}
	c := WIPCollapse{Tree: head.Tree, HeadOID: head.OID, CommitCount: len(s.Commits)}
	if len(merges) == 1 {
		c.MergeCommit = merges[0]
	} else {
		c.Parent = s.Commits[0].Parents[0]
	}
	return c, nil
}

// CollapsedMessage is the message of the collapsed commit: the PR title, then
// the SquashMessage body (the non-WIP commits in COMMIT_MESSAGES shape, empty
// for a sole WIP PR), with no trailer. GitHub appends " (#N)" to a single
// commit's subject, so the queue lands it as "<title> (#N)" under
// COMMIT_OR_PR_TITLE.
func (s PRSquashSource) CollapsedMessage() string {
	_, body := s.SquashMessage()
	msg := strings.TrimSpace(s.Title)
	if body != "" {
		msg += "\n\n" + body
	}
	return msg
}

// SquashMessage is SquashCommitMessage over this source.
func (s PRSquashSource) SquashMessage() (headline, body string) {
	return SquashCommitMessage(s.Title, s.Number, s.Messages)
}

const prSquashSourceQuery = `query prSquashSource($id: ID!) {
  node(id: $id) {
    ... on PullRequest {
      number
      title
      headRefName
      headRefOid
      isCrossRepository
      baseRefName
      baseRepository { id name owner { login } }
      commits(first: 250) { totalCount nodes { commit { oid message tree { oid } parents(first: 3) { nodes { oid } } } } }
    }
  }
}`

// SquashSource reads the PR's squash-message inputs by node ID.
func (q *MergeQueue) SquashSource(ctx context.Context, prID string) (PRSquashSource, error) {
	body, err := q.do(ctx, prSquashSourceQuery, map[string]any{"id": prID})
	if err != nil {
		return PRSquashSource{}, fmt.Errorf("squash source: %w", err)
	}
	var data struct {
		Node *struct {
			Number            int    `json:"number"`
			Title             string `json:"title"`
			HeadRefName       string `json:"headRefName"`
			HeadRefOid        string `json:"headRefOid"`
			IsCrossRepository bool   `json:"isCrossRepository"`
			BaseRefName       string `json:"baseRefName"`
			BaseRepository    *struct {
				ID    string `json:"id"`
				Name  string `json:"name"`
				Owner struct {
					Login string `json:"login"`
				} `json:"owner"`
			} `json:"baseRepository"`
			Commits struct {
				TotalCount int `json:"totalCount"`
				Nodes      []struct {
					Commit struct {
						OID     string `json:"oid"`
						Message string `json:"message"`
						Tree    struct {
							OID string `json:"oid"`
						} `json:"tree"`
						Parents struct {
							Nodes []struct {
								OID string `json:"oid"`
							} `json:"nodes"`
						} `json:"parents"`
					} `json:"commit"`
				} `json:"nodes"`
			} `json:"commits"`
		} `json:"node"`
	}
	if err := decodeGraphQL(body, &data); err != nil {
		return PRSquashSource{}, fmt.Errorf("squash source: %w", err)
	}
	if data.Node == nil || data.Node.Number == 0 {
		return PRSquashSource{}, fmt.Errorf("squash source: pull request %s not found", prID)
	}
	n := data.Node
	src := PRSquashSource{Number: n.Number, Title: n.Title, HeadRefName: n.HeadRefName,
		HeadRefOid: n.HeadRefOid, CrossRepository: n.IsCrossRepository, BaseRefName: n.BaseRefName,
		TotalCommits: n.Commits.TotalCount}
	if br := n.BaseRepository; br != nil {
		src.Owner, src.Repo, src.RepoID = br.Owner.Login, br.Name, br.ID
	}
	for _, c := range n.Commits.Nodes {
		src.Messages = append(src.Messages, c.Commit.Message)
		pc := PRSquashCommit{OID: c.Commit.OID, Tree: c.Commit.Tree.OID, Message: c.Commit.Message}
		for _, p := range c.Commit.Parents.Nodes {
			pc.Parents = append(pc.Parents, p.OID)
		}
		src.Commits = append(src.Commits, pc)
	}
	return src, nil
}

// updateRefCASMutation moves one ref only if it still points at beforeOid
// (#2988): a push that landed after the probe makes the swap fail.
const updateRefCASMutation = `mutation updateRefCAS($repo: ID!, $name: GitRefname!, $after: GitObjectID!, $before: GitObjectID!) {
  updateRefs(input: {repositoryId: $repo, refUpdates: [{name: $name, afterOid: $after, beforeOid: $before, force: true}]}) { clientMutationId }
}`

// collapseParent resolves the parent of a collapse whose history holds one
// merge commit (#4099): the merge base of the base branch and the head, read
// by opts.MergeBase from the REST compare endpoint, the same base GitHub's
// squash diff uses. A linear collapse is returned unchanged. A missing
// reader, base ref, read error or empty SHA refuses the collapse.
func collapseParent(ctx context.Context, src PRSquashSource, c WIPCollapse, opts MergeQueueWaitOptions) (WIPCollapse, error) {
	if c.MergeCommit == "" {
		return c, nil
	}
	fail := func(cause error) (WIPCollapse, error) {
		return WIPCollapse{}, fmt.Errorf("merge base of %s...%s: %w; the PR cannot be collapsed",
			src.BaseRefName, shortOID(c.HeadOID), cause)
	}
	if opts.MergeBase == nil {
		return fail(errors.New("no merge-base reader configured"))
	}
	if src.BaseRefName == "" {
		return fail(errors.New("base ref unknown"))
	}
	// The base ref is interpolated into a URL path and a gh endpoint, which
	// expands {placeholders}: refuse the characters that would rewrite it.
	if strings.ContainsAny(src.BaseRefName, "%#?{} ") {
		return fail(fmt.Errorf("base ref %q cannot be compared", src.BaseRefName))
	}
	sha, err := opts.MergeBase(ctx, src.Owner, src.Repo, src.BaseRefName, c.HeadOID)
	if err != nil {
		return fail(err)
	}
	if sha == "" {
		return fail(errors.New("no merge base returned"))
	}
	if !isCommitSHA(sha) {
		return fail(fmt.Errorf("merge base %q is not a commit SHA", sha))
	}
	log.Printf("merge queue: PR #%d merge commit %s, collapsing onto merge base %s",
		src.Number, shortOID(c.MergeCommit), shortOID(sha))
	c.Parent = sha
	return c, nil
}

// collapseWIP replaces the PR's history with one commit of the head tree on
// c.Parent (the fork point, or the merge base for a history with one merge
// commit) whose message is CollapsedMessage, and moves the head ref to it by
// compare-and-swap (#2988, #3124, #4099). It writes the PR branch only.
func (q *MergeQueue) collapseWIP(ctx context.Context, src PRSquashSource, c WIPCollapse, opts MergeQueueWaitOptions) (string, error) {
	if opts.CreateCommit == nil {
		return "", fmt.Errorf("no commit writer configured to collapse the PR")
	}
	if src.RepoID == "" || src.HeadRefName == "" {
		return "", fmt.Errorf("head ref unknown; the PR cannot be collapsed")
	}
	oid, err := opts.CreateCommit(ctx, src.Owner, src.Repo, src.CollapsedMessage(), c.Tree, []string{c.Parent})
	if err != nil {
		return "", fmt.Errorf("create collapsed commit: %w", err)
	}
	if oid == "" {
		return "", fmt.Errorf("create collapsed commit: no oid returned")
	}
	body, err := q.do(ctx, updateRefCASMutation, map[string]any{"repo": src.RepoID,
		"name": "refs/heads/" + src.HeadRefName, "after": oid, "before": c.HeadOID})
	if err == nil {
		err = decodeGraphQL(body, &struct{}{})
	}
	if err != nil {
		return "", fmt.Errorf("move %s from %s to %s: %w", src.HeadRefName, c.HeadOID, oid, err)
	}
	log.Printf("merge queue: PR #%d collapsed %d commit(s) at %s to %s", src.Number, c.CommitCount, c.HeadOID, oid)
	return oid, nil
}

// guardSquashDefaults runs before an enqueue (#2728). enqueuePullRequest takes
// no headline, so the queue builds the squash commit from the repository's
// squash defaults; opts.CheckSquashDefaults reads whether they are
// PR_TITLE/PR_BODY. When they are not (or cannot be read), a PR without a
// WIP-preservation commit is enqueued as before; a WIP-carrying PR with a
// complete history that is linear or holds one merge from the base is
// collapsed to one trailer-free commit (#2988, #3124, #4099) and its new OID
// is returned so the caller waits for the PR to report it and for its checks;
// any other WIP-carrying PR (fork, several merge commits, unreadable merge
// base, truncated history, or commits that cannot be read) is refused with the
// cause, so the trailer never reaches the base branch. Repository settings are never changed here.
func (q *MergeQueue) guardSquashDefaults(ctx context.Context, status MergeQueueStatus, opts MergeQueueWaitOptions) (collapsedOID string, err error) {
	if opts.CheckSquashDefaults == nil {
		return "", nil
	}
	prTitled, err := opts.CheckSquashDefaults(ctx)
	if err == nil && prTitled {
		return "", nil
	}
	if err == nil {
		err = fmt.Errorf("squash defaults are not %s/%s", SquashTitlePRTitle, SquashMessagePRBody)
	}
	src, probeErr := q.SquashSource(ctx, status.PRID)
	if probeErr == nil && !src.HasWIPPreservation() {
		log.Printf("merge queue: PR #%d has no WIP commit, enqueueing: %v", status.Number, err)
		return "", nil
	}
	cause := err
	if probeErr != nil {
		cause = fmt.Errorf("%v; commit probe: %w", err, probeErr)
	} else if c, cerr := src.WIPCollapse(); cerr != nil {
		cause = fmt.Errorf("%v; collapse: %w", err, cerr)
	} else if c, cerr = collapseParent(ctx, src, c, opts); cerr != nil {
		cause = fmt.Errorf("%v; collapse: %w", err, cerr)
	} else {
		oid, rerr := q.collapseWIP(ctx, src, c, opts)
		if rerr == nil {
			return oid, nil
		}
		cause = fmt.Errorf("%v; collapse: %w", err, rerr)
	}
	return "", &MergeQueueError{PRNumber: status.Number, Kind: MergeQueueSquashDefaults, Cause: cause}
}

// isCommitSHA reports whether s is a 40- or 64-character hex object ID.
func isCommitSHA(s string) bool {
	if len(s) != 40 && len(s) != 64 {
		return false
	}
	for _, r := range s {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
