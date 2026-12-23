package scaffold

import (
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	markerPrefix      = "// mmw:"
	sliceMarkerPrefix = markerPrefix + "slice-"
	// probeEntity is the entity the expected snippets are rendered for: a word
	// no real name contains, so the names it brings can be told apart.
	probeEntity = "mmwprobe"
	parseMode   = parser.ParseComments | parser.SkipObjectResolution
)

// MarkerProblem is one marker `mmw new slice` could not use.
type MarkerProblem struct {
	File   string // relative to the repository root, with slashes
	Line   int    // 0 when there is no line to point at
	Marker string // without "// mmw:", e.g. slice-wire
	Reason string
}

// String returns "file:line: marker: reason", or "file: marker: reason".
func (p MarkerProblem) String() string {
	if p.Line == 0 {
		return fmt.Sprintf("%s: %s: %s", p.File, p.Marker, p.Reason)
	}

	return fmt.Sprintf("%s:%d: %s: %s", p.File, p.Line, p.Marker, p.Reason)
}

// CheckMarkers tells whether `mmw new slice` can wire an entity into
// modules/<module>: every marker its snippets need is there, once, at a place
// where the snippet compiles and takes effect. marked is false when no
// expected file holds a "// mmw:slice-" text; problems then lists every marker
// as missing, and nothing was parsed.
func CheckMarkers(repoRoot, module string) (problems []MarkerProblem, marked bool, err error) {
	traits, err := DetectModule(repoRoot, module)
	if err != nil {
		return nil, false, err
	}
	vars := map[string]any{"Entity": probeEntity, "Shape": ShapeAggregate} // a shape with every snippet
	traits.Apply(vars)
	snippets, err := RenderSnippets(vars)
	if err != nil {
		return nil, false, err
	}

	dir := path.Join("modules", module)
	sources, marked, err := readMarkedFiles(repoRoot, dir, snippets)
	if err != nil {
		return nil, false, err
	}
	files := make(map[string]*markedFile, len(sources))

	for _, s := range snippets {
		line, reason := 0, "missing"
		if src, ok := sources[s.Path]; ok && marked {
			if files[s.Path] == nil {
				if files[s.Path], err = loadMarkedFile(repoRoot, path.Join(dir, s.Path), src); err != nil {
					return nil, true, err
				}
			}
			line, reason = files[s.Path].check(s)
		}
		if reason != "" {
			problems = append(problems, MarkerProblem{
				File: path.Join(dir, s.Path), Line: line,
				Marker: strings.TrimPrefix(s.Marker, markerPrefix), Reason: reason,
			})
		}
	}

	return problems, marked, nil
}

// readMarkedFiles reads the files of dir the snippets go to, by Snippet.Path;
// a missing file is left out. marked tells whether one holds a slice marker,
// even misspelt.
func readMarkedFiles(repoRoot, dir string, snippets []Snippet) (sources map[string]string, marked bool, err error) {
	sources = make(map[string]string, len(snippets))
	for _, s := range snippets {
		if _, ok := sources[s.Path]; ok {
			continue
		}
		data, err := os.ReadFile(filepath.Join(repoRoot, dir, s.Path))
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, false, fmt.Errorf("check markers: %w", err)
		}
		sources[s.Path] = string(data)
		marked = marked || strings.Contains(sources[s.Path], sliceMarkerPrefix)
	}

	return sources, marked, nil
}

// markedFile is a parsed file that should hold markers, with its package's scopes.
type markedFile struct {
	lines []string
	fset  *token.FileSet
	ast   *ast.File
	pkg   *types.Package
}

// loadMarkedFile parses the package of the file rel, whose content is src, and
// resolves its scopes. Imports stay unresolved: go/types puts a placeholder
// package in the file scope, which is enough to look names up.
//
// ponytail: for an import with no alias, the placeholder is named after the
// last path element. A snippet package whose folder and package names differ
// needs an explicit alias in the file, as the templates do (connecthandler);
// to lift that, resolve imports with an Importer.
func loadMarkedFile(repoRoot, rel, src string) (*markedFile, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, rel, src, parseMode)
	if err != nil {
		return nil, fmt.Errorf("check markers: %w", err)
	}
	siblings, err := parseSiblings(fset, repoRoot, rel, file.Name.Name)
	if err != nil {
		return nil, err
	}

	// Without Error, the check stops at the first unresolved import and
	// function bodies get no scope.
	conf := types.Config{Error: func(error) {}}
	pkg, _ := conf.Check(path.Dir(rel), fset, append(siblings, file), nil)

	return &markedFile{lines: strings.Split(src, "\n"), fset: fset, ast: file, pkg: pkg}, nil
}

// parseSiblings parses the other files of rel's package: neither tests, nor
// files the go command ignores, nor those of another package (go:build ignore
// helpers).
func parseSiblings(fset *token.FileSet, repoRoot, rel, pkgName string) ([]*ast.File, error) {
	dir, base := path.Split(rel)
	entries, err := os.ReadDir(filepath.Join(repoRoot, dir))
	if err != nil {
		return nil, fmt.Errorf("check markers: %w", err)
	}

	var files []*ast.File
	for _, e := range entries {
		name := e.Name()
		if name == base || e.IsDir() || !isPackageSource(name) {
			continue
		}
		src, err := os.ReadFile(filepath.Join(repoRoot, dir, name))
		if err != nil {
			return nil, fmt.Errorf("check markers: %w", err)
		}
		file, err := parser.ParseFile(fset, path.Join(dir, name), src, parseMode)
		// The name is known even on a syntax error, unless the package clause
		// itself is broken: it is empty then.
		if file.Name.Name != "" && file.Name.Name != pkgName {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("check markers: %w", err)
		}
		files = append(files, file)
	}

	return files, nil
}

func isPackageSource(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") &&
		!strings.HasPrefix(name, ".") && !strings.HasPrefix(name, "_")
}

// check returns the first problem of the snippet's marker: its line, 0 when
// there is none, and the reason, empty when the marker is right.
func (f *markedFile) check(s Snippet) (line int, reason string) {
	pos, line, reason := f.find(s.Marker)
	if reason != "" {
		return line, reason
	}

	if s.Marker == MarkerField {
		if reason = f.checkFieldPlace(pos); reason == "" {
			reason = f.checkNames(s, pos)
		}

		return line, reason
	}

	body, reason := f.checkStmtPlace(pos)
	if reason == "" {
		reason = f.checkNames(s, pos)
	}
	if reason == "" {
		reason = f.checkOrder(s.Marker, body, pos)
	}

	return line, reason
}

// find looks for the marker the way InsertBefore does, by raw lines, and
// requires the only one to be a // comment of its own.
func (f *markedFile) find(marker string) (pos token.Pos, line int, reason string) {
	for i, l := range f.lines {
		if !strings.Contains(l, marker) {
			continue
		}
		if line != 0 {
			return token.NoPos, i + 1, fmt.Sprintf("already on line %d", line)
		}
		line = i + 1
	}
	if line == 0 {
		return token.NoPos, 0, "missing"
	}
	if !strings.HasPrefix(strings.TrimLeft(f.lines[line-1], " \t"), marker) {
		return token.NoPos, line, "must be alone on its line"
	}

	for _, group := range f.ast.Comments {
		for _, c := range group.List {
			if f.line(c.Pos()) == line && strings.HasPrefix(c.Text, marker) {
				return c.Pos(), line, ""
			}
		}
	}

	return token.NoPos, line, "must be a // comment"
}

// line returns the line of pos in the file itself, whatever //line says.
func (f *markedFile) line(pos token.Pos) int { return f.fset.PositionFor(pos, false).Line }

// checkFieldPlace requires pos directly inside the braces of type Module struct.
func (f *markedFile) checkFieldPlace(pos token.Pos) string {
	fields := f.moduleFields()
	if fields == nil || pos <= fields.Opening || fields.Closing <= pos || insideOne(fields.List, pos) {
		return "must be directly inside type Module struct"
	}

	return ""
}

// moduleFields returns the fields of the top-level type Module struct, or nil.
func (f *markedFile) moduleFields() *ast.FieldList {
	for _, decl := range f.ast.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gen.Specs {
			typ, ok := spec.(*ast.TypeSpec)
			if !ok || typ.Name.Name != "Module" {
				continue
			}
			if st, ok := typ.Type.(*ast.StructType); ok {
				return st.Fields
			}
		}
	}

	return nil
}

// checkStmtPlace requires pos directly inside a function body, declaration or
// literal, and not after a return of that body. It returns the body.
func (f *markedFile) checkStmtPlace(pos token.Pos) (body *ast.BlockStmt, reason string) {
	body = f.enclosingBody(pos)
	if body == nil || insideOne(body.List, pos) {
		return nil, "must be directly inside a function body"
	}
	for _, stmt := range body.List {
		if ret, ok := stmt.(*ast.ReturnStmt); ok && ret.End() <= pos {
			return nil, fmt.Sprintf("must come before the return on line %d", f.line(ret.Pos()))
		}
	}

	return body, ""
}

// enclosingBody returns the innermost function body around pos, or nil.
func (f *markedFile) enclosingBody(pos token.Pos) *ast.BlockStmt {
	var found *ast.BlockStmt
	ast.Inspect(f.ast, func(n ast.Node) bool {
		var body *ast.BlockStmt
		switch fn := n.(type) {
		case *ast.FuncDecl:
			body = fn.Body
		case *ast.FuncLit:
			body = fn.Body
		}
		if body != nil && body.Lbrace < pos && pos < body.Rbrace {
			found = body // outer bodies are visited first
		}

		return true
	})

	return found
}

// insideOne tells whether one of nodes contains pos.
func insideOne[N ast.Node](nodes []N, pos token.Pos) bool {
	for _, n := range nodes {
		if n.Pos() <= pos && pos < n.End() {
			return true
		}
	}

	return false
}

// checkNames requires every name the snippet needs to be visible at pos.
func (f *markedFile) checkNames(s Snippet, pos token.Pos) string {
	names, err := neededNames(s)
	if err != nil {
		return err.Error()
	}
	for _, name := range names {
		if f.lookup(name, pos) == nil {
			return name + " is not visible here"
		}
	}

	return ""
}

// lookup returns the object name denotes at pos, or nil. pos also hides the
// local variables declared after it.
func (f *markedFile) lookup(name string, pos token.Pos) types.Object {
	return lookupAt(f.pkg, name, pos)
}

func lookupAt(pkg *types.Package, name string, pos token.Pos) types.Object {
	scope := pkg.Scope().Innermost(pos)
	if scope == nil {
		return nil
	}
	_, obj := scope.LookupParent(name, pos)

	return obj
}

// watchedVars names, by marker, the variable that must not be handed over
// before the marker: what the slice adds to it there would come too late. It
// is the only rule the snippets cannot give. health is not here: it is a map
// the server reads at each request.
var watchedVars = map[string]string{MarkerWire: "m", MarkerHandler: "names"}

// checkOrder requires that no statement of body before pos hands the marker's
// watched variable over.
func (f *markedFile) checkOrder(marker string, body *ast.BlockStmt, pos token.Pos) string {
	name, ok := watchedVars[marker]
	if !ok {
		return ""
	}
	h := handover{pkg: f.pkg, watched: f.lookup(name, pos), copied: marker == MarkerHandler}
	for _, stmt := range body.List {
		if stmt.End() <= pos {
			h.walk(stmt, "")
		}
	}
	if h.found == "" {
		return ""
	}

	return fmt.Sprintf("must come before %s is %s", name, h.found)
}

// handover searches statements for the first place where the value of a
// variable is handed over.
//
// Identifiers are resolved by scope lookup at their own position, not with
// types.Info.Uses: unresolved imports leave holes in it. A lookup knows only
// names, so it is never applied to the field of a selector or to a field key.
type handover struct {
	pkg     *types.Package
	watched types.Object
	copied  bool   // a slice: copying it hands it over too, taking its address does not
	found   string // how it is handed over, e.g. "passed to newHTTPServer"
}

// walk searches node. held says how the value of node leaves the function, and
// is empty when it does not.
func (h *handover) walk(node ast.Node, held string) {
	if h.found != "" {
		return
	}
	switch n := node.(type) {
	case *ast.FuncLit: // runs later
	case *ast.UnaryExpr:
		h.walkUnary(n, held)
	case *ast.SliceExpr:
		h.walkSlice(n, held)
	case *ast.CompositeLit:
		h.walkLiteral(n, held)
	case *ast.CallExpr:
		h.walkCall(n)
	case *ast.AssignStmt:
		h.walkAssign(n.Lhs, n.Rhs, n.End())
	case *ast.ValueSpec:
		targets := make([]ast.Expr, len(n.Names))
		for i, name := range n.Names {
			targets[i] = name
		}
		h.walkAssign(targets, n.Values, n.End())
	default:
		h.walkOperand(node, held)
	}
}

// walkOperand searches the nodes whose value is that of their operand, and
// every node walk has no rule for.
func (h *handover) walkOperand(node ast.Node, held string) {
	switch n := node.(type) {
	case *ast.Ident:
		if held != "" && h.isWatched(n) {
			h.found = held
		}
	case *ast.ParenExpr:
		h.walk(n.X, held)
	case *ast.StarExpr:
		h.walk(n.X, held)
	case *ast.TypeAssertExpr:
		h.walk(n.X, held)
	case *ast.SelectorExpr:
		if !h.isWatched(n.X) {
			h.walk(n.X, held)
		}
	default: // comparisons, indexing, statements: the value itself goes nowhere
		h.walkChildren(n)
	}
}

func (h *handover) walkChildren(n ast.Node) {
	ast.Inspect(n, func(child ast.Node) bool {
		if child == nil || child == n {
			return true
		}
		h.walk(child, "")

		return false
	})
}

func (h *handover) walkUnary(n *ast.UnaryExpr, held string) {
	switch {
	case n.Op != token.AND:
		h.walk(n.X, "")
	case h.copied && h.isWatched(n.X): // &names shares the slice, later appends included
	default:
		h.walk(n.X, held)
	}
}

func (h *handover) walkSlice(n *ast.SliceExpr, held string) {
	h.walk(n.X, held)
	for _, bound := range []ast.Expr{n.Low, n.High, n.Max} {
		if bound != nil {
			h.walk(bound, "")
		}
	}
}

func (h *handover) walkLiteral(n *ast.CompositeLit, held string) {
	stored := held
	if held == "" && h.copied {
		stored = "stored in a composite literal"
	}
	for _, elt := range n.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			h.walk(elt, stored)

			continue
		}
		if _, field := kv.Key.(*ast.Ident); !field {
			h.walk(kv.Key, "")
		}
		h.walk(kv.Value, stored)
	}
}

func (h *handover) walkCall(n *ast.CallExpr) {
	switch h.builtin(n.Fun) {
	case "":
		h.walkPlainCall(n)
	case "append":
		h.walkAppend(n, false)
	case "copy":
		for i, arg := range n.Args {
			if h.copied && i == 1 { // the source
				h.walk(arg, "copied by copy")
			} else {
				h.walk(arg, "")
			}
		}
	default:
		for _, arg := range n.Args {
			h.walk(arg, "")
		}
	}
}

func (h *handover) walkPlainCall(n *ast.CallExpr) {
	passed := "passed to " + types.ExprString(n.Fun)
	if method, ok := ast.Unparen(n.Fun).(*ast.SelectorExpr); ok && !h.copied && h.isWatched(method.X) {
		h.found = passed // as the receiver

		return
	}
	h.walk(n.Fun, "")
	for _, arg := range n.Args {
		h.walk(arg, passed)
	}
}

// walkAppend searches the arguments of an append; back tells whether its
// result is assigned back to the watched variable.
func (h *handover) walkAppend(n *ast.CallExpr, back bool) {
	held := ""
	if h.copied && !back {
		held = "copied by append"
	}
	for _, arg := range n.Args {
		h.walk(arg, held)
	}
}

// walkAssign searches an assignment or a declaration that ends at end.
func (h *handover) walkAssign(targets, values []ast.Expr, end token.Pos) {
	for _, target := range targets {
		if _, plain := target.(*ast.Ident); !plain {
			h.walk(target, "")
		}
	}
	for i, value := range values {
		if h.copied && len(targets) == len(values) {
			h.walkCopy(targets[i], value, end)
		} else {
			h.walk(value, "")
		}
	}
}

// walkCopy searches value, assigned to target: the slice itself, or a slice
// of it, is copied unless it goes back to the variable or to _.
func (h *handover) walkCopy(target, value ast.Expr, end token.Pos) {
	back := h.isTarget(target, end)
	if call, ok := ast.Unparen(value).(*ast.CallExpr); ok && h.builtin(call.Fun) == "append" {
		h.walkAppend(call, back)

		return
	}
	held := ""
	if to := types.ExprString(target); !back && to != "_" && h.isSliceOfWatched(value) {
		held = "copied to " + to
	}
	h.walk(value, held)
}

// isSliceOfWatched tells whether x is the variable, x[a:b], x[a:b][c:d]…
func (h *handover) isSliceOfWatched(x ast.Expr) bool {
	if s, ok := ast.Unparen(x).(*ast.SliceExpr); ok {
		return h.isSliceOfWatched(s.X)
	}

	return h.isWatched(x)
}

// isWatched tells whether x, without parentheses or *, is the variable.
func (h *handover) isWatched(x ast.Expr) bool {
	switch v := ast.Unparen(x).(type) {
	case *ast.StarExpr:
		return h.isWatched(v.X)
	case *ast.Ident:
		return lookupAt(h.pkg, v.Name, v.Pos()) == h.watched
	default:
		return false
	}
}

// isTarget tells whether target, assigned or declared by a statement that ends
// at end, is the variable. A new variable is visible only from end, but end
// may already be out of its scope: hence the two positions.
func (h *handover) isTarget(target ast.Expr, end token.Pos) bool {
	id, ok := ast.Unparen(target).(*ast.Ident)
	if !ok {
		return false
	}
	_, obj := h.pkg.Scope().Innermost(id.Pos()).LookupParent(id.Name, end)

	return obj == h.watched
}

// builtin returns the name of the builtin function fun denotes, or "".
func (h *handover) builtin(fun ast.Expr) string {
	id, ok := ast.Unparen(fun).(*ast.Ident)
	if !ok {
		return ""
	}
	if _, ok := lookupAt(h.pkg, id.Name, id.Pos()).(*types.Builtin); !ok {
		return ""
	}

	return id.Name
}

// neededNames returns the names a snippet for probeEntity expects around its
// marker, in source order: those it neither declares nor brings with the
// slice. Of a.b, only a counts.
func neededNames(s Snippet) ([]string, error) {
	// A field is not a statement: it only parses inside a struct.
	src := "package p\nfunc _() {\n" + s.Text + "\n}\n"
	if s.Marker == MarkerField {
		src = "package p\ntype _ struct {\n" + s.Text + "\n}\n"
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "snippet.go", src, parser.SkipObjectResolution)
	if err != nil {
		return nil, fmt.Errorf("parse the snippet of %s: %w", s.Marker, err)
	}
	info := types.Info{Defs: make(map[*ast.Ident]types.Object)}
	conf := types.Config{Error: func(error) {}} // the needed names are all undefined here
	pkg, _ := conf.Check("p", fset, []*ast.File{file}, &info)

	var names []string
	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SelectorExpr:
			ast.Inspect(n.X, visit)

			return false
		case *ast.Ident:
			_, declared := info.Defs[n]
			if !declared && !strings.Contains(strings.ToLower(n.Name), probeEntity) &&
				lookupAt(pkg, n.Name, n.Pos()) == nil {
				names = append(names, n.Name)
			}
		}

		return true
	}
	ast.Inspect(file, visit)

	return names, nil
}
