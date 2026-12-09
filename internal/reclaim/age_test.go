package reclaim

import (
	"testing"
	"time"
)

func TestCommitAge(t *testing.T) {
	now := time.Date(2026, 5, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name string
		at   time.Time
		want time.Duration
	}{
		{"zero time is unknown age", time.Time{}, 0},
		{"future clamps to zero", now.Add(time.Hour), 0},
		{"same instant", now, 0},
		{"past is exact", now.Add(-50 * time.Hour), 50 * time.Hour},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := commitAge(tc.at, now); got != tc.want {
				t.Errorf("commitAge = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestWholeDays(t *testing.T) {
	cases := []struct {
		d    time.Duration
		want int
	}{
		{0, 0},
		{23 * time.Hour, 0},
		{71 * time.Hour, 2},
		{72 * time.Hour, 3},
		// Only StashEntry.Age can be negative (it does not clamp a future
		// CreatedAt); stash_sweep's ageDays relies on truncation toward zero.
		{-30 * time.Hour, -1},
	}
	for _, tc := range cases {
		t.Run(tc.d.String(), func(t *testing.T) {
			if got := wholeDays(tc.d); got != tc.want {
				t.Errorf("wholeDays(%v) = %d, want %d", tc.d, got, tc.want)
			}
		})
	}
}
