package git

import (
	"strings"
	"testing"
)

func TestParseConflictEntries(t *testing.T) {
	paths, stages, err := ParseConflictEntries([]string{
		"100644 aa 1\tb c", "100644 bb 3\tb c", "100644 cc 2\ta"})
	if err != nil || strings.Join(paths, ",") != "b c,a" ||
		stages["b c"] != (ConflictStages{StageAncestor: true, StageBase: true}) ||
		stages["a"] != (ConflictStages{StageBranch: true}) {
		t.Fatalf("got %q, %v, %v", paths, stages, err)
	}
	for _, bad := range []string{"", "a.txt", "100644 aa 2\t", "100644 2\ta", "100644 aa 0\ta", "100644 aa 4\ta"} {
		if _, _, err := ParseConflictEntries([]string{bad}); err == nil || !strings.Contains(err.Error(), "unexpected conflict entry") {
			t.Errorf("%q: err = %v, want it refused", bad, err)
		}
	}
}

func TestConflictStagesBothSides(t *testing.T) {
	for _, tc := range []struct {
		stages ConflictStages
		want   bool
	}{
		{ConflictStages{StageAncestor: true, StageBranch: true, StageBase: true}, true},
		{ConflictStages{StageBranch: true, StageBase: true}, true}, // added on both sides
		{ConflictStages{StageAncestor: true, StageBranch: true}, false},
		{ConflictStages{StageAncestor: true, StageBase: true}, false},
		{ConflictStages{StageAncestor: true}, false},
	} {
		if got := tc.stages.BothSides(); got != tc.want {
			t.Errorf("%v.BothSides() = %v, want %v", tc.stages, got, tc.want)
		}
	}
}
