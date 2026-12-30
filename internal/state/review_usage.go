package state

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/nightgauge/nightgauge/internal/history"
)

// reviewUsageName is the ledger's name in the pipeline state directory.
const reviewUsageName = "review-usage.jsonl"

// ReviewUsage is what one reviewer process spent. `nightgauge review` starts
// each reviewer as a process of its own, so its tokens are in neither its
// stage's stream nor its stage's cost. The rows of a run are its record's
// Reviews, beside Tokens and never in it: the estimator forecasts a stage's own
// spend from Tokens.
type ReviewUsage struct {
	// TS is when the process ended.
	TS    string `json:"ts"`
	RunID string `json:"run_id,omitempty"`
	Issue int    `json:"issue"`
	// Stage is the stage that started it.
	Stage string `json:"stage"`
	// Reviewer is "independent" for feature-validate's review and the unit's id
	// for a feature-dev quality reviewer.
	Reviewer string `json:"reviewer"`
	Adapter  string `json:"adapter"`
	// Model is the model that served it, or the one it was started with when
	// its output names none.
	Model string `json:"model,omitempty"`
	// The four pools are disjoint, as in V2StageTokens.
	Input         int     `json:"input"`
	Output        int     `json:"output"`
	CacheRead     int     `json:"cache_read"`
	CacheCreation int     `json:"cache_creation"`
	CostUSD       float64 `json:"cost_usd"`
	// CostSource is CostSourceNative, CostSourceComputed or CostSourceUnknown.
	// An unknown cost is a placeholder 0.
	CostSource string `json:"cost_source"`
	DurationMs int64  `json:"duration_ms"`
	// Failed is true for a process that did not exit cleanly, a timeout
	// included. What it spent until then still counts.
	Failed bool `json:"failed,omitempty"`
}

// ReviewCost sums the rows' cost. unknown counts the rows whose cost is not
// known; when it is not 0 the sum is a floor.
func ReviewCost(rows []ReviewUsage) (usd float64, unknown int) {
	for _, r := range rows {
		usd += r.CostUSD
		if r.CostSource == CostSourceUnknown {
			unknown++
		}
	}
	return usd, unknown
}

// AppendReviewUsage adds one row to the ledger of the clone holding root,
// stamping TS when it is empty.
func AppendReviewUsage(root string, row ReviewUsage) error {
	dir, err := PipelineStateDir(root)
	if err != nil {
		return fmt.Errorf("review usage: %w", err)
	}
	if row.TS == "" {
		row.TS = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return history.AppendJSONL(filepath.Join(dir, reviewUsageName), row)
}

// ReviewUsageForRun returns a run's rows, oldest first. A line that does not
// parse is skipped.
func ReviewUsageForRun(root, runID string) ([]ReviewUsage, error) {
	if runID == "" {
		return nil, nil
	}
	dir, err := PipelineStateDir(root)
	if err != nil {
		return nil, fmt.Errorf("review usage: %w", err)
	}
	f, err := os.Open(filepath.Join(dir, reviewUsageName))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("review usage: %w", err)
	}
	defer f.Close()
	var rows []ReviewUsage
	lines := bufio.NewScanner(f)
	for lines.Scan() {
		var row ReviewUsage
		if json.Unmarshal(lines.Bytes(), &row) == nil && row.RunID == runID {
			rows = append(rows, row)
		}
	}
	if err := lines.Err(); err != nil {
		return rows, fmt.Errorf("review usage: %w", err)
	}
	return rows, nil
}
