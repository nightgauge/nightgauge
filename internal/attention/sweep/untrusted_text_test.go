package sweep

import (
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/attention"
	"github.com/nightgauge/nightgauge/internal/forge"
	forgetypes "github.com/nightgauge/nightgauge/internal/forge/types"
	"github.com/nightgauge/nightgauge/pkg/types"
)

// hostile is forge-supplied text that renders as a link, emphasis and HTML
// when interpolated into a Markdown card body raw (#3076).
const hostile = "[x](http://evil.example) *b* <i> ops@evil.example"

// TestSweepBodiesEscapeUntrustedText feeds a hostile value through each sweep
// body builder that interpolates forge text and asserts the body carries the
// escaped form and never the raw one. Intentional link fields stay as given.
func TestSweepBodiesEscapeUntrustedText(t *testing.T) {
	escaped := attention.EscapeMarkdown(hostile)
	const advisoryURL = "https://github.com/advisories/GHSA-xxxx"
	alert := forgetypes.SecurityAlert{
		Number: 7, Severity: forgetypes.AlertSeverityHigh, Package: "lodash",
		Summary: hostile, AdvisoryURL: advisoryURL,
	}
	notPossible := alert
	notPossible.Remediation = forgetypes.Remediation{
		State: forgetypes.RemediationNotPossible, ReasonDetail: hostile,
	}
	prOpen := alert
	prOpen.Remediation = forgetypes.Remediation{
		State: forgetypes.RemediationPROpen, PRNumber: 9, PRTitle: hostile,
	}
	g := gatedPR{pr: types.PullRequest{Number: 9, Title: hostile}, gate: gate{reason: "awaiting review"}}
	var checks strings.Builder
	(&DefaultBranchHealth{}).writeRuns(&checks, []failedCheck{{name: hostile, completedAt: time.Now()}})
	headRef := "a`b`/" + hostile
	_, trackingBody := strandedTrackingIssue(forge.OpenPRSummary{Number: 9, HeadRef: headRef}, 3)
	strandedCard := strandedFollowUpRequest("o/r", forge.OpenPRSummary{Number: 9, HeadRef: headRef}, 3, &forgetypes.Issue{Number: 4}).Body
	bare := alert
	bare.Summary = ""
	pkgAlert := bare
	pkgAlert.Package = hostile
	idAlert := bare
	idAlert.Package, idAlert.AdvisoryID, idAlert.CVE = "", hostile, "CVE-2024-0001"
	cveAlert := bare
	cveAlert.Package, cveAlert.CVE = "", hostile
	verAlert := bare
	verAlert.VulnerableRange, verAlert.FirstPatchedVersion = hostile, hostile
	sevAlert := bare
	sevAlert.Severity = forgetypes.AlertSeverity(hostile)
	staleOf := func(a forgetypes.SecurityAlert) string {
		return staleBody(Input{}, &staleRemediation{pr: 9, prTitle: "t", alerts: []forgetypes.SecurityAlert{a}}, 24*time.Hour)
	}
	reasoned := notPossible
	reasoned.Remediation.Reason = hostile

	for name, tc := range map[string]struct{ body, want string }{
		"humangate individual":  {(&HumanGate{}).individual("o/r", g).Body, escaped},
		"humangate aggregate":   {(&HumanGate{}).aggregate("o/r", []gatedPR{g}).Body, escaped},
		"alert summary":         {alertBody("o/r", alert), escaped},
		"alert reason detail":   {alertBody("o/r", notPossible), escaped},
		"alert remediation PR":  {alertBody("o/r", prOpen), escaped},
		"stale PR and summary":  {staleBody(Input{}, &staleRemediation{pr: 9, prTitle: hostile, alerts: []forgetypes.SecurityAlert{alert}}, 24*time.Hour), escaped},
		"alert package":         {alertBody("o/r", pkgAlert), escaped},
		"alert advisory id":     {alertBody("o/r", idAlert), escaped},
		"alert CVE":             {alertBody("o/r", cveAlert), escaped},
		"alert versions":        {alertBody("o/r", verAlert), escaped},
		"stale patched version": {staleOf(verAlert), escaped},
		"stale package":         {staleOf(pkgAlert), escaped},
		"stale advisory id":     {staleOf(idAlert), escaped},
		"stale CVE":             {staleOf(cveAlert), escaped},
		"alert severity":        {alertBody("o/r", sevAlert), escaped},
		"stale severity":        {staleOf(sevAlert), escaped},
		"default-branch checks": {checks.String(), escaped},
		"stranded tracking":     {trackingBody, attention.CodeSpan(headRef)},
		"stranded card":         {strandedCard, attention.CodeSpan(headRef)},
		"alert reason":          {alertBody("o/r", reasoned), attention.CodeSpan(hostile)},
		"default-branch body":   {(&DefaultBranchHealth{}).body("o/r", hostile, nil), attention.CodeSpan(hostile)},
		"default-branch advice": {(&DefaultBranchHealth{}).advisoryBody("o/r", hostile, nil), attention.CodeSpan(hostile)},
	} {
		if !strings.Contains(tc.body, tc.want) {
			t.Errorf("%s: body lacks the escaped value %q:\n%s", name, tc.want, tc.body)
		}
		if tc.want == escaped && strings.Contains(tc.body, hostile) {
			t.Errorf("%s: body carries the raw hostile value:\n%s", name, tc.body)
		}
	}
	if body := alertBody("o/r", alert); !strings.Contains(body, advisoryURL) {
		t.Errorf("advisory URL no longer renders as given:\n%s", body)
	}
	// Title stays raw: its renderer escapes it (#3076 ADR-001).
	if title := alertTitle(pkgAlert); !strings.Contains(title, hostile) {
		t.Errorf("alert title no longer carries the raw package: %q", title)
	}
}
