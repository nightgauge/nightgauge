package hooks

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	gh "github.com/nightgauge/nightgauge/internal/github"
	"github.com/nightgauge/nightgauge/internal/trust"
)

// Shared by remainderComment (the writer) and ParsePartialDeliveryComment (the
// reader), so the two cannot drift apart (#3089).
const (
	partialDeliveryMarkerFormat = "<!-- nightgauge:partial-delivery pr=%d -->"
	// RemainingCriteriaHeading introduces the bulleted remainder list.
	RemainingCriteriaHeading = "Remaining acceptance criteria:"
	// MetCriteriaHeading introduces the criteria the PR met, as the issue
	// words them (#3318). A numbered or plain criterion has no box to tick,
	// so this list is where its met state persists for later remainders.
	MetCriteriaHeading = "Met by this PR:"
	// NotVerifiableCriteriaHeading introduces the remaining criteria the PR
	// marked not verifiable by the pipeline (#3362). They are still part of
	// the remainder, but unlike an unmet entry they do not cancel an earlier
	// record's met credit.
	NotVerifiableCriteriaHeading = "Not verifiable by the pipeline:"
)

// partialDeliveryMarkerRE matches the marker only at byte 0 of a body, where
// remainderComment writes it (#3487): no (?m), so a marker an issue author got
// quoted into a pipeline comment is not a record. The trust filter on the
// comments stays the authorship check.
var partialDeliveryMarkerRE = regexp.MustCompile(`^<!-- nightgauge:partial-delivery pr=(\d+) -->`)

// leadingPartialDeliveryMarker returns the PR named by the marker that opens
// body. Every reader of the marker goes through it.
func leadingPartialDeliveryMarker(body string) (pr int, ok bool) {
	m := partialDeliveryMarkerRE.FindStringSubmatch(body)
	if m == nil {
		return 0, false
	}
	pr, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	return pr, true
}

// PartialDeliveryReader is what PendingPartialDelivery reads: the issue's
// comments through the trust filter, and the newest merged PR that closes it.
// *github.IssueService plus a trust.Gate satisfy it (see NewPartialDeliveryReader).
type PartialDeliveryReader interface {
	TrustedComments(ctx context.Context, owner, repo string, number int) ([]trust.Comment, error)
	LatestClosingMerge(ctx context.Context, owner, repo string, number int) (*gh.ClosingMerge, error)
}

// PartialDeliveryStatus is the answer to "does this issue carry a recorded
// partial-delivery remainder that nothing merged since has closed?" (#3089).
type PartialDeliveryStatus struct {
	// Pending is true when the newest trusted marker comment is not followed
	// by a merged PR that closes the issue. It is the pre-reconcile answer:
	// orchestrator.ReconcilePendingPartialDelivery clears it when every listed
	// criterion was since ticked or removed from the issue body (#3719).
	Pending bool `json:"pending"`
	// PR is the partial delivery the newest marker names (0 when none).
	PR int `json:"pr,omitempty"`
	// Criteria are the remaining criteria that comment listed, as written.
	Criteria []string `json:"criteria"`
	// Unlisted is true when the comment listed no criteria: the remainder is
	// unknown, so it is not proven met.
	Unlisted bool `json:"unlisted,omitempty"`
	// CommentAt is when the newest marker comment was posted.
	CommentAt *time.Time `json:"commentAt,omitempty"`
	// ClosedBy is the closing PR merged after the comment (0 when none).
	ClosedBy int `json:"closedBy,omitempty"`
}

// ParsePartialDeliveryComment extracts the PR a remainder comment names and the
// criteria it left: the unmet list, then the not-verifiable list (#3362).
// ok is false when body does not open with the marker.
func ParsePartialDeliveryComment(body string) (pr int, criteria []string, ok bool) {
	pr, ok = leadingPartialDeliveryMarker(body)
	if !ok {
		return 0, nil, false
	}
	criteria = append(sectionBullets(body, RemainingCriteriaHeading), sectionBullets(body, NotVerifiableCriteriaHeading)...)
	return pr, criteria, true
}

// ParsePartialDeliveryNotVerifiable returns the remaining criteria a marker
// comment records as not verifiable by the pipeline (#3362). It is nil when
// body does not open with the marker or has no such list.
func ParsePartialDeliveryNotVerifiable(body string) []string {
	if _, ok := leadingPartialDeliveryMarker(body); !ok {
		return nil
	}
	return sectionBullets(body, NotVerifiableCriteriaHeading)
}

// sectionBullets returns the bullets under heading, up to the next section
// heading; nil when body has no such heading.
func sectionBullets(body, heading string) []string {
	idx := strings.Index(body, heading)
	if idx < 0 {
		return nil
	}
	return bulletsUntil(body[idx+len(heading):],
		RemainingCriteriaHeading, MetCriteriaHeading, NotVerifiableCriteriaHeading)
}

// ParsePartialDeliveryMet returns the criteria a marker comment records as met
// by its PR (#3318). It is nil when body does not open with the marker or has
// no met list.
func ParsePartialDeliveryMet(body string) []string {
	if _, ok := leadingPartialDeliveryMarker(body); !ok {
		return nil
	}
	return sectionBullets(body, MetCriteriaHeading)
}

// bulletsUntil collects the "- " bullets in s up to the first line holding
// any of stops.
func bulletsUntil(s string, stops ...string) []string {
	var out []string
lines:
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		for _, stop := range stops {
			if strings.Contains(line, stop) {
				break lines
			}
		}
		if strings.HasPrefix(line, "- ") {
			if c := strings.TrimSpace(strings.TrimPrefix(line, "- ")); c != "" {
				out = append(out, c)
			}
		}
	}
	return out
}

// PendingPartialDelivery finds the newest trusted partial-delivery marker on
// owner/repo#number and decides whether its remainder still stands: only a PR
// merged AFTER that comment that closes the issue retires it. Any read error
// is returned, so callers fail closed.
func PendingPartialDelivery(ctx context.Context, r PartialDeliveryReader, owner, repo string, number int) (PartialDeliveryStatus, error) {
	status := PartialDeliveryStatus{Criteria: []string{}}
	comments, err := r.TrustedComments(ctx, owner, repo, number)
	if err != nil {
		return status, fmt.Errorf("read comments of %s/%s#%d: %w", owner, repo, number, err)
	}
	var newest *trust.Comment
	var newestPR int
	var newestCriteria []string
	for i := range comments {
		pr, criteria, ok := ParsePartialDeliveryComment(comments[i].Body)
		if !ok {
			continue
		}
		if newest == nil || !comments[i].CreatedAt.Before(newest.CreatedAt) {
			newest, newestPR, newestCriteria = &comments[i], pr, criteria
		}
	}
	if newest == nil {
		return status, nil
	}
	at := newest.CreatedAt
	status.PR = newestPR
	status.CommentAt = &at
	if len(newestCriteria) > 0 {
		status.Criteria = newestCriteria
	} else {
		status.Unlisted = true
	}
	merge, err := r.LatestClosingMerge(ctx, owner, repo, number)
	if err != nil {
		return status, fmt.Errorf("read closing merges of %s/%s#%d: %w", owner, repo, number, err)
	}
	if merge != nil && merge.MergedAt.After(at) {
		status.ClosedBy = merge.Number
		return status, nil
	}
	status.Pending = true
	return status, nil
}

// partialDeliveryReader joins a trust gate (comments) with an issue service
// (closing merges).
type partialDeliveryReader struct {
	gate   *trust.Gate
	issues *gh.IssueService
}

func (p partialDeliveryReader) TrustedComments(ctx context.Context, owner, repo string, number int) ([]trust.Comment, error) {
	return p.gate.TrustedComments(ctx, owner, repo, number)
}

func (p partialDeliveryReader) LatestClosingMerge(ctx context.Context, owner, repo string, number int) (*gh.ClosingMerge, error) {
	return p.issues.LatestClosingMerge(ctx, owner, repo, number)
}

// NewPartialDeliveryReader is the production reader: comments through a trust
// gate trusting writers and trustedBots, merges through the issue service.
func NewPartialDeliveryReader(client *gh.Client, trustedBots []string) PartialDeliveryReader {
	return partialDeliveryReader{
		gate:   trust.NewGate(gh.NewTrustForge(client), trustedBots),
		issues: gh.NewIssueService(client),
	}
}

// NewPartialDeliveryReaderFromGate is the reader for a caller that already
// holds a trust gate, such as the scheduler (#3160): comments through gate,
// closing merges through issues.
func NewPartialDeliveryReaderFromGate(gate *trust.Gate, issues *gh.IssueService) PartialDeliveryReader {
	return partialDeliveryReader{gate: gate, issues: issues}
}
