package execution

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/nightgauge/nightgauge/internal/gittest"
)

// TestEveryProductionSweepCallSiteOpensTheMergedPRDoor is a SOURCE-level test,
// and it is source-level on purpose (#916).
//
// `MergedPRLookup` shipped in #593 with a careful doc comment and two unit
// tests, and for its entire life no production call site set it. Every
// behavioural test passed, because each supplied the callback itself. The
// mechanism was never broken; the wiring never existed. That is the **Unpinned
// Wiring** class in docs/FAILURE_TAXONOMY.md — a guarantee produced by WHERE a
// thing is constructed, which the mechanism's own tests structurally cannot
// see — and the only test that can see it is one that looks at the
// construction sites.
//
// So: every non-test composite literal of WorktreeSweepOptions or
// StrandedBranchOptions in the tree must name MergedPRLookup. Setting it to a
// nil-returning expression is fine and is the documented closed door; OMITTING
// it is the failure, because omission is invisible and silent — exactly how
// this lasted from #593 to #916.
//
// Tests are exempt: a test that constructs its own door is doing the right
// thing, and requiring the field there would be noise.
func TestEveryProductionSweepCallSiteOpensTheMergedPRDoor(t *testing.T) {
	root := repoRoot(t)

	var missing []string
	count := 0
	fset := token.NewFileSet()

	// One walk (#4023): it used to walk the tree twice, parsing every .go
	// file each time. A file that never names a watched type cannot hold a
	// literal of one, so it is not parsed at all.
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			if gittest.TolerateConcurrentScratchWrite(err) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "dist", "out":
				return filepath.SkipDir
			}
			if gittest.IsScratchOutputDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			if gittest.TolerateConcurrentScratchWrite(rerr) {
				return nil
			}
			return rerr
		}
		rel, _ := filepath.Rel(root, path)
		m, n, perr := watchedSweepLiterals(fset, rel, src)
		if perr != nil {
			// A file this test cannot parse is not a finding about wiring.
			return nil
		}
		missing = append(missing, m...)
		count += n
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		t.Fatalf("production sweep call site(s) omit MergedPRLookup, so the second door is closed there and nothing says so:\n  %s\n"+
			"Set the field — a nil-returning expression is the documented closed door; omission is the #593 bug.",
			strings.Join(missing, "\n  "))
	}

	// A guard against the guard: if the walk found no literals at all, this
	// test is vacuous and would stay green through any refactor that renamed
	// the types out from under it.
	if count == 0 {
		t.Fatal("found no production WorktreeSweepOptions/StrandedBranchOptions literals at all — this test is asserting nothing")
	}
}

// watchedSweepTypes are the option types whose every production literal must
// name MergedPRLookup.
var watchedSweepTypes = map[string]bool{
	"WorktreeSweepOptions":  true,
	"StrandedBranchOptions": true,
}

// watchedSweepLiterals reports the literals of a watched type in one file's
// source that omit MergedPRLookup, as "rel:line:col Type", and how many
// watched literals the file holds. A source that never names a watched type
// is skipped unparsed: a composite literal of one names its type in the text,
// the same identifier litTypeName matches.
func watchedSweepLiterals(fset *token.FileSet, rel string, src []byte) (missing []string, count int, err error) {
	named := false
	for name := range watchedSweepTypes {
		if bytes.Contains(src, []byte(name)) {
			named = true
			break
		}
	}
	if !named {
		return nil, 0, nil
	}
	file, err := parser.ParseFile(fset, rel, src, parser.SkipObjectResolution)
	if err != nil {
		return nil, 0, err
	}
	ast.Inspect(file, func(n ast.Node) bool {
		lit, ok := n.(*ast.CompositeLit)
		if !ok {
			return true
		}
		name := litTypeName(lit)
		if !watchedSweepTypes[name] {
			return true
		}
		count++
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			if id, ok := kv.Key.(*ast.Ident); ok && id.Name == "MergedPRLookup" {
				return true
			}
		}
		missing = append(missing, rel+":"+itoaLine(fset, lit.Pos())+" "+name)
		return true
	})
	return missing, count, nil
}

// TestWatchedSweepLiteralsFlagsAnOmittedMergedPRLookup pins the guard's
// detection (#4023): a watched literal without MergedPRLookup is reported,
// qualified or bare, and one that names it, even as nil, is not.
func TestWatchedSweepLiteralsFlagsAnOmittedMergedPRLookup(t *testing.T) {
	src := []byte(`package p

import "github.com/nightgauge/nightgauge/internal/execution"

var a = execution.WorktreeSweepOptions{RepoRoot: "x"}
var b = StrandedBranchOptions{}
var c = execution.WorktreeSweepOptions{MergedPRLookup: nil}
var d = StrandedBranchOptions{MergedPRLookup: lookup}
`)
	missing, count, err := watchedSweepLiterals(token.NewFileSet(), "p/p.go", src)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if count != 4 {
		t.Errorf("count = %d, want 4", count)
	}
	want := []string{"p/p.go:5:9 WorktreeSweepOptions", "p/p.go:6:9 StrandedBranchOptions"}
	if strings.Join(missing, "|") != strings.Join(want, "|") {
		t.Errorf("missing = %q, want %q", missing, want)
	}

	// Not valid Go: only the prefilter's skip, not a parse, returns no error.
	none, n, err := watchedSweepLiterals(token.NewFileSet(), "q.go", []byte("package q\n\nfunc ("))
	if err != nil || len(none) != 0 || n != 0 {
		t.Errorf("unwatched source: missing=%q count=%d err=%v", none, n, err)
	}
}

func litTypeName(lit *ast.CompositeLit) string {
	switch t := lit.Type.(type) {
	case *ast.Ident:
		return t.Name
	case *ast.SelectorExpr:
		return t.Sel.Name
	}
	return ""
}

func itoaLine(fset *token.FileSet, pos token.Pos) string {
	return strings.TrimPrefix(fset.Position(pos).String(), fset.Position(pos).Filename+":")
}

// repoRoot walks up from the package directory to the module root, so the test
// is independent of where `go test` is invoked from.
func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for i := 0; i < 10; i++ {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	t.Fatal("could not find the module root (no go.mod above the package directory)")
	return ""
}
