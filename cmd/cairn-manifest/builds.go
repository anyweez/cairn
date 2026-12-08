package main

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build"
	"go/build/constraint"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/mod/modfile"
)

// refuseConstrainedSpec refuses a file a build constraint selects that declares
// or contributes to anything the manifest records: a rule, a table, a codec
// registration or upcaster, a type a stored shape reaches, a marshaler on such a
// type, or a constant a rule's fields, a table's edges or a stored shape's array
// length names.
//
// The manifest states one spec for the whole module and records no build for a
// rule, a table or a shape, so a declaration one build selects has one meaning
// per build and the committed file is whichever build generated it: stale on
// every other host, and read by -base as a change that never happened. The
// alternative -- reading the other builds and reconciling them -- needs a load
// per platform, and a value only one side states cannot be recorded at all. So
// anything a constraint could make differ is refused, with the file, its
// constraint and the item, and no manifest is written.
//
// The files are found without loading another build: the packages' ignored
// files, the files this build read, and -- for the whole module -- every Go file
// under dir. The constraint is the file's own name and build line. A constrained
// file that declares nothing the manifest records is ordinary platform code and
// is not refused.
func (x *extractor) refuseConstrainedSpec(dir string, patterns []string) {
	files := x.specFiles(dir, patterns)
	// A name is only meaningful beside the declarations it reads, so every
	// file is parsed before any is refused: an alias, a helper's result type or
	// a constant's value can live in a sibling file or another package.
	trees := make(map[string]*ast.File, len(files))
	parseErrs := make(map[string]error, len(files))
	for _, path := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			parseErrs[path] = err
			continue
		}
		trees[path] = f
	}
	idx := x.declIndex(files, trees)
	// A stored shape's array length can name a constant computed from another
	// constant, and a build can select that one; the recorded use names only the
	// first, so it is followed to every constant in the expression.
	x.followConsts(idx)
	for _, path := range files {
		constraint := buildConstraint(path)
		if fileBuild(path) == "" {
			if x.seen[path] {
				continue
			}
			// The file states no build constraint of its own, so this build left
			// it out for a reason the file does not carry -- cgo is off, say. A
			// host that reads it writes a spec this one would not, so the
			// difference is an error rather than a shorter manifest.
			constraint = "absent from this build for a reason the file does not state"
		}
		f := trees[path]
		if f == nil {
			x.errs = append(x.errs, fmt.Sprintf("%s: %s: cannot be read, so whether it declares a rule, table or stored shape cannot be told: %v", x.rel(path), constraint, parseErrs[path]))
			continue
		}
		items := x.constrainedItems(f, x.importPathOf(path, f), strings.HasSuffix(path, "_test.go"), idx, packageKey(path, f))
		slices.Sort(items)
		for _, item := range slices.Compact(items) {
			x.errs = append(x.errs, fmt.Sprintf("%s: %s: %s", x.rel(path), constraint, item))
		}
	}
}

// packageKey names the package a file is part of: the directory, because a
// package is one directory's files, and the package clause, because a
// directory can hold a second package no build includes.
func packageKey(path string, f *ast.File) string {
	name := ""
	if f.Name != nil {
		name = f.Name.Name
	}
	return filepath.Dir(path) + " " + name
}

// specFiles lists the Go files the manifest's spec could be declared in: those
// the loads read, the ones the packages report as ignored by this build, and --
// when the whole module was asked for -- every Go file under dir, which is what
// finds a package whose files are all excluded and so appear in no load's
// ignored list.
func (x *extractor) specFiles(dir string, patterns []string) []string {
	files := make([]string, 0, len(x.seen)+len(x.ignored))
	for path := range x.seen {
		files = append(files, path)
	}
	files = append(files, x.ignored...)
	if wholeModule(dir, patterns) {
		walked, err := moduleGoFiles(dir)
		if err != nil {
			x.errs = append(x.errs, err.Error())
		}
		files = append(files, walked...)
	}
	for i, path := range files {
		files[i] = filepath.Clean(path)
	}
	slices.Sort(files)
	return slices.Compact(files)
}

// packagePathOf names the package declared in dir: the path a build of the
// module gave it when one read it, and otherwise the module path joined with
// the directory's place in it.
func (x *extractor) packagePathOf(dir string) string {
	if p, ok := x.dirPkg[dir]; ok {
		return p
	}
	module := modulePath(x.dir)
	if module == "" {
		return ""
	}
	rel, err := filepath.Rel(x.dir, dir)
	if err != nil {
		return ""
	}
	if rel == "." {
		return module
	}
	return module + "/" + filepath.ToSlash(rel)
}

// constrainedItems returns what f declares that the manifest records, named as
// the error that refuses it should name it. A test file is scanned for rules and
// tables only: the manifest records those from tests too, while a test's types,
// codecs and methods are not the module's spec.
func (x *extractor) constrainedItems(f *ast.File, pkg string, test bool, idx *declIndex, pkgKey string) []string {
	local := localImports(f)
	var items []string
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			switch d.Tok {
			case token.CONST:
				items = append(items, x.constItems(d, pkg)...)
			case token.VAR:
				items = append(items, x.varItems(d, local, idx, pkgKey, pkg)...)
			case token.TYPE:
				if !test {
					items = append(items, x.typeItems(d, pkg)...)
				}
			}
		case *ast.FuncDecl:
			if item := x.methodItem(d, pkg); item != "" && !test {
				items = append(items, item)
			}
		}
	}
	if test {
		return items
	}
	return append(items, callItems(f, local)...)
}

// constItems names the constants the spec reads that d declares.
func (x *extractor) constItems(d *ast.GenDecl, pkg string) []string {
	var items []string
	for _, spec := range d.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for _, ident := range vs.Names {
			if what := x.constUses[constKey{pkg: pkg, name: ident.Name}]; len(what) > 0 {
				items = append(items, fmt.Sprintf("declares constant %s, which %s uses", ident.Name, strings.Join(sortedKeys(what), " and ")))
			}
		}
	}
	return items
}

// varItems names the rules and tables d declares.
func (x *extractor) varItems(d *ast.GenDecl, local map[string]string, idx *declIndex, pkgKey, pkg string) []string {
	var items []string
	for _, spec := range d.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		for i, ident := range vs.Names {
			var value ast.Expr
			if i < len(vs.Values) {
				value = vs.Values[i]
			} else if len(vs.Values) == 1 {
				value = vs.Values[0]
			}
			kind := idx.specKind(pkgKey, local, vs.Type)
			if kind == "" {
				w := &declWalk{seen: map[string]bool{}}
				kind = idx.valueKind(pkgKey, local, value, w)
				if kind == "" && w.cycle {
					items = append(items, fmt.Sprintf("declares var %s, whose initializer refers back to itself, so whether it declares a rule or table cannot be told", ident.Name))
				}
			}
			switch kind {
			case "rule":
				items = append(items, "declares rule "+ident.Name)
			case "table":
				items = append(items, "declares table "+pkg+"."+ident.Name)
			case "?":
				items = append(items, fmt.Sprintf("declares %s, which a generic helper's type parameter makes it impossible to tell apart from a rule or a table", ident.Name))
			}
		}
	}
	return items
}

// typeItems names the types d declares that a stored shape reaches.
func (x *extractor) typeItems(d *ast.GenDecl, pkg string) []string {
	var items []string
	for _, spec := range d.Specs {
		ts, ok := spec.(*ast.TypeSpec)
		if !ok {
			continue
		}
		if codecs := x.shapeRef[typeKey{pkg: pkg, name: ts.Name.Name}]; len(codecs) > 0 {
			items = append(items, fmt.Sprintf("declares type %s, which the stored shape of %s reaches", ts.Name.Name, strings.Join(sortedKeys(codecs), ", ")))
		}
	}
	return items
}

// methodItem names the marshaler d declares on a type a stored shape reaches,
// or "" when d is not one.
func (x *extractor) methodItem(d *ast.FuncDecl, pkg string) string {
	if d.Recv == nil || (d.Name.Name != "MarshalJSON" && d.Name.Name != "MarshalText") {
		return ""
	}
	for _, field := range d.Recv.List {
		recv := receiverName(field.Type)
		if codecs := x.shapeRef[typeKey{pkg: pkg, name: recv}]; len(codecs) > 0 {
			return fmt.Sprintf("declares method %s.%s, which the stored shape of %s depends on", recv, d.Name.Name, strings.Join(sortedKeys(codecs), ", "))
		}
	}
	return ""
}

// callItems names the codec registrations and upcasters f makes.
func callItems(f *ast.File, local map[string]string) []string {
	var items []string
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		switch {
		case selectorFrom(call.Fun, local, codecPath, "Register") || dotCall(call.Fun, local, codecPath, "Register"):
			items = append(items, "declares a codec registration"+registeredName(call))
		case upcastCall(call.Fun):
			items = append(items, "declares an upcaster registration"+registeredName(call))
		}
		return true
	})
	return items
}

// localImports maps the name a file refers to each import by to its path: the
// name the file gives it, or the package name, which is the path's last element
// for the three packages the manifest reads.
func localImports(f *ast.File) map[string]string {
	out := make(map[string]string, len(f.Imports))
	for _, im := range f.Imports {
		p, err := strconv.Unquote(im.Path.Value)
		if err != nil {
			continue
		}
		name := path.Base(p)
		if im.Name != nil {
			name = im.Name.Name
		}
		out[name] = p
	}
	return out
}

// selectorFrom reports whether e is pkg's name, written as a qualified
// selector through the name the file imports pkg by, with any type arguments
// of a generic call dropped.
func selectorFrom(e ast.Expr, local map[string]string, pkg, name string) bool {
	return selectorIs(unwrapInstantiation(e), local, pkg, name)
}

// selectorIs reports whether e is a qualified selector through the name the
// file imports pkg by.
func selectorIs(e ast.Expr, local map[string]string, pkg, name string) bool {
	sel, ok := e.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && local[id.Name] == pkg
}

// dotCall reports whether e is an unqualified name from a package the file
// dot-imports.
func dotCall(e ast.Expr, local map[string]string, pkg, name string) bool {
	id, ok := unwrapInstantiation(e).(*ast.Ident)
	return ok && id.Name == name && local["."] == pkg
}

// namedExpr reports whether e names pkg's type, qualified or through a dot
// import.
func namedExpr(e ast.Expr, local map[string]string, pkg, name string) bool {
	return selectorFrom(e, local, pkg, name) || dotCall(e, local, pkg, name)
}

// declIndex indexes the package-level declarations of every file the
// constrained-file scan reads, so a name a recorded value rests on resolves to
// the declaration it names: in the same file, a sibling file, or another
// package of the module. It is built from trees the scan already parses and is
// not type-checked, because the file a build selected is exactly the one the
// load did not read.
type declIndex struct {
	pkgs   map[string]*pkgDecls
	byPath map[string]string
	// x is the extractor the scan belongs to, which resolves and caches the
	// directory an imported package lives in.
	x *extractor
	// tried records the import paths whose package source has been read, so a
	// name that does not resolve is not looked for twice.
	tried map[string]bool
}

// pkgDecls holds one package's declarations, keyed by name.
type pkgDecls struct {
	path    string
	consts  map[string][]decl // a name declared once per build has one per file
	vars    map[string]decl
	types   map[string]decl
	funcs   map[string][]decl
	methods map[string]map[string]decl // receiver type name -> method name
}

// declWalk is the set of declarations a value walk has entered, and whether a
// declaration referred back to one already on that path. A constrained file is
// read without a type checker, so its package-level declarations are the only
// source of their own types: a var whose initializer calls a method on itself
// (`var X = X.A()`) would follow the same declaration forever. The walk stops
// at the repeat and the file is refused instead.
type declWalk struct {
	seen  map[string]bool
	cycle bool
}

// decl is one package-level declaration, with the package and imports of the
// file that writes it so the expressions in it are read where they were
// written.
type decl struct {
	pkg   string
	local map[string]string
	typ   ast.Expr // a var's or function result's declared type, or a type's body
	value ast.Expr // a constant's value, or a var's initializer
	alias bool     // the type declaration writes `type X = ...`
	// typeParams names a function's type parameters, and paramTypes lists its
	// parameter types one per argument position. A helper whose result is one
	// of its type parameters is classified from the argument the caller
	// supplies at that position: the result type alone is the parameter, not
	// the rule or table the call site instantiates it with.
	typeParams map[string]bool
	paramTypes []ast.Expr
}

// declIndex builds the declaration index for the parsed trees. A file that did
// not parse contributes nothing; it is refused by the scan itself.
func (x *extractor) declIndex(files []string, trees map[string]*ast.File) *declIndex {
	idx := &declIndex{pkgs: map[string]*pkgDecls{}, byPath: map[string]string{}, x: x, tried: map[string]bool{}}
	for _, path := range files {
		f := trees[path]
		if f == nil {
			continue
		}
		key := packageKey(path, f)
		pkg := idx.pkg(key)
		if pkg.path == "" {
			pkg.path = x.importPathOf(path, f)
		}
		if pkg.path != "" {
			if _, ok := idx.byPath[pkg.path]; !ok {
				idx.byPath[pkg.path] = key
			}
		}
		idx.declare(pkg, key, f, localImports(f))
	}
	return idx
}

// importPathOf names the package a file is imported by, including the _test
// suffix of a package declared only by external test files.
func (x *extractor) importPathOf(path string, f *ast.File) string {
	p := x.packagePathOf(filepath.Dir(path))
	if p == "" {
		return ""
	}
	if f.Name != nil && strings.HasSuffix(f.Name.Name, "_test") && !strings.HasSuffix(p, "_test") {
		return p + "_test"
	}
	return p
}

// pkg returns the declarations for key, creating them when absent.
func (i *declIndex) pkg(key string) *pkgDecls {
	pkg := i.pkgs[key]
	if pkg == nil {
		pkg = &pkgDecls{
			consts: map[string][]decl{}, vars: map[string]decl{},
			types: map[string]decl{}, funcs: map[string][]decl{},
			methods: map[string]map[string]decl{},
		}
		i.pkgs[key] = pkg
	}
	return pkg
}

// declare adds f's package-level declarations to pkg.
func (i *declIndex) declare(pkg *pkgDecls, key string, f *ast.File, local map[string]string) {
	for _, node := range f.Decls {
		switch d := node.(type) {
		case *ast.GenDecl:
			switch d.Tok {
			case token.CONST:
				i.declareConsts(pkg, key, local, d)
			case token.VAR:
				for _, spec := range d.Specs {
					vs, ok := spec.(*ast.ValueSpec)
					if !ok {
						continue
					}
					for n, name := range vs.Names {
						var value ast.Expr
						switch {
						case n < len(vs.Values):
							value = vs.Values[n]
						case len(vs.Values) == 1:
							value = vs.Values[0]
						}
						pkg.vars[name.Name] = decl{pkg: key, local: local, typ: vs.Type, value: value}
					}
				}
			case token.TYPE:
				for _, spec := range d.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok {
						continue
					}
					pkg.types[ts.Name.Name] = decl{pkg: key, local: local, typ: ts.Type, alias: ts.Assign != token.NoPos}
				}
			}
		case *ast.FuncDecl:
			if d.Name == nil || d.Type == nil || d.Type.Results == nil || d.Type.Results.NumFields() != 1 {
				continue
			}
			result := decl{
				pkg: key, local: local, typ: d.Type.Results.List[0].Type,
				typeParams: funcTypeParams(d.Type), paramTypes: funcParamTypes(d.Type),
			}
			if d.Recv == nil {
				pkg.funcs[d.Name.Name] = append(pkg.funcs[d.Name.Name], result)
				continue
			}
			for _, field := range d.Recv.List {
				recv := receiverName(field.Type)
				if recv == "" {
					continue
				}
				if pkg.methods[recv] == nil {
					pkg.methods[recv] = map[string]decl{}
				}
				pkg.methods[recv][d.Name.Name] = result
			}
		}
	}
}

// declareConsts adds a const group's names, carrying a repeated expression and
// type forward as the language does: `const ( A = base; B )` gives B base's
// expression, which is what names the declaration B depends on.
func (i *declIndex) declareConsts(pkg *pkgDecls, key string, local map[string]string, d *ast.GenDecl) {
	var lastValues []ast.Expr
	var lastType ast.Expr
	for _, spec := range d.Specs {
		vs, ok := spec.(*ast.ValueSpec)
		if !ok {
			continue
		}
		if len(vs.Values) > 0 {
			lastValues = vs.Values
		}
		if vs.Type != nil {
			lastType = vs.Type
		}
		for n, name := range vs.Names {
			var value ast.Expr
			switch {
			case n < len(vs.Values):
				value = vs.Values[n]
			case n < len(lastValues):
				value = lastValues[n]
			}
			typ := vs.Type
			if typ == nil {
				typ = lastType
			}
			pkg.consts[name.Name] = append(pkg.consts[name.Name], decl{pkg: key, local: local, typ: typ, value: value})
		}
	}
}

// resolve names the package and declaration an expression refers to: an
// unqualified name in its own package, or a selector through the name its file
// imports another package by. An import the index has not read yet is loaded
// from its package's source, so a helper or an alias the module imports is
// classified like one it declares.
func (i *declIndex) resolve(pkgKey string, local map[string]string, e ast.Expr) (string, string, bool) {
	switch v := e.(type) {
	case *ast.Ident:
		return pkgKey, v.Name, pkgKey != ""
	case *ast.SelectorExpr:
		id, ok := v.X.(*ast.Ident)
		if !ok {
			return "", "", false
		}
		path, ok := local[id.Name]
		if !ok {
			return "", "", false
		}
		key, ok := i.byPath[path]
		if !ok {
			key, ok = i.loadPackage(path)
			if !ok {
				return "", "", false
			}
		}
		return key, v.Sel.Name, true
	}
	return "", "", false
}

// loadPackage reads an imported package's declarations into the index, so a
// constrained file that builds a rule or table through a helper from another
// module, or writes one through that module's alias of spec.Rule, is refused
// instead of silently recorded as declaring nothing.
//
// The package's ordinary Go files are read, which is the same syntax the scan
// reads for the module's own packages; a dependency's test files are its tests,
// not the spec of the module being read. A package the go command cannot
// resolve has no declarations to offer and is left unresolved.
func (i *declIndex) loadPackage(importPath string) (string, bool) {
	if i.tried[importPath] {
		return "", false
	}
	i.tried[importPath] = true
	dir, ok := i.x.packageDir(importPath)
	if !ok {
		return "", false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", false
	}
	key := "import " + importPath
	pkg := i.pkg(key)
	pkg.path = importPath
	i.byPath[importPath] = key
	for _, e := range entries {
		name := e.Name()
		if !isGoFile(name) || strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join(dir, name), nil, parser.SkipObjectResolution)
		if err != nil {
			continue
		}
		i.declare(pkg, key, f, localImports(f))
	}
	return key, true
}

// packageDir names the directory the go command resolves an imported package
// to, which is what lets the constrained-file scan read a helper or an alias
// that lives outside the module. The answer is cached: one scan asks once per
// package. An import the go command cannot resolve has no directory, and the
// declaration that named it stays unresolved.
func (x *extractor) packageDir(importPath string) (string, bool) {
	if dir, ok := x.pkgDirs[importPath]; ok {
		return dir, dir != ""
	}
	cmd := exec.Command("go", "list", "-e", "-f", "{{.Dir}}", "--", importPath)
	cmd.Dir = x.dir
	out, err := cmd.Output()
	dir := ""
	if err == nil {
		dir = strings.TrimSpace(string(out))
	}
	if x.pkgDirs == nil {
		x.pkgDirs = map[string]string{}
	}
	x.pkgDirs[importPath] = dir
	return dir, dir != ""
}

// specKind names the spec declaration a type expression denotes: "rule" for
// spec.Rule and "table" for fsm.Table, written directly or through an alias in
// this package or another.
func (i *declIndex) specKind(pkgKey string, local map[string]string, e ast.Expr) string {
	return i.specKindIn(pkgKey, local, e, map[string]bool{})
}

func (i *declIndex) specKindIn(pkgKey string, local map[string]string, e ast.Expr, seen map[string]bool) string {
	e = unwrapInstantiation(e)
	switch {
	case namedExpr(e, local, specPath, "Rule"):
		return "rule"
	case namedExpr(e, local, fsmPath, "Table"):
		return "table"
	}
	key, name, ok := i.resolveName(pkgKey, local, e)
	if !ok {
		return ""
	}
	pkg := i.pkgs[key]
	if pkg == nil {
		return ""
	}
	d, ok := pkg.types[name]
	if !ok || !d.alias {
		return ""
	}
	marked := d.pkg + " " + name
	if seen[marked] {
		return ""
	}
	seen[marked] = true
	return i.specKindIn(d.pkg, d.local, d.typ, seen)
}

// valueKind names what a package-level var's value declares: "rule" for a
// spec.Rule literal, a var of that type or a call whose declaration returns
// one, and "table" for a direct fsm.New call or a call whose declaration
// returns an fsm.Table. "?" means the value reads through a generic helper's
// type parameter that the call site does not fix, so the scan cannot tell what
// it declares. w records a declaration the walk came back to, which stops it
// and refuses the file instead of following the one declaration forever.
func (i *declIndex) valueKind(pkgKey string, local map[string]string, e ast.Expr, w *declWalk) string {
	return i.valueKindAt(pkgKey, local, e, 0, w)
}

func (i *declIndex) valueKindAt(pkgKey string, local map[string]string, e ast.Expr, depth int, w *declWalk) string {
	// A helper that calls itself through its result type would otherwise be
	// followed forever; nothing this deep is a declaration the scan can state.
	if depth > 32 {
		return ""
	}
	switch v := e.(type) {
	case *ast.CompositeLit:
		return i.specKind(pkgKey, local, v.Type)
	case *ast.CallExpr:
		if namedExpr(v.Fun, local, fsmPath, "New") {
			return "table"
		}
		if d, ok := i.funcResult(pkgKey, local, v.Fun, w); ok {
			if kind := i.specKind(d.pkg, d.local, d.typ); kind != "" {
				return kind
			}
			if kind, isParam := i.typeParamArgKind(pkgKey, local, d, v, depth, w); isParam {
				return kind
			}
		}
	case *ast.Ident:
		return i.varKind(pkgKey, local, v)
	case *ast.SelectorExpr:
		return i.varKind(pkgKey, local, v)
	}
	return ""
}

// typeParamArgKind names what a call declares when the helper's result type is
// one of its own type parameters. The declared result is then the parameter,
// not the rule or table the call site supplies for it, so the argument at that
// parameter's position is the value the manifest would record. It reports
// whether the result was a type parameter at all; a parameter no argument
// position fixes is "?" rather than a silent "declares nothing".
func (i *declIndex) typeParamArgKind(pkgKey string, local map[string]string, d decl, call *ast.CallExpr, depth int, w *declWalk) (string, bool) {
	name := typeParamIdent(d.typ)
	if name == "" || !d.typeParams[name] {
		return "", false
	}
	if call.Ellipsis.IsValid() {
		return "?", true
	}
	for n, typ := range d.paramTypes {
		if n >= len(call.Args) {
			break
		}
		if typeParamIdent(typ) == name {
			return i.valueKindAt(pkgKey, local, call.Args[n], depth+1, w), true
		}
	}
	return "?", true
}

// typeParamIdent names the type a parameterised helper writes for an argument
// or its result, or "" when the expression is not a bare name.
func typeParamIdent(e ast.Expr) string {
	id, ok := unwrapType(e).(*ast.Ident)
	if !ok {
		return ""
	}
	return id.Name
}

// funcTypeParams names a function's type parameters.
func funcTypeParams(ft *ast.FuncType) map[string]bool {
	if ft.TypeParams == nil {
		return nil
	}
	out := map[string]bool{}
	for _, field := range ft.TypeParams.List {
		for _, name := range field.Names {
			out[name.Name] = true
		}
	}
	return out
}

// funcParamTypes lists a function's parameter types one per argument position,
// so a call's arguments line up with the type signature a type-parameter result
// is followed through.
func funcParamTypes(ft *ast.FuncType) []ast.Expr {
	if ft.Params == nil {
		return nil
	}
	var out []ast.Expr
	for _, field := range ft.Params.List {
		n := len(field.Names)
		if n == 0 {
			n = 1
		}
		for range n {
			out = append(out, field.Type)
		}
	}
	return out
}

// varKind names what a package-level var's declared type denotes, for a value
// that is another var rather than a literal or a call.
func (i *declIndex) varKind(pkgKey string, local map[string]string, e ast.Expr) string {
	key, name, ok := i.resolveName(pkgKey, local, e)
	if !ok {
		return ""
	}
	pkg := i.pkgs[key]
	if pkg == nil {
		return ""
	}
	d, ok := pkg.vars[name]
	if !ok {
		return ""
	}
	return i.specKind(d.pkg, d.local, d.typ)
}

// specDeclaration picks the declaration of a function name that some build
// reads as a rule or a table. A helper declared once per platform can return a
// rule in one build and something else in another; a constrained file that
// calls it declares the rule in that build, so the reading that names a spec is
// the one the manifest cannot state. When no declaration is a spec, the first
// is as good as another for answering "not a rule or a table".
func (i *declIndex) specDeclaration(decls []decl) decl {
	for _, d := range decls {
		if i.specKind(d.pkg, d.local, d.typ) != "" {
			return d
		}
	}
	return decls[0]
}

// funcResult returns the declaration of the function or method a call names.
// A method is followed through its receiver's type, so a rule a helper method
// builds is classified like one a package-level function builds.
func (i *declIndex) funcResult(pkgKey string, local map[string]string, fun ast.Expr, w *declWalk) (decl, bool) {
	fun = unwrapInstantiation(fun)
	if key, name, ok := i.resolveName(pkgKey, local, fun); ok {
		if pkg := i.pkgs[key]; pkg != nil {
			if decls := pkg.funcs[name]; len(decls) > 0 {
				return i.specDeclaration(decls), true
			}
		}
	}
	sel, ok := fun.(*ast.SelectorExpr)
	if !ok {
		return decl{}, false
	}
	if _, imported := i.importKey(local, sel.X); imported {
		// A package's function, already looked up above.
		return decl{}, false
	}
	key, name, ok := i.receiverType(pkgKey, local, sel.X, w)
	if !ok {
		return decl{}, false
	}
	pkg := i.pkgs[key]
	if pkg == nil {
		return decl{}, false
	}
	d, ok := pkg.methods[name][sel.Sel.Name]
	return d, ok
}

// receiverType names the type a method selector's receiver has: a package-level
// var's declared type, a call's result type, a composite literal's type, or a
// type name written for a method expression.
func (i *declIndex) receiverType(pkgKey string, local map[string]string, e ast.Expr, w *declWalk) (string, string, bool) {
	switch v := e.(type) {
	case *ast.CallExpr:
		d, ok := i.funcResult(pkgKey, local, v.Fun, w)
		if !ok {
			return "", "", false
		}
		return i.namedType(d.pkg, d.local, d.typ)
	case *ast.CompositeLit:
		return i.namedType(pkgKey, local, v.Type)
	}
	key, name, ok := i.resolveName(pkgKey, local, e)
	if !ok {
		return "", "", false
	}
	pkg := i.pkgs[key]
	if pkg == nil {
		return "", "", false
	}
	if d, ok := pkg.vars[name]; ok {
		if d.typ != nil {
			return i.namedType(d.pkg, d.local, d.typ)
		}
		// A var written without a type takes it from its initializer.
		marked := key + " " + name
		if w.seen[marked] {
			w.cycle = true
			return "", "", false
		}
		w.seen[marked] = true
		switch v := d.value.(type) {
		case *ast.CallExpr:
			return i.receiverType(d.pkg, d.local, v, w)
		case *ast.CompositeLit:
			return i.namedType(d.pkg, d.local, v.Type)
		}
		return "", "", false
	}
	if d, ok := pkg.types[name]; ok {
		return i.namedType(d.pkg, d.local, d.typ)
	}
	return "", "", false
}

// namedType names the type a type expression denotes, following an alias chain
// and dropping a pointer or type arguments, so a method is found on the type
// that declares it.
func (i *declIndex) namedType(pkgKey string, local map[string]string, e ast.Expr) (string, string, bool) {
	seen := map[string]bool{}
	for {
		e = unwrapType(e)
		if e == nil {
			return "", "", false
		}
		key, name, ok := i.resolveName(pkgKey, local, e)
		if !ok {
			return "", "", false
		}
		pkg := i.pkgs[key]
		if pkg == nil {
			return "", "", false
		}
		d, ok := pkg.types[name]
		if !ok {
			return "", "", false
		}
		if !d.alias {
			return key, name, true
		}
		marked := d.pkg + " " + name
		if seen[marked] {
			return "", "", false
		}
		seen[marked] = true
		pkgKey, local, e = d.pkg, d.local, d.typ
	}
}

// resolveName resolves e like resolve, and falls back to the file's
// dot-imported package when an unqualified name is not declared locally.
func (i *declIndex) resolveName(pkgKey string, local map[string]string, e ast.Expr) (string, string, bool) {
	key, name, ok := i.resolve(pkgKey, local, e)
	if !ok {
		return "", "", false
	}
	if pkg := i.pkgs[key]; pkg != nil && pkg.declares(name) {
		return key, name, true
	}
	if _, ok := e.(*ast.Ident); ok {
		if dot, ok := i.dotKey(local); ok {
			if pkg := i.pkgs[dot]; pkg != nil && pkg.declares(name) {
				return dot, name, true
			}
		}
	}
	return "", "", false
}

// importKey names the package a qualifier refers to, and reports whether it is
// an import at all rather than a var or a type.
func (i *declIndex) importKey(local map[string]string, e ast.Expr) (string, bool) {
	id, ok := e.(*ast.Ident)
	if !ok {
		return "", false
	}
	path, ok := local[id.Name]
	if !ok {
		return "", false
	}
	key, ok := i.byPath[path]
	return key, ok
}

// dotKey names the package a file dot-imports, if any.
func (i *declIndex) dotKey(local map[string]string) (string, bool) {
	path, ok := local["."]
	if !ok {
		return "", false
	}
	key, ok := i.byPath[path]
	return key, ok
}

// declares reports whether the package has a package-level name. Names are
// unique across consts, vars, types and funcs, so one check answers for all.
func (p *pkgDecls) declares(name string) bool {
	if len(p.consts[name]) > 0 {
		return true
	}
	if _, ok := p.vars[name]; ok {
		return true
	}
	if _, ok := p.types[name]; ok {
		return true
	}
	_, ok := p.funcs[name]
	return ok
}

// unwrapType drops a pointer, parentheses and type arguments from a type
// expression, so a method is found on the named type the caller wrote.
func unwrapType(e ast.Expr) ast.Expr {
	for {
		switch v := e.(type) {
		case *ast.StarExpr:
			e = v.X
		case *ast.ParenExpr:
			e = v.X
		case *ast.IndexExpr:
			e = v.X
		case *ast.IndexListExpr:
			e = v.X
		default:
			return e
		}
	}
}

// constDeps names the constants one constant's value expression reads, in its
// own package or through an import. It is one level: the caller follows each
// result until nothing new is reached.
func (i *declIndex) constDeps(c constKey) []constKey {
	key, ok := i.byPath[c.pkg]
	if !ok {
		return nil
	}
	pkg := i.pkgs[key]
	if pkg == nil {
		return nil
	}
	decls, ok := pkg.consts[c.name]
	if !ok {
		return nil
	}
	var deps []constKey
	seen := map[string]bool{}
	add := func(next constKey, ok bool) {
		if !ok {
			return
		}
		marked := next.pkg + " " + next.name
		if seen[marked] {
			return
		}
		seen[marked] = true
		deps = append(deps, next)
	}
	// A name declared once per build has one expression per build, and the
	// value depends on every declaration any build could select, so all of
	// them are followed.
	for _, d := range decls {
		if d.value == nil {
			continue
		}
		ast.Inspect(d.value, func(n ast.Node) bool {
			switch v := n.(type) {
			case *ast.SelectorExpr:
				add(i.constNamed(d.pkg, d.local, v))
				// The halves of a qualified name are one declaration, so the
				// selector's own identifiers are not read again.
				return false
			case *ast.Ident:
				add(i.constNamed(d.pkg, d.local, v))
			}
			return true
		})
	}
	return deps
}

// constNamed names the constant an expression refers to, in its own package,
// through an import or through a dot-imported package.
func (i *declIndex) constNamed(pkgKey string, local map[string]string, e ast.Expr) (constKey, bool) {
	key, name, ok := i.resolveName(pkgKey, local, e)
	if !ok {
		return constKey{}, false
	}
	pkg := i.pkgs[key]
	if pkg == nil || pkg.path == "" {
		return constKey{}, false
	}
	if len(pkg.consts[name]) == 0 {
		return constKey{}, false
	}
	return constKey{pkg: pkg.path, name: name}, true
}

// followConsts records, for every constant the spec already reads, the
// constants its value is computed from, transitively. A build that selects one
// of them is then refused with the value that depends on it, not only the name
// written at the use site.
func (x *extractor) followConsts(idx *declIndex) {
	work := make([]constKey, 0, len(x.constUses))
	for c := range x.constUses {
		work = append(work, c)
	}
	for len(work) > 0 {
		c := work[len(work)-1]
		work = work[:len(work)-1]
		what := x.constUses[c]
		for _, dep := range idx.constDeps(c) {
			uses := x.constUses[dep]
			if uses == nil {
				uses = map[string]bool{}
				x.constUses[dep] = uses
			}
			grew := false
			for use := range what {
				if !uses[use] {
					uses[use] = true
					grew = true
				}
			}
			if grew {
				work = append(work, dep)
			}
		}
	}
}

// upcastCall reports whether e registers an upcaster: a call to a method named
// Upcast. The receiver's type is not read here -- the file may import nothing
// but encoding/json, and a codec's Upcast is the only method of that name in
// this module's vocabulary -- so a false match costs one refusal a person can
// see and rename.
func upcastCall(e ast.Expr) bool {
	sel, ok := unwrapInstantiation(e).(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Upcast"
}

// registeredName returns a codec registration's name argument in parentheses,
// or "" when it is not a string literal the call states.
func registeredName(call *ast.CallExpr) string {
	for i := len(call.Args) - 1; i >= 0; i-- {
		lit, ok := call.Args[i].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			continue
		}
		if name, err := strconv.Unquote(lit.Value); err == nil {
			return " (" + name + ")"
		}
	}
	return ""
}

// unwrapInstantiation drops the type arguments of a generic call, so
// codec.Register[T] is recognised as the Register call it is.
func unwrapInstantiation(e ast.Expr) ast.Expr {
	for {
		switch x := e.(type) {
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		default:
			return e
		}
	}
}

// receiverName returns the type a method receiver expression names, dropping a
// pointer and a type parameter list.
func receiverName(e ast.Expr) string {
	switch e := e.(type) {
	case *ast.Ident:
		return e.Name
	case *ast.StarExpr:
		return receiverName(e.X)
	case *ast.IndexExpr:
		return receiverName(e.X)
	case *ast.IndexListExpr:
		return receiverName(e.X)
	}
	return ""
}

// sortedKeys lists a set's keys in order, so an error naming several is the
// same on every host.
func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	return keys
}

// wholeModule reports whether the patterns select the whole module rooted at
// dir rather than part of it, which is what makes walking every Go file under
// dir the right way to find a package no build this host makes can see. A
// package whose every file a build constraint excludes does not appear in the
// load at all, so it is named in no package's ignored files; only the walk
// finds it. The go command spells the whole module "./..." and "<module
// path>/..."; a narrower pattern -- "./pkg/...", or one package's import path
// -- selects a subset whose excluded packages are not the manifest's, and must
// not pull the rest of the module in.
func wholeModule(dir string, patterns []string) bool {
	whole := []string{"./..."}
	if path := modulePath(dir); path != "" {
		whole = append(whole, path+"/...")
	}
	return slices.ContainsFunc(patterns, func(p string) bool { return slices.Contains(whole, p) })
}

// modulePath returns the module path go.mod in dir declares, or "" when dir has
// no readable go.mod or it names no module.
func modulePath(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return ""
	}
	return modfile.ModulePath(data)
}

// isGoFile reports whether name is a Go file the go command reads, rather than
// one it ignores for its name.
func isGoFile(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".")
}

// buildConstraint names the constraint that keeps path out of this run's build:
// its //go:build line when it has one, the equivalent line for the legacy
// // +build lines it writes instead, and its name when it states neither.
func buildConstraint(path string) string {
	goBuild, plusBuilds := buildHeader(path)
	if goBuild != "" {
		return goBuild
	}
	if expr := plusBuildExpr(plusBuilds); expr != nil {
		return "//go:build " + expr.String()
	}
	return fmt.Sprintf("file name %q", filepath.Base(path))
}

// buildExpr parses path's build constraint as the go command reads it, or
// returns nil when it has none.
func buildExpr(path string) constraint.Expr {
	goBuild, plusBuilds := buildHeader(path)
	if goBuild != "" {
		expr, err := constraint.Parse(goBuild)
		if err != nil {
			return nil
		}
		return expr
	}
	return plusBuildExpr(plusBuilds)
}

// fileBuild returns the constraint selecting the builds that include path, as
// the manifest records it, or "" when every build includes the file.
//
// The constraint is the file's own -- the suffix of its name and its build
// line -- rather than the context this run read it in, so the same tree records
// the same membership on every host.
func fileBuild(path string) string {
	name, line := fileNameExpr(path), buildExpr(path)
	switch {
	case name == nil:
		if line == nil {
			return ""
		}
		return line.String()
	case line == nil:
		return name.String()
	case name.String() == line.String():
		// foo_linux.go with //go:build linux names the same build twice.
		return name.String()
	default:
		return (&constraint.AndExpr{X: name, Y: line}).String()
	}
}

// fileNameExpr returns the constraint a file name states, or nil when it states
// none. The go command ties a file to a build by a _GOOS, _GOARCH or
// _GOOS_GOARCH suffix after a non-empty prefix; linux.go alone is not
// constrained, and foo_linux_test.go is.
func fileNameExpr(path string) constraint.Expr {
	name, _, _ := strings.Cut(filepath.Base(path), ".")
	i := strings.Index(name, "_")
	if i < 0 {
		return nil
	}
	parts := strings.Split(name[i:], "_")
	if n := len(parts); n > 0 && parts[n-1] == "test" {
		parts = parts[:n-1]
	}
	goosTags, goarchTags := knownPlatformTags()
	n := len(parts)
	if n >= 2 && goosTags[parts[n-2]] && goarchTags[parts[n-1]] {
		return &constraint.AndExpr{
			X: &constraint.TagExpr{Tag: parts[n-2]},
			Y: &constraint.TagExpr{Tag: parts[n-1]},
		}
	}
	if n >= 1 && (goosTags[parts[n-1]] || goarchTags[parts[n-1]]) {
		return &constraint.TagExpr{Tag: parts[n-1]}
	}
	return nil
}

// buildHeader returns the //go:build line in path's header as go/build reads
// it, or, when it has none, the legacy // +build lines it ANDs there, in order.
//
// This is go/build's own scan of the file: a //go:build line counts anywhere in
// the leading run of comments, including directly above the package clause,
// while the legacy form ends at the last blank line before the first line of
// code, and a block comment ends it outright. Reading the file's bytes rather
// than its syntax tree is what keeps a directive-shaped line inside a raw
// string or the body from being taken as the header, and it handles the BOM.
func buildHeader(path string) (goBuild string, plusBuilds []string) {
	content, err := os.ReadFile(path)
	if err != nil {
		return "", nil
	}
	header, line := fileHeader(bytes.TrimPrefix(content, utf8BOM))
	if len(line) > 0 {
		goBuild = string(line)
	}
	for _, l := range strings.Split(string(header), "\n") {
		l = strings.TrimSpace(l)
		if _, err := constraint.Parse(l); err == nil && constraint.IsPlusBuild(l) {
			plusBuilds = append(plusBuilds, l)
		}
	}
	return goBuild, plusBuilds
}

// utf8BOM is the byte order mark the go command drops before reading a file's
// header, so a directive after it is still a directive.
var utf8BOM = []byte("\xef\xbb\xbf")

// fileHeader returns the part of content the legacy // +build lines are read
// from, and the //go:build line anywhere in the leading comment run, as
// go/build's parseFileHeader does. content must not begin with a BOM.
func fileHeader(content []byte) (header, goBuild []byte) {
	return legacyHeader(content), goBuildHeader(content)
}

// legacyHeader returns content's leading run of blank lines and // comments,
// which is where go/build reads the legacy // +build form. The run ends at the
// first line that is neither, so a blank line after it -- or a directive inside
// a block comment or a raw string -- is not part of the header.
func legacyHeader(content []byte) []byte {
	end := 0
	for p := content; len(p) > 0; {
		var line []byte
		line, p = firstLine(p)
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			end = len(content) - len(p)
			continue
		}
		if !bytes.HasPrefix(line, []byte("//")) {
			break
		}
	}
	return content[:end]
}

// goBuildHeader returns the first //go:build line in content's leading comment
// run, or nil. Unlike the legacy form it counts wherever a blank line falls,
// including directly above the package clause; go/build accepts one before the
// first line of code and ignores one inside a block comment or a string.
func goBuildHeader(content []byte) []byte {
	inSlashStar := false
	for p := content; len(p) > 0; {
		var line []byte
		line, p = firstLine(p)
		line = bytes.TrimSpace(line)
		if !inSlashStar && constraint.IsGoBuild(string(line)) {
			return line
		}
		var code bool
		inSlashStar, code = scanComment(line, inSlashStar)
		if code {
			return nil
		}
	}
	return nil
}

// scanComment advances the /* */ state through one line of a file, and reports
// whether the line holds text that is not a comment.
func scanComment(line []byte, inSlashStar bool) (next, code bool) {
	for len(line) > 0 {
		if inSlashStar {
			i := bytes.Index(line, []byte("*/"))
			if i < 0 {
				return true, false
			}
			inSlashStar = false
			line = bytes.TrimSpace(line[i+len("*/"):])
			continue
		}
		switch {
		case bytes.HasPrefix(line, []byte("//")):
			return false, false
		case bytes.HasPrefix(line, []byte("/*")):
			inSlashStar = true
			line = bytes.TrimSpace(line[len("/*"):])
		default:
			return false, true
		}
	}
	return inSlashStar, false
}

// firstLine splits p at its first newline.
func firstLine(p []byte) (line, rest []byte) {
	if i := bytes.IndexByte(p, '\n'); i >= 0 {
		return p[:i], p[i+1:]
	}
	return p, nil
}

// plusBuildExpr ANDs the legacy // +build lines in a file header, one per
// conjunct, as the go command does. It returns nil when the header has none.
func plusBuildExpr(lines []string) constraint.Expr {
	var expr constraint.Expr
	for _, line := range lines {
		x, err := constraint.Parse(line)
		if err != nil {
			continue
		}
		if expr == nil {
			expr = x
		} else {
			expr = &constraint.AndExpr{X: expr, Y: x}
		}
	}
	return expr
}

// moduleGoFiles lists every Go file in the module rooted at dir, skipping the
// directories the go command never reads: testdata, vendor, names beginning
// with "." or "_", and nested modules, which are separate modules with manifests
// of their own. Files the go command ignores for their name are skipped too.
func moduleGoFiles(dir string) ([]string, error) {
	var out []string
	var walk func(path string) error
	walk = func(path string) error {
		entries, err := os.ReadDir(path)
		if err != nil {
			return err
		}
		if path != dir {
			for _, e := range entries {
				if e.Name() == "go.mod" && e.Type().IsRegular() {
					return nil
				}
			}
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() {
				if name == "testdata" || name == "vendor" || strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
					continue
				}
				if err := walk(filepath.Join(path, name)); err != nil {
					return err
				}
				continue
			}
			if !isGoFile(name) {
				continue
			}
			out = append(out, filepath.Join(path, name))
		}
		return nil
	}
	if err := walk(dir); err != nil {
		return nil, fmt.Errorf("walking %s: %w", dir, err)
	}
	return out, nil
}

var (
	pairsOnce sync.Once
	pairsAll  [][2]string
)

var (
	platformTagsOnce sync.Once
	knownOS          map[string]bool
	knownArch        map[string]bool
)

// knownPlatformTags lists the GOOS and GOARCH names the toolchain knows, which
// are the suffixes a file name can use to select a build.
func knownPlatformTags() (map[string]bool, map[string]bool) {
	platformTagsOnce.Do(func() {
		knownOS, knownArch = map[string]bool{}, map[string]bool{}
		for _, pair := range platformPairs() {
			knownOS[pair[0]] = true
			knownArch[pair[1]] = true
		}
	})
	return knownOS, knownArch
}

// platformPairs lists the GOOS/GOARCH pairs the toolchain can target, the
// inherited build first. It asks `go tool dist list` rather than carrying its
// own copy of the list, so a platform added to a later toolchain is recognised
// in a file name rather than missed.
func platformPairs() [][2]string {
	pairsOnce.Do(func() {
		host := [2]string{build.Default.GOOS, build.Default.GOARCH}
		pairsAll = [][2]string{host}
		out, err := exec.Command("go", "tool", "dist", "list").Output()
		if err != nil {
			return
		}
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			goos, goarch, ok := strings.Cut(strings.TrimSpace(line), "/")
			if !ok || (goos == host[0] && goarch == host[1]) {
				continue
			}
			pairsAll = append(pairsAll, [2]string{goos, goarch})
		}
	})
	return pairsAll
}
