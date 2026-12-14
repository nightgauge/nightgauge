package detect

import "testing"

func TestCommandOverridesFor(t *testing.T) {
	o := CommandOverrides{
		Test: " make test ", Lint: "make lint", Typecheck: "make tc",
		Format: "make fmt", Build: "make build", Analyze: "make analyze",
	}
	want := map[Slot]string{
		SlotTest: "make test", SlotLint: "make lint", SlotTypecheck: "make tc",
		SlotFormat: "make fmt", SlotBuild: "make build", SlotAnalyze: "make analyze",
	}
	for _, slot := range CommandSlots {
		if got := o.For(slot); got != want[slot] {
			t.Errorf("For(%q) = %q, want %q", slot, got, want[slot])
		}
	}
	if got := (CommandOverrides{Lint: "   "}).For(SlotLint); got != "" {
		t.Errorf("blank override = %q, want empty", got)
	}
}
