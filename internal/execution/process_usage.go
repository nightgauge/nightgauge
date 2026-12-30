package execution

import (
	"os"

	"github.com/nightgauge/nightgauge/internal/intelligence/tokens"
	"github.com/nightgauge/nightgauge/internal/state"
)

// ProcessUsage is what one agent process spent, read from its saved output.
type ProcessUsage struct {
	// Model is the model that served it, or the requested one when the output
	// names none.
	Model  string
	Tokens tokens.TokenCounts
	// CostUSD is the figure the CLI reported, else the rate card's price for
	// Tokens. CostSource says which, or CostSourceUnknown with CostUSD 0.
	CostUSD    float64
	CostSource string
}

// ReadProcessUsage totals the output an agent process on adapter wrote to path.
// model is the one it was started with. A process that was stopped has no
// closing event, so its cost is priced from the turns it finished.
func ReadProcessUsage(adapter, model, path string) (ProcessUsage, error) {
	usage := ProcessUsage{Model: model, CostSource: state.CostSourceUnknown}
	f, err := os.Open(path)
	if err != nil {
		return usage, err
	}
	defer f.Close()

	format := StreamFormatForAdapter(adapter)
	acc, served := &TokenAccumulator{}, &ServedModelTracker{}
	var reported *float64
	if err := forEachLine(f, streamLineLimit, func(line []byte) {
		event, _ := acc.ParseLine(format, string(line))
		served.Observe(event)
		if event != nil && event.TotalCostUSD != nil {
			reported = event.TotalCostUSD
		}
	}, func(_, _ []byte) {}); err != nil {
		return usage, err
	}

	switch {
	case served.ServedModel != "":
		usage.Model = served.ServedModel
	case format == StreamFormatOpenCode:
		usage.Model = ResolveOpenCodeServedModel("", "", model).Model
	}
	fiveMinute, oneHour := acc.CacheCreationByTTL()
	usage.Tokens = tokens.TokenCounts{
		Input: acc.InputTokens, Output: acc.OutputTokens, CacheRead: acc.CacheRead,
		CacheCreation5m: fiveMinute, CacheCreation1h: oneHour,
	}
	if reported != nil {
		usage.CostUSD, usage.CostSource = *reported, state.CostSourceNative
	} else if usage.Tokens != (tokens.TokenCounts{}) {
		// No tokens is not a cost of 0: the output just did not say.
		if cost, priced := tokens.CalculateCostFor(adapter, usage.Model, usage.Tokens); priced {
			usage.CostUSD, usage.CostSource = cost, state.CostSourceComputed
		}
	}
	return usage, nil
}
