package github

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/nightgauge/nightgauge/internal/intelligence/survival"
	"github.com/nightgauge/nightgauge/internal/layout/layouttest"
)

// ghScenario configures the stubbed survivalExecGh responses for one test.
type ghScenario struct {
	commitsList string            // JSON array for the revert-scan commits call
	headSHA     string            // resolved base HEAD sha (refSHA)
	checkRuns   map[string]string // sha -> gh output: one JSON check-run per line, every page

	// The default-branch fallback (#4065).
	defaultBranch string // answer to repos/o/r --jq .default_branch
	compare       string // answer to compare/<default>...<sha> --jq .status
	// errs fails a call, keyed as ghCallKey names it: "list:<branch>",
	// "ref:<branch>", "checks:<sha>", "repo" or "compare".
	errs map[string]error
	// calls, when set, records every call's key in order.
	calls *[]string
}

// ghCallKey names one stubbed gh call by what it looks up.
func ghCallKey(args []string) string {
	joined := strings.Join(args, " ")
	switch {
	case strings.Contains(joined, "/check-runs"):
		return "checks:" + shaFromCheckRunsArgs(args)
	case strings.Contains(joined, "/compare/"):
		return "compare"
	case containsArg(args, ".default_branch"):
		return "repo"
	case containsArg(args, "GET"):
		for _, a := range args {
			if branch, ok := strings.CutPrefix(a, "sha="); ok {
				return "list:" + branch
			}
		}
		return "list:"
	default:
		return "ref:" + strings.SplitN(args[1], "/commits/", 2)[1]
	}
}

// ghHTTPError is the error a failed `gh api` returns: the status is only on
// stderr, and Error() says nothing about it.
func ghHTTPError(status int, msg string) error {
	return &exec.ExitError{Stderr: []byte(fmt.Sprintf("gh: %s (HTTP %d)\n", msg, status))}
}

func installGhStub(t *testing.T, sc ghScenario) {
	t.Helper()
	orig := survivalExecGh
	t.Cleanup(func() { survivalExecGh = orig })

	survivalExecGh = func(_ context.Context, args ...string) ([]byte, error) {
		joined := strings.Join(args, " ")
		key := ghCallKey(args)
		if sc.calls != nil {
			*sc.calls = append(*sc.calls, key)
		}
		if err := sc.errs[key]; err != nil {
			return nil, err
		}
		switch {
		case key == "repo":
			return []byte(sc.defaultBranch + "\n"), nil
		case key == "compare":
			// Swapped operands would invert "behind" and "ahead".
			want := fmt.Sprintf("repos/o/r/compare/%s...%s?per_page=1", sc.defaultBranch, goneSHA)
			if !containsArg(args, want) {
				return nil, fmt.Errorf("stub: compare must be %s, got %s", want, joined)
			}
			return []byte(sc.compare + "\n"), nil
		case strings.Contains(joined, "/check-runs"):
			// #1681: a check-runs read without --paginate sees page 1 only.
			// The stub refuses it outright rather than modelling the page.
			if !containsArg(args, "--paginate") || !strings.Contains(joined, "per_page=100") {
				return nil, fmt.Errorf("stub: check-runs read must be paginated at per_page=100: %s", joined)
			}
			sha := shaFromCheckRunsArgs(args)
			if body, ok := sc.checkRuns[sha]; ok {
				return []byte(body), nil
			}
			return nil, nil
		case containsArg(args, "GET"):
			return []byte(sc.commitsList), nil
		default: // refSHA: repos/o/r/commits/<ref> --jq .sha
			return []byte(sc.headSHA + "\n"), nil
		}
	}
}

func containsArg(args []string, want string) bool {
	for _, a := range args {
		if a == want {
			return true
		}
	}
	return false
}

func shaFromCheckRunsArgs(args []string) string {
	for _, a := range args {
		if strings.Contains(a, "/check-runs") {
			// repos/o/r/commits/<sha>/check-runs?per_page=100
			parts := strings.Split(strings.SplitN(a, "?", 2)[0], "/")
			for i, p := range parts {
				if p == "check-runs" && i > 0 {
					return parts[i-1]
				}
			}
		}
	}
	return ""
}

// checkRunsJSON renders what `gh api --paginate --jq '.check_runs[] | ... |
// tojson'` prints: one compact JSON object per line, pages concatenated.
func checkRunsJSON(runs ...[2]string) string {
	var b strings.Builder
	for _, r := range runs {
		fmt.Fprintf(&b, "{\"name\":%q,\"status\":\"completed\",\"conclusion\":%q}\n", r[0], r[1])
	}
	return b.String()
}

func rec(mergeSHA string) survival.Record {
	return survival.NewPending("nightgauge/nightgauge", 1, 2, mergeSHA, "2026-06-01T12:00:00Z", "main")
}

func TestSurvivalDetector_RevertFound(t *testing.T) {
	installGhStub(t, ghScenario{
		commitsList: `[{"sha":"revertSHA","commit":{"message":"Revert \"feat\"\n\nThis reverts commit mergeSHA111."}}]`,
	})
	obs, err := NewSurvivalDetector().Observe(context.Background(), rec("mergeSHA111"))
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if !obs.RevertFound || obs.RevertSHA != "revertSHA" {
		t.Errorf("got %+v, want RevertFound w/ sha=revertSHA", obs)
	}
}

func TestSurvivalDetector_RevertOfDifferentShaIgnored(t *testing.T) {
	installGhStub(t, ghScenario{
		commitsList: `[{"sha":"x","commit":{"message":"This reverts commit SOMEOTHER."}}]`,
		headSHA:     "mergeSHA111", // no descendant → no breakage either
	})
	obs, err := NewSurvivalDetector().Observe(context.Background(), rec("mergeSHA111"))
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if obs.RevertFound {
		t.Errorf("a revert of a different sha must not match, got %+v", obs)
	}
}

func TestSurvivalDetector_AncestryBreakage(t *testing.T) {
	installGhStub(t, ghScenario{
		commitsList: `[]`,
		headSHA:     "headSHA222",
		checkRuns: map[string]string{
			"mergeSHA111": checkRunsJSON([2]string{"build", "success"}, [2]string{"lint", "success"}),
			"headSHA222":  checkRunsJSON([2]string{"build", "failure"}),
		},
	})
	obs, err := NewSurvivalDetector().Observe(context.Background(), rec("mergeSHA111"))
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if !obs.Broke {
		t.Errorf("expected broke=true (build was green@merge, failing@head), got %+v", obs)
	}
}

func TestSurvivalDetector_NoDescendantNoBreakage(t *testing.T) {
	installGhStub(t, ghScenario{
		commitsList: `[]`,
		headSHA:     "mergeSHA111", // HEAD == merge → no descendant
		checkRuns: map[string]string{
			"mergeSHA111": checkRunsJSON([2]string{"build", "success"}),
		},
	})
	obs, err := NewSurvivalDetector().Observe(context.Background(), rec("mergeSHA111"))
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if obs.Broke {
		t.Errorf("no descendant must not yield breakage, got %+v", obs)
	}
}

func TestSurvivalDetector_FailingCheckNotGreenAtMergeIsNotAttributed(t *testing.T) {
	installGhStub(t, ghScenario{
		commitsList: `[]`,
		headSHA:     "headSHA222",
		checkRuns: map[string]string{
			// "build" was NOT success at merge (it was already failing), so a
			// failing "build" at head is NOT attributable to this merge.
			"mergeSHA111": checkRunsJSON([2]string{"build", "failure"}),
			"headSHA222":  checkRunsJSON([2]string{"build", "failure"}),
		},
	})
	obs, err := NewSurvivalDetector().Observe(context.Background(), rec("mergeSHA111"))
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if obs.Broke {
		t.Errorf("a check not green@merge must not be attributed, got %+v", obs)
	}
}

func TestSurvivalDetector_NoBaselineNoBreakage(t *testing.T) {
	installGhStub(t, ghScenario{
		commitsList: `[]`,
		headSHA:     "headSHA222",
		checkRuns: map[string]string{
			"mergeSHA111": "", // no green-at-merge baseline
			"headSHA222":  checkRunsJSON([2]string{"build", "failure"}),
		},
	})
	obs, err := NewSurvivalDetector().Observe(context.Background(), rec("mergeSHA111"))
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if obs.Broke {
		t.Errorf("no baseline → cannot attribute, got %+v", obs)
	}
}

func TestSurvivalDetector_MalformedRepo(t *testing.T) {
	installGhStub(t, ghScenario{})
	bad := rec("mergeSHA111")
	bad.Repo = "not-a-repo"
	if _, err := NewSurvivalDetector().Observe(context.Background(), bad); err == nil {
		t.Error("expected error on malformed repo slug")
	}
}

// TestSurvivalDetector_BreakagePastTheFirstPage is the #1681 regression: the
// check that broke is the 31st run on the head commit, past the 30-run first
// page an un-paginated read returned. Every page's lines must be parsed.
func TestSurvivalDetector_BreakagePastTheFirstPage(t *testing.T) {
	var headRuns, mergeRuns [][2]string
	for i := 1; i <= 30; i++ {
		name := fmt.Sprintf("job-%02d", i)
		headRuns = append(headRuns, [2]string{name, "success"})
		mergeRuns = append(mergeRuns, [2]string{name, "success"})
	}
	headRuns = append(headRuns, [2]string{"late", "failure"})
	mergeRuns = append(mergeRuns, [2]string{"late", "success"})

	installGhStub(t, ghScenario{
		commitsList: `[]`,
		headSHA:     "headSHA222",
		checkRuns: map[string]string{
			"mergeSHA111": checkRunsJSON(mergeRuns...),
			"headSHA222":  checkRunsJSON(headRuns...),
		},
	})
	obs, err := NewSurvivalDetector().Observe(context.Background(), rec("mergeSHA111"))
	if err != nil {
		t.Fatalf("observe: %v", err)
	}
	if !obs.Broke || !strings.Contains(obs.BrokeDetail, "late") {
		t.Errorf("a failure on page 2 must be attributed, got %+v", obs)
	}
}

// The survival sweep polls `gh api` for commits and check-runs on every merged
// PR it is still watching — a steady, unbounded-in-principle REST spend that
// was invisible to the ledger before #1913. The default seam must route
// through the gated, ledgered helper; the stub seam above must keep working.
func TestSurvivalExecGhDefaultIsGatedAndLedgered(t *testing.T) {
	isolateSharedTracker(t, &RateLimitInfo{
		Remaining: 1, Limit: 5000, ResetAt: time.Now().Add(30 * time.Minute).Unix(),
	})
	t.Setenv(rateLimitFloorEnv, "100")
	t.Setenv(rateLimitNoWaitEnv, "1")

	_, err := survivalExecGh(context.Background(), "api", "repos/o/r/commits")
	if !errors.Is(err, ErrRateLimitGated) {
		t.Fatalf("err = %v, want ErrRateLimitGated — the default survivalExecGh must route through RunGhSubprocess", err)
	}
}

const (
	epicBase = "epic/2085-doctor"
	goneSHA  = "1111111111222222222233333333334444444444"
)

// goneRec is a due record whose merge landed on an epic branch.
func goneRec(base string) survival.Record {
	return survival.NewPending("o/r", 1, 2, goneSHA, "2026-06-01T12:00:00Z", base)
}

// deletedBase is the real case behind #4065: the epic branch is deleted and the
// merge commit never reached the default branch.
func deletedBase() ghScenario {
	return ghScenario{
		commitsList:   `[]`,
		headSHA:       "headSHA222",
		defaultBranch: "main",
		compare:       "diverged",
		errs: map[string]error{
			"list:" + epicBase: ghHTTPError(404, "Not Found"),
			"ref:" + epicBase:  ghHTTPError(422, "No commit found for SHA: "+epicBase),
		},
	}
}

func TestSurvivalDetector_UnresolvableCommit(t *testing.T) {
	unknownSHA := ghScenario{
		commitsList:   `[]`,
		headSHA:       "headSHA222",
		defaultBranch: "main",
		errs: map[string]error{
			"checks:" + goneSHA: ghHTTPError(422, "No commit found for SHA: "+goneSHA),
			"compare":           ghHTTPError(404, "Not Found"),
		},
	}
	// The branch disappears between the listing and the ref lookup.
	refOnly := deletedBase()
	delete(refOnly.errs, "list:"+epicBase)
	ahead := deletedBase()
	ahead.compare = "ahead"

	cases := []struct {
		name string
		base string
		sc   ghScenario
	}{
		{"deleted base, diverged from default", epicBase, deletedBase()},
		{"deleted base, ahead of default", epicBase, ahead},
		{"base missing only at the ref lookup", epicBase, refOnly},
		{"live default base, unknown sha", "main", unknownSHA},
		{"live epic base, unknown sha", epicBase, unknownSHA},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installGhStub(t, tc.sc)
			obs, err := NewSurvivalDetector().Observe(context.Background(), goneRec(tc.base))
			if err != nil {
				t.Fatalf("a permanently missing commit must be an observation, got error: %v", err)
			}
			if !obs.CommitUnresolvable || obs.RevertFound || obs.Broke {
				t.Fatalf("got %+v, want only CommitUnresolvable", obs)
			}
			for _, want := range []string{goneSHA, tc.base, "main"} {
				if !strings.Contains(obs.UnresolvableDetail, want) {
					t.Errorf("detail %q does not name %q", obs.UnresolvableDetail, want)
				}
			}
		})
	}
}

// A commit that reached the default branch still earns a real verdict there.
func TestSurvivalDetector_DeletedBaseObservedOnDefaultBranch(t *testing.T) {
	for _, status := range []string{"behind", "identical"} {
		t.Run(status, func(t *testing.T) {
			sc := deletedBase()
			sc.compare = status
			sc.commitsList = `[{"sha":"revertSHA","commit":{"message":"This reverts commit ` + goneSHA + `."}}]`
			installGhStub(t, sc)
			obs, err := NewSurvivalDetector().Observe(context.Background(), goneRec(epicBase))
			if err != nil {
				t.Fatalf("observe: %v", err)
			}
			if !obs.RevertFound || obs.RevertSHA != "revertSHA" || obs.CommitUnresolvable {
				t.Errorf("got %+v, want the revert on the default branch", obs)
			}
		})
	}
}

// The fallback runs the whole observation on the default branch, not only the
// revert scan.
func TestSurvivalDetector_DeletedBaseBreakageAndCleanOnDefaultBranch(t *testing.T) {
	for conclusion, wantBroke := range map[string]bool{"failure": true, "success": false} {
		t.Run(conclusion, func(t *testing.T) {
			sc := deletedBase()
			sc.compare = "behind"
			sc.checkRuns = map[string]string{
				goneSHA:      checkRunsJSON([2]string{"build", "success"}),
				"headSHA222": checkRunsJSON([2]string{"build", conclusion}),
			}
			installGhStub(t, sc)
			obs, err := NewSurvivalDetector().Observe(context.Background(), goneRec(epicBase))
			if err != nil {
				t.Fatalf("observe: %v", err)
			}
			if obs.Broke != wantBroke || obs.RevertFound || obs.CommitUnresolvable {
				t.Errorf("got %+v, want only Broke=%v", obs, wantBroke)
			}
		})
	}
}

// A 404 for a malformed SHA describes the request, not a missing commit.
func TestSurvivalDetector_MalformedSHAStaysAnError(t *testing.T) {
	sc := deletedBase()
	sc.errs["compare"] = ghHTTPError(404, "Not Found")
	installGhStub(t, sc)
	bad := goneRec(epicBase)
	bad.MergeCommitSHA = "../" + goneSHA
	if obs, err := NewSurvivalDetector().Observe(context.Background(), bad); err == nil {
		t.Fatalf("want an error, got %+v", obs)
	}
}

// Everything short of a definite answer must stay an error, because the
// unobserved verdict it would otherwise produce is permanent.
func TestSurvivalDetector_InconclusiveFailuresStayErrors(t *testing.T) {
	type tcase struct {
		name string
		base string
		sc   ghScenario
	}
	with := func(key string, err error) ghScenario {
		sc := deletedBase()
		sc.errs[key] = err
		return sc
	}
	var cases []tcase
	transient := map[string]error{
		"403":     ghHTTPError(403, "API rate limit exceeded"),
		"429":     ghHTTPError(429, "Too Many Requests"),
		"502":     ghHTTPError(502, "Bad Gateway"),
		"gated":   fmt.Errorf("gh api: %w", ErrRateLimitGated),
		"network": errors.New("dial tcp: no route to host"),
		"timeout": context.DeadlineExceeded,
	}
	for name, err := range transient {
		for _, key := range []string{"list:" + epicBase, "repo", "ref:main", "compare"} {
			cases = append(cases, tcase{key + " fails with " + name, epicBase, with(key, err)})
		}
	}

	// GitHub answers 404 for every path of a repository the token cannot read.
	unreadable := with("repo", ghHTTPError(404, "Not Found"))
	unreadable.errs["ref:main"] = ghHTTPError(404, "Not Found")
	unreadable.errs["compare"] = ghHTTPError(404, "Not Found")
	// Repository metadata is readable but its commits are not.
	noCommits := with("ref:main", ghHTTPError(404, "Not Found"))
	noCommits.errs["compare"] = ghHTTPError(404, "Not Found")
	noDefault := deletedBase()
	noDefault.defaultBranch = ""
	noHead := deletedBase()
	noHead.headSHA = ""
	oddStatus := deletedBase()
	oddStatus.compare = ""

	contradiction := deletedBase()
	contradiction.errs = map[string]error{"list:main": ghHTTPError(404, "Not Found")}
	reachableButUnknown := deletedBase()
	reachableButUnknown.compare = "behind"
	reachableButUnknown.errs = map[string]error{"checks:" + goneSHA: ghHTTPError(422, "No commit found")}
	// The head commit is not the record's commit: its 404 proves nothing.
	headMissing := deletedBase()
	headMissing.checkRuns = map[string]string{goneSHA: checkRunsJSON([2]string{"build", "success"})}
	headMissing.errs = map[string]error{"checks:headSHA222": ghHTTPError(404, "Not Found")}

	cases = append(cases,
		tcase{"unreadable repository", epicBase, unreadable},
		tcase{"unreadable commits", epicBase, noCommits},
		tcase{"no default branch", epicBase, noDefault},
		tcase{"default branch without a head", epicBase, noHead},
		tcase{"unrecognised compare status", epicBase, oddStatus},
		tcase{"default branch missing then resolved", "main", contradiction},
		tcase{"commit on default but check-runs unknown", "main", reachableButUnknown},
		tcase{"head check-runs 404", "main", headMissing},
	)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			installGhStub(t, tc.sc)
			obs, err := NewSurvivalDetector().Observe(context.Background(), goneRec(tc.base))
			if err == nil {
				t.Fatalf("want an error so the record stays pending, got %+v", obs)
			}
		})
	}
}

// The sweep reports Observe's error text (#4323), so it must carry the API answer
// from either path, not only gh's "exit status 1".
func TestSurvivalDetector_ErrorCarriesGhStderr(t *testing.T) {
	forbidden := ghHTTPError(403, "API rate limit exceeded")
	direct := ghScenario{errs: map[string]error{"list:main": forbidden}}
	fallback := deletedBase()
	fallback.errs["compare"] = forbidden

	for _, tc := range []struct {
		name, base, call string
		sc               ghScenario
	}{
		{"record's own base", "main", "list commits", direct},
		{"default branch fallback", epicBase, "compare", fallback},
	} {
		t.Run(tc.name, func(t *testing.T) {
			installGhStub(t, tc.sc)
			_, err := NewSurvivalDetector().Observe(context.Background(), goneRec(tc.base))
			if err == nil {
				t.Fatal("want an error")
			}
			for _, want := range []string{tc.call, "gh: API rate limit exceeded (HTTP 403)"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err, want)
				}
			}
			var ee *exec.ExitError
			if !errors.As(err, &ee) {
				t.Errorf("error %q no longer wraps the gh exit error", err)
			}
		})
	}
}

// The fallback must cost nothing when the base branch resolves.
func TestSurvivalDetector_NormalPathMakesNoFallbackCalls(t *testing.T) {
	var calls []string
	installGhStub(t, ghScenario{commitsList: `[]`, headSHA: "headSHA222", calls: &calls})
	if _, err := NewSurvivalDetector().Observe(context.Background(), goneRec("main")); err != nil {
		t.Fatalf("observe: %v", err)
	}
	want := "list:main ref:main checks:" + goneSHA
	if got := strings.Join(calls, " "); got != want {
		t.Errorf("calls = %q, want %q", got, want)
	}
}

// TestFinalizeDueSurvivalRecords_DeletedBase drives the real detector through
// the production finalize path (#4065).
func TestFinalizeDueSurvivalRecords_DeletedBase(t *testing.T) {
	root := layouttest.Repo(t)
	store := survival.NewStore(root)
	if _, err := store.Append(goneRec(epicBase)); err != nil {
		t.Fatalf("append: %v", err)
	}
	installGhStub(t, deletedBase())

	now := time.Date(2026, 6, 9, 12, 0, 0, 0, time.UTC) // due, inside 2x window
	res, err := FinalizeDueSurvivalRecordsWith(context.Background(), root, NewSurvivalDetector(), now, 7)
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if res.Errors != 0 || res.Finalized != 1 || res.ByVerdict[survival.Unobserved] != 1 {
		t.Fatalf("errors=%d finalized=%d byVerdict=%v, want 0/1/unobserved", res.Errors, res.Finalized, res.ByVerdict)
	}
	got := res.FinalizedRecords[0]
	if got.Evidence != survival.EvidenceCommitUnresolvable || !strings.Contains(got.EvidenceDetail, goneSHA) {
		t.Errorf("evidence=%q detail=%q, want the missing commit named", got.Evidence, got.EvidenceDetail)
	}
}
