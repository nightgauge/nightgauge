package orchestrator

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/attention"
	gh "github.com/nightgauge/nightgauge/internal/github"
	pmstages "github.com/nightgauge/nightgauge/internal/orchestrator/stages"
)

// untrustedHostile is forge-supplied text that renders as a link, emphasis and
// HTML when interpolated into a Markdown card body raw (#3076).
const untrustedHostile = "[x](http://evil.example) *b* <i>"

// untrustedTextBuilders raises each attention_wiring.go card whose builder
// takes a forge-supplied title, branch or label with the hostile value and
// returns the card Body. want is the escaped form the Body must carry, or ""
// when the value reaches only the plain-text Title.
var untrustedTextBuilders = map[string]struct {
	body func(t *testing.T) string
	want string
}{
	"raiseOwnerActionHandoff": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseOwnerActionHandoff("octocat/acme", 51, "t", untrustedHostile)
		return onlyBody(t, openRequests(t, as))
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseBlockedByDeferral": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseBlockedByDeferral("octocat/acme", 51, untrustedHostile, "detail")
		return onlyBody(t, openRequests(t, as))
	}, ""},
	"raiseNotPipelineActionable": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseNotPipelineActionable("octocat/acme", 51, untrustedHostile, "detail", false)
		return onlyBody(t, openRequests(t, as))
	}, ""},
	"raiseArchitectureApproval": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseArchitectureApproval("octocat/acme", 51, untrustedHostile, "detail")
		return onlyBody(t, openRequests(t, as))
	}, ""},
	"raiseReviewCapReached": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseReviewCapReached("octocat/acme", 51, untrustedHostile, "detail")
		return onlyBody(t, openRequests(t, as))
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseResumeNoOp": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseResumeNoOp("octocat/acme", 51, untrustedHostile)
		return onlyBody(t, openRequests(t, as))
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseHostSlept": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseHostSlept("octocat/acme", 51, untrustedHostile, "detail")
		return onlyBody(t, openRequests(t, as))
	}, attention.EscapeMarkdown(untrustedHostile)},
	"hostSleptCardBody": {func(t *testing.T) string {
		return hostSleptCardBody("octocat/acme", 51, untrustedHostile, "detail")
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseSelfRepoRefusal": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseSelfRepoRefusal("octocat/acme", 51, untrustedHostile)
		return onlyBody(t, openRequests(t, as))
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseUntrustedAuthorSkip": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseUntrustedAuthorSkip("octocat", "acme", 51, untrustedHostile, untrustedDecision, "refinement")
		return onlyBody(t, openRequests(t, as))
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseRefinementExhausted": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseRefinementExhausted("octocat", "acme", 51, untrustedHostile)
		return onlyBody(t, openRequests(t, as))
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseStuckEpic": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseStuckEpic("octocat/acme", 51, untrustedHostile, "summary")
		return onlyBody(t, openRequests(t, as))
	}, ""},
	"raiseBranchForked": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseBranchForked("octocat/acme", 51, "run-1", untrustedHostile, BranchFork{Detail: "diverged"}, "", "")
		return onlyBody(t, openRunRequests(t, s))
	}, attention.CodeSpan("origin/" + untrustedHostile)},
	"BuildPartialDeliveryCloseRefused": {func(t *testing.T) string {
		return BuildPartialDeliveryCloseRefused("octocat/acme", 51, "run-1", 9, []string{untrustedHostile}, false).Body
	}, attention.EscapeMarkdown(untrustedHostile)},
	"BuildPartialRemainderMet": {func(t *testing.T) string {
		return BuildPartialRemainderMet("octocat/acme", 51, 9, []pmstages.ACVerdict{
			{Text: untrustedHostile, Source: "judge", Evidence: untrustedHostile},
		}).Body
	}, attention.EscapeMarkdown(untrustedHostile)},
	"raiseEpicIntegration": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseEpicIntegration("octocat/acme", 51, gh.EpicIntegration{
			Outcome: gh.IntegrationConflict, Branch: "epic/51", ConflictFiles: []string{untrustedHostile},
		})
		return onlyBody(t, openRunRequests(t, s))
	}, attention.CodeSpan(untrustedHostile)},
	"partialNoOpCardBody": {func(t *testing.T) string {
		return partialNoOpCardBody("detail", 9, []attention.RemainderCriterion{
			{Text: untrustedHostile, Evidence: untrustedHostile},
		})
	}, attention.EscapeMarkdown(untrustedHostile)},
}

func onlyBody(t *testing.T, reqs []attention.DecisionRequest) string {
	t.Helper()
	if len(reqs) != 1 {
		t.Fatalf("got %d requests, want 1", len(reqs))
	}
	return reqs[0].Body
}

// TestAttentionBodiesEscapeUntrustedText asserts no forge-supplied title,
// branch or label reaches a card Body as live Markdown (#3076).
func TestAttentionBodiesEscapeUntrustedText(t *testing.T) {
	t.Parallel()
	for name, tc := range untrustedTextBuilders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := tc.body(t)
			if tc.want != "" && !strings.Contains(body, tc.want) {
				t.Errorf("body lacks the escaped value %q:\n%s", tc.want, body)
			}
			if !strings.HasPrefix(tc.want, "`") && strings.Contains(body, untrustedHostile) {
				t.Errorf("body carries the raw hostile value:\n%s", body)
			}
		})
	}
}

// TestAttentionUntrustedTextBuildersEnumerated fails when a raise* or
// *CardBody builder in attention_wiring.go takes a title, branch or label
// string parameter and has no row in untrustedTextBuilders, so a new builder
// cannot skip the escaping test.
func TestAttentionUntrustedTextBuildersEnumerated(t *testing.T) {
	t.Parallel()
	file, err := parser.ParseFile(token.NewFileSet(), "attention_wiring.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok {
			continue
		}
		name := fn.Name.Name
		if !strings.HasPrefix(name, "raise") && !strings.HasSuffix(name, "CardBody") {
			continue
		}
		for _, field := range fn.Type.Params.List {
			if id, ok := field.Type.(*ast.Ident); !ok || id.Name != "string" {
				continue
			}
			for _, p := range field.Names {
				switch p.Name {
				case "title", "branch", "label":
					if _, ok := untrustedTextBuilders[name]; !ok {
						t.Errorf("%s takes untrusted %q but has no untrustedTextBuilders row", name, p.Name)
					}
				}
			}
		}
	}
}

// TestRepoAffinityCardCodeSpansEvidencePath: an evidence path is read from the
// issue body and must render as a code span, not live Markdown (#3076).
func TestRepoAffinityCardCodeSpansEvidencePath(t *testing.T) {
	t.Parallel()
	s := newAttentionProducerRunScheduler(t)
	path := "a`b`/" + untrustedHostile
	s.raiseRepoAffinityCard("octocat/acme", 51, untrustedHostile, affinityVerdict{
		Action: affinityMisfiled, Reason: "misfiled", OwningRepos: []string{"octocat/other"},
		Evidence: []affinityEvidence{{Path: path, Line: 3, Repo: "octocat/other"}},
	})
	if body := onlyBody(t, openRunRequests(t, s)); !strings.Contains(body, attention.CodeSpan(path)) {
		t.Errorf("evidence path not code-spanned:\n%s", body)
	}
}
