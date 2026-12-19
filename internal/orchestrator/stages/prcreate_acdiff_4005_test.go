package stages

import (
	"strings"
	"testing"
)

const (
	tracker4005    = "src/RecommendationTracker.ts"
	trackerOld4005 = "import { execSync } from \"node:child_process\";\nexecSync(`gh issue view ${n}`);\n"
	trackerNew4005 = "import { execFileSync } from \"node:child_process\";\n// gh issue view via argv\n" +
		"execFileSync(\"gh\", [\"issue\", \"view\", n]);\n"
	// acLockRange is a lockfile-range criterion from a downstream repository.
	acLockRange = "`package-lock.json` resolves no `minimatch` version in the range `>= 7.4.0, <= 11.0.7`: " +
		"every `\"node_modules/**/minimatch\"` entry is 11.0.10 or later."
)

// repo4005 diffs the #3968 change: the tracker swaps `execSync(` for
// `execFileSync(`, the semgrep allowlist drops a line holding `gh`, and the
// changelog and a sibling file mention `execSync` — none of which is the
// tracker, so none may decide the clause.
func repo4005(t *testing.T, tracker string) *ACDiff {
	t.Helper()
	return repo3582(t,
		map[string]string{
			tracker4005:               trackerOld4005,
			".semgrep/allowlist.yaml": "rules:\n  - gh-exec\n  - keepme\n",
			"src/other.ts":            "export const a = 1;\n",
		},
		map[string]string{
			tracker4005:               tracker,
			".semgrep/allowlist.yaml": "rules:\n  - keepme # edited\n",
			"src/other.ts":            "export const a = 1;\nexecSync(\"ls\");\n",
			"CHANGELOG.md":            "# Changelog\n\n## [Unreleased]\n\n- Replace `execSync` with `execFileSync` for `gh`.\n",
		})
}

func TestVerifyACAgainstDiff_4005_NegatedRemoval(t *testing.T) {
	cases := []struct {
		name     string
		tracker  string
		ac       string
		ok       bool
		status   string
		evidence string
		absent   []string
	}{
		{"#3968 criterion met", trackerNew4005, ac4004, true, ACMet,
			"no `execSync` in `" + tracker4005 + "`", []string{"allowlist", "CHANGELOG", "other.ts"}},
		{"#3968 criterion unmet names the line", trackerNew4005 + "execSync(`gh pr view ${n}`);\n", ac4004, true, ACUnmet,
			"`execSync` still present at `" + tracker4005 + ":4`", []string{"allowlist", "CHANGELOG"}},
		{"is left", trackerNew4005, "no `execSync` is left in `" + tracker4005 + "`", true, ACMet, tracker4005, nil},
		{"are present, unmet", trackerOld4005, "no `execSync` calls are present in `" + tracker4005 + "`", true, ACUnmet,
			tracker4005 + ":1", nil},
		{"identifier matches whole words only", trackerNew4005,
			"No `execSync` or `exec` call remains in `" + tracker4005 + "`", true, ACMet, tracker4005, nil},
		{"bare file name resolves to the diffed path", trackerNew4005,
			"no `execSync` remains in `RecommendationTracker.ts`", true, ACMet, tracker4005, nil},
		{"no file named goes to the judge", trackerNew4005, "no `execSync` call remains", false, "", "", nil},
		{"that file with no earlier file goes to the judge", trackerNew4005,
			"no `execSync` remains in that file", false, "", "", nil},
		{"remains unchanged stays a preservation", trackerNew4005, "`keepme` remains unchanged", true, ACUnmet,
			"allowlist", nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			d := repo4005(t, c.tracker)
			got, ok := VerifyACAgainstDiff(c.ac, nil, d, ACTestState{})
			if ok != c.ok || got.Status != c.status || !strings.Contains(got.Evidence, c.evidence) {
				t.Fatalf("got %+v ok=%v, want ok=%v %s with %q", got, ok, c.ok, c.status, c.evidence)
			}
			for _, a := range c.absent {
				if strings.Contains(got.Evidence, a) {
					t.Errorf("evidence %q cites %q, which the clause does not name", got.Evidence, a)
				}
			}
		})
	}
}

// A deleted file holds nothing, so the clause is met.
func TestVerifyACAgainstDiff_4005_DeletedFile(t *testing.T) {
	d := repo3582(t, map[string]string{"src/a.ts": "execSync(\"x\");\n", "src/b.ts": "x\n"},
		map[string]string{"src/b.ts": "y\n"})
	gitOut(t, d.Workdir, "rm", "-q", "src/a.ts")
	d = collect(t, d.Workdir)
	got, ok := VerifyACAgainstDiff("no `execSync` remains in `src/a.ts`", nil, d, ACTestState{})
	if !ok || got.Status != ACMet {
		t.Fatalf("got %+v ok=%v, want met", got, ok)
	}
}

func TestVerifyACOnMerge_4005_NegatedRemoval(t *testing.T) {
	const ac = "no `execSync` call remains in `" + tracker4005 + "`"
	dir, merge := mergeRepo(t, func(dir string) { writeFile(t, dir, tracker4005, trackerNew4005) })
	if met, ev := judgeOnMerge(t, dir, merge, ac); !met || !strings.Contains(ev, tracker4005) {
		t.Errorf("absent at the merge: met=%v (%s), want met", met, ev)
	}
	dir, merge = mergeRepo(t, func(dir string) { writeFile(t, dir, tracker4005, trackerOld4005) })
	if met, ev := judgeOnMerge(t, dir, merge, ac); met || !strings.Contains(ev, tracker4005+":1") {
		t.Errorf("present at the merge: met=%v (%s), want unmet naming the line", met, ev)
	}
}

func lock4005(entries map[string]string) string {
	var b strings.Builder
	b.WriteString("{\n  \"name\": \"x\",\n  \"lockfileVersion\": 3,\n  \"packages\": {\n    \"\": {\"name\": \"x\"}")
	for k, v := range entries {
		b.WriteString(",\n    \"" + k + "\": {\"version\": \"" + v + "\"}")
	}
	b.WriteString("\n  }\n}\n")
	return b.String()
}

func TestVerifyACAgainstDiff_4005_LockfileRange(t *testing.T) {
	base := lock4005(map[string]string{"node_modules/minimatch": "10.2.6"})
	v1 := "{\"lockfileVersion\": 1, \"dependencies\": {\"foo\": {\"version\": \"1.0.0\", " +
		"\"dependencies\": {\"minimatch\": {\"version\": \"9.0.0\"}}}}}\n"
	cases := []struct {
		name     string
		lock     string
		ac       string
		ok       bool
		status   string
		evidence string
	}{
		{"dashboard#1110 met", lock4005(map[string]string{"node_modules/minimatch": "11.0.12"}), acLockRange, true, ACMet,
			"node_modules/minimatch@11.0.12"},
		{"dashboard#1110 unmet names entry and version", lock4005(map[string]string{
			"node_modules/minimatch":                      "11.0.12",
			"node_modules/foo/node_modules/minimatch":     "10.2.6",
			"node_modules/foo/node_modules/not-minimatch": "1.0.0",
		}), acLockRange, true, ACUnmet, "`node_modules/foo/node_modules/minimatch` 10.2.6"},
		{"floor below 11.0.10 is unmet", lock4005(map[string]string{"node_modules/minimatch": "11.0.8"}), acLockRange,
			true, ACUnmet, "below 11.0.10"},
		{"range alone", lock4005(map[string]string{"node_modules/minimatch": "11.0.8"}),
			"`package-lock.json` resolves no `minimatch` version in the range `>= 7.4.0, <= 11.0.7`", true, ACMet,
			"none in `>= 7.4.0, <= 11.0.7`"},
		{"lockfile v1 nested entry", v1,
			"`package-lock.json` resolves no `minimatch` versions within `>=7.4.0 <=11.0.7`", true, ACUnmet,
			"`node_modules/foo/node_modules/minimatch` 9.0.0"},
		{"caret range goes to the judge", lock4005(map[string]string{"node_modules/minimatch": "11.0.12"}),
			"`package-lock.json` resolves no `minimatch` version in the range `^10.0.0`", false, "", ""},
		{"no entry for the package goes to the judge", lock4005(map[string]string{"node_modules/glob": "1.0.0"}),
			acLockRange, false, "", ""},
		{"other lockfiles go to the judge", "", "`yarn.lock` resolves no `minimatch` version in `<= 11.0.7`",
			false, "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			branch := map[string]string{"README.md": "touched\n"}
			if c.lock != "" {
				branch["package-lock.json"] = c.lock
			}
			d := repo3582(t, map[string]string{"package-lock.json": base}, branch)
			got, ok := VerifyACAgainstDiff(c.ac, nil, d, ACTestState{})
			if ok != c.ok || got.Status != c.status || !strings.Contains(got.Evidence, c.evidence) {
				t.Fatalf("got %+v ok=%v, want ok=%v %s with %q", got, ok, c.ok, c.status, c.evidence)
			}
		})
	}
}

func TestACParseRangeAndSemver_4005(t *testing.T) {
	for r, want := range map[string]int{
		">= 7.4.0, <= 11.0.7": 2,
		">=7.4.0 <11.0.0":     2,
		"1.2.3":               1,
		"= v1.2.3-beta.1":     1,
		"^1.2.3":              0,
		"~1.2":                0,
		">=1.0.0 || <0.5.0":   0,
		">=":                  0,
		"1.x":                 0,
		"":                    0,
	} {
		set, ok := acParseRange(r)
		if (want > 0) != ok || len(set) != want {
			t.Errorf("acParseRange(%q) = %v ok=%v, want %d terms", r, set, ok, want)
		}
	}
	for _, c := range []struct {
		a, b string
		want int
	}{
		{"11.0.10", "11.0.7", 1},
		{"10.2.6", "11.0.7", -1},
		{"1.0.0-beta", "1.0.0", -1},
		{"1.0.0-alpha.2", "1.0.0-alpha.10", -1},
		{"1.0.0-alpha", "1.0.0-alpha.1", -1},
		{"1.0.0-1", "1.0.0-alpha", -1},
		{"1.0.0+build", "1.0.0", 0},
	} {
		if got, ok := acSemverCmp(c.a, c.b); !ok || got != c.want {
			t.Errorf("acSemverCmp(%q, %q) = %d ok=%v, want %d", c.a, c.b, got, ok, c.want)
		}
	}
	if _, ok := acSemverCmp("file:../x", "1.0.0"); ok {
		t.Error("acSemverCmp accepted a non-semver version")
	}
}

// A span only in a comment is not code, and a bare name two diffed files
// share names neither, so the judge decides.
func TestVerifyACAgainstDiff_4005_CommentAndAmbiguity(t *testing.T) {
	d := repo3582(t, map[string]string{"a/x.ts": "execSync(1);\n", "b/x.ts": "1\n"},
		map[string]string{"a/x.ts": "// was execSync\nexecFileSync(1);\n", "b/x.ts": "2\n"})
	if got, ok := VerifyACAgainstDiff("no `execSync` remains in `a/x.ts`", nil, d, ACTestState{}); !ok || got.Status != ACMet {
		t.Errorf("comment-only span: got %+v ok=%v, want met", got, ok)
	}
	if got, ok := VerifyACAgainstDiff("no `execSync` remains in `x.ts`", nil, d, ACTestState{}); ok {
		t.Errorf("ambiguous bare name: got %+v, want the judge", got)
	}
	if got, ok := VerifyACAgainstDiff("no `execSync` remains in `c/missing.ts`", nil, d, ACTestState{}); ok {
		t.Errorf("unreadable file: got %+v, want the judge", got)
	}
}

// A bare lockfile name resolves to the one diffed lockfile; a traversal path
// and a non-semver version go to the judge.
func TestVerifyACAgainstDiff_4005_LockfilePaths(t *testing.T) {
	d := repo3582(t, map[string]string{"web/package-lock.json": lock4005(map[string]string{"node_modules/minimatch": "10.2.6"})},
		map[string]string{"web/package-lock.json": lock4005(map[string]string{"node_modules/minimatch": "11.0.12"})})
	if got, ok := VerifyACAgainstDiff(acLockRange, nil, d, ACTestState{}); !ok || got.Status != ACMet ||
		!strings.Contains(got.Evidence, "web/package-lock.json") {
		t.Errorf("bare lockfile name: got %+v ok=%v, want met on web/package-lock.json", got, ok)
	}
	ac := "`../web/package-lock.json` resolves no `minimatch` version in the range `<= 11.0.7`"
	if got, ok := VerifyACAgainstDiff(ac, nil, d, ACTestState{}); ok {
		t.Errorf("traversal path: got %+v, want the judge", got)
	}
	d = repo3582(t, map[string]string{"package-lock.json": lock4005(map[string]string{"node_modules/minimatch": "10.2.6"})},
		map[string]string{"package-lock.json": lock4005(map[string]string{"node_modules/minimatch": "file:../mm"})})
	if got, ok := VerifyACAgainstDiff(acLockRange, nil, d, ACTestState{}); ok {
		t.Errorf("non-semver version: got %+v, want the judge", got)
	}
}

func TestVerifyACOnMerge_4005_LockfileRange(t *testing.T) {
	dir, merge := mergeRepo(t, func(dir string) {
		writeFile(t, dir, "package-lock.json", lock4005(map[string]string{"node_modules/minimatch": "11.0.12"}))
	})
	if met, ev := judgeOnMerge(t, dir, merge, acLockRange); !met || !strings.Contains(ev, "11.0.12") {
		t.Errorf("no version in range at the merge: met=%v (%s), want met", met, ev)
	}
	dir, merge = mergeRepo(t, func(dir string) {
		writeFile(t, dir, "package-lock.json", lock4005(map[string]string{"node_modules/minimatch": "10.2.6"}))
	})
	if met, ev := judgeOnMerge(t, dir, merge, acLockRange); met || !strings.Contains(ev, "10.2.6") {
		t.Errorf("version in range at the merge: met=%v (%s), want unmet", met, ev)
	}
	if met, ev := judgeOnMerge(t, dir, merge, "`package-lock.json` resolves no `minimatch` version in `^10.0.0`"); met ||
		!strings.HasPrefix(ev, "undecidable:") {
		t.Errorf("caret range at the merge: met=%v (%s), want undecidable", met, ev)
	}
}

func TestACInRange_4005(t *testing.T) {
	for _, c := range []struct {
		v, r string
		want bool
	}{
		{"7.4.0", ">= 7.4.0, <= 11.0.7", true},
		{"11.0.7", ">= 7.4.0, <= 11.0.7", true},
		{"11.0.8", ">= 7.4.0, <= 11.0.7", false},
		{"7.3.9", ">= 7.4.0, <= 11.0.7", false},
		{"1.0.0", "> 1.0.0", false},
		{"1.0.1", ">1.0.0", true},
		{"2.0.0", "< 2.0.0", false},
		{"1.9.9", "<2.0.0", true},
		{"1.2.3", "1.2.3", true},
		{"1.2.4", "= 1.2.3", false},
	} {
		set, ok := acParseRange(c.r)
		if !ok {
			t.Fatalf("acParseRange(%q) failed", c.r)
		}
		if in, ok := acInRange(c.v, set); !ok || in != c.want {
			t.Errorf("acInRange(%q, %q) = %v ok=%v, want %v", c.v, c.r, in, ok, c.want)
		}
	}
}
