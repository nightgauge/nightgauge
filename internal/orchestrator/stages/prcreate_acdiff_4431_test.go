package stages

import (
	"path/filepath"
	"strings"
	"testing"
)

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
		{"glob", "`scripts/*.sh` no longer uses `git add -A`", held, two("a\n", add), "", ""},
		{"glob beside a file that holds it", "`scripts/*.sh` and `scripts/a.sh` no longer use `git add -A`", held, edited, ACUnmet, "scripts/a.sh:2"},
		{"blank span", "`scripts/a.sh` no longer uses ` `", held, edited, "", ""},
		{"bold phrase, removed", "`scripts/a.sh` **no longer uses** `git add -A`", held, gone, "", ""},
		{"bold phrase, added elsewhere", "`scripts/a.sh` **no longer** uses `git add -A`", held, two("a\n", add), "", ""},
		{"bold phrase, still there", "`scripts/a.sh` **no longer uses** `git add -A`", held, edited, ACUnmet, "scripts/a.sh:2"},
		// A span the phrase does not govern gets no decision either: it comes after "no longer".
		{"not governed, added", "`scripts/a.sh` no longer runs twice and logs `newFlag`", held, script4357("a\nnewFlag\n"), "", ""},
		{"not governed, absent", "`scripts/a.sh` no longer runs twice and logs `newFlag`", held, gone, "", ""},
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

// #4431: every wording of the phrase, and every place its subject or section can
// stand, gives the same three answers: unmet while the file holds the span, else
// no decision, whatever another file adds.
func TestVerifyACAgainstDiff_Issue4431Wordings(t *testing.T) {
	const (
		a, b = "scripts/a.sh", "scripts/b.sh"
		add  = "git add -A\n"
		body = "a\nnewFlag\n"
	)
	base := map[string]string{a: "a\n" + add, b: "a\n"}
	var cases []case4357
	for _, crit := range []string{
		"`scripts/a.sh` no longer uses or calls `git add -A`",
		"`scripts/a.sh` no longer uses, calls, or runs `git add -A`",
		"`scripts/a.sh` no longer uses: `git add -A`",
		"`scripts/a.sh` no longer uses (`git add -A`)",
		"`scripts/a.sh` no longer uses the staging command (`git add -A`)",
		"`scripts/a.sh` is no longer using `git add -A`",
		"`scripts/a.sh` no longer uses \"`git add -A`\"",
		"`scripts/a.sh` no longer uses `git add -A` and does not contain `foo`",
		"`scripts/a.sh` does not contain `foo` and no longer uses `git add -A`",
		"`scripts/a.sh` no longer uses a blanket `git add -A`",
		"`scripts/a.sh` no longer uses commands such as `git add -A`",
		"`scripts/a.sh` no longer uses blanket commands (e.g. `git add -A`)",
		"`scripts/a.sh` no longer uses staging commands, for example `git add -A`",
		"`scripts/a.sh` documents `newFlag` and no longer uses `git add -A`",
		"`scripts/a.sh` will no longer be using `git add -A`",
		"`scripts/a.sh` no longer uses `git add -A`, `newFlag` is logged",
		"`scripts/a.sh` no longer uses `git add -A` and `newFlag` is logged",
		"`scripts/a.sh` no longer uses `git commit -a`, `git add -A` and `foo`",
		"A test asserts that `scripts/a.sh` no longer uses `git add -A`",
		"`scripts/a.sh` no longer uses the old and unsafe `git add -A`",
		"`scripts/a.sh` no longer uses the unscoped, repository-wide `git add -A`",
		"`scripts/a.sh` no longer uses either `git add -A` or `git commit -a`",
		"`scripts/a.sh` no longer uses both `git commit -a` and `git add -A`",
		"`scripts/a.sh` no longer uses `git commit -a` nor `git add -A`",
		"`scripts/a.sh` no longer uses temporary files or `git add -A`",
		"`scripts/a.sh` no longer uses `scripts/old.sh` or `git add -A`",
		"`scripts/a.sh` no longer uses `git add -A` or `scripts/old.sh`",
		"`scripts/*.sh` and `scripts/a.sh` no longer use `git add -A`",
		"`scripts/a.sh` and `scripts/*.sh` no longer use `git add -A`",
		"`scripts/a.sh` logs `newFlag` and no longer uses `git add -A`",
		"`scripts/a.sh` exits 1 and no longer uses `git add -A`",
		"`scripts/a.sh` exits 1, and no longer uses `git add -A`",
		"`scripts/a.sh` keeps `a` and no longer uses `git add -A`",
		"`scripts/a.sh` calls `scripts/b.sh` and no longer uses `git add -A`",
		"`scripts/a.sh` no longer uses `foo bar` and no longer uses `git add -A`",
		"The pipeline no longer uses (`git add -A`) in the file `scripts/a.sh`",
	} {
		cases = append(cases,
			case4357{crit + ": held", crit, base, script4357(body + add), ACUnmet, "`git add -A` still present at `scripts/a.sh:3`"},
			case4357{crit + ": gone", crit, base, script4357(body), "", ""},
			case4357{crit + ": added elsewhere", crit, base, map[string]string{a: body, b: add}, "", ""},
		)
	}
	// No verdict in any state: the phrase, its object or its subject is unclear.
	for _, crit := range []string{
		"`scripts/a.sh` no longer directly calls `git add -A`",
		"`scripts/a.sh` no longer ever uses `git add -A`",
		"`scripts/a.sh` no longer uses the output of `git add -A`",
		"`scripts/a.sh` no longer runs the check and logs `git add -A`",
		"`scripts/a.sh` no longer uses temporary files: it logs `git add -A`",
		"`scripts/*.sh` no longer uses `git add -A`",
		"`scripts/a.sh` no longer runs `git add -A` or `unzip -d`",
		"`scripts/a.sh` exits 1 and the pipeline no longer uses `git add -A`",
		"The pipeline calls `scripts/a.sh` and no longer uses `git add -A`",
		"`scripts/a.sh` says the pipeline no longer uses `git add -A`",
		"`scripts/a.sh` no longer uses a command that stages everything (`git add -A`)",
		"`scripts/a.sh` no longer uses commands that stage files and caches (`git add -A`)",
		"`scripts/a.sh` no longer uses the staging command for all files, `git add -A`",
		"`scripts/a.sh` no longer calls out to `git add -A`",
		"`scripts/a.sh` no longer uses temp files, using `git add -A` instead",
		"`scripts/a.sh` no longer uses temp files, only `git add -A`",
		"`scripts/a.sh` no longer uses the cache, only `git add -A`",
		"`scripts/a.sh` no longer uses the cache → `git add -A`",
		"`scripts/a.sh` no longer uses temp files and instead `git add -A`",
		"When `scripts/a.sh` no longer uses temp files, `git add -A` is logged",
		"`scripts/a.sh` no longer uses temp files (`git add -A` replaces them)",
		"`scripts/a.sh` no longer uses temp files - `git add -A` replaces them",
		"`scripts/a.sh` documents that the pipeline no longer uses `git add -A`",
		"`scripts/a.sh` has a comment stating: the pipeline no longer uses `git add -A`",
		"`scripts/a.sh` exits 1 because the pipeline no longer uses `git add -A`",
		"`scripts/a.sh` exits 1 while the stage logs and no longer uses `git add -A`",
		"`scripts/a.sh` and `scripts/b.sh` no longer use the cache and log `git add -A`",
	} {
		cases = append(cases,
			case4357{crit + ": held", crit, base, script4357(body + add), "", ""},
			case4357{crit + ": gone", crit, base, script4357(body), "", ""},
			case4357{crit + ": added elsewhere", crit, base, map[string]string{a: body, b: add}, "", ""},
		)
	}
	const calls = "`scripts/a.sh` no longer calls `scripts/old.sh`"
	old := script4357("a\nscripts/old.sh\n")
	const page, setup = "docs/a.md", "`docs/a.md` no longer uses `git add -A` under `## Setup`"
	doc := func(setup, other string) map[string]string {
		return map[string]string{page: "## Setup\n\n" + setup + "\n## Other\n\n" + other}
	}
	run4357(t, append(cases,
		case4357{"path object, held", calls, old, script4357("b\nscripts/old.sh\n"), ACUnmet, "`scripts/old.sh` still present at `scripts/a.sh:2`"},
		case4357{"path object, gone", calls, old, script4357("a\n"), "", ""},
		case4357{"path object, added elsewhere", calls, old, map[string]string{a: "a\n", b: "scripts/old.sh\n"}, "", ""},
		case4357{"heading, held", setup, doc(add, "a\n"), doc("b\n"+add, "a\n"), ACUnmet, "docs/a.md:4"},
		case4357{"heading, held under another only", setup, doc(add, add), doc("b\n", add), "", ""},
		case4357{"heading, added elsewhere", setup, doc(add, "a\n"), map[string]string{page: doc("b\n", "a\n")[page], b: add}, "", ""},
		case4357{"heading, file reports it", "`docs/a.md` has a section `## Setup` that says the pipeline no longer uses `git add -A`",
			doc("a\n", "a\n"), doc("The pipeline no longer uses `git add -A`.\n", "a\n"), "", ""},
		case4357{"heading added, held", "`docs/a.md` adds `## New` and no longer uses `git add -A`", doc(add, "a\n"),
			map[string]string{page: doc(add, "a\n")[page] + "\n## New\n\nb\n"}, ACUnmet, "docs/a.md:3"},
		case4357{"command and flags, new wording", "`scripts/a.sh` is no longer using `unzip -d`",
			script4357("a\n" + loose4357), script4357("a\n"), ACMet, "removed"},
		case4357{"later path in an or list", "`scripts/a.sh` no longer uses `git add -A` or `scripts/old.sh`", old,
			script4357("b\nscripts/old.sh\n"), ACUnmet, "`scripts/old.sh` still present"},
		case4357{"path after a comma opens a new part", "`scripts/a.sh` no longer uses `git add -A`, `scripts/old.sh`", old,
			script4357("b\nscripts/old.sh\n"), "", ""},
		case4357{"helper is not the subject", "The pipeline no longer uses `git add -A` and calls `scripts/b.sh` instead", base,
			map[string]string{a: "a\n", b: add}, "", ""},
		case4357{"helper after the named file", "The pipeline no longer uses `git add -A` in `scripts/a.sh` and calls `scripts/b.sh`", base,
			map[string]string{a: "a\n", b: add}, "", ""},
		case4357{"two heading levels", "`docs/a.md` no longer uses `git add -A` under `## Setup` and `### Sub`", doc(add, "a\n"),
			doc(add+"\n### Sub\n\nb\n", "a\n"), "", ""},
		case4357{"two heading levels, held", "`docs/a.md` no longer uses `git add -A` under `## Setup` and `### Sub`", doc(add, "a\n"),
			doc("b\n\n### Sub\n\n"+add, "a\n"), ACUnmet, "docs/a.md:7"},
		case4357{"heading in a fence", setup, doc(add, "a\n"), doc("```\n## Other\n```\n"+add, "a\n"), ACUnmet, "docs/a.md:6"},
		// Text the phrase does not govern, but after "no longer": no decision.
		case4357{"new part after and", "`scripts/a.sh` no longer uses temp files and `newFlag` is logged", base, script4357(body), "", ""},
		case4357{"condition before the span", "`scripts/a.sh` no longer runs when `newFlag` is set", base, script4357(body), "", ""},
		case4357{"next sentence", "`scripts/a.sh` no longer uses temp files. It logs `newFlag`", base, script4357(body), "", ""},
		case4357{"phrase in a code span", "`scripts/a.sh` logs `no longer uses x` and `newFlag`", base,
			script4357("no longer uses x\nnewFlag\n"), ACMet, "newFlag"},
		case4357{"names a test", "`TestFoo` asserts `scripts/a.sh` no longer uses `git add -A`", base, script4357(body + add), ACUnmet, "`TestFoo` is not defined"},
		// Malformed text must not panic or bind anything.
		case4357{"ends after the phrase", "`scripts/a.sh` no longer uses", base, script4357(body), "", ""},
		case4357{"unclosed backtick", "`scripts/a.sh` no longer uses `git add -A", base, script4357(body + add), "", ""},
		case4357{"empty span", "`scripts/a.sh` no longer uses ``", base, script4357(body + add), "", ""},
	))
}

// #4431: a wording the "no longer uses" rule does not read never reaches the
// presence rules, which would judge it by what the diff adds.
func TestVerifyACAgainstDiff_Issue4431SpanAfterNoLonger(t *testing.T) {
	const a, b, add = "scripts/a.sh", "scripts/b.sh", "git add -A\n"
	base := map[string]string{a: "a\n" + add, b: "a\n"}
	var cases []case4357
	for _, crit := range []string{
		"`scripts/a.sh` no longer uses temp files or runs `git add -A`",
		"`scripts/a.sh` no longer uses temp files: it stages paths or runs `git add -A`",
		"`scripts/a.sh` no longer uses blanket staging when committing `git add -A`",
		"`scripts/a.sh` no longer _uses_ `git add -A`",
		"`scripts/a.sh` no longer makes use of `git add -A`",
		"`scripts/a.sh` no longer needs to use `git add -A`",
		"`scripts/a.sh` no  longer uses `git add -A`",
	} {
		cases = append(cases,
			case4357{crit + ": gone", crit, base, script4357("a\n"), "", ""},
			case4357{crit + ": added elsewhere", crit, base, map[string]string{a: "a\n", b: add}, "", ""},
		)
		t.Run(crit+": held", func(t *testing.T) {
			dir := repo3042(t, base)
			// The diff adds the text again, which the presence rules would read as met.
			writeFile(t, dir, a, "a\n"+add+"b\n"+add)
			got, _ := VerifyACAgainstDiff(crit, nil, collect(t, dir), ACTestState{})
			if got.Status == ACMet {
				t.Errorf("met while the file still holds the text: %+v", got)
			}
		})
	}
	// The glob and section rules are skipped too.
	const page = "docs/a.md"
	run4357(t, append(cases,
		case4357{"glob", "The stage no longer needs to update `lib/*.sh`", base, script4357("b\n"), "", ""},
		case4357{"heading", "`docs/a.md` no longer needs to use `git add -A` under `## Setup`",
			map[string]string{page: "## Setup\n\na\n"}, map[string]string{page: "## Setup\n\na\n" + add}, "", ""},
	))
}

func TestACSpanAfterNoLonger(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"it no longer uses `x`", true},
		{"No\nLonger uses `x`", true},
		{"NO\tLONGER uses `x`", true},
		{"no\u00a0longer uses `x`", true},
		{"no\vlonger uses `x`", true},
		{"no\u0085longer uses `x`", true},
		{"it _no longer_ uses `x`", true},
		{"it **no** *longer* uses `x`", true},
		{"`y` no longer uses temp files or `x`", true},
		{"`no longer` is dropped and it no longer uses `x`", true},
		{"`x` is no longer used", false},
		{"it no longer uses x", false},
		{"it logs `no longer` and `x`", false},
		{"no `x` longer `y`", false},
		{"no_longer `x`", false},
		{"casino longer `x`", false},
		{"no longerish `x`", false},
		{"", false},
	} {
		if got := acSpanAfterNoLonger(tc.raw); got != tc.want {
			t.Errorf("acSpanAfterNoLonger(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
}

// #4431: a phrase inside quotation marks is quoted text, not a claim.
func TestVerifyACAgainstDiff_Issue4431Quoted(t *testing.T) {
	const add = "git add -A\n"
	dir := repo3042(t, script4357("a\n"+add))
	writeFile(t, dir, "scripts/a.sh", "b\n"+add)
	got, _ := VerifyACAgainstDiff("`scripts/a.sh` drops the comment \"no longer uses `git add -A`\"", nil, collect(t, dir), ACTestState{})
	if strings.Contains(got.Evidence, "still present") {
		t.Errorf("quoted phrase judged as a claim: %+v", got)
	}
}

// #4431: a bare name that several diffed files share names none of them, nor an
// unchanged file of that name in the root.
func TestVerifyACAgainstDiff_Issue4431AmbiguousName(t *testing.T) {
	const add, crit = "git add -A\n", "`a.sh` no longer uses `git add -A`"
	base := map[string]string{"x/a.sh": add, "y/a.sh": add}
	change := map[string]string{"x/a.sh": "b\n" + add, "y/a.sh": "a\n"}
	run4357(t, []case4357{
		{"shared name", crit, base, change, "", ""},
		{"shared with a root file", crit, map[string]string{"a.sh": add, "x/a.sh": add, "y/a.sh": add}, change, "", ""},
	})
}

// #4431: a criterion cannot make the judge read a file outside the worktree.
func TestACDiffLines_StaysInWorktree(t *testing.T) {
	root := t.TempDir()
	writeFile(t, root, "secret.json", "x\n")
	writeFile(t, root, "repo/a.json", "x\n")
	d := &ACDiff{Workdir: filepath.Join(root, "repo")}
	if _, ok := d.lines("../secret.json"); ok {
		t.Error("read a file outside the worktree")
	}
	if _, ok := d.lines("a.json"); !ok {
		t.Error("did not read a file in the worktree")
	}
}
