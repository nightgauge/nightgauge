package github

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/nightgauge/nightgauge/internal/forge"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
	"github.com/nightgauge/nightgauge/pkg/types"
	"github.com/shurcooL/graphql"
)

// PRService provides pull request operations.
type PRService struct {
	client *Client
	// QueueWait bounds the merge-queue wait of MergePRWithStrategy on a base
	// branch that requires a merge queue (#2214). Zero fields take defaults.
	QueueWait MergeQueueWaitOptions
	// DirectMergeLock, when set, is held around a merge into a base that has
	// no merge queue. An enqueue never takes it.
	DirectMergeLock func(base string) (unlock func())
}

// NewPRService creates a PR service.
func NewPRService(client *Client) *PRService {
	return &PRService{client: client}
}

// GetPRState fetches the state of a single pull request ("OPEN", "MERGED", "CLOSED").
// Satisfies hooks.PRVerifier so callers can inject a *PRService directly.
func (s *PRService) GetPRState(ctx context.Context, owner, repo string, number int) (string, error) {
	pr, err := s.GetPR(ctx, owner, repo, number)
	if err != nil {
		return "", err
	}
	return pr.State, nil
}

// PRMergeInfo is the ground-truth breadcrumb of a merged PR (#4133): the merge
// commit on the base branch, GitHub's ISO-8601 merge timestamp, and the base
// branch itself — which is the ref the post-merge verification (#1249) reads
// check runs against and the key the resulting Action Center card is filed
// under. All three are empty on an un-merged PR.
type PRMergeInfo struct {
	SHA      string
	MergedAt string
	BaseRef  string
	// MergedBy is the login of the actor GitHub records as having merged the
	// PR (#1283); empty when un-merged or the actor is gone.
	MergedBy string
	// Body is the PR body as merged (#2595). Post-merge reads its closing
	// keyword: a PR that says `Refs #N` delivered only part of the issue.
	Body string
	// ChangedFiles is the merged PR's changed-file count (#3012), meaningful
	// only when ChangedFilesKnown. Post-merge refuses to send a known 0-file
	// merge back to Ready: an empty PR delivered nothing, so re-running it loops.
	ChangedFiles      int
	ChangedFilesKnown bool
}

// GetPRMergeInfo fetches the merge breadcrumb of a merged PR. Satisfies
// hooks.PRMergeInfoFetcher so the post-merge hook can capture it.
func (s *PRService) GetPRMergeInfo(ctx context.Context, owner, repo string, number int) (PRMergeInfo, error) {
	pr, err := s.GetPR(ctx, owner, repo, number)
	if err != nil {
		return PRMergeInfo{}, err
	}
	info := PRMergeInfo{SHA: pr.MergeCommitSHA, MergedAt: pr.MergedAt, BaseRef: pr.BaseRef, MergedBy: pr.MergedBy, Body: pr.Body}
	if pr.ChangedFiles != nil {
		info.ChangedFiles = *pr.ChangedFiles
		info.ChangedFilesKnown = true
	}
	return info, nil
}

// GetPR fetches a single pull request with review and check status.
//
// GraphQL retained: one document carries the PR's state, labels, review
// decision and check rollup; REST needs a request per facet and has no review
// decision. The attention sweep reads it only for a Dependabot remediation PR
// already past its staleness threshold, not every pass.
func (s *PRService) GetPR(ctx context.Context, owner, repo string, number int) (*types.PullRequest, error) {
	graphQLNumber, err := checkedGraphQLInt("pull request number", number)
	if err != nil {
		return nil, err
	}
	var q pullRequestQuery
	vars := map[string]interface{}{
		"owner":  graphql.String(owner),
		"name":   graphql.String(repo),
		"number": graphQLNumber,
	}

	if err := s.client.query(ctx, &q, vars); err != nil {
		return nil, fmt.Errorf("fetch PR #%d: %w", number, err)
	}

	pr := q.Repository.PullRequest
	result := &types.PullRequest{
		NodeID:           fmt.Sprintf("%v", pr.ID),
		Number:           int(pr.Number),
		Title:            string(pr.Title),
		Body:             string(pr.Body),
		State:            string(pr.State),
		HeadRef:          string(pr.HeadRefName),
		BaseRef:          string(pr.BaseRefName),
		Repo:             owner + "/" + repo,
		URL:              string(pr.URL),
		Mergeable:        string(pr.Mergeable),
		MergeStateStatus: string(pr.MergeStateStatus),
		ReviewStatus:     string(pr.ReviewDecision),
		IsDraft:          bool(pr.IsDraft),
		Additions:        int(pr.Additions),
		Deletions:        int(pr.Deletions),
		MergedAt:         string(pr.MergedAt),
		CreatedAt:        string(pr.CreatedAt),
	}
	if pr.ChangedFiles != nil {
		n := int(*pr.ChangedFiles)
		result.ChangedFiles = &n
	}
	if pr.MergeCommit != nil {
		result.MergeCommitSHA = string(pr.MergeCommit.OID)
	}
	if pr.MergedBy != nil {
		result.MergedBy = string(pr.MergedBy.Login)
	}

	for _, l := range pr.Labels.Nodes {
		result.Labels = append(result.Labels, string(l.Name))
	}

	// Get check status from the last commit
	if len(pr.Commits.Nodes) > 0 {
		commit := pr.Commits.Nodes[0].Commit
		if commit.StatusCheckRollup != nil {
			result.CheckStatus = string(commit.StatusCheckRollup.State)
		}
	}

	return result, nil
}

// ListPRs lists pull requests filtered by state and optionally by head ref.
//
// GraphQL retained: each PR carries reviewDecision, mergeStateStatus and the
// head commit's statusCheckRollup, none of which the REST pull list reports
// (REST has no review decision at all, and mergeable_state only on the
// single-PR read), so REST would be several requests per PR. The attention
// sweep asks HasOpenPRs first — a free conditional REST read — and skips
// this call when there is no open PR.
func (s *PRService) ListPRs(ctx context.Context, owner, repo string, state string, headRef string) ([]types.PullRequest, error) {
	stateFilter := []PullRequestState{PullRequestState("OPEN")}
	if state != "" {
		stateFilter = []PullRequestState{PullRequestState(state)}
	}

	var results []types.PullRequest

	if headRef != "" {
		var q pullRequestListQuery
		vars := map[string]interface{}{
			"owner":   graphql.String(owner),
			"name":    graphql.String(repo),
			"first":   graphql.Int(20),
			"states":  stateFilter,
			"headRef": graphql.String(headRef),
		}
		if err := s.client.query(ctx, &q, vars); err != nil {
			return nil, fmt.Errorf("list PRs: %w", err)
		}
		for _, pr := range q.Repository.PullRequests.Nodes {
			results = append(results, listNodeToPR(pr, owner, repo))
		}
	} else {
		var q pullRequestListByStateQuery
		vars := map[string]interface{}{
			"owner":  graphql.String(owner),
			"name":   graphql.String(repo),
			"first":  graphql.Int(20),
			"states": stateFilter,
		}
		if err := s.client.query(ctx, &q, vars); err != nil {
			return nil, fmt.Errorf("list PRs: %w", err)
		}
		for _, pr := range q.Repository.PullRequests.Nodes {
			results = append(results, listNodeToPR(pr, owner, repo))
		}
	}

	return results, nil
}

// listNodeToPR maps one listed PR node onto the shared PullRequest shape.
// Both list paths go through it so a field added to the query can never be
// populated on one path and silently dropped on the other.
func listNodeToPR(pr pullRequestListNode, owner, repo string) types.PullRequest {
	p := types.PullRequest{
		NodeID:           fmt.Sprintf("%v", pr.ID),
		Number:           int(pr.Number),
		Title:            string(pr.Title),
		State:            string(pr.State),
		HeadRef:          string(pr.HeadRefName),
		BaseRef:          string(pr.BaseRefName),
		URL:              string(pr.URL),
		IsDraft:          bool(pr.IsDraft),
		Repo:             owner + "/" + repo,
		CreatedAt:        string(pr.CreatedAt),
		Mergeable:        string(pr.Mergeable),
		MergeStateStatus: string(pr.MergeStateStatus),
		ReviewStatus:     string(pr.ReviewDecision),
	}
	for _, l := range pr.Labels.Nodes {
		p.Labels = append(p.Labels, string(l.Name))
	}
	if len(pr.Commits.Nodes) > 0 {
		if rollup := pr.Commits.Nodes[0].Commit.StatusCheckRollup; rollup != nil {
			p.CheckStatus = string(rollup.State)
		}
	}
	return p
}

// CreatePR creates a new pull request.
func (s *PRService) CreatePR(ctx context.Context, repoID, title, body, headRef, baseRef string) (*types.PullRequest, error) {
	var m createPullRequestMutation
	input := map[string]interface{}{
		"input": CreatePullRequestInput{
			RepositoryID: graphql.ID(repoID),
			Title:        graphql.String(title),
			Body:         graphql.String(body),
			HeadRefName:  graphql.String(headRef),
			BaseRefName:  graphql.String(baseRef),
		},
	}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return nil, fmt.Errorf("create PR: %w", err)
	}

	created := m.CreatePullRequest.PullRequest
	pr := &types.PullRequest{
		NodeID:  fmt.Sprintf("%v", created.ID),
		Number:  int(created.Number),
		URL:     string(created.URL),
		Title:   title,
		HeadRef: headRef,
		BaseRef: baseRef,
	}

	// Pipeline stamp (#1479): a body carrying the pipeline footer gets the
	// pipeline:created label. The PR already exists, so a labelling failure is
	// logged, not returned — failing here would make the caller retry a create
	// that succeeded.
	if forge.HasPipelineMarker(body) {
		owner, repo := string(created.Repository.Owner.Login), string(created.Repository.Name)
		if err := s.applyPipelineLabel(ctx, owner, repo, pr.NodeID); err != nil {
			log.Printf("warning: PR #%d created but %q label not applied: %v", pr.Number, forge.PipelineCreatedLabel, err)
		} else {
			pr.Labels = append(pr.Labels, forge.PipelineCreatedLabel)
		}
	}
	return pr, nil
}

// applyPipelineLabel ensures the pipeline:created label exists on owner/repo
// (LabelService.Create is idempotent by name) and adds it to the PR.
func (s *PRService) applyPipelineLabel(ctx context.Context, owner, repo, prNodeID string) error {
	if owner == "" || repo == "" {
		return fmt.Errorf("createPullRequest response did not name the repository")
	}
	label, err := NewLabelService(s.client, owner, repo).Create(ctx,
		forge.PipelineCreatedLabel, forge.PipelineCreatedLabelDescription, forge.PipelineCreatedLabelColor)
	if err != nil {
		return err
	}
	var m addLabelsMutation
	input := map[string]interface{}{
		"input": AddLabelsToLabelableInput{
			LabelableID: graphql.ID(prNodeID),
			LabelIDs:    []graphql.ID{graphql.ID(label.ID)},
		},
	}
	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("add label: %w", err)
	}
	return nil
}

// UpdatePR patches the documented attributes of a pull request identified
// by node ID. Title/Body/BaseBranch flow through the updatePullRequest
// GraphQL mutation; State transitions and Draft toggles are dispatched to
// dedicated mutations.
//
// Forge fields not natively expressed by GitHub (Squash, AllowForcePush,
// ApprovalsBeforeMerge) are silently ignored on this adapter — they are
// merge-time concerns on GitHub, not PR attributes.
func (s *PRService) UpdatePR(ctx context.Context, prID string, opts forge.UpdatePROptions) (*types.PullRequest, error) {
	if prID == "" {
		return nil, fmt.Errorf("update PR: prID is required")
	}

	in := UpdatePullRequestInput{PullRequestID: graphql.ID(prID)}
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
	if opts.TargetBranch != nil {
		bb := graphql.String(*opts.TargetBranch)
		in.BaseRefName = &bb
		hasField = true
	}

	var result *types.PullRequest
	if hasField {
		var m updatePullRequestMutation
		input := map[string]interface{}{"input": in}
		if err := s.client.mutate(ctx, &m, input); err != nil {
			return nil, fmt.Errorf("update PR: %w", err)
		}
		result = &types.PullRequest{
			NodeID:  fmt.Sprintf("%v", m.UpdatePullRequest.PullRequest.ID),
			Number:  int(m.UpdatePullRequest.PullRequest.Number),
			Title:   string(m.UpdatePullRequest.PullRequest.Title),
			Body:    string(m.UpdatePullRequest.PullRequest.Body),
			State:   string(m.UpdatePullRequest.PullRequest.State),
			HeadRef: string(m.UpdatePullRequest.PullRequest.HeadRefName),
			BaseRef: string(m.UpdatePullRequest.PullRequest.BaseRefName),
			IsDraft: bool(m.UpdatePullRequest.PullRequest.IsDraft),
		}
	}

	if result == nil {
		result = &types.PullRequest{NodeID: prID}
	}
	return result, nil
}

// ClosePR closes a pull request without merging it.
func (s *PRService) ClosePR(ctx context.Context, prID string) error {
	if prID == "" {
		return fmt.Errorf("close PR: prID is required")
	}
	var m closePullRequestMutation
	input := map[string]interface{}{
		"input": ClosePullRequestInput{PullRequestID: graphql.ID(prID)},
	}
	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("close PR: %w", err)
	}
	return nil
}

// IteratePRs returns an iterator over pull requests matching the given
// state and head ref filters. Slice-backed today (eager fetch via
// ListPRs); cursor-driven streaming will replace it without changing
// the surface.
func (s *PRService) IteratePRs(ctx context.Context, owner, repo, state, headRef string) forge.Iterator[types.PullRequest] {
	prs, err := s.ListPRs(ctx, owner, repo, state, headRef)
	return newSliceIterator(prs, err)
}

// MergePR merges a pull request using squash merge by default.
func (s *PRService) MergePR(ctx context.Context, prID string) error {
	_, err := s.MergePRWithStrategy(ctx, prID, "SQUASH")
	return err
}

// MergePRWithStrategy merges a pull request with the specified merge method.
// Valid strategies: "SQUASH", "MERGE", "REBASE".
// Returns the merge commit SHA (empty string if unavailable) and any error.
//
// On a base branch that requires a merge queue (#2214) a direct merge is
// rejected, so the PR is enqueued instead and the call waits — bounded by
// s.QueueWait — for the queue to merge it. The queue's own merge method then
// applies and strategy is ignored. A failed or expired queue attempt returns a
// *MergeQueueError naming the failing merge-group checks.
func (s *PRService) MergePRWithStrategy(ctx context.Context, prID string, strategy string) (string, error) {
	return s.mergePR(ctx, prID, strategy, "")
}

// MergePRAtHead is MergePRWithStrategy pinned to expectedHead, the commit
// whose checks the caller read (#3477). A commit pushed after that read is
// never merged: both the direct merge and the enqueue carry expectedHeadOid,
// and any other observed head is refused with ErrHeadMoved. A head that
// cannot be read refuses too.
func (s *PRService) MergePRAtHead(ctx context.Context, prID, strategy, expectedHead string) (string, error) {
	if expectedHead == "" {
		return "", fmt.Errorf("merge PR %s: no head commit to pin the merge to", prID)
	}
	return s.mergePR(ctx, prID, strategy, expectedHead)
}

// mergePR is the one merge body; an empty expectedHead pins nothing.
func (s *PRService) mergePR(ctx context.Context, prID, strategy, expectedHead string) (string, error) {
	mq := NewMergeQueue(s.client.queryRaw)
	st, statusErr := mq.StatusByID(ctx, prID)
	if expectedHead != "" {
		if statusErr != nil {
			return "", fmt.Errorf("merge PR %s: read the head to pin: %w", prID, statusErr)
		}
		if st.HeadOID != expectedHead {
			return "", fmt.Errorf("merge PR #%d: %w", st.Number, headMovedError(expectedHead, st.HeadOID))
		}
	}
	if statusErr != nil {
		// Detection is best-effort: a failed read must not change the merge
		// behaviour of a branch without a queue.
		log.Printf("merge PR: merge-queue detection failed for %s, merging directly: %v", prID, statusErr)
	} else if st.QueueRequired && st.State == "OPEN" {
		if strategy != "" && strategy != "SQUASH" {
			log.Printf("merge PR #%d: base %s requires a merge queue; the queue's merge method applies instead of %s", st.Number, st.BaseRef, strategy)
		}
		opts := s.QueueWait
		opts.ExpectedHeadOID = expectedHead
		if opts.CheckSquashDefaults == nil {
			opts.CheckSquashDefaults = func(ctx context.Context) (bool, error) {
				src, err := mq.SquashSource(ctx, prID)
				if err != nil {
					return false, err
				}
				return NewSettingsService(s.client).SquashDefaultsPRTitled(ctx, src.Owner, src.Repo)
			}
		}
		if opts.CreateCommit == nil && expectedHead == "" {
			opts.CreateCommit = s.createCommit
		}
		final, err := mq.EnqueueAndWait(ctx, st, opts)
		if err != nil {
			return "", fmt.Errorf("merge PR #%d via merge queue: %w", st.Number, err)
		}
		return final.MergeCommitOID, nil
	}
	if s.DirectMergeLock != nil && statusErr == nil {
		defer s.DirectMergeLock(st.BaseRef)()
	}

	in := MergePullRequestInput{
		PullRequestID: graphql.ID(prID),
		MergeMethod:   graphql.String(strategy),
	}
	if expectedHead != "" {
		head := graphql.String(expectedHead)
		in.ExpectedHeadOID = &head
	}
	if strategy == "" || strategy == "SQUASH" {
		// Supply the squash commit explicitly (#2728): left to the repository
		// defaults, a sole WIP-preservation commit becomes the subject. The
		// queue path takes no headline and rewords that commit instead (#2988).
		src, err := mq.SquashSource(ctx, prID)
		if err != nil {
			return "", fmt.Errorf("merge PR (%s): %w", strategy, err)
		}
		if expectedHead != "" && src.HeadRefOid != expectedHead {
			return "", fmt.Errorf("merge PR #%d: %w", src.Number, headMovedError(expectedHead, src.HeadRefOid))
		}
		h, b := src.SquashMessage()
		hs, bs := graphql.String(h), graphql.String(b)
		in.CommitHeadline, in.CommitBody = &hs, &bs
		if in.MergeMethod == "" {
			in.MergeMethod = "SQUASH"
		}
	}
	var m mergePullRequestMutation
	input := map[string]interface{}{"input": in}

	if err := s.client.mutate(ctx, &m, input); err != nil {
		return "", fmt.Errorf("merge PR (%s): %w", strategy, err)
	}
	sha := ""
	if m.MergePullRequest.PullRequest.MergeCommit != nil {
		sha = string(m.MergePullRequest.PullRequest.MergeCommit.OID)
	}
	return sha, nil
}

// DeleteBranch deletes a remote branch via the GitHub GraphQL deleteRef mutation.
func (s *PRService) DeleteBranch(ctx context.Context, owner, repo, branch string) error {
	// First, get the ref's node ID
	var q repositoryRefQuery
	vars := map[string]interface{}{
		"owner": graphql.String(owner),
		"name":  graphql.String(repo),
		"ref":   graphql.String("refs/heads/" + branch),
	}
	if err := s.client.query(ctx, &q, vars); err != nil {
		return fmt.Errorf("lookup ref %s: %w", branch, err)
	}
	if q.Repository.Ref == nil {
		return nil // Branch already deleted — idempotent
	}

	// Delete the ref
	var m deleteRefMutation
	input := map[string]interface{}{
		"input": DeleteRefInput{
			RefID: q.Repository.Ref.ID,
		},
	}
	if err := s.client.mutate(ctx, &m, input); err != nil {
		return fmt.Errorf("delete ref %s: %w", branch, err)
	}
	return nil
}

// EpicPRResult is an alias for the forge-agnostic epic-PR-result shape.
type EpicPRResult = forgetypes.EpicPRResult

// CreateEpicPR creates a PR to merge an epic branch into the base branch (usually main).
// Returns "already_exists" if an open PR already exists, "already_merged" if previously merged.
func (s *PRService) CreateEpicPR(ctx context.Context, owner, repo string, epicNumber int, epicTitle, epicBranch, baseBranch string) (*EpicPRResult, error) {
	// Check for existing PR from this branch
	existing, err := s.ListPRs(ctx, owner, repo, "", epicBranch)
	if err != nil {
		return nil, fmt.Errorf("check existing PRs: %w", err)
	}

	for _, pr := range existing {
		if pr.State == "OPEN" {
			return &EpicPRResult{
				Action:   "already_exists",
				PRNumber: pr.Number,
				PRURL:    pr.URL,
				PRNodeID: pr.NodeID,
			}, nil
		}
		if pr.State == "MERGED" {
			return &EpicPRResult{
				Action:   "already_merged",
				PRNumber: pr.Number,
				PRURL:    pr.URL,
			}, nil
		}
	}

	// Get repo node ID for CreatePR
	repoID, err := s.client.GetRepositoryID(ctx, owner, repo)
	if err != nil {
		return nil, fmt.Errorf("get repo ID: %w", err)
	}

	title := fmt.Sprintf("epic(#%d): %s", epicNumber, epicTitle)
	body := fmt.Sprintf("## Epic #%d: %s\n\nAll sub-issues have been completed and merged to the `%s` branch.\n\nThis PR merges the epic branch into `%s`.\n\n---\n*Auto-created by Nightgauge pipeline on epic completion.*",
		epicNumber, epicTitle, epicBranch, baseBranch)

	pr, err := s.CreatePR(ctx, repoID, title, body, epicBranch, baseBranch)
	if err != nil {
		return nil, fmt.Errorf("create epic PR: %w", err)
	}

	return &EpicPRResult{
		Action:   "created",
		PRNumber: pr.Number,
		PRURL:    pr.URL,
		PRNodeID: pr.NodeID,
	}, nil
}

// MergeEpicPR merges an epic PR using MERGE strategy (preserves sub-issue commit history)
// and deletes the epic branch afterward. It first checks the default branch's
// merge policy: when MERGE is refused it returns *EpicMergeRefusedError without
// merging or deleting the branch, and a policy read error also aborts (#3358).
func (s *PRService) MergeEpicPR(ctx context.Context, owner, repo string, prNodeID, epicBranch string) error {
	// Epic PRs use MERGE (not SQUASH) to preserve sub-issue commit history.
	// A required merge queue applies its own method, so check first that the
	// default branch will take a MERGE; never let an epic land squashed (#3358).
	check, err := NewSettingsService(s.client).CheckEpicMerge(ctx, owner, repo)
	if err != nil {
		return fmt.Errorf("merge epic PR: check epic merge policy: %w", err)
	}
	if !check.Allowed {
		return &EpicMergeRefusedError{Check: check}
	}
	if _, err := s.MergePRWithStrategy(ctx, prNodeID, EpicMergeMethod); err != nil {
		return fmt.Errorf("merge epic PR: %w", err)
	}

	// Delete the epic branch via GitHub API (authoritative remote deletion)
	if err := s.DeleteBranch(ctx, owner, repo, epicBranch); err != nil {
		// Non-fatal: branch may have been auto-deleted by GitHub settings
		_ = err
	}

	return nil
}

// splitPROwnerRepo splits "owner/repo" into parts.
func splitPROwnerRepo(full string) (string, string) {
	parts := strings.SplitN(full, "/", 2)
	if len(parts) != 2 {
		return "", full
	}
	return parts[0], parts[1]
}

// UpdatePRBranch merges the base branch into a pull request's head branch via
// the REST update-branch endpoint, so a PR that is green but BEHIND its base
// can merge (#1575).
//
// REST rather than GraphQL: GitHub exposes no `updatePullRequestBranch`
// mutation, and this endpoint is the same one `gh pr update-branch` calls.
//
// A 202 is the success case (GitHub queues the merge). A PR that is already up
// to date answers 422, and that is reported as SUCCESS rather than an error:
// the caller is an Action Center repair whose card is CAS-resolved only when
// this returns nil, so failing on "nothing to do" would leave an
// un-resolvable card in front of an operator whose PR is genuinely mergeable.
// Every other non-2xx — a protected branch, a conflict that appeared since the
// sweep, a revoked token — is a real failure and is returned.
func (s *PRService) UpdatePRBranch(ctx context.Context, owner, repo string, number int) error {
	if owner == "" || repo == "" || number <= 0 {
		return fmt.Errorf("update PR branch: owner, repo and number are required (got %q/%q#%d)", owner, repo, number)
	}
	path := fmt.Sprintf("/repos/%s/%s/pulls/%d/update-branch", owner, repo, number)
	body, status, err := s.client.restDoStatus(ctx, http.MethodPut, path, map[string]any{})
	if err != nil {
		return fmt.Errorf("update branch for %s/%s#%d: %w", owner, repo, number, err)
	}
	if status == http.StatusUnprocessableEntity {
		// Already up to date — the base stopped moving between the sweep and
		// the click. Nothing to do is not a failure.
		return nil
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("update branch for %s/%s#%d: status %d: %s", owner, repo, number, status, string(body))
	}
	return nil
}

// openPullsPath is the open-PR list's first page. Kept as one function so every
// reader of this URL stores the SAME reduced shape under it: the conditional
// store is keyed by URL, and a 304 hands back whatever the last 200 stored.
func openPullsPath(owner, repo string) string {
	return fmt.Sprintf("/repos/%s/%s/pulls?state=open&per_page=100", url.PathEscape(owner), url.PathEscape(repo))
}

// openPullsDigest is the stored form of the open-PR list's first page.
type openPullsDigest struct {
	Count int             `json:"count"`
	PRs   []openPullEntry `json:"prs"`
}

// openPullEntry is what the digest keeps of one open PR: enough for the
// stranded-follow-up sweep to read its head branch and closing keywords, and
// for the Dependabot supervisor (#3477) to read its author, labels, head
// commit, base branch and node id.
type openPullEntry struct {
	Number   int      `json:"number"`
	HeadRef  string   `json:"headRef"`
	HeadRepo string   `json:"headRepo"`
	Body     string   `json:"body"`
	URL      string   `json:"url"`
	NodeID   string   `json:"nodeId"`
	Author   string   `json:"author"`
	HeadSHA  string   `json:"headSha"`
	BaseRef  string   `json:"baseRef"`
	Labels   []string `json:"labels,omitempty"`
	Draft    bool     `json:"draft,omitempty"`
}

// openPullsSchema tags the stored shape of one open-PR page. v3 (#3477)
// added author, labels, head SHA, base, node id and draft; a stored v2 digest
// lacks them and must not be read as if it had them.
const openPullsSchema = "open-pulls/v3"

// reduceOpenPulls is the one decoder of an open-PR page: openPulls and
// ListOpenPRDetails store the same shape under the same key.
func reduceOpenPulls(body []byte) (any, error) {
	var raw []struct {
		Number  int    `json:"number"`
		NodeID  string `json:"node_id"`
		Body    string `json:"body"`
		HTMLURL string `json:"html_url"`
		Draft   bool   `json:"draft"`
		User    struct {
			Login string `json:"login"`
		} `json:"user"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
		Head struct {
			Ref  string `json:"ref"`
			SHA  string `json:"sha"`
			Repo *struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	d := openPullsDigest{Count: len(raw), PRs: make([]openPullEntry, 0, len(raw))}
	for _, pr := range raw {
		e := openPullEntry{Number: pr.Number, HeadRef: pr.Head.Ref, Body: pr.Body, URL: pr.HTMLURL,
			NodeID: pr.NodeID, Author: pr.User.Login, HeadSHA: pr.Head.SHA, BaseRef: pr.Base.Ref, Draft: pr.Draft}
		for _, l := range pr.Labels {
			e.Labels = append(e.Labels, l.Name)
		}
		if pr.Head.Repo != nil { // nil when the fork was deleted
			e.HeadRepo = pr.Head.Repo.FullName
		}
		d.PRs = append(d.PRs, e)
	}
	return d, nil
}

// openPulls reads the first page of the repository's open PRs conditionally
// and returns its digest and the ETag it is current under.
func (c *Client) openPulls(ctx context.Context, owner, repo string) (openPullsDigest, string, error) {
	resp, err := c.condGet(ctx, openPullsPath(owner, repo), openPullsSchema, reduceOpenPulls)
	if err != nil {
		return openPullsDigest{}, "", fmt.Errorf("list open PRs for %s/%s: %w", owner, repo, err)
	}
	if resp.Status != http.StatusOK && resp.Status != http.StatusNotModified {
		return openPullsDigest{}, "", fmt.Errorf("list open PRs for %s/%s: %w", owner, repo, restStatusErr(resp.Status, resp.Body))
	}
	var d openPullsDigest
	if err := json.Unmarshal(resp.Payload, &d); err != nil {
		return openPullsDigest{}, "", fmt.Errorf("list open PRs for %s/%s: decode: %w", owner, repo, err)
	}
	return d, resp.ETag, nil
}

// HasOpenPRs reports whether the repository has any open pull request, from
// one conditional REST request: free while the open-PR list is unchanged.
// The attention sweep asks this before ListPRs, whose GraphQL read (review
// decision, merge state, check rollup) it only needs when there is a PR to
// classify.
func (s *PRService) HasOpenPRs(ctx context.Context, owner, repo string) (bool, error) {
	d, _, err := s.client.openPulls(ctx, owner, repo)
	if err != nil {
		return false, err
	}
	return d.Count > 0, nil
}

// ListOpenPRSummaries returns the first page of open PRs with only their
// number, head branch and repository, body and URL, from the same conditional REST read
// HasOpenPRs makes: free while the open-PR list is unchanged.
func (s *PRService) ListOpenPRSummaries(ctx context.Context, owner, repo string) ([]forge.OpenPRSummary, error) {
	d, _, err := s.client.openPulls(ctx, owner, repo)
	if err != nil {
		return nil, err
	}
	out := make([]forge.OpenPRSummary, 0, len(d.PRs))
	for _, pr := range d.PRs {
		out = append(out, forge.OpenPRSummary{Number: pr.Number, HeadRef: pr.HeadRef, HeadRepo: pr.HeadRepo, Body: pr.Body, URL: pr.URL})
	}
	return out, nil
}

// OpenPRDetail is one open PR's identity, author, labels and head commit —
// what the Dependabot supervisor (#3477) classifies a PR by.
type OpenPRDetail struct {
	Number int
	// HeadRepo is the "owner/name" of the head branch's repository; empty
	// when the fork was deleted.
	HeadRepo string
	NodeID   string
	Author   string
	HeadSHA  string
	BaseRef  string
	Labels   []string
	Draft    bool
	URL      string
}

// ListOpenPRDetails returns every open PR with its author, labels, head
// commit and base branch. It walks every page conditionally, so it is free
// while the list is unchanged; its first page is the read HasOpenPRs makes.
// A page that cannot be read fails the whole list.
func (s *PRService) ListOpenPRDetails(ctx context.Context, owner, repo string) ([]OpenPRDetail, error) {
	pages, _, err := s.client.condGetAll(ctx, openPullsPath(owner, repo), openPullsSchema, reduceOpenPulls)
	if err != nil {
		return nil, fmt.Errorf("list open PRs %s/%s: %w", owner, repo, err)
	}
	var out []OpenPRDetail
	seen := map[int]bool{}
	for _, page := range pages {
		var d openPullsDigest
		if err := json.Unmarshal(page, &d); err != nil {
			return nil, fmt.Errorf("decode open PRs %s/%s: %w", owner, repo, err)
		}
		for _, pr := range d.PRs {
			if seen[pr.Number] { // the list shifted between two pages
				continue
			}
			seen[pr.Number] = true
			out = append(out, OpenPRDetail{Number: pr.Number, HeadRepo: pr.HeadRepo, NodeID: pr.NodeID, Author: pr.Author,
				HeadSHA: pr.HeadSHA, BaseRef: pr.BaseRef, Labels: pr.Labels, Draft: pr.Draft, URL: pr.URL})
		}
	}
	return out, nil
}

// MaxListedPRCommits is the most commits GitHub lists for one PR. A list that
// long may be cut short, so it is not evidence for every commit.
const MaxListedPRCommits = 250

// PRCommit is who made one commit of a PR, as GitHub attributes it. The
// logins come from GitHub's own matching; Verified is its signature verdict.
// The names and emails inside the commit are forgeable and are not kept.
type PRCommit struct {
	SHA       string `json:"sha"`
	Author    string `json:"author,omitempty"`
	Committer string `json:"committer,omitempty"`
	Verified  bool   `json:"verified,omitempty"`
}

// prCommitsSchema tags the stored shape of one PR-commits page.
const prCommitsSchema = "pr-commits/v1"

func reducePRCommits(body []byte) (any, error) {
	type account struct {
		Login string `json:"login"`
	}
	var raw []struct {
		SHA    string `json:"sha"`
		Commit struct {
			Verification struct {
				Verified bool `json:"verified"`
			} `json:"verification"`
		} `json:"commit"`
		Author    *account `json:"author"`
		Committer *account `json:"committer"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, err
	}
	out := make([]PRCommit, 0, len(raw))
	for _, r := range raw {
		c := PRCommit{SHA: r.SHA, Verified: r.Commit.Verification.Verified}
		if r.Author != nil { // nil when no account matches
			c.Author = r.Author.Login
		}
		if r.Committer != nil {
			c.Committer = r.Committer.Login
		}
		out = append(out, c)
	}
	return out, nil
}

// ListPRCommits returns every listed commit of a PR, oldest first, at most
// MaxListedPRCommits. A page that cannot be read fails the whole list.
func (s *PRService) ListPRCommits(ctx context.Context, owner, repo string, number int) ([]PRCommit, error) {
	target := fmt.Sprintf("/repos/%s/%s/pulls/%d/commits?per_page=100", url.PathEscape(owner), url.PathEscape(repo), number)
	pages, _, err := s.client.condGetAll(ctx, target, prCommitsSchema, reducePRCommits)
	if err != nil {
		return nil, fmt.Errorf("list commits of %s/%s#%d: %w", owner, repo, number, err)
	}
	var out []PRCommit
	for _, page := range pages {
		var commits []PRCommit
		if err := json.Unmarshal(page, &commits); err != nil {
			return nil, fmt.Errorf("decode commits of %s/%s#%d: %w", owner, repo, number, err)
		}
		out = append(out, commits...)
	}
	return out, nil
}

// branchTipSchema tags the stored shape of a branch's tip.
const branchTipSchema = "branch-tip/v1"

// BranchTip returns the commit branch points at now. A PR's recorded base SHA
// is not that: it does not follow the branch.
func (s *PRService) BranchTip(ctx context.Context, owner, repo, branch string) (string, error) {
	parts := strings.Split(branch, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	target := fmt.Sprintf("/repos/%s/%s/git/ref/heads/%s", url.PathEscape(owner), url.PathEscape(repo), strings.Join(parts, "/"))
	resp, err := s.client.condGet(ctx, target, branchTipSchema, func(body []byte) (any, error) {
		var ref struct {
			Object struct {
				SHA string `json:"sha"`
			} `json:"object"`
		}
		if err := json.Unmarshal(body, &ref); err != nil {
			return nil, err
		}
		return ref.Object.SHA, nil
	})
	if err != nil {
		return "", fmt.Errorf("read the tip of %s/%s@%s: %w", owner, repo, branch, err)
	}
	if resp.Status != http.StatusOK && resp.Status != http.StatusNotModified {
		return "", fmt.Errorf("read the tip of %s/%s@%s: %w", owner, repo, branch,
			&restStatusError{Target: target, Status: resp.Status, Body: resp.Body})
	}
	var sha string
	if err := json.Unmarshal(resp.Payload, &sha); err != nil {
		return "", fmt.Errorf("decode the tip of %s/%s@%s: %w", owner, repo, branch, err)
	}
	if sha == "" {
		return "", fmt.Errorf("read the tip of %s/%s@%s: no commit", owner, repo, branch)
	}
	return sha, nil
}

// createCommit implements MergeQueueWaitOptions.CreateCommit over the REST
// git commits API (#2988): it creates a commit object and moves no ref.
func (s *PRService) createCommit(ctx context.Context, owner, repo, message, tree string, parents []string) (string, error) {
	body, err := s.client.restPost(ctx, fmt.Sprintf("/repos/%s/%s/git/commits", owner, repo),
		map[string]any{"message": message, "tree": tree, "parents": parents})
	if err != nil {
		return "", err
	}
	var out struct {
		SHA string `json:"sha"`
	}
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("parse created commit: %w", err)
	}
	return out.SHA, nil
}
