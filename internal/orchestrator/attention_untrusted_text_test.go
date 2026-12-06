package orchestrator

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/deliverable"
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

// untrustedDetail is pipeline-built detail/reason text that quotes git or
// forge output: a newline, a link span and a bare URL all render as structure
// when interpolated into a card Body raw (#3743).
const untrustedDetail = "first line\n[link](https://example.com) https://evil.example/x"

// untrustedBillingLine is the provider-billing line the billing card quotes
// from untrustedBillingDetail; the card keeps only that line.
const (
	untrustedBillingLine   = "credit balance is too low [link](https://example.com) https://evil.example/x"
	untrustedBillingDetail = "first line\n" + untrustedBillingLine
)

// untrustedDetailBuilders raises each card whose Body interpolates a detail or
// reason value with untrustedDetail and returns the Body. quotesBody is false
// when the value reaches only Context, never the Body.
var untrustedDetailBuilders = map[string]struct {
	body       func(t *testing.T) string
	quotesBody bool   // the escaped value must appear in the Body
	quoted     string // the raw text the Body quotes; untrustedDetail when ""
}{
	// The cascade-pause reason reaches only Context.Blocker, which keeps the
	// raw text (#3076 ADR-001); the row pins that.
	"raiseCascadePause": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseCascadePause("octocat/acme", 51, untrustedDetail)
		req := openRequests(t, as)
		if len(req) == 1 && req[0].Context.Blocker != untrustedDetail {
			t.Errorf("Context.Blocker = %q, want the raw reason", req[0].Context.Blocker)
		}
		return onlyBody(t, req)
	}, false, ""},
	"raiseBlockedByDeferral": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseBlockedByDeferral("octocat/acme", 51, "t", untrustedDetail)
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"raiseNotPipelineActionable": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseNotPipelineActionable("octocat/acme", 51, "t", untrustedDetail, false)
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"partialNoOpCardBody": {func(t *testing.T) string {
		return partialNoOpCardBody(untrustedDetail, 9, nil)
	}, true, ""},
	"raiseArchitectureApproval": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseArchitectureApproval("octocat/acme", 51, "t", untrustedDetail)
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"raiseReviewCapReached": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseReviewCapReached("octocat/acme", 51, "t", untrustedDetail)
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"raiseHostSlept": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseHostSlept("octocat/acme", 51, "t", HostSleptMarker+untrustedDetail)
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"hostSleptCardBody": {func(t *testing.T) string {
		return hostSleptCardBody("octocat/acme", 51, "t", HostSleptMarker+untrustedDetail)
	}, true, ""},
	"raiseUntrustedAuthorSkip": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		d := untrustedDecision
		d.Reason = untrustedDetail
		as.raiseUntrustedAuthorSkip("octocat", "acme", 51, "t", d, "refinement")
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"raiseSafetyRailTrip": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseSafetyRailTrip(untrustedDetail, "")
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"RaiseTerminalFailure": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		if !as.PauseRepo("octocat/acme", "[merge-conflict] "+untrustedDetail, "haltQueueOnSlotFailure", 51, "pr-merge") {
			t.Fatal("PauseRepo declined")
		}
		as.RaiseTerminalFailure("octocat/acme", 51, "pr-merge", TerminalKindMergeConflict, 0)
		return onlyBody(t, openRequests(t, as))
	}, true, ""},
	"BuildBranchProtectionBlock": {func(t *testing.T) string {
		return BuildBranchProtectionBlock("octocat/acme", 51, 9, "run-1", untrustedDetail).Body
	}, true, ""},
	"raiseBranchProtectionBlock": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseBranchProtectionBlock("octocat/acme", 51, 9, "run-1", untrustedDetail)
		return onlyBody(t, openRunRequests(t, s))
	}, true, ""},
	"BuildPrMergeParkedBlock": {func(t *testing.T) string {
		return BuildPrMergeParkedBlock("octocat/acme", 51, 9, "run-1", untrustedDetail).Body
	}, true, ""},
	"raiseUnverifiedDeliverableStreak": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		// The streak card raises on the third consecutive miss; a few more
		// calls bound the loop without restating that threshold.
		for i := 0; i < 10; i++ {
			s.raiseUnverifiedDeliverableStreak("octocat/acme", deliverable.TierUnit, 51, "run-1", untrustedDetail)
			if reqs := openRunRequests(t, s); len(reqs) > 0 {
				return onlyBody(t, reqs)
			}
		}
		t.Fatal("streak card never raised")
		return ""
	}, true, ""},
	"raiseAuthFailure": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseAuthFailure("octocat/acme", 51, "run-1", untrustedDetail)
		return onlyBody(t, openRunRequests(t, s))
	}, true, ""},
	"gatePluginMissingRequest": {func(t *testing.T) string {
		return gatePluginMissingRequest("octocat/acme", 51, "run-1", "feature-dev", untrustedDetail).Body
	}, true, ""},
	"raiseGatePluginMissing": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseGatePluginMissing("octocat/acme", 51, "run-1", "feature-dev", untrustedDetail)
		return onlyBody(t, openRunRequests(t, s))
	}, true, ""},
	"RaiseGatePluginMissing": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		RaiseGatePluginMissing(s.attention, "octocat/acme", 51, "run-1", "feature-dev", untrustedDetail)
		return onlyBody(t, openRunRequests(t, s))
	}, true, ""},
	"providerBillingRequest": {func(t *testing.T) string {
		return providerBillingRequest("octocat/acme", 51, "run-1", "feature-dev", untrustedBillingDetail).Body
	}, true, untrustedBillingLine},
	"raiseProviderBilling": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseProviderBilling("octocat/acme", 51, "run-1", "feature-dev", untrustedBillingDetail)
		return onlyBody(t, openRunRequests(t, s))
	}, true, untrustedBillingLine},
	"providerBillingHaltRequest": {func(t *testing.T) string {
		return providerBillingHaltRequest("Anthropic", "octocat/acme", 51, untrustedBillingDetail, "t0").Body
	}, true, untrustedBillingLine},
	"raiseProviderBillingHalt": {func(t *testing.T) string {
		as := newAttentionProducerScheduler(t)
		as.raiseProviderBillingHalt("Anthropic", "octocat/acme", 51, untrustedBillingDetail, "t0")
		return onlyBody(t, openRequests(t, as))
	}, true, untrustedBillingLine},
	"RaiseProviderBilling": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		RaiseProviderBilling(s.attention, "octocat/acme", 51, "run-1", "feature-dev", untrustedBillingDetail)
		return onlyBody(t, openRunRequests(t, s))
	}, true, untrustedBillingLine},
	"raiseBranchForked": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseBranchForked("octocat/acme", 51, "run-1", "feat/x", BranchFork{Detail: untrustedDetail}, "", "")
		return onlyBody(t, openRunRequests(t, s))
	}, true, ""},
	// The tier reason arrives in a struct field, so the enumeration test
	// cannot see it; this row pins it.
	"raiseUnverifiedDeliverable": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseUnverifiedDeliverable("octocat/acme", 51, "run-1", deliverable.Finding{
			Tiers:       []deliverable.Tier{deliverable.TierE2E},
			TierReasons: map[deliverable.Tier]string{deliverable.TierE2E: untrustedDetail},
		})
		return onlyBody(t, openRunRequests(t, s))
	}, true, ""},
	// The integration error is git or forge output in a struct field.
	"raiseEpicIntegrationError": {func(t *testing.T) string {
		s := newAttentionProducerRunScheduler(t)
		s.raiseEpicIntegration("octocat/acme", 51, gh.EpicIntegration{
			Outcome: gh.IntegrationConflict, Branch: "epic/51", Error: untrustedDetail,
		})
		return onlyBody(t, openRunRequests(t, s))
	}, true, ""},
}

// TestAttentionBodiesEscapeUntrustedDetail asserts no detail or reason value
// reaches a card Body as live Markdown: no raw newline, link span or URL (#3743).
func TestAttentionBodiesEscapeUntrustedDetail(t *testing.T) {
	t.Parallel()
	for name, tc := range untrustedDetailBuilders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			body := tc.body(t)
			quoted := tc.quoted
			if quoted == "" {
				quoted = untrustedDetail
			}
			if want := attention.EscapeMarkdown(quoted); tc.quotesBody && !strings.Contains(body, want) {
				t.Errorf("body lacks the escaped value %q:\n%s", want, body)
			}
			for _, raw := range []string{"first line\n", "[link](https://example.com)", "https://evil.example"} {
				if strings.Contains(body, raw) {
					t.Errorf("body carries raw %q:\n%s", raw, body)
				}
			}
		})
	}
}

// TestAttentionUntrustedDetailBuildersEnumerated fails when a card builder in
// attention_wiring.go takes a detail or reason string and has no row in
// untrustedDetailBuilders, so a new builder cannot skip the escaping test.
// Detail reaching a builder another way (a struct field such as
// BranchFork.Detail, or state such as RaiseTerminalFailure's halt reason) is
// outside this net; those rows are listed by hand.
func TestAttentionUntrustedDetailBuildersEnumerated(t *testing.T) {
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
		// raise matches both the method (raiseX) and the exported store
		// helper (RaiseX); the other affixes are spelled one way in this file.
		if !strings.HasPrefix(strings.ToLower(name), "raise") && !strings.HasPrefix(name, "Build") &&
			!strings.HasSuffix(name, "CardBody") && !strings.HasSuffix(name, "Request") {
			continue
		}
		for _, field := range fn.Type.Params.List {
			if id, ok := field.Type.(*ast.Ident); !ok || id.Name != "string" {
				continue
			}
			for _, p := range field.Names {
				if p.Name == "detail" || p.Name == "reason" {
					if _, ok := untrustedDetailBuilders[name]; !ok {
						t.Errorf("%s takes %q but has no untrustedDetailBuilders row", name, p.Name)
					}
				}
			}
		}
	}
}

// TestClipEscapedDropsOnlyAnUnpairedBackslash: escaping before clipping keeps
// the clip honest, and a cut through an escape pair must not leave a lone '\'
// before the marker, while a complete pair survives (#3743).
func TestClipEscapedDropsOnlyAnUnpairedBackslash(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, in, want string }{
		{"split escape", `abc\[def`, "abc…"},
		{"complete pair", `ab\\\[def`, `ab\\…`},
		{"multibyte at cut", "abcdé…xyz", "abcd…"},
		{"fits", `a\[`, `a\[`},
	} {
		if got := clipEscaped(tc.in, 7); got != tc.want {
			t.Errorf("%s: clipEscaped(%q, 7) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
	long := strings.Repeat("a", noOpReasonMaxBytes-len(clipMarker)-1) + "[link](https://evil.example)"
	head, _, _ := strings.Cut(partialNoOpCardBody(long, 9, nil), "\n\nOpen criteria")
	if len(head) > noOpReasonMaxBytes || !strings.HasSuffix(head, "a…") {
		t.Errorf("clipped reason = %q (%d bytes), want it cut inside the escape with no stray backslash", head[len(head)-8:], len(head))
	}
}
