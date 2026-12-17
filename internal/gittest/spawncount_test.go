package gittest

import (
	"reflect"
	"testing"
)

func TestStripGlobalPairs(t *testing.T) {
	for _, tc := range []struct{ in, want []string }{
		{[]string{"-C", "/x", "-c", "a=b", "diff", "--name-only"}, []string{"diff", "--name-only"}},
		{[]string{"diff", "-C", "--name-only"}, []string{"diff", "-C", "--name-only"}},
		{[]string{"status"}, []string{"status"}},
		{[]string{"-C"}, []string{"-C"}},
	} {
		if got := stripGlobalPairs(tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("stripGlobalPairs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
