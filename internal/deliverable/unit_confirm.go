package deliverable

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/nightgauge/nightgauge/internal/gateledger"
)

// UnitSourceGateLedger marks a `unit_tests` block whose pass comes from the
// gate ledger rather than from the stage's own report (#2941).
const UnitSourceGateLedger = "gate-ledger"

// LedgerUnitPass reports whether the gate ledger holds a full local-gate pass
// for the tree checked out at workspace. A full local gate runs the
// repository's complete suite, unit tests included, so it answers "did the
// unit tests run and pass on this code?" even when the stage that ran it — a
// background `ci-local.sh` it polled, say — wrote no structured result (#2941).
// Any doubt (no fingerprint, unreadable ledger, a later failure) is false.
func LedgerUnitPass(ctx context.Context, workspace string) (gateledger.Answer, bool) {
	ans, err := gateledger.LatestForWorktree(ctx, workspace, gateledger.KindLocalGate)
	if err != nil || !ans.Reusable {
		return ans, false
	}
	return ans, true
}

// ConfirmUnitFromLedger records a ledger pass in a validate document whose
// `unit_tests` block does not already say the suite ran. A block that ran
// keeps its own verdict, so a recorded failure is never overwritten by a
// pass. It reports whether it changed the document.
func ConfirmUnitFromLedger(doc map[string]any, ans gateledger.Answer) bool {
	if !ans.Reusable || tierRan(doc, "unit_tests") {
		return false
	}
	block, _ := doc["unit_tests"].(map[string]any)
	if block == nil {
		block = map[string]any{}
	}
	block["ran"] = true
	block["passed"] = true
	block["source"] = UnitSourceGateLedger
	block["tree"] = ans.Pass.Tree
	doc["unit_tests"] = block
	return true
}

// UnitTestsLog is the gate log a validate document names in
// `unit_tests.log`, or "".
func UnitTestsLog(doc map[string]any) string {
	block, _ := doc["unit_tests"].(map[string]any)
	s, _ := block["log"].(string)
	return strings.TrimSpace(s)
}

// TestOutcomes is what a gate log says about individual tests.
type TestOutcomes struct {
	Passed map[string]bool
	Failed map[string]bool
	// Lines holds, per name, the matched result text of the gate log line that
	// recorded its result (the first failing one for a failed name), without
	// any trailing message, backticks or excess length, so it is safe to quote.
	// ParseTestOutcomes fills it.
	Lines map[string]string
}

// goTestResultRE matches `go test -v` result lines, nested subtests
// included: `--- PASS: TestX (0.35s)`, `    --- FAIL: TestX/sub (0.00s)`.
var goTestResultRE = regexp.MustCompile(`^\s*--- (PASS|FAIL): (\S+) \(`)

// ParseGoTestOutcomes reads per-test results from a gate log. Only Go's own
// result lines count: anything else that happens to say PASS proves nothing
// about a named test. A test reported both ways (a -count run with a flake)
// is failed.
func ParseGoTestOutcomes(path string) (TestOutcomes, error) {
	out := TestOutcomes{Passed: map[string]bool{}, Failed: map[string]bool{}}
	f, err := os.Open(path)
	if err != nil {
		return out, fmt.Errorf("open gate log: %w", err)
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		m := goTestResultRE.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		if m[1] == "PASS" {
			out.Passed[m[2]] = true
		} else {
			out.Failed[m[2]] = true
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("read gate log: %w", err)
	}
	for name := range out.Failed {
		delete(out.Passed, name)
	}
	return out, nil
}

// jestTimingPattern is jest's trailing `(5 ms)` / `(1.2 s)` timing.
const jestTimingPattern = `(?:\s+\(\d+(?:\.\d+)?\s*m?s\))?`

var (
	// jestPassRE / jestFailRE match jest's verbose per-test lines:
	// `  ✓ renders the header (5 ms)`, `  ✕ rejects bad input (3 ms)`.
	jestPassRE = regexp.MustCompile(`^\s*[✓✔√]\s+(.+?)` + jestTimingPattern + `\s*$`)
	jestFailRE = regexp.MustCompile(`^\s*[✕✖×]\s+(.+?)` + jestTimingPattern + `\s*$`)
	// jestFailHeaderRE matches a jest failure header, `● Suite › nested › title`.
	jestFailHeaderRE = regexp.MustCompile(`^\s*●\s+(.+?)\s*$`)
	// pytestVerboseRE matches `pytest -v` lines:
	// `tests/test_a.py::Cls::test_x[p1] PASSED  [ 50%]`.
	pytestVerboseRE = regexp.MustCompile(`^(\S+::[^\s\[]+(?:\[[^\]]*\])?)\s+(PASSED|FAILED|ERROR)\b`)
	// pytestSummaryRE matches `pytest -rA` summary lines:
	// `FAILED tests/test_a.py::test_x[p1] - AssertionError`.
	pytestSummaryRE = regexp.MustCompile(`^(PASSED|FAILED|ERROR)\s+(\S+::[^\s\[]+(?:\[[^\]]*\])?)`)
)

// jestNonTestHeaders are jest `●` headers that name no test.
var jestNonTestHeaders = map[string]bool{"Console": true, "Test suite failed to run": true}

// maxResultLine caps a quoted result line.
const maxResultLine = 200

// quotableLine makes matched result text safe inside a Markdown code span.
func quotableLine(s string) string {
	s = strings.ReplaceAll(strings.TrimSpace(s), "`", "'")
	if r := []rune(s); len(r) > maxResultLine {
		s = string(r[:maxResultLine]) + "…"
	}
	return s
}

// pytestName reduces a pytest node id to the bare function name a criterion
// writes: `tests/test_a.py::Cls::test_x[p1]` is `test_x`.
func pytestName(nodeID string) string {
	if i := strings.LastIndex(nodeID, "::"); i >= 0 {
		nodeID = nodeID[i+2:]
	}
	name, _, _ := strings.Cut(nodeID, "[")
	return name
}

// ParseTestOutcomes reads per-test results from a gate log in Go, jest and
// pytest formats (#2963), keyed by the names a criterion uses: Go `TestX` and
// `TestX/sub`, a jest test title (the last ` › ` segment of a failure header),
// and a pytest function name without its class or `[param]`. Skipped, xfail
// and xpass lines are neither. A name reported both ways is failed, and
// Lines keeps the line that recorded the result that stands.
func ParseTestOutcomes(path string) (TestOutcomes, error) {
	out := TestOutcomes{Passed: map[string]bool{}, Failed: map[string]bool{}, Lines: map[string]string{}}
	f, err := os.Open(path)
	if err != nil {
		return out, fmt.Errorf("open gate log: %w", err)
	}
	defer f.Close()
	passLines := map[string]string{}
	record := func(name string, passed bool, line string) {
		if name == "" {
			return
		}
		line = quotableLine(line)
		if passed {
			out.Passed[name] = true
			if _, ok := passLines[name]; !ok {
				passLines[name] = line
			}
			return
		}
		if !out.Failed[name] {
			out.Lines[name] = line
		}
		out.Failed[name] = true
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := sc.Text()
		if m := goTestResultRE.FindStringSubmatch(line); m != nil {
			record(m[2], m[1] == "PASS", "--- "+m[1]+": "+m[2])
		} else if m := pytestVerboseRE.FindStringSubmatch(line); m != nil {
			record(pytestName(m[1]), m[2] == "PASSED", m[1]+" "+m[2])
		} else if m := pytestSummaryRE.FindStringSubmatch(line); m != nil {
			record(pytestName(m[2]), m[1] == "PASSED", m[1]+" "+m[2])
		} else if m := jestPassRE.FindStringSubmatch(line); m != nil {
			record(m[1], true, "✓ "+m[1])
		} else if m := jestFailRE.FindStringSubmatch(line); m != nil {
			record(m[1], false, "✕ "+m[1])
		} else if m := jestFailHeaderRE.FindStringSubmatch(line); m != nil && !jestNonTestHeaders[m[1]] {
			parts := strings.Split(m[1], " › ")
			record(strings.TrimSpace(parts[len(parts)-1]), false, "● "+m[1])
		}
	}
	if err := sc.Err(); err != nil {
		return out, fmt.Errorf("read gate log: %w", err)
	}
	for name := range out.Failed {
		delete(out.Passed, name)
	}
	for name, line := range passLines {
		if out.Passed[name] {
			out.Lines[name] = line
		}
	}
	return out, nil
}

// LogFromPass reports whether the gate log at path was written by the ledger
// pass pass: its last write falls inside that run's window. Without a pass
// for the current tree, no log can be tied to it, so a stale log from an
// earlier run never answers for named tests (#2941).
func LogFromPass(path string, pass *gateledger.Event) bool {
	if pass == nil {
		return false
	}
	finish, err := time.Parse(time.RFC3339Nano, pass.TS)
	if err != nil {
		return false
	}
	info, err := os.Stat(path)
	if err != nil {
		return false
	}
	start := finish.Add(-time.Duration(pass.Seconds)*time.Second - logWindowSlack)
	mt := info.ModTime()
	return !mt.Before(start) && !mt.After(finish.Add(logWindowSlack))
}

// logWindowSlack absorbs clock granularity and the gap between the log's last
// write and the ledger's finish event.
const logWindowSlack = 2 * time.Minute
