package orchestrator

import (
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/depgraph"
)

// ProducerUnvalidatedDependency names the card for a dependency that is
// CLOSED but carries no post-merge validation marker, holding a Ready issue
// that nothing else holds (#3081). The hold is correct — the marker says main
// was green after the merge — but it was silent: the dependent waited forever
// and the only clue was a log line.
const ProducerUnvalidatedDependency = "unvalidated-dependency"

func keyUnvalidatedDependency(dep string) string {
	return ProducerUnvalidatedDependency + ":" + dep
}

// unvalidatedOnlyHolds returns the dependencies that hold an issue solely
// because they are closed without the validation marker, or nil when any other
// dependency also holds it. Each dependency is judged on its own by
// evaluateDeps, the rule dispatch itself applies.
//
// conclusive is false when a dependency's state or marker could not be read.
// Such a pass proves neither that a hold started nor that one ended, so it
// returns only the holds already in known.
func unvalidatedOnlyHolds(deps []string, g *depgraph.Graph, resolved map[string]string, validation map[string]ValidationState, known map[string]bool) (held []string, conclusive bool) {
	conclusive = true
	for _, d := range deps {
		res := evaluateDeps([]string{d}, g, resolved, validation)
		switch {
		case !res.blocked:
		case res.unvalidated && res.status == missingValidationMarkerStatus:
			held = append(held, d)
		case depUnread(d, g, resolved, validation):
			conclusive = false
			if known[d] {
				held = append(held, d)
			}
		default:
			return nil, true
		}
	}
	if !conclusive {
		held = slices.DeleteFunc(held, func(d string) bool { return !known[d] })
	}
	return held, conclusive
}

// depUnread reports whether dep blocks only because this pass could not read
// its issue state or, once closed, its validation standing.
func depUnread(dep string, g *depgraph.Graph, resolved map[string]string, validation map[string]ValidationState) bool {
	if node, onBoard := g.Nodes[dep]; onBoard {
		if strings.EqualFold(node.State, "OPEN") {
			return false
		}
	} else if state, read := resolved[dep]; !read {
		return !depKeyNamesNoRepository(dep)
	} else if !strings.EqualFold(state, "CLOSED") {
		return false
	}
	_, read := validation[dep]
	return !read
}

// reconcileUnvalidatedDependencies raises one card per closed, unvalidated
// dependency that is the only thing holding at least one open Ready issue, and
// retracts the card of every dependency that no longer does (#3081). It walks
// the whole graph, so the observed set is complete. Without a validation
// resolver nothing can be judged, and it neither raises nor retracts.
//
// A card is raised only once the hold has been seen for PostMergeRerunBudget
// (#4517): until then the post-merge hook may still be waiting for main, and
// will write the marker itself. A waiting dependency still counts as observed,
// so a card already open (from before a daemon restart, say) stays open.
// unvalidatedSince is rebuilt on every pass, which forgets a hold that ended.
// An issue with a dependency this pass could not read keeps the waits and open
// cards of its known holds, but starts no wait and raises no card.
func (as *AutonomousScheduler) reconcileUnvalidatedDependencies(g *depgraph.Graph, adj map[string][]string, resolved map[string]string, validation map[string]ValidationState) {
	if g == nil || as.resolveValidationFn == nil {
		return
	}
	known := as.knownUnvalidatedHolds()
	confirmed := map[string]bool{}
	dependents := map[string][]string{}
	for key, node := range g.Nodes {
		if !strings.EqualFold(node.State, "OPEN") || !isReadyStatus(node.BoardStatus) {
			continue
		}
		held, conclusive := unvalidatedOnlyHolds(adj[key], g, resolved, validation, known)
		for _, dep := range held {
			dependents[dep] = append(dependents[dep], key)
			if conclusive {
				confirmed[dep] = true
			}
		}
	}
	deps := make([]string, 0, len(dependents))
	for dep := range dependents {
		deps = append(deps, dep)
	}
	sort.Strings(deps)
	now := as.attentionClock()
	since := make(map[string]time.Time, len(deps))
	observed := make([]string, 0, len(deps))
	for _, dep := range deps {
		first, seen := as.unvalidatedSince[dep]
		if !seen {
			first = now
		}
		since[dep] = first
		sort.Strings(dependents[dep])
		if req, ok := BuildUnvalidatedDependencyCard(dep, dependents[dep]); ok {
			observed = append(observed, req.IdempotencyKey)
			if confirmed[dep] && now.Sub(first) >= PostMergeRerunBudget {
				as.raiseAttention(req)
			}
		}
	}
	as.unvalidatedSince = since
	as.autoResolveAttention(ProducerUnvalidatedDependency, observed)
}

// knownUnvalidatedHolds returns the dependencies earlier passes saw as holds:
// those in unvalidatedSince and, after a daemon restart, those with an open
// card.
func (as *AutonomousScheduler) knownUnvalidatedHolds() map[string]bool {
	known := map[string]bool{}
	for dep := range as.unvalidatedSince {
		known[dep] = true
	}
	if as.attention == nil {
		return known
	}
	cards, err := as.attention.List(attention.ListFilter{})
	if err != nil {
		log.Printf("attention: list open %q cards failed (fail-open): %v", ProducerUnvalidatedDependency, err)
	}
	for _, c := range cards {
		if dep, ok := strings.CutPrefix(c.IdempotencyKey, keyUnvalidatedDependency("")); ok {
			known[dep] = true
		}
	}
	return known
}

// BuildUnvalidatedDependencyCard is the card naming the closed, unvalidated
// dependency dep and the Ready issues it alone holds. Its remedy re-runs the
// post-merge hook for dep (issue.rerunPostMerge), the documented way a merge
// earns its marker once main is green. Standing, keyed by the dependency, so
// every dependent it holds shares one card. ok is false for a key that names
// no issue.
func BuildUnvalidatedDependencyCard(dep string, dependents []string) (attention.DecisionRequest, bool) {
	repo, number, ok := splitNodeKey(dep)
	if !ok || !isOwnerRepo(repo) {
		return attention.DecisionRequest{}, false
	}
	var body strings.Builder
	fmt.Fprintf(&body, "%s is closed, but it carries no post-merge validation marker, so the Ready issue(s) below "+
		"wait on it and nothing else:\n\n", dep)
	for _, d := range dependents {
		fmt.Fprintf(&body, "- %s\n", d)
	}
	body.WriteString("\nThe marker is written by the post-merge hook once main is green after the merge. " +
		"**Run post-merge hook** finds the pull request that closed the dependency and runs the hook for it; " +
		"if main is still red the marker is not written and this card stays.")
	return attention.DecisionRequest{
		IdempotencyKey: keyUnvalidatedDependency(dep),
		Kind:           attention.KindUnblock,
		Severity:       attention.SeverityBlockingRun,
		Title:          fmt.Sprintf("%s is closed without its validation marker", dep),
		Body:           body.String(),
		Producer:       ProducerUnvalidatedDependency,
		Standing:       true,
		Fingerprint:    "unvalidated:" + strings.Join(dependents, ","),
		Context: attention.Context{Repo: repo, Issue: number,
			Blocker: "closed without the post-merge validation marker"},
		Options: []attention.Option{
			{ID: "rerun-post-merge", Label: "Run post-merge hook",
				Verb: attention.VerbIssueRerunPostMerge, Style: attention.StylePrimary},
			noopOption("leave", "Leave held"),
		},
		DefaultAction: "leave",
		ExpiresAt:     standingExpiry(),
	}, true
}
