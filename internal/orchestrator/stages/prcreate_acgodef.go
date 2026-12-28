package stages

import (
	"bytes"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"strings"
)

// acGoUnchangedRE matches a clause that opens by saying Go symbols are
// unchanged, and says nothing else of them (#4416): "`X` is unchanged", "The
// `X` and `Y` patterns are untouched". The wording is closed. "Calls to `X` are unchanged",
// "keeps `X`" and "the behaviour of `X` is unchanged" may be about the use, so
// they do not match and keep the strict line check.
var acGoUnchangedRE = regexp.MustCompile("(?i)^\\s*(?:in `[^`]+`,?\\s+)?(?:(?:the|both|existing)\\s+)*(?:(?:definitions?|declarations?)\\s+of\\s+)?(?:" + acGoKind + "\\s+)?" +
	"(" + acGoNameSpan + "(?:(?:\\s*,\\s*(?:(?:and|or)\\s+)?|\\s+(?:and|or)\\s+)(?:the\\s+)?" + acGoNameSpan + ")*)" +
	"(?:\\s+" + acGoKind + ")?\\s+(is|are|remains?|stays?)\\s+" +
	"(?:unchanged|untouched|unmodified|intact|not\\s+(?:modified|changed|touched|edited))" +
	"(?:\\s+in `[^`]+`)?\\s*(?:$|[.;!](?:\\s|$))")

const (
	acGoKind     = `(?:patterns?|constants?|variables?|functions?|methods?|types?|symbols?|definitions?|declarations?)`
	acGoNameSpan = "`[A-Za-z_][A-Za-z0-9_]*(?:\\(\\))?`"
)

// acGoUseRE marks text about a symbol's uses rather than its definition. It is
// wide on purpose: a match only keeps the strict line check.
var acGoUseRE = regexp.MustCompile(`(?i)\b(?:its|their|call(?:s|ed|ers?|ing|[- ]?sites?)?|us(?:es?|ed|ing|ages?|ers?)|read(?:s|ers?|ing)?|refer(?:s|red|ring|ences?|enced)?|consumers?|invo(?:kes?|ked|king|cations?))\b`)

// acGoUnchangedNames returns the symbols a clause says are unchanged, or nil
// when its wording is not acGoUnchangedRE's, the criterion speaks of uses, or
// later text names the symbols again.
func acGoUnchangedNames(c acClause) []string {
	m := acGoUnchangedRE.FindStringSubmatchIndex(c.Raw)
	if m == nil || c.NamesUses || len(c.Globs) > 0 || len(c.Headings) > 0 {
		return nil
	}
	// A plural verb after a split ", and" may share a subject with the clause
	// before ("calls to `A`, and `X` are unchanged").
	switch strings.ToLower(c.Raw[m[4]:m[5]]) {
	case "is", "remains", "stays":
	default:
		if c.AfterAnd {
			return nil
		}
	}
	rest := c.Raw[m[1]:]
	var names []string
	list := c.Raw[m[2]:m[3]]
	for _, sp := range acCodeSpans(list) {
		name := strings.TrimSuffix(list[sp[2]:sp[3]], "()")
		if name == "_" || strings.Contains(rest, "`"+name) {
			return nil
		}
		names = append(names, name)
	}
	return names
}

// acGoDef is one package-level definition of a symbol.
type acGoDef struct {
	path string
	line int
	pkg  string // directory, package name and whether it is a test file
	text string // source bytes, without the doc comment
	dirs string // the compiler directives above it, which text leaves out
}

// acGoVerdict says what the diff did to the symbols a clause names. The zero
// value is no answer. kept is one place per symbol; changed is evidence.
type acGoVerdict struct {
	kept    []string
	changed string
	path    string
}

// acGoDefinitions judges "`X` is unchanged" by the Go definition of X at the
// base and on the branch (#4416). kept needs every named symbol's definitions,
// and every other place that binds or sets the name, to be byte-identical.
// changed needs one symbol none of whose definitions survives, comments and
// layout aside. wantKept=false asks only for changed, which saves reading files the
// diff does not touch. A merged diff, a file that cannot be read or parsed, a symbol
// with no Go definition and any other doubt give no answer.
func acGoDefinitions(tokens []string, c acClause, wantKept bool, d *ACDiff) acGoVerdict {
	if d.FromRev != "" || d.Workdir == "" || d.BaseRev == "" || strings.HasPrefix(d.BaseRev, "-") ||
		!slices.ContainsFunc(d.sortedPaths(), acIsGo) {
		return acGoVerdict{}
	}
	names := acGoUnchangedNames(c)
	if len(names) == 0 {
		return acGoVerdict{}
	}
	for _, tok := range tokens {
		if !slices.Contains(names, strings.TrimSuffix(tok, "()")) {
			return acGoVerdict{}
		}
	}
	// diffed holds the base paths of the diff's files. A path git quotes can be
	// missing from its headers, and then its changes are not known here.
	diffed := map[string]bool{}
	for p, f := range d.Files {
		diffed[p] = true
		if f.OldPath != "" {
			diffed[f.OldPath] = true
		}
	}
	_, touched, ok := d.baseListing()
	if !ok {
		return acGoVerdict{}
	}
	for p := range touched {
		if acIsGo(p) && !diffed[p] {
			return acGoVerdict{}
		}
	}
	var out acGoVerdict
	allKept := true
	for _, name := range names {
		loc, changed, p := acGoJudgeSymbol(name, c.Paths, diffed, wantKept, d)
		if changed != "" {
			return acGoVerdict{changed: changed, path: p}
		}
		allKept = allKept && loc != ""
		out.kept = append(out.kept, fmt.Sprintf("`%s` at `%s`", name, loc))
	}
	if !allKept {
		return acGoVerdict{}
	}
	return out
}

// acGoJudgeSymbol is acGoDefinitions for one symbol: the place on the branch of
// its kept definition, or evidence that the definition changed, or neither.
func acGoJudgeSymbol(name string, paths []string, diffed map[string]bool, wantKept bool, d *ACDiff) (loc, changed, changedPath string) {
	// git grep skips a blob it cannot read and says so only on stderr.
	var grepErr bytes.Buffer
	hits, err := acGitList(d.Workdir, &grepErr, "grep", "--no-color", "-l", "-z", "-w", "-F", "-e", name, d.BaseRev, "--", "*.go")
	if err != nil || grepErr.Len() > 0 {
		return "", "", "" // exit 1, no match, means no definition either
	}
	for i := range hits {
		hits[i] = strings.TrimPrefix(hits[i], d.BaseRev+":")
	}
	if !wantKept && !slices.ContainsFunc(hits, func(p string) bool { return diffed[p] }) {
		return "", "", ""
	}
	blobs := acBlobs(d.Workdir, d.BaseRev, hits)

	var baseDefs, headDefs []acGoDef // every definition at each side
	var before, after []string       // what the diffed files hold at each side
	for _, p := range hits {
		src, ok := blobs[p]
		if !ok {
			return "", "", ""
		}
		defs, binds, ok := acGoNamed(name, p, string(src))
		if !ok {
			return "", "", ""
		}
		baseDefs = append(baseDefs, defs...)
		if diffed[p] {
			before = append(before, acGoKeys(defs, binds)...)
		} else {
			headDefs = append(headDefs, defs...)
		}
	}
	for _, p := range d.sortedPaths() {
		if !acIsGo(p) || d.Files[p].Status == "deleted" {
			continue
		}
		lines, ok := d.lines(p)
		if !ok {
			return "", "", ""
		}
		src := strings.Join(lines, "\n")
		if !strings.Contains(src, name) {
			continue
		}
		defs, binds, ok := acGoNamed(name, p, src)
		if !ok {
			return "", "", ""
		}
		headDefs = append(headDefs, defs...)
		after = append(after, acGoKeys(defs, binds)...)
	}

	named := func(defs []acGoDef) []acGoDef {
		if len(paths) == 0 {
			return defs
		}
		return slices.DeleteFunc(slices.Clone(defs), func(g acGoDef) bool { return !slices.Contains(paths, g.path) })
	}
	base, head := named(baseDefs), named(headDefs)
	slices.Sort(before)
	slices.Sort(after)
	if slices.Equal(before, after) {
		if len(base) == 0 || len(head) == 0 {
			return "", "", ""
		}
		return fmt.Sprintf("%s:%d", head[0].path, head[0].line), "", ""
	}
	// The definitions on the branch, including those in files the diff leaves alone.
	now := map[string]bool{}
	for _, g := range headDefs {
		now[g.dirs+"\x00"+acGoTokens(g.text)] = true
	}
	survives := func(g acGoDef) bool { return now[g.dirs+"\x00"+acGoTokens(g.text)] }
	if len(base) > 0 && !slices.ContainsFunc(base, survives) {
		return "", fmt.Sprintf("the diff changes the definition of `%s`, at `%s:%d` before the change",
			name, base[0].path, base[0].line), base[0].path
	}
	return "", "", ""
}

// acMayHaveGoDefinition reports whether a Go file at the base or in the diff defines
// tok at package level, so that acGoDefinitions has something to compare (#4439). A
// search, read or parse that fails counts as a definition, which keeps the strict
// line check.
func acMayHaveGoDefinition(tok string, d *ACDiff) bool {
	name := strings.TrimSuffix(tok, "()")
	if !token.IsIdentifier(name) {
		return false
	}
	if d.BaseRev == "" || strings.HasPrefix(d.BaseRev, "-") {
		return true
	}
	var grepErr bytes.Buffer
	hits, err := acGitList(d.Workdir, &grepErr, "grep", "--no-color", "-l", "-z", "-w", "-F", "-e", name, d.BaseRev, "--", "*.go")
	var ee *exec.ExitError
	if grepErr.Len() > 0 || err != nil && (!errors.As(err, &ee) || ee.ExitCode() != 1) {
		return true // exit 1 alone means no match
	}
	defined := func(p, src string) bool {
		defs, _, ok := acGoNamed(name, p, src)
		return !ok || len(defs) > 0
	}
	for i := range hits {
		hits[i] = strings.TrimPrefix(hits[i], d.BaseRev+":")
	}
	blobs := acBlobs(d.Workdir, d.BaseRev, hits)
	for _, p := range hits {
		if src, ok := blobs[p]; !ok || defined(p, string(src)) {
			return true
		}
	}
	for _, p := range d.sortedPaths() {
		if !acIsGo(p) || d.Files[p].Status == "deleted" {
			continue
		}
		lines, ok := d.lines(p)
		if !ok {
			return true
		}
		if src := strings.Join(lines, "\n"); strings.Contains(src, name) && defined(p, src) {
			return true
		}
	}
	return false
}

func acIsGo(p string) bool { return strings.HasSuffix(p, ".go") }

// acGoKeys renders definitions and other bindings as comparable strings. A
// definition's file is not part of its key, so a move within a package is no
// change.
func acGoKeys(defs []acGoDef, binds []string) []string {
	out := slices.Clone(binds)
	for _, g := range defs {
		out = append(out, "def\x00"+g.pkg+"\x00"+g.dirs+"\x00"+g.text)
	}
	return out
}

// acGoTokens is Go source without comments and layout.
func acGoTokens(src string) string {
	var s scanner.Scanner
	fset := token.NewFileSet()
	s.Init(fset.AddFile("", fset.Base(), len(src)), []byte(src), nil, 0)
	var b strings.Builder
	for {
		_, tok, lit := s.Scan()
		if tok == token.EOF {
			return b.String()
		}
		if tok == token.SEMICOLON {
			lit = "" // written or implied by a line end
		}
		b.WriteString(tok.String() + "\x00" + lit + "\x00")
	}
}

// acGoNamedMaxBytes bounds the text acGoNamed collects from one file. Nested
// matches repeat their source, so a hostile file could otherwise hold many
// times its own size.
const acGoNamedMaxBytes = 4 * acReadMaxBytes

// acGoNamed collects from one Go file the package-level definitions of name
// and the source of every other place that binds or sets it: local
// declarations, parameters, fields, imports, assignments, address-taking,
// range variables, increments, compiler directives that name it, the first
// argument of delete, clear and copy, composite-literal keys that may be
// fields, methods of a type of that name, strings equal to it and struct tags
// that hold it. ok=false when the file does not parse, or when
// the collected text exceeds acGoNamedMaxBytes.
func acGoNamed(name, p, src string) (defs []acGoDef, binds []string, ok bool) {
	src = strings.ReplaceAll(src, "\r\n", "\n") // a checkout may convert line ends
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, p, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return nil, nil, false
	}
	pkg := fmt.Sprintf("%s\x00%s\x00%v", path.Dir(p), f.Name.Name, strings.HasSuffix(p, "_test.go"))
	size := 0
	text := func(from, to token.Pos) string {
		size += int(to - from)
		if size > acGoNamedMaxBytes {
			return "" // reported as ok=false below
		}
		return src[fset.PositionFor(from, false).Offset:fset.PositionFor(to, false).Offset]
	}
	isName := func(id *ast.Ident) bool { return id != nil && id.Name == name }
	directives := acGoDirectives(f)
	for _, c := range directives {
		if slices.Contains(strings.Fields(c.Text), name) { // //go:linkname may be anywhere in the file
			binds = append(binds, "directive\x00"+pkg+"\x00"+c.Text)
		}
	}
	// define records a definition at at. Its directives are those between the
	// end of the declaration before it and at: a blank line may follow one, so
	// the parser's doc comment does not always hold it.
	define := func(after, at token.Pos, s string) {
		var dirs strings.Builder
		for _, c := range directives {
			if c.Pos() >= after && c.Pos() < at {
				dirs.WriteString(c.Text + "\n")
			}
		}
		defs = append(defs, acGoDef{path: p, line: fset.PositionFor(at, false).Line, pkg: pkg, text: s, dirs: dirs.String()})
	}
	bind := func(n ast.Node) { binds = append(binds, "bind\x00"+pkg+"\x00"+text(n.Pos(), n.End())) }

	top := map[ast.Spec]bool{}
	prev := f.Name.End() // the end of the declaration or spec before
	for _, decl := range f.Decls {
		switch x := decl.(type) {
		case *ast.FuncDecl:
			if isName(x.Name) {
				define(prev, x.Name.Pos(), text(x.Pos(), x.End()))
			}
			if x.Recv != nil && len(x.Recv.List) == 1 && acEmbeddedName(x.Recv.List[0].Type) == name {
				binds = append(binds, "method\x00"+pkg+"\x00"+text(x.Pos(), x.Type.End()))
			}
		case *ast.GenDecl:
			var setBy *ast.ValueSpec // the spec whose values a constant without its own repeats
			for i, spec := range x.Specs {
				top[spec] = true
				if s, ok := spec.(*ast.ValueSpec); ok && len(s.Values) > 0 {
					setBy = s
				}
				var at token.Pos
				switch s := spec.(type) {
				case *ast.TypeSpec:
					if isName(s.Name) {
						at = s.Name.Pos()
					}
				case *ast.ValueSpec:
					if i := slices.IndexFunc(s.Names, isName); i >= 0 {
						at = s.Names[i].Pos()
					}
				}
				switch {
				case !at.IsValid():
				case x.Tok == token.CONST && setBy != nil && (setBy != spec || acGoUsesIota(setBy.Values)):
					// Its value is the repeated type and expressions, at its own
					// place in the group when they use iota.
					from := setBy.Values[0].Pos()
					if setBy.Type != nil {
						from = setBy.Type.Pos()
					}
					def := "const " + text(spec.Pos(), spec.End()) + "\n= " + text(from, setBy.End())
					if acGoUsesIota(setBy.Values) {
						def += fmt.Sprintf("\niota %d", i)
					}
					define(prev, at, def)
				default:
					define(prev, at, x.Tok.String()+" "+text(spec.Pos(), spec.End()))
				}
				prev = spec.End()
			}
		}
		prev = decl.End()
	}
	indexed := map[ast.Expr]bool{} // elements of map and array literals
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.CompositeLit:
			// A map or array literal reads its keys; they are not fields.
			switch x.Type.(type) {
			case *ast.MapType, *ast.ArrayType:
				for _, e := range x.Elts {
					indexed[e] = true
				}
			}
		case *ast.ImportSpec:
			if isName(x.Name) {
				bind(x)
			}
		case *ast.TypeSpec:
			if !top[x] && isName(x.Name) {
				bind(x)
			}
		case *ast.ValueSpec:
			if !top[x] && slices.ContainsFunc(x.Names, isName) {
				bind(x)
			}
		case *ast.Field:
			if slices.ContainsFunc(x.Names, isName) || x.Tag != nil && strings.Contains(x.Tag.Value, name) {
				bind(x)
			}
		case *ast.AssignStmt:
			if slices.ContainsFunc(x.Lhs, func(e ast.Expr) bool { return acGoSets(e, name) }) {
				bind(x)
			}
		case *ast.IncDecStmt:
			if acGoSets(x.X, name) {
				bind(x)
			}
		case *ast.RangeStmt:
			if acGoSets(x.Key, name) || acGoSets(x.Value, name) {
				binds = append(binds, "range\x00"+pkg+"\x00"+text(x.Pos(), x.Body.Pos()))
			}
		case *ast.UnaryExpr:
			if x.Op == token.AND && acGoSets(x.X, name) {
				bind(x)
			}
		case *ast.CallExpr:
			// The builtins that write to their first argument.
			if fn, isIdent := x.Fun.(*ast.Ident); isIdent && len(x.Args) > 0 &&
				(fn.Name == "delete" || fn.Name == "clear" || fn.Name == "copy") && acGoSets(x.Args[0], name) {
				bind(x)
			}
		case *ast.KeyValueExpr:
			if k, isIdent := x.Key.(*ast.Ident); isIdent && isName(k) && !indexed[x] {
				bind(x)
			}
		case *ast.BasicLit:
			if x.Kind == token.STRING && len(x.Value) >= 2 && x.Value[1:len(x.Value)-1] == name {
				bind(x)
			}
		}
		return true
	})
	return defs, binds, size <= acGoNamedMaxBytes
}

// acGoDirectives returns a file's comments that the compiler acts on, such as
// //go:embed. //go:generate runs a tool and changes no declaration.
func acGoDirectives(f *ast.File) []*ast.Comment {
	var out []*ast.Comment
	for _, g := range f.Comments {
		for _, c := range g.List {
			if strings.HasPrefix(c.Text, "//go:") && !strings.HasPrefix(c.Text, "//go:generate") {
				out = append(out, c)
			}
		}
	}
	return out
}

// acGoUsesIota reports whether a constant's value expressions use iota.
func acGoUsesIota(values []ast.Expr) bool {
	found := false
	for _, v := range values {
		ast.Inspect(v, func(n ast.Node) bool {
			id, isIdent := n.(*ast.Ident)
			found = found || isIdent && id.Name == "iota"
			return !found
		})
	}
	return found
}

// acGoSets reports whether writing to e writes to name or into it: `X`,
// `p.X`, `X.f`, `X[i]`, `*X`. An index is only read, so `m[X]` does not.
func acGoSets(e ast.Expr, name string) bool {
	for {
		switch x := e.(type) {
		case *ast.Ident:
			return x.Name == name
		case *ast.SelectorExpr:
			if x.Sel.Name == name {
				return true
			}
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.SliceExpr:
			e = x.X
		case *ast.StarExpr:
			e = x.X
		case *ast.ParenExpr:
			e = x.X
		default:
			return false
		}
	}
}

// acWithoutGo is d without its `.go` files' changes, for the line checks.
func acWithoutGo(d *ACDiff) *ACDiff {
	out := &ACDiff{Files: map[string]*ACFileDiff{}}
	for p, f := range d.Files {
		if !acIsGo(p) {
			out.Files[p] = f
		}
	}
	return out
}
