package reclaim

import "time"

// commitAge is how long ago committedAt was, relative to now. A zero
// committedAt, or one in the future, yields 0.
func commitAge(committedAt, now time.Time) time.Duration {
	if committedAt.IsZero() {
		return 0
	}
	if d := now.Sub(committedAt); d > 0 {
		return d
	}
	return 0
}

// wholeDays is d in whole days, truncated toward zero: the unit every leak
// report uses.
func wholeDays(d time.Duration) int {
	return int(d.Hours() / 24)
}
