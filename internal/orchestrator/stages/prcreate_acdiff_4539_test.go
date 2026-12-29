package stages

import (
	"strings"
	"testing"
)

type case4539 struct {
	case4357
	absent string // text the evidence must not hold
}

func run4539(t *testing.T, cases []case4539) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := verify4357(t, tc.case4357)
			if tc.absent != "" && strings.Contains(got.Evidence, tc.absent) {
				t.Errorf("evidence %q holds %q", got.Evidence, tc.absent)
			}
		})
	}
}

// #4539: a span after "instead of in the ..." names what the change replaces.
// The first criterion is #4528's, verbatim.
func TestVerifyACAgainstDiff_Issue4539ReplacedPlace(t *testing.T) {
	const crit = "`internal/orchestrator/stages` is listed in `scripts/go-test-shards.txt` as a `shard` line, " +
		"so its tests run as separate `go test -run` processes instead of in the unsharded `--rest` pass."
	const shards = "scripts/go-test-shards.txt"
	const missingRest = "does not add `--rest`"
	file := func(body string) map[string]string { return map[string]string{shards: body} }
	base := file("# list\ngo-test-shard --rest\n")
	const added = "shard internal/orchestrator/stages 5\n# each shard is one go test -run process\n"
	const leading = "Instead of in the unsharded `--rest` pass, `scripts/a.sh` runs `newCall`"
	const direct = "`scripts/a.sh` runs `newCall` instead of in `--rest`"
	const nested = "`scripts/a.sh` calls `newCall` instead of in the parser inside `runMain`"
	const verb = "`scripts/a.sh` calls `newCall` instead of in the parser sets `runMain`"
	const parser = "`scripts/a.sh` calls `oldCall` instead of in the parser and `newCall`"

	run4539(t, []case4539{
		{case4357{"sharded pass added, unsharded removed", crit, base, file("# list\n" + added), ACMet, "go test -run"}, missingRest},
		{case4357{"rather than", strings.Replace(crit, "instead of", "rather than", 1), base, file("# list\n" + added), ACMet, "go test -run"}, missingRest},
		{case4357{"required span not added", crit, base, file("# list\nshard internal/orchestrator/stages 5\n"), ACUnmet, "`go test -run`"}, "--rest"},
		{case4357{"replaced span still held", crit, base, file("# list\ngo-test-shard --rest\n" + added), "", ""}, ""},
		{case4357{"no article", direct, script4357("a\nx --rest\n"), script4357("a\nnewCall\n"), ACMet, "newCall"}, missingRest},
		{case4357{"replaced span first", leading, script4357("a\nx --rest\n"), script4357("a\nnewCall\n"), ACMet, "newCall"}, missingRest},
		{case4357{"replaced span first, required span not added", leading, script4357("a\nx --rest\n"), script4357("a\nb\n"), ACUnmet, "`newCall`"}, "--rest"},
		{case4357{"second place phrase", nested, script4357("a\n"), script4357("a\nnewCall\n"), ACUnmet, "`runMain`"}, ""},
		{case4357{"verb after the place", verb, script4357("a\n"), script4357("a\nnewCall\n"), ACUnmet, "`runMain`"}, ""},
		{case4357{"another statement after the place", parser, script4357("a\n"), script4357("a\noldCall\n"), ACUnmet, "`newCall`"}, "`oldCall`"},
	})
}

func TestACReplaced_Issue4539(t *testing.T) {
	for crit, want := range map[string]bool{
		"runs `a` instead of `X`":                             true,
		"runs `a` instead of in the `X` pass":                 true,
		"runs `a` instead of in the old unsharded `X` pass":   true,
		"runs `a` rather than via an `X` call":                true,
		"runs `a` instead of in `X`":                          true,
		"Instead of in the unsharded `X` pass, it runs `a`":   true,
		"Instead of `X`, it runs `a`":                         true,
		"Instead of in the parser and `X`, it runs `a`":       false,
		"Not `X`, it runs `a`":                                false,
		"runs `a` instead of in the previous `X` pass":        true,
		"runs `a` instead of in the serverless `X` pass":      true,
		"runs `a` instead of in the very old unsharded `X`":   false,
		"runs `a` instead of in the parser, `X`":              false,
		"runs `a` instead of in the parser and `X`":           false,
		"runs `a` instead of in the gate with `X`":            false,
		"runs `a` instead of in the parser inside `X`":        false,
		"runs `a` instead of in the loop in `X`":              false,
		"runs `a` instead of at the end from `X`":             false,
		"runs `a` instead of in the parser sets `X`":          false,
		"runs `a` instead of in the parser passes `X`":        false,
		"runs `a` instead of in the gate. The script has `X`": false,
		"runs `a` instead of in the `X` pass and adds `X`":    false,
	} {
		if got := acReplaced(crit, "X"); got != want {
			t.Errorf("acReplaced(%q) = %v, want %v", crit, got, want)
		}
	}
	for _, prep := range strings.Fields("in on at from by via through with under inside within as") {
		if crit := "runs `a` instead of " + prep + " the old `X`"; !acReplaced(crit, "X") {
			t.Errorf("acReplaced(%q) = false, want true", crit)
		}
	}
	for _, word := range strings.Fields("and or but then that which when where while if so with via by " +
		"through using to for is are add adds run runs use uses call calls " +
		"in on at from under inside within as into onto of over after before without " +
		"has does sets writes must will should") {
		if crit := "runs `a` instead of in the parser " + word + " `X`"; acReplaced(crit, "X") {
			t.Errorf("acReplaced(%q) = true, want false", crit)
		}
	}
}

// #4539: `i/N` in a longer span stands for a concrete ratio. The criterion is
// #4528's, verbatim.
func TestVerifyACAgainstDiff_Issue4539Ratio(t *testing.T) {
	const span = "go test ... internal/orchestrator/stages shard i/N"
	const crit = "`scripts/ci-local-steps.txt` lists the new `" + span + "` steps, and no `--rest` step runs that package."
	const only = "`scripts/ci-local-steps.txt` lists the new `" + span + "` steps"
	dots := strings.Replace(only, "...", "…", 1)
	steps := func(body string) map[string]string {
		return map[string]string{"scripts/ci-local-steps.txt": "# steps\n" + body}
	}
	const race = "go test -race internal/orchestrator/stages shard "
	const lacks = "does not add"

	run4539(t, []case4539{
		{case4357{"digits", only, steps(""), steps(race + "1/5\n"), ACMet, span}, lacks},
		{case4357{"letter and digit", only, steps(""), steps(race + "i/4\n"), ACMet, span}, lacks},
		{case4357{"unicode ellipsis", dots, steps(""), steps(race + "1/5\n"), ACMet, "shard i/N"}, lacks},
		{case4357{"other package", only, steps(""), steps("go test -race internal/other shard 1/5\n"), ACUnmet, span}, ""},
		{case4357{"no shard", only, steps(""), steps(strings.TrimSuffix(race, " shard ") + "\n"), ACUnmet, span}, ""},
		{case4357{"full criterion", crit, steps(""), steps(race + "1/5\n"), ACMet, span}, lacks},
		{case4357{"full criterion, other package", crit, steps(""), steps("go test -race internal/other shard 1/5\n"), ACUnmet, span}, ""},
	})
}

// #4539: a command-and-flag span reads the ratio with arguments in between.
func TestVerifyACAgainstDiff_Issue4539RatioFlag(t *testing.T) {
	const add = "`scripts/a.sh` runs `jest --shard=i/N`"
	const gone = "`scripts/a.sh` no longer runs `jest --shard=i/N`"
	const held = "a\njest --ci --shard=1/3\n"
	run4357(t, []case4357{
		{"added", add, script4357("a\n"), script4357(held), ACMet, "scripts/a.sh:2"},
		{"no ratio", add, script4357("a\n"), script4357("a\njest --ci --shard=all\n"), ACUnmet, "does not add"},
		{"still there", gone, script4357(held), script4357("b\njest --ci --shard=1/3\n"), ACUnmet, "scripts/a.sh:2"},
		{"gone", gone, script4357(held), script4357("a\n"), ACMet, "scripts/a.sh"},
	})
}

// #4539: a removal criterion reads the ratio too.
func TestVerifyACAgainstDiff_Issue4539RatioRemoval(t *testing.T) {
	const crit = "`scripts/a.sh` no longer contains `shard i/N`"
	run4357(t, []case4357{
		{"still there", crit, script4357("a\nshard 1/5\n"), script4357("b\nshard 1/5\n"), ACUnmet, "scripts/a.sh:2"},
		{"gone", crit, script4357("a\nshard 1/5\n"), script4357("a\n"), ACMet, "scripts/a.sh"},
	})
}

// #4539: what an `i/N` span matches, and that the fixed text searched for first
// is on every line it matches.
func TestACSpanMatcher_Ratio(t *testing.T) {
	for _, tc := range []struct {
		tok, line string
		want      bool
	}{
		{"shard i/N", "go test ./a shard 1/5", true},
		{"shard i/N", "shard i/4", true},
		{"shard i/N", "shard i/N", true},
		{"shard i/N", "shard x/y", false},
		{"shard i/N", "shard 1/5x", false},
		{"shard i/N", "part 1/5", false},
		{"i/N shards", "3/10 shards", true},
		{"shard=i/N", `"shard": "2/3"`, true},
		{"shard=i/N", "Shard=2/3", true},
		{"shard=i/N", "shard=two", false},
		{"--shard=i/N", "run --shard=2/3", true},
		{"go test … shard i/N", "go test -race shard 1/5", true},
		{"/files/{id} part i/N", "/files/$x part 1/2", true},
		{"a/i/N", "a/i/N", true},
		{"a/i/N", "a/1/5", false},
		{"shard i/N/x", "shard 1/5/x", false},
		{"shard i/N.txt", "shard 1/5.txt", false},
		{"x-i/N y", "x-1/5 y", false},
		{"shard i/Next", "shard 1/5", false},
		{"i/N shards", "v3/10 shards", false},
		{"shard i/N of i/N", "shard 1/5 of 2/3", true},
		{"shard i/N in a/i/N", "shard 1/5 in a/i/N", true},
		{"shard i/N in a/i/N", "shard 1/5 in a/2/3", false},
		{"shard i/N in /a/{id}/b", "shard 1/5 in /a/$x/b", true},
		{"i/N", "1/5", false},
		{"i/N", "i/N", true},
		{"(i/N)", "(1/5)", false},
		{"... i/N", "at 1/5", false},
	} {
		if got := acSpanMatcher(tc.tok)(tc.line); got != tc.want {
			t.Errorf("acSpanMatcher(%q)(%q) = %v, want %v", tc.tok, tc.line, got, tc.want)
		}
		if lit := acGrepLiteral(tc.tok); tc.want && !strings.Contains(tc.line, lit) {
			t.Errorf("acGrepLiteral(%q) = %q, which %q lacks", tc.tok, lit, tc.line)
		}
	}
}
