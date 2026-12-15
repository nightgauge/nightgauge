package orchestrator

import (
	"log"
	"math"
	"sort"
	"strings"

	"github.com/nightgauge/nightgauge/internal/intelligence/routing"
	"github.com/nightgauge/nightgauge/internal/platform"
	"github.com/nightgauge/nightgauge/internal/state"
)

// The scheduler's pre-flight cost estimate (#3496, Part R).
//
// Go has no cost estimator on purpose: #1213 deleted it so that one estimator
// (the SDK's estimatePipelineCost) is the only one. What this file mirrors is
// not an estimator but one deterministic statistic over the shared run
// history: the whole-run historical-p75 cohort of #3364
// (packages/nightgauge/src/utils/wholeRunCalibration.ts), which the extension
// publishes first whenever it qualifies. The shared fixture
// testdata/whole_run_calibration.json is asserted by both implementations so
// they cannot drift.

// Whole-run cohort constants; each mirrors its namesake in
// wholeRunCalibration.ts.
const (
	minWholeRunSamples = 3  // MIN_WHOLE_RUN_SAMPLES
	minRoutingSamples  = 5  // MIN_ROUTING_SAMPLES
	wholeRunWindow     = 30 // WHOLE_RUN_WINDOW
	// completedRunCostLimit is getCompletedRunCosts' default limit: the most
	// recent completed runs the cohort is drawn from.
	completedRunCostLimit = 200
	// maxRoutingAssignments bounds routingCouldNarrow's enumeration. Above it
	// the answer is "could narrow", so the estimate is omitted, never guessed.
	maxRoutingAssignments = 4096
)

// Whole-run cohort sources, the TS WholeRunSource values.
const (
	wholeRunSourceNone        = "none"
	wholeRunSourceSameSize    = "same-size"
	wholeRunSourceSameRouting = "same-routing"
)

// History record vocabulary completedRunCosts filters on, as
// getCompletedRunCosts does.
const (
	historyRecordTypeRun   = "run"
	historyOutcomeComplete = "complete"
)

// estimateBasisHistoricalP75 is the platform's estimateBasis for a figure
// taken from the whole-run cohort, the value the extension sends for it.
const estimateBasisHistoricalP75 = "historical-p75"

// completedRunCost is one completed run priced as a whole (TS
// CompletedRunCost). SizeLabel is nil for an unlabelled run (TS null).
type completedRunCost struct {
	TotalCostUSD float64           `json:"totalCostUsd"`
	SizeLabel    *string           `json:"sizeLabel"`
	StageModels  map[string]string `json:"stageModels"`
	RecordedAt   string            `json:"recordedAt"`
}

// wholeRunCalibration is the TS WholeRunCalibration: CostUSD is nil when no
// cohort qualifies (source "none").
type wholeRunCalibration struct {
	CostUSD     *float64 `json:"costUsd"`
	SampleCount int      `json:"sampleCount"`
	Source      string   `json:"source"`
}

// modelBand reduces a model id to its family band (TS modelBand): the first
// TIER_BANDS entry, in the SDK's ascending order, the lower-cased id contains.
func modelBand(model string) string {
	m := strings.ToLower(model)
	bands := routing.TierBandsStrongestFirst
	for i := len(bands) - 1; i >= 0; i-- {
		if strings.Contains(m, bands[i]) {
			return bands[i]
		}
	}
	return m
}

// sameRouting mirrors the TS rule: every stage the run dispatched a model for
// ran on the band the plan selects for that stage.
func sameRouting(run completedRunCost, planned map[string]string) bool {
	if len(run.StageModels) == 0 {
		return false
	}
	for stage, model := range run.StageModels {
		p, ok := planned[stage]
		if !ok || modelBand(p) != modelBand(model) {
			return false
		}
	}
	return true
}

// p75Sorted is the nearest-rank p75 over an ascending slice.
func p75Sorted(sorted []float64) float64 {
	idx := int(math.Ceil(0.75*float64(len(sorted)))) - 1
	if idx < 0 {
		idx = 0
	}
	return sorted[idx]
}

// computeWholeRunCalibration mirrors the TS function of the same name: the
// p75 whole-run cost of the most recent completed runs of sizeLabel, narrowed
// to planned routing when at least minRoutingSamples such runs exist.
func computeWholeRunCalibration(runs []completedRunCost, sizeLabel string, planned map[string]string) wholeRunCalibration {
	var sameSize []completedRunCost
	for _, r := range runs {
		if r.TotalCostUSD > 0 && r.SizeLabel != nil && *r.SizeLabel == sizeLabel {
			sameSize = append(sameSize, r)
		}
	}
	if len(sameSize) < minWholeRunSamples {
		return wholeRunCalibration{SampleCount: len(sameSize), Source: wholeRunSourceNone}
	}
	var routed []completedRunCost
	for _, r := range sameSize {
		if sameRouting(r, planned) {
			routed = append(routed, r)
		}
	}
	useRouting := len(routed) >= minRoutingSamples
	cohort := sameSize
	if useRouting {
		cohort = routed
	}
	cohort = append([]completedRunCost(nil), cohort...)
	sort.SliceStable(cohort, func(i, j int) bool { return cohort[i].RecordedAt > cohort[j].RecordedAt })
	if len(cohort) > wholeRunWindow {
		cohort = cohort[:wholeRunWindow]
	}
	costs := make([]float64, len(cohort))
	for i, r := range cohort {
		costs[i] = r.TotalCostUSD
	}
	sort.Float64s(costs)
	usd := p75Sorted(costs)
	source := wholeRunSourceSameSize
	if useRouting {
		source = wholeRunSourceSameRouting
	}
	return wholeRunCalibration{CostUSD: &usd, SampleCount: len(cohort), Source: source}
}

// routingCouldNarrow reports whether SOME planned routing would make the TS
// rule narrow runs to a same-routing cohort, i.e. whether at least
// minRoutingSamples of them can share one routing. The scheduler resolves each
// stage's model at dispatch, so it has no planned routing before the run; the
// size cohort it computes is the extension's figure only when no planned
// routing could narrow it.
//
// A run matches a planning that assigns each of its stages its band, and
// assigning a stage never unmatches a run, so the maximum is reached by an
// assignment covering every stage seen, drawn from the bands seen for it.
func routingCouldNarrow(runs []completedRunCost) bool {
	// Each run's stage -> band, computed once; runs with no dispatched stage
	// can match no routing and are dropped.
	var runBands []map[string]string
	bandsByStage := map[string]map[string]bool{}
	for _, r := range runs {
		if len(r.StageModels) == 0 {
			continue
		}
		bands := make(map[string]string, len(r.StageModels))
		for stage, model := range r.StageModels {
			b := modelBand(model)
			bands[stage] = b
			if bandsByStage[stage] == nil {
				bandsByStage[stage] = map[string]bool{}
			}
			bandsByStage[stage][b] = true
		}
		runBands = append(runBands, bands)
	}
	if len(runBands) < minRoutingSamples {
		return false
	}
	stages := make([]string, 0, len(bandsByStage))
	for stage := range bandsByStage {
		stages = append(stages, stage)
	}
	sort.Strings(stages)
	options := make([][]string, 0, len(stages))
	combos := 1
	for _, stage := range stages {
		var bands []string
		for b := range bandsByStage[stage] {
			bands = append(bands, b)
		}
		sort.Strings(bands)
		options = append(options, bands)
		combos *= len(bands)
		if combos > maxRoutingAssignments {
			return true
		}
	}
	assign := make(map[string]string, len(stages))
	var walk func(i int) bool
	walk = func(i int) bool {
		if i == len(stages) {
			n := 0
			for _, bands := range runBands {
				match := true
				for stage, b := range bands {
					if assign[stage] != b {
						match = false
						break
					}
				}
				if match {
					n++
				}
			}
			return n >= minRoutingSamples
		}
		for _, b := range options[i] {
			assign[stages[i]] = b
			if walk(i + 1) {
				return true
			}
		}
		return false
	}
	return walk(0)
}

// wholeRunEstimate is the scheduler's pre-flight estimate: the whole-run p75
// of sizeLabel's cohort, ok only when that cohort qualifies AND is the one
// the extension's rule would use whatever routing it plans. Otherwise the
// estimate is omitted, never sent as 0 and never replaced by another figure.
func wholeRunEstimate(runs []completedRunCost, sizeLabel string) (float64, bool) {
	if sizeLabel == "" {
		return 0, false
	}
	cal := computeWholeRunCalibration(runs, sizeLabel, nil)
	if cal.CostUSD == nil || cal.Source != wholeRunSourceSameSize {
		return 0, false
	}
	var sameSize []completedRunCost
	for _, r := range runs {
		if r.TotalCostUSD > 0 && r.SizeLabel != nil && *r.SizeLabel == sizeLabel {
			sameSize = append(sameSize, r)
		}
	}
	if routingCouldNarrow(sameSize) {
		return 0, false
	}
	return *cal.CostUSD, true
}

// completedRunCosts mirrors ExecutionHistoryReader.getCompletedRunCosts: the
// completed, priced run records of the history under root, most recent first,
// at most completedRunCostLimit of them.
func completedRunCosts(root string) []completedRunCost {
	// Every daily file, unlimited records (n=0), as the TS reader reads the
	// whole history; history retention (90 days by default) bounds it.
	records, err := state.NewHistoryWriter(root).ReadRecentV2(0, math.MaxInt32)
	if err != nil {
		log.Printf("pre-flight estimate: reading run history: %v", err)
		return nil
	}
	var rows []completedRunCost
	for _, rec := range records {
		if rec.RecordType != historyRecordTypeRun || rec.Outcome != historyOutcomeComplete || !(rec.Tokens.EstimatedCostUSD > 0) {
			continue
		}
		models := map[string]string{}
		for stage, usage := range rec.Tokens.PerStage {
			if usage.Model != "" {
				models[stage] = usage.Model
			}
		}
		var size *string
		if rec.Size != nil {
			s := *rec.Size
			size = &s
		}
		rows = append(rows, completedRunCost{
			TotalCostUSD: rec.Tokens.EstimatedCostUSD,
			SizeLabel:    size,
			StageModels:  models,
			RecordedAt:   rec.RecordedAt,
		})
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].RecordedAt > rows[j].RecordedAt })
	if len(rows) > completedRunCostLimit {
		rows = rows[:completedRunCostLimit]
	}
	return rows
}

// preflightBudgetEstimate is the run's pre-flight estimate as the history
// record carries it (#4144): the whole-run historical p75, the provider it was
// dispatched to and the ceiling in force. Nil when the cohort does not
// qualify: an absent block means "not estimated", never a zero.
func preflightBudgetEstimate(runs []completedRunCost, sizeLabel, provider string, ceilingUSD float64) *state.V2BudgetEstimate {
	usd, ok := wholeRunEstimate(runs, sizeLabel)
	if !ok {
		return nil
	}
	return &state.V2BudgetEstimate{
		USD:        usd,
		Source:     estimateBasisHistoricalP75,
		Provider:   provider,
		CeilingUSD: ceilingUSD,
	}
}

// stampPreflightEstimate puts the run's pre-flight estimate on its first
// stage_started event (#3455, #3496). It takes the figure the run recorded at
// dispatch, so telemetry and history carry the same number (#4144). A run
// without an estimate carries no estimate fields at all.
func stampPreflightEstimate(event *platform.PipelineEvent, est *state.V2BudgetEstimate) {
	if est == nil {
		return
	}
	usd := est.USD
	event.EstimatedCostUsd = &usd
	event.EstimateBasis = est.Source
}
