package stages

import "testing"

// #4431: "no longer uses" a span that is not one command word and flags is
// judged by what the named file holds, never by what the diff adds.
func TestVerifyACAgainstDiff_Issue4431NoLongerUses(t *testing.T) {
	const (
		a, b = "scripts/a.sh", "scripts/b.sh"
		uses = "`scripts/a.sh` no longer uses `git add -A`"
		add  = "git add -A\n"
	)
	held := script4357("a\n" + add)
	gone := script4357("a\n")
	edited := script4357("b\n" + add)
	two := func(x, y string) map[string]string { return map[string]string{a: x, b: y} }

	cases := []case4357{
		{"removed", uses, held, gone, "", ""},
		{"still there", uses, held, edited, ACUnmet, "`git add -A` still present at `scripts/a.sh:2`"},
		{"removed while another file adds it", uses, held, two("a\n", add), "", ""},
		{"still there while another file adds it", uses, held, two("b\n"+add, add), ACUnmet, "scripts/a.sh:2"},
		{"named file not in the diff", uses, held, map[string]string{b: "b\n"}, ACUnmet, "scripts/a.sh:2"},
		{"file deleted", uses, held, script4357(deleted4357), "", ""},
		{"file missing", "`scripts/zz.sh` no longer uses `git add -A`", held, two("a\n", add), "", ""},
		{"bare name, still there", "`a.sh` no longer uses `git add -A`", held, edited, ACUnmet, "scripts/a.sh:2"},
		{"bare name, removed", "`a.sh` no longer uses `git add -A`", held, two("a\n", add), "", ""},
		{"bare name, deleted", "`a.sh` no longer uses `git add -A`", held, two(deleted4357, add), "", ""},
		{"second file holds it", "`scripts/a.sh` and `scripts/b.sh` no longer use `git add -A`",
			two(add, add), two("a\n", "b\n"+add), ACUnmet, "scripts/b.sh:2"},
		{"second span held", uses + " or `git commit -a`", script4357(add + "git commit -a\n"),
			script4357("git commit -a\n"), ACUnmet, "`git commit -a` still present at `scripts/a.sh:1`"},
		{"with an addition, still there", uses + " and adds `newFlag`", held, script4357("newFlag\n" + add), ACUnmet, "scripts/a.sh:2"},
		{"with an addition, removed", uses + " and adds `newFlag`", held, script4357("a\nnewFlag\n"), "", ""},
		{"first file deleted, second holds it", "`scripts/a.sh` and `scripts/b.sh` no longer use `git add -A`",
			two(add, add), two(deleted4357, "b\n"+add), ACUnmet, "scripts/b.sh:2"},
		{"first file missing, second holds it", "`zz.sh` and `scripts/b.sh` no longer use `git add -A`",
			two(add, add), two("a\n", "b\n"+add), ACUnmet, "scripts/b.sh:2"},
		{"bare name of a root file", "`run.sh` no longer uses `git add -A`",
			map[string]string{"run.sh": add, "x/run.sh": add}, map[string]string{"x/run.sh": "a\n"}, ACUnmet, "`run.sh:1`"},
		{"inside a longer line", uses, held, script4357("  git add -A && git commit\n"), ACUnmet, "scripts/a.sh:1"},
		{"with arguments in between", uses, held, script4357("git add -v -A\n"), "", ""},
		{"declaration is not a use", "`src/a.go` no longer calls `foo()`",
			map[string]string{"src/a.go": "func foo(x int)\nfoo()\n"}, map[string]string{"src/a.go": "func foo(x int)\n"}, "", ""},
		{"a test asserts it, still there", "A test asserts that " + uses, held, edited, ACUnmet, "scripts/a.sh:2"},
		// These shapes get no decision, and the added text does not give one.
		{"glob", "`scripts/*.sh` no longer uses `git add -A`", held, two("a\n", add), "", ""},
		{"glob beside a file that holds it", "`scripts/*.sh` and `scripts/a.sh` no longer use `git add -A`", held, edited, "", ""},
		{"blank span", "`scripts/a.sh` no longer uses ` `", held, edited, "", ""},
		{"path first in the list, added elsewhere", "`scripts/a.sh` no longer uses `scripts/old.sh` or `git add -A`",
			script4357("scripts/old.sh\n" + add), two("a\n", add), "", ""},
		{"path first in the list, removed", "`scripts/a.sh` no longer uses `scripts/old.sh` or `git add -A`",
			script4357("scripts/old.sh\n" + add), gone, "", ""},
		{"bold phrase, removed", "`scripts/a.sh` **no longer uses** `git add -A`", held, gone, "", ""},
		{"bold phrase, added elsewhere", "`scripts/a.sh` **no longer** uses `git add -A`", held, two("a\n", add), "", ""},
		{"bold phrase, still there", "`scripts/a.sh` **no longer uses** `git add -A`", held, edited, ACUnmet, "scripts/a.sh:2"},
		{"qualifier, removed", "`scripts/a.sh` no longer uses a blanket `git add -A`", held, gone, "", ""},
		{"qualifier, added elsewhere", "`scripts/a.sh` no longer uses a blanket `git add -A`", held, two("a\n", add), "", ""},
		{"adverb, removed", "`scripts/a.sh` no longer directly calls `git add -A`", held, gone, "", ""},
		{"adverb, added elsewhere", "`scripts/a.sh` no longer directly calls `git add -A`", held, two("a\n", add), "", ""},
		// A span the phrase does not govern is still judged by the presence rules.
		{"not governed, added", "`scripts/a.sh` no longer runs twice and logs `newFlag`", held, script4357("a\nnewFlag\n"), ACMet, "newFlag"},
		{"not governed, absent", "`scripts/a.sh` no longer runs twice and logs `newFlag`", held, gone, ACUnmet, "newFlag"},
		{"joined qualifiers, removed", "`scripts/a.sh` no longer uses the old and unsafe `git add -A`", held, gone, "", ""},
		{"comma qualifiers, added elsewhere", "`scripts/a.sh` no longer uses the unscoped, repository-wide `git add -A`", held, two("a\n", add), "", ""},
		{"part of a longer word", "`scripts/a.sh` no longer runs `sed`", held, script4357("# used\nsed-x\n"), "", ""},
		{"whole word", "`scripts/a.sh` no longer runs `sed`", held, script4357("used\n/usr/bin/sed x\n"), ACUnmet, "scripts/a.sh:2"},
		{"longer flag", "`scripts/a.sh` no longer uses `git add -A`", held, script4357("git add -All\n"), "", ""},
		{"moved to a helper", "`scripts/a.sh` no longer uses `git add -A` and calls `scripts/b.sh` instead", held, two("a\n", add), "", ""},
		{"moved to a helper, still there", "`scripts/a.sh` no longer uses `git add -A` and calls `scripts/b.sh` instead", held, two("b\n"+add, "b\n"), ACUnmet, "scripts/a.sh:2"},
		{"another file is nearest", "`scripts/a.sh` calls `scripts/b.sh` and no longer uses `git add -A`", held, two("a\n", add), "", ""},
		{"file after the span", "The pipeline no longer uses `git add -A` in `scripts/a.sh`", held, edited, ACUnmet, "scripts/a.sh:2"},
		{"file after the span, removed", "The pipeline no longer uses `git add -A` in `scripts/a.sh`", held, two("a\n", add), "", ""},
		{"file before with prose", "In `scripts/a.sh`, the stage no longer uses `git add -A`", held, edited, ACUnmet, "scripts/a.sh:2"},
		{"a file listed after a longer path that contains it", "`run scripts/a.sh/b.sh`, `scripts/a.sh` and `a.sh/b.sh` no longer use `git add -A`", held, edited, ACUnmet, "scripts/a.sh:2"},
		{"no file named", "The pipeline no longer uses `git add -A`", held, two("a\n", add), "", ""},
		{"heading", "`docs/a.md` no longer uses `git add -A` under `## Setup`",
			map[string]string{"docs/a.md": "## Setup\n\n" + add + "\n## Other\n\n" + add},
			map[string]string{"docs/a.md": "## Setup\n\n## Other\n\n" + add}, "", ""},
		{"list with a command and flags, removed", "`scripts/a.sh` no longer runs `bsdtar` or `unzip -d`",
			script4357("a\nbsdtar\nunzip -d x\n"), gone, "", ""},
	}
	for _, verb := range []string{"runs", "calls", "invokes", "executes"} {
		crit := "`scripts/a.sh` no longer " + verb + " `git add -A`"
		cases = append(cases,
			case4357{verb + ": removed", crit, held, gone, "", ""},
			case4357{verb + ": still there", crit, held, edited, ACUnmet, "scripts/a.sh:2"},
			case4357{verb + ": added elsewhere", crit, held, two("a\n", add), "", ""},
		)
	}
	run4357(t, cases)
}
