package detect

import "strings"

// Slot names one check a `commands.*` key can override. A named type keeps a
// misspelled slot from compiling.
type Slot string

// Command slots, in the order ci discovery lists a framework's fallback
// checks: cheap static checks first, the test suite last (#3493).
const (
	SlotFormat    Slot = "format"
	SlotLint      Slot = "lint"
	SlotTypecheck Slot = "typecheck"
	SlotAnalyze   Slot = "analyze"
	SlotBuild     Slot = "build"
	SlotTest      Slot = "test"
)

// CommandSlots lists every slot in canonical order.
var CommandSlots = []Slot{SlotFormat, SlotLint, SlotTypecheck, SlotAnalyze, SlotBuild, SlotTest}

// CommandOverrides carries the `commands.*` values from the merged config
// tiers. It lives here, not in internal/config, because internal/ci consumes
// it and internal/config transitively imports internal/ci (#3493).
type CommandOverrides struct {
	Test      string
	Lint      string
	Typecheck string
	Format    string
	Build     string
	Analyze   string
}

// For returns the trimmed override for slot, or "" when none is set.
func (o CommandOverrides) For(slot Slot) string {
	var v string
	switch slot {
	case SlotTest:
		v = o.Test
	case SlotLint:
		v = o.Lint
	case SlotTypecheck:
		v = o.Typecheck
	case SlotFormat:
		v = o.Format
	case SlotBuild:
		v = o.Build
	case SlotAnalyze:
		v = o.Analyze
	}
	return strings.TrimSpace(v)
}
