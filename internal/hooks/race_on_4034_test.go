//go:build race

package hooks

// raceSlowdown scales wall-clock bounds in tests: the race detector slows
// regexp-heavy code about thirtyfold, so a production-time bound measured
// under -race asserts the detector's cost, not the code's (#4034).
const raceSlowdown = 20
