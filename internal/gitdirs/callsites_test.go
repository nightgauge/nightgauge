package gitdirs

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"testing"
)

// gitDirLookupFlags are the rev-parse arguments that read a git dir. Any of
// them in a guarded file means a separate spawn for what Resolve answers.
var gitDirLookupFlags = map[string]bool{
	"--absolute-git-dir": true,
	"--git-common-dir":   true,
	"--git-dir":          true,
}

// guardedBodyLiterals are rejected inside the four guarded functions. Their
// bodies are meant to spawn no git at all, so any rev-parse is forbidden
// there, not only a git-dir lookup.
var guardedBodyLiterals = map[string]bool{
	"--absolute-git-dir":     true,
	"--git-common-dir":       true,
	"--git-dir":              true,
	"--path-format=absolute": true,
	"rev-parse":              true,
}

// TestCallSitesUseResolve guards #4107: the four lookups that used to spawn
// their own `git rev-parse` must answer through Resolve, which reads both git
// dirs with one spawn and caches the result per path. The test parses the
// source, so it runs no git; it finds each function by name, so a rename fails
// here rather than passing silently.
func TestCallSitesUseResolve(t *testing.T) {
	sites := []struct {
		name string
		file string
		fn   string
	}{
		{"layout.GitDir", "../layout/checkout.go", "GitDir"},
		{"layout.GitCommonDir", "../layout/worktree.go", "GitCommonDir"},
		{"gitworktree.resolveCommonDir", "../gitworktree/gitworktree.go", "resolveCommonDir"},
		{"orchestrator.recoveryCommitTargetRefusal", "../orchestrator/scheduler.go", "recoveryCommitTargetRefusal"},
	}
	for _, s := range sites {
		t.Run(s.name, func(t *testing.T) {
			decl := findFunc(t, parseFile(t, s.file), s.fn)
			if !callsResolve(decl.Body) {
				t.Errorf("%s (%s) does not call gitdirs.Resolve", s.name, s.file)
			}
			for _, lit := range stringLiterals(decl.Body, guardedBodyLiterals) {
				t.Errorf("%s (%s) spawns git itself (%s); use gitdirs.Resolve", s.name, s.file, lit)
			}
		})
	}
}

// TestCallSiteFilesSpawnNoGitDirLookup checks whole files, so a helper added
// beside a guarded function cannot reintroduce the separate spawns. Comments
// are not literals, so documentation naming the flags is fine.
// gitworktree/basecommit.go is deliberately absent: RecordBaseCommit writes
// into a newly created worktree's admin directory, and a path-keyed cached
// answer could name a deleted worktrees/<name> directory, so it keeps its own
// spawn.
func TestCallSiteFilesSpawnNoGitDirLookup(t *testing.T) {
	for _, file := range []string{
		"../layout/checkout.go",
		"../layout/worktree.go",
		"../layout/clone.go",
		"../gitworktree/gitworktree.go",
		"../orchestrator/scheduler.go",
	} {
		for _, lit := range stringLiterals(parseFile(t, file), gitDirLookupFlags) {
			t.Errorf("%s passes %s to git; use gitdirs.Resolve", file, lit)
		}
	}
}

func parseFile(t *testing.T, path string) *ast.File {
	t.Helper()
	f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return f
}

func findFunc(t *testing.T, f *ast.File, name string) *ast.FuncDecl {
	t.Helper()
	for _, d := range f.Decls {
		if fd, ok := d.(*ast.FuncDecl); ok && fd.Name.Name == name && fd.Body != nil {
			return fd
		}
	}
	t.Fatalf("function %s not found; update this guard if it was renamed or moved", name)
	return nil
}

func callsResolve(n ast.Node) bool {
	found := false
	ast.Inspect(n, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return !found
		}
		if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Resolve" {
			if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "gitdirs" {
				found = true
			}
		}
		return !found
	})
	return found
}

// stringLiterals returns the string literals under n whose value is in want.
func stringLiterals(n ast.Node, want map[string]bool) []string {
	var hits []string
	ast.Inspect(n, func(n ast.Node) bool {
		lit, ok := n.(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		if v, err := strconv.Unquote(lit.Value); err == nil && want[v] {
			hits = append(hits, v)
		}
		return true
	})
	return hits
}
