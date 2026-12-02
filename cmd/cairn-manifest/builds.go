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
	// An alias is package-scoped, so a rule or table a constrained file writes
	// through one declared in a file this build reads is only readable once
	// the package's aliases are known. Every file is parsed first for that.
	trees := make(map[string]*ast.File, len(files))
	parseErrs := make(map[string]error, len(files))
	aliases := map[string]map[string]typeAlias{}
	for _, path := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			parseErrs[path] = err
			continue
		}
		trees[path] = f
		key := packageKey(path, f)
		if aliases[key] == nil {
			aliases[key] = map[string]typeAlias{}
		}
		for name, alias := range fileAliases(f, localImports(f)) {
			aliases[key][name] = alias
		}
	}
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
		items := x.constrainedItems(f, x.packagePathOf(filepath.Dir(path)), strings.HasSuffix(path, "_test.go"), aliases[packageKey(path, f)])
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
func (x *extractor) constrainedItems(f *ast.File, pkg string, test bool, aliases map[string]typeAlias) []string {
	local := localImports(f)
	var items []string
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.GenDecl:
			switch d.Tok {
			case token.CONST:
				items = append(items, x.constItems(d, pkg)...)
			case token.VAR:
				items = append(items, x.varItems(d, local, aliases, pkg)...)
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
func (x *extractor) varItems(d *ast.GenDecl, local map[string]string, aliases map[string]typeAlias, pkg string) []string {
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
			}
			kind := specKind(vs.Type, local, aliases)
			if kind == "" {
				kind = valueKind(value, local, aliases)
			}
			switch kind {
			case "rule":
				items = append(items, "declares rule "+ident.Name)
			case "table":
				items = append(items, "declares table "+pkg+"."+ident.Name)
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

// valueKind names what a package-level var's value declares: "rule" for a
// spec.Rule literal, "table" for a direct fsm.New call.
func valueKind(e ast.Expr, local map[string]string, aliases map[string]typeAlias) string {
	switch v := e.(type) {
	case *ast.CompositeLit:
		return specKind(v.Type, local, aliases)
	case *ast.CallExpr:
		if namedExpr(v.Fun, local, fsmPath, "New") {
			return "table"
		}
	}
	return ""
}

// specKind names the spec declaration a type expression denotes: "rule" and
// "table" for spec.Rule and fsm.Table, written directly or through an alias.
func specKind(e ast.Expr, local map[string]string, aliases map[string]typeAlias) string {
	switch {
	case namedExpr(e, local, specPath, "Rule"):
		return "rule"
	case namedExpr(e, local, fsmPath, "Table"):
		return "table"
	}
	if id, ok := e.(*ast.Ident); ok {
		return aliasKind(id.Name, aliases)
	}
	return ""
}

// typeAlias is one package-level `type X = ...`, with the imports of the file
// that declares it so a qualified type written there can be read from any file
// of its package.

type typeAlias struct {
	expr  ast.Expr
	local map[string]string
}

// fileAliases maps the type aliases f declares to what they name. An alias
// keeps the type it denotes -- types.Unalias sees spec.Rule -- so a rule or a
// table written through one is recorded by the extractor and must be refused
// here like the direct form.
func fileAliases(f *ast.File, local map[string]string) map[string]typeAlias {
	aliases := map[string]typeAlias{}
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok || ts.Assign == token.NoPos {
				continue
			}
			aliases[ts.Name.Name] = typeAlias{expr: ts.Type, local: local}
		}
	}
	return aliases
}

// aliasKind names what a package-level alias denotes, following a chain of
// aliases through the files that declare it.
func aliasKind(name string, aliases map[string]typeAlias) string {
	seen := map[string]bool{}
	for !seen[name] {
		seen[name] = true
		a, ok := aliases[name]
		if !ok {
			return ""
		}
		if kind := specKind(a.expr, a.local, nil); kind != "" {
			return kind
		}
		id, ok := a.expr.(*ast.Ident)
		if !ok {
			return ""
		}
		name = id.Name
	}
	return ""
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

// parseBuild parses a constraint the manifest records. The manifest writes the
// expression without the //go:build prefix the go command requires.
func parseBuild(s string) (constraint.Expr, error) {
	return constraint.Parse("//go:build " + s)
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

// unixOS lists the GOOS values the go command satisfies the "unix" build tag
// for. go/build keeps the same table in its internal syslist package, which a
// module cannot import, so TestBuildTagsMatchTheGoCommand compares this copy
// with go/build itself.
var unixOS = map[string]bool{
	"aix":       true,
	"android":   true,
	"darwin":    true,
	"dragonfly": true,
	"freebsd":   true,
	"hurd":      true,
	"illumos":   true,
	"ios":       true,
	"linux":     true,
	"netbsd":    true,
	"openbsd":   true,
	"solaris":   true,
}

// buildTags lists the tags the go command satisfies for one GOOS/GOARCH pair:
// the two names, the OS the GOOS implies, and "unix" for a unix-like GOOS.
// Every other tag a constraint names is free: a build may or may not have it.
func buildTags(goos, goarch string) map[string]bool {
	tags := map[string]bool{goos: true, goarch: true}
	switch goos {
	case "android":
		tags["linux"] = true
	case "ios":
		tags["darwin"] = true
	case "illumos":
		tags["solaris"] = true
	}
	if unixOS[goos] {
		tags["unix"] = true
	}
	return tags
}

// platformPairs lists the GOOS/GOARCH pairs the toolchain can target, the
// inherited build first. It asks `go tool dist list` rather than carrying its
// own copy of the list, so a platform added to a later toolchain is searched
// for rather than refused.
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
