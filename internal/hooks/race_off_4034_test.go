//go:build !race

package hooks

// raceSlowdown scales wall-clock bounds in tests; see race_on_4034_test.go.
const raceSlowdown = 1
