package adapters

import (
	"fmt"
	"runtime"
	"slices"
	"sync"
	"testing"
)

// openCodeProbeConcurrency bounds how many opencode processes the probes run
// at once, independent of -parallel and GOMAXPROCS (#3563). It scales with the
// host because the step runs alone since #3143, so a fixed 4 left most of a
// large gate host idle (#4092). The floor of 4 keeps CI's 4-vCPU runners as
// they were; the cap of 16 bounds memory.
func openCodeProbeConcurrency(cpus int) int {
	return min(max(cpus/2, openCodeProbeMin), openCodeProbeMax)
}

const (
	openCodeProbeMin = 4
	openCodeProbeMax = 16
)

// openCodeProbeEach runs probe once per name, each in its own subtest, at most
// openCodeProbeConcurrency at a time. It returns once every probe has
// finished, so the caller can aggregate their results.
//
// The bound is held by parallel worker subtests ("probes/worker-k"), each of
// which runs its probes as serial subtests. A probe subtest therefore starts
// only when its process is about to run, and its reported time is its own:
// with a semaphore taken inside parallel subtests every subtest also counted
// its time in the queue (#4092). Subtests, not goroutines: openCodeModelsFrom
// calls t.Fatalf and t.TempDir, which belong to the goroutine of their own t.
func openCodeProbeEach(t *testing.T, names []string, probe func(t *testing.T, name string)) {
	t.Helper()
	queue := make(chan string, len(names))
	for _, name := range names {
		queue <- name
	}
	close(queue)
	n := min(openCodeProbeConcurrency(runtime.NumCPU()), max(len(names), 1))
	t.Run("probes", func(t *testing.T) {
		for k := 1; k <= n; k++ {
			t.Run(fmt.Sprintf("worker-%d", k), func(t *testing.T) {
				t.Parallel()
				for name := range queue {
					t.Run(name, func(t *testing.T) { probe(t, name) })
				}
			})
		}
	})
}

// openCodeUnboundLoads is the binding check of the single-variable catalog
// probes (TestOpenCodeCatalogEnvMatchesTheBinary): each provider listed with
// only v set, absent from the no-variable baseline, whose env entry does not
// hold v. It returns one sorted line per such provider. It is untagged so the
// negative case below runs in every ordinary go test (#4092).
func openCodeUnboundLoads(baseline map[string]bool, v string, listed []string, env map[string][]string) []string {
	var out []string
	for _, key := range listed {
		if !baseline[key] && !slices.Contains(env[key], v) {
			out = append(out, fmt.Sprintf("%s alone loads %q, and openCodeCatalogEnv[%q] = %q", v, key, key, env[key]))
		}
	}
	slices.Sort(out)
	return out
}

func TestOpenCodeUnboundLoadsFlagsAnUnknownBinding(t *testing.T) {
	env := map[string][]string{
		"alpha": {"ALPHA_API_KEY"},
		"beta":  {"BETA_API_KEY"},
		"free":  nil,
	}
	baseline := map[string]bool{"free": true}
	cases := []struct {
		name   string
		v      string
		listed []string
		want   []string
	}{
		{
			name:   "a provider bound to a different variable is reported",
			v:      "ALPHA_API_KEY",
			listed: []string{"alpha", "beta"},
			want:   []string{`ALPHA_API_KEY alone loads "beta", and openCodeCatalogEnv["beta"] = ["BETA_API_KEY"]`},
		},
		{
			name:   "a provider the env does not hold is reported",
			v:      "ALPHA_API_KEY",
			listed: []string{"gamma"},
			want:   []string{`ALPHA_API_KEY alone loads "gamma", and openCodeCatalogEnv["gamma"] = []`},
		},
		{name: "a baseline provider is not reported", v: "ALPHA_API_KEY", listed: []string{"free", "alpha"}},
		{name: "a correctly bound provider is not reported", v: "BETA_API_KEY", listed: []string{"beta"}},
		{
			name:   "the output is sorted",
			v:      "OTHER_KEY",
			listed: []string{"beta", "alpha", "free"},
			want: []string{
				`OTHER_KEY alone loads "alpha", and openCodeCatalogEnv["alpha"] = ["ALPHA_API_KEY"]`,
				`OTHER_KEY alone loads "beta", and openCodeCatalogEnv["beta"] = ["BETA_API_KEY"]`,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := openCodeUnboundLoads(baseline, tc.v, tc.listed, env); !slices.Equal(got, tc.want) {
				t.Errorf("openCodeUnboundLoads = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestOpenCodeProbeConcurrencyClampsToTheHost(t *testing.T) {
	for cpus, want := range map[int]int{1: 4, 8: 4, 9: 4, 10: 5, 30: 15, 32: 16, 64: 16} {
		if got := openCodeProbeConcurrency(cpus); got != want {
			t.Errorf("openCodeProbeConcurrency(%d) = %d, want %d", cpus, got, want)
		}
	}
}

// TestOpenCodeProbeEachRunsEveryNameOnceWithinTheBound: the pool must neither
// drop nor repeat a probe, or the catalog check passes without probing some
// variables, and must not run more than the bound at once.
func TestOpenCodeProbeEachRunsEveryNameOnceWithinTheBound(t *testing.T) {
	names := make([]string, 50)
	for i := range names {
		names[i] = fmt.Sprintf("V%02d", i)
	}
	var (
		mu             sync.Mutex
		seen           = map[string]int{}
		inFlight, peak int
	)
	release := make(chan struct{})
	go func() {
		// Hold each probe briefly so concurrent workers overlap.
		for range names {
			release <- struct{}{}
		}
	}()
	openCodeProbeEach(t, names, func(t *testing.T, name string) {
		mu.Lock()
		seen[name]++
		inFlight++
		peak = max(peak, inFlight)
		mu.Unlock()
		<-release
		mu.Lock()
		inFlight--
		mu.Unlock()
	})
	for _, name := range names {
		if seen[name] != 1 {
			t.Errorf("probe %s ran %d times, want 1", name, seen[name])
		}
	}
	if len(seen) != len(names) {
		t.Errorf("probes ran %d distinct names, want %d", len(seen), len(names))
	}
	if bound := openCodeProbeConcurrency(runtime.NumCPU()); peak > bound {
		t.Errorf("peak concurrency %d exceeds the bound %d", peak, bound)
	}
	openCodeProbeEach(t, nil, func(t *testing.T, name string) { t.Errorf("probe ran for %q with no names", name) })
}
