package stages

import (
	"strings"
	"testing"
)

type case4357 struct {
	name, crit   string
	base, change map[string]string // deleted4357 as a body in change deletes the file
	status       string
	evidence     string
}

const deleted4357 = "\x00deleted"

func run4357(t *testing.T, cases []case4357) {
	t.Helper()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { verify4357(t, tc) })
	}
}

// verify4357 checks one case and returns the verdict for further checks.
func verify4357(t *testing.T, tc case4357) ACCheck {
	t.Helper()
	dir := repo3042(t, tc.base)
	for p, body := range tc.change {
		if body == deleted4357 {
			gitOut(t, dir, "rm", "-q", p)
			continue
		}
		writeFile(t, dir, p, body)
	}
	got, ok := VerifyACAgainstDiff(tc.crit, nil, collect(t, dir), ACTestState{})
	wantStatus(t, tc.name, got, ok, tc.status)
	if !strings.Contains(got.Evidence, tc.evidence) {
		t.Errorf("evidence %q does not hold %q", got.Evidence, tc.evidence)
	}
	return got
}

func script4357(body string) map[string]string { return map[string]string{"scripts/a.sh": body} }

const loose4357 = "unzip -o a.zip -d dir\n"

// #4357: a removal criterion reads a command-and-flag span with arguments in
// between, whichever wording asks for the removal.
func TestVerifyACAgainstDiff_Issue4357Removal(t *testing.T) {
	var cases []case4357
	for _, crit := range []string{
		"`scripts/a.sh` no longer runs `unzip -d`",
		"`scripts/a.sh` no longer calls `unzip -d`",
		"`scripts/a.sh` no longer invokes the command `unzip -d`",
		"Verify that `scripts/a.sh` no longer executes `unzip -d`",
		"`scripts/a.sh` no longer contains `unzip -d`",
		"`unzip -d` is removed from `scripts/a.sh`",
	} {
		cases = append(cases,
			case4357{crit + ": still present with arguments", crit, script4357("unzip -d x\n"), script4357(loose4357), ACUnmet, "scripts/a.sh:1"},
			case4357{crit + ": removed literally", crit, script4357("a\nunzip -d x\n"), script4357("a\n"), ACMet, "scripts/a.sh"},
			case4357{crit + ": removed with arguments", crit, script4357("a\n" + loose4357), script4357("a\n"), ACMet, "removed"},
		)
	}
	const runs = "`scripts/a.sh` no longer runs `unzip -d`"
	held := script4357("a\n" + loose4357)
	gone := script4357("a\n")
	run4357(t, append(cases,
		case4357{"nothing removed", runs, gone, script4357("a\nb\n"), "", ""},
		case4357{"both spans gone", runs + " or `tar -C`", script4357("a\n" + loose4357 + "tar -xf a.tgz -C d\n"), gone, ACMet, ""},
		case4357{"second span still there", runs + " or `tar -C`", script4357(loose4357 + "tar -xf a.tgz -C d\n"),
			script4357("tar -xf a.tgz -C d\n"), ACUnmet, "scripts/a.sh:1"},
		// The removal answers only a part of each of these.
		case4357{"another command asked for", runs + " but runs `bsdtar -x`", held, gone, "", ""},
		case4357{"comma and and", runs + ", `tar -C`, and `zip -r`", script4357("a\n" + loose4357 + "tar -xf a.tgz -C d\nzip -q -r b c\n"), gone, ACMet, ""},
		case4357{"script deleted", runs, held, script4357(deleted4357), ACMet, "scripts/a.sh"},
		case4357{"unreadable file", "`unzip -d` is removed from `scripts/a.sh` and `scripts/zz.sh`", held, gone, "", ""},
		case4357{"covered by a test", "A test asserts that " + runs, held, gone, "", ""},
		case4357{"quoted phrase", "`scripts/a.sh` drops the comment \"no longer runs `unzip -d`\"", held, gone, "", ""},
		case4357{"condition", runs + " when offline", held, gone, "", ""},
		case4357{"addition", runs + " and adds a check", held, gone, "", ""},
		case4357{"second action", runs + " and exits 1 on failure", held, gone, "", ""},
		case4357{"second message", runs + " and prints a message to the user", held, gone, "", ""},
		case4357{"second path used", runs + " and uses `scripts/b.sh`", held,
			map[string]string{"scripts/a.sh": "a\n", "scripts/b.sh": "b\n"}, "", ""},
		case4357{"second path called", runs + " but calls `scripts/b.sh`", held,
			map[string]string{"scripts/a.sh": "a\n", "scripts/b.sh": "b\n"}, "", ""},
		case4357{"second action after removed from", "`unzip -d` is removed from `scripts/a.sh` and the script exits 1", held, gone, "", ""},
		case4357{"filler words", "The script `scripts/a.sh` no longer runs the old `unzip -d` command", held, gone, ACMet, ""},
		// Not the object of the phrase: the rule does not decide it.
		case4357{"other object", "`scripts/a.sh` no longer uses temporary files for `unzip -d`", held, gone, "", ""},
	))
}

// #4357: a removal the rule cannot judge is never met from the span it asks to
// be gone, here still there on an edited line.
func TestVerifyACAgainstDiff_Issue4357StillThereNeverMet(t *testing.T) {
	var cases []case4357
	for _, crit := range []string{
		"`scripts/a.sh` does not run `unzip -d`",
		"`scripts/a.sh` stops using `unzip -d`",
		"`scripts/a.sh` no longer needs `unzip -d`",
		"`unzip -d` is no longer used in `scripts/a.sh`",
		"`scripts/*.sh` no longer runs `unzip -d`",
		"`scripts/a.sh` no longer runs `bsdtar` or `unzip -d`",
	} {
		cases = append(cases, case4357{crit, crit, script4357("bsdtar\nunzip -d x\n"), script4357("bsdtar\nunzip -d y\n"), "", ""})
	}
	run4357(t, cases)
	// Once it is gone, the diff is not asked to add it either.
	cases = nil
	for _, crit := range []string{
		"`scripts/a.sh` does not run `unzip -d`",
		"`scripts/a.sh` never runs `unzip -d`",
		"`scripts/a.sh` stops using `unzip -d`",
		"`scripts/a.sh` no longer needs `unzip -d`",
		"`unzip -d` is no longer used in `scripts/a.sh`",
	} {
		cases = append(cases, case4357{crit + ": gone", crit, script4357("a\n" + loose4357), script4357("a\n"), "", ""})
	}
	run4357(t, cases)
	t.Run("inherited file", func(t *testing.T) {
		dir := repo3042(t, script4357("unzip -d x\n"))
		writeFile(t, dir, "scripts/a.sh", "unzip -d y\n")
		got, ok := VerifyACAgainstDiff("The script no longer runs `unzip -d`", []string{"`scripts/a.sh` changes"}, collect(t, dir), ACTestState{})
		wantStatus(t, "inherited file", got, ok, "")
	})
}

// #4357: a kept command-and-flag span is judged by the lines that remain.
func TestVerifyACAgainstDiff_Issue4357Kept(t *testing.T) {
	const keeps = "`scripts/a.sh` keeps `unzip -d`"
	const tree = "The `unzip -d` call is unchanged"
	held := script4357("a\n" + loose4357)
	run4357(t, []case4357{
		{"removed with arguments", keeps, held, script4357("a\n"), ACUnmet, "the last line holding `unzip -d` from `scripts/a.sh`"},
		{"removed literally", keeps, script4357("a\nunzip -d x\n"), script4357("a\n"), ACUnmet, "scripts/a.sh"},
		{"removed, no file named", tree, held, script4357("a\n"), ACUnmet, "scripts/a.sh"},
		{"another line remains", keeps, script4357(loose4357 + "unzip -q b.zip -d e\n"), script4357(loose4357), "", ""},
		{"line edited", keeps, held, script4357("a\nunzip -q a.zip -d dir\n"), "", ""},
		{"untouched", keeps, held, script4357("b\n" + loose4357), ACMet, "scripts/a.sh:2"},
		{"untouched, no file named", tree, held, script4357("b\n" + loose4357), ACMet, "scripts/a.sh:2"},
		{"comment removed", keeps, script4357("# unzip -d x\n" + loose4357), script4357(loose4357), ACMet, "scripts/a.sh:1"},
		{"glob", "`scripts/*.sh` keeps `unzip -d`", held, script4357("a\n"), "", ""},
		{"its tests kept", "The `unzip -d` tests are unchanged", held, script4357("a\n"), "", ""},
		{"never there", keeps, script4357("a\n"), script4357("b\n"), ACUnmet, "not on the branch"},
		{"a tool's behaviour", "The `mytool --json` format is unchanged", script4357("a\n"), script4357("b\n"), "", ""},
		{"only in Markdown", tree, map[string]string{"docs/a.md": loose4357, "x": "a\n"}, map[string]string{"x": "b\n"}, "", ""},
		{"beside a changed span", "`unzip -d` is unchanged and `keepMe` is unchanged", script4357("keepMe\n" + loose4357),
			script4357("keepMe 2\n" + loose4357), "", ""}, // no Go definition (#4439)
		{"a result is not kept text", "`tsc --noEmit` still passes", script4357("a\n"), script4357("b\n"), "", ""},
		{"nor is a clean run", "`tsc --noEmit` stays clean", script4357("a\n"), script4357("b\n"), "", ""},
		{"kept and an addition", keeps + " and adds `newFlag`", held, script4357("a\n" + loose4357 + "newFlag\n"), ACMet, "scripts/a.sh:3"},
		{"dropped beside an addition", keeps + " and adds `newFlag`", held, script4357("a\nnewFlag\n"), ACUnmet, "unzip -d"},
	})
}

// #4357: a replaced span is not required once it is gone.
func TestVerifyACAgainstDiff_Issue4357Replaced(t *testing.T) {
	const base = "a\nbsdtar x\n"
	const crit = "`scripts/a.sh` runs `unzip -d` instead of `bsdtar`"
	run4357(t, []case4357{
		{"instead of", crit, script4357(base), script4357("a\n" + loose4357), ACMet, "adds `unzip -d`"},
		{"rather than", "`scripts/a.sh` runs `unzip -d` rather than `bsdtar`", script4357(base), script4357("a\n" + loose4357), ACMet, ""},
		{"not", "`scripts/a.sh` runs `unzip -d`, not `bsdtar`", script4357(base), script4357("a\n" + loose4357), ACMet, ""},
		{"replacement missing", crit, script4357(base), script4357("a\n"), ACUnmet, "does not add `unzip -d`"},
		{"held with arguments", "`scripts/a.sh` runs `bsdtar` instead of `unzip -d`", script4357("a\n"),
			script4357("a\nbsdtar x\n" + loose4357), ACUnmet, "unzip -d"},
		{"also asked for", crit + " and logs `bsdtar`", script4357(base), script4357("a\n" + loose4357), ACUnmet, "bsdtar"},
		{"does not", "`scripts/a.sh` runs `unzip -d` and does not `bsdtar`", script4357(base), script4357("a\n" + loose4357), ACUnmet, "bsdtar"},
		{"still there literally", crit, script4357(base), script4357(base + loose4357), "", ""},
		{"flag span still there literally", "`scripts/a.sh` runs `bsdtar` instead of `unzip -d`", script4357("unzip -d x\n"),
			script4357("unzip -d x\nbsdtar x\n"), "", ""},
		{"still under the heading", "`docs/a.md` names `unzip` instead of `bsdtar` under `## Setup`",
			map[string]string{"docs/a.md": "## Setup\n\nbsdtar\n"}, map[string]string{"docs/a.md": "## Setup\n\nunzip\nbsdtar 2\n"}, "", ""},
		{"under a heading", "`docs/a.md` names `unzip` instead of `bsdtar` under `## Setup`",
			map[string]string{"docs/a.md": "## Setup\n\nbsdtar\n"}, map[string]string{"docs/a.md": "## Setup\n\nunzip\n"}, ACMet, ""},
		{"still under another heading", "`docs/a.md` names `unzip` instead of `bsdtar` under `## Setup`",
			map[string]string{"docs/a.md": "bsdtar\n\n## Setup\n\nbsdtar\n"}, map[string]string{"docs/a.md": "bsdtar\n\n## Setup\n\nunzip\n"}, ACUnmet, "bsdtar"},
		{"added to another file", "`docs/a.md` names `unzip` instead of `bsdtar` under `## Setup`",
			map[string]string{"docs/a.md": "## Setup\n\nbsdtar\n"}, map[string]string{"docs/a.md": "## Setup\n\nunzip\n", "b.sh": "bsdtar\n"}, ACUnmet, "bsdtar"},
		{"alone under a heading", "`docs/a.md` has text instead of `bsdtar` under `## Setup`",
			map[string]string{"docs/a.md": "## Setup\n\nbsdtar\n"}, map[string]string{"docs/a.md": "## Setup\n\ntext\n"}, "", ""},
	})
}

// #4357: a preservation verb inside double quotation marks governs nothing, and
// wording that names a document in passing is not about documentation.
func TestVerifyACAgainstDiff_Issue4357Prose(t *testing.T) {
	const (
		page   = "docs/page.md"
		src    = "src/a.go"
		quoted = "`docs/page.md` corrects the sentence \"The `minClientVersion` field is unchanged\""
		spec   = "The `minClientVersion` field stays unchanged, as the spec requires"
		behave = "The documented behaviour of the `minClientVersion` field is unchanged"
		log    = "CHANGELOG.md"
	)
	base := map[string]string{page: "The `minClientVersion` field is unchanged.\n", src: "var minClientVersion = 1\n", log: "# C\n"}
	rewritten := map[string]string{page: "The field is new.\n"}
	noted := map[string]string{log: "# C\n- `minClientVersion`\n"}
	source := map[string]string{src: "var minClientVersion = 2\n"}
	run4357(t, []case4357{
		{"quoted sentence", quoted, base, rewritten, "", ""},
		{"curly quotes", "`docs/page.md` corrects “The `minClientVersion` field is unchanged”", base, rewritten, "", ""},
		{"other span beside the quotation", quoted + " and names `other`", base, rewritten, ACUnmet, "`other`"},
		{"unquoted verb still preserves", "The `minClientVersion` field is unchanged; the text says \"`other` is unchanged\"", base, source, ACUnmet, src},
		{"as the spec requires", spec, base, noted, ACMet, src},
		{"documented behaviour", behave, base, noted, ACMet, src},
		{"as the spec requires, source line", spec, base, source, ACUnmet, src},
		{"documented behaviour, source line", behave, base, source, ACUnmet, src},
		{"as documented", "`minClientVersion` remains as documented", base, noted, ACUnmet, log},
	})
}

// #4357: a call span is not found in a longer name outside Markdown.
func TestVerifyACAgainstDiff_Issue4357CallOutsideMarkdown(t *testing.T) {
	const crit = "`foo()` is unchanged"
	doc := map[string]string{"docs/a.md": "`foo()` b\n"}
	base := func(src string) map[string]string {
		return map[string]string{"docs/a.md": "`foo()` a\n", "src/a.go": src}
	}
	run4357(t, []case4357{
		{"longer name", crit, base("foobar()\n"), doc, "", ""}, // no Go definition (#4439)
		{"real call after a longer name", crit, base("foobar()\nfoo(1)\n"), doc, ACMet, "src/a.go:2"},
	})
}

// #4357: the merged-diff judge applies the same rules.
func TestVerifyACOnMerge_Issue4357(t *testing.T) {
	const path = "scripts/a.sh"
	merge := func(t *testing.T, before, after string) (string, string) {
		dir, _ := mergeRepo(t, func(dir string) { writeFile(t, dir, path, before) })
		gitOut(t, dir, "checkout", "-q", "-b", "second")
		writeFile(t, dir, path, after)
		gitOut(t, dir, "commit", "-qam", "second")
		gitOut(t, dir, "checkout", "-q", "main")
		gitOut(t, dir, "merge", "-q", "--no-ff", "-m", "second", "second")
		return dir, strings.TrimSpace(gitOut(t, dir, "rev-parse", "HEAD"))
	}
	for _, tc := range []struct {
		name, crit, before, after string
		met                       bool
		evidence                  string
	}{
		{"still there with arguments", "`unzip -d` is removed from `scripts/a.sh`", "a\nunzip -d x\n", "a\n" + loose4357, false, "scripts/a.sh:2"},
		{"removed with arguments", "`unzip -d` is removed from `scripts/a.sh`", "a\n" + loose4357, "a\n", true, "scripts/a.sh:2"},
		{"kept text removed", "`scripts/a.sh` keeps `unzip -d`", "a\n" + loose4357, "a\n", false, "last line"},
		{"quoted unchanged", "`README.md` corrects \"The `x` text is unchanged\"", "a\n", "b\n", false, "neither a preservation nor a removal"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, sha := merge(t, tc.before, tc.after)
			met, ev := judgeOnMerge(t, dir, sha, tc.crit)
			if met != tc.met || !strings.Contains(ev, tc.evidence) {
				t.Errorf("met=%v (%s), want %v holding %q", met, ev, tc.met, tc.evidence)
			}
		})
	}
}

// #4357: a search that did not answer is an error, never an absence.
func TestACGrepSpan(t *testing.T) {
	dir := repo3042(t, map[string]string{"a.txt": "foobar\nfoo(1)\n", "b.bin": "\x00zed(1)\n"})
	d := &ACDiff{Workdir: dir}
	for _, tc := range []struct {
		rev, tok, loc string
		found, fails  bool
	}{
		{"", "foo()", "a.txt:2", true, false},
		{"HEAD", "foo()", "a.txt:2", true, false},
		{"HEAD", "absent()", "", false, false},
		{"", "zed()", "", false, true}, // a binary file: the line is not shown
		{"nosuchrev", "foo()", "", false, true},
		{"--help", "foo()", "", false, true},
	} {
		loc, found, err := acGrepSpan(d, tc.rev, tc.tok, acSpanMatcher(tc.tok))
		if loc != tc.loc || found != tc.found || (err != nil) != tc.fails {
			t.Errorf("rev %q tok %q: %q %v %v, want %q %v fails=%v", tc.rev, tc.tok, loc, found, err, tc.loc, tc.found, tc.fails)
		}
	}
}
