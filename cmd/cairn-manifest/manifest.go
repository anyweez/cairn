package main

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"io"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	specPath  = "github.com/anyweez/cairn/spec"
	codecPath = "github.com/anyweez/cairn/codec"
	fsmPath   = "github.com/anyweez/cairn/blocks/fsm"
)

// Manifest is a module's spec as a reviewer reads it.
type Manifest struct {
	Rules  []Rule  `yaml:"rules"`
	Codecs []Codec `yaml:"codecs"`
	Tables []Table `yaml:"tables"`
}

// Rule is one spec.Rule declared as a package-level variable.
type Rule struct {
	ID        string `yaml:"id"`
	Kind      string `yaml:"kind"`
	Status    string `yaml:"status"`
	Statement string `yaml:"statement"`
	Package   string `yaml:"package"`
}

// Codec is one type registered with codec.Register outside a test file: a
// type whose values are stored in the ledger.
type Codec struct {
	// Sum is the sum type the codec encodes, Name the registered name.
	Sum     string `yaml:"sum"`
	Name    string `yaml:"name"`
	Version int    `yaml:"version"`
	Type    string `yaml:"type"`
	// Build is the constraint the builds that register this codec share, when
	// it is not registered in every build: "linux", "windows && amd64". It
	// comes from the files the registration is written in, unioned when no
	// build selects two of them, so a tree records the same membership on
	// every host. Empty means every build. A build that does not register the
	// codec cannot decode the entries it stored, so -base fails when this
	// narrows.
	Build string `yaml:"build,omitempty"`
	// Upcasts lists the versions that have an upcaster to the next one.
	Upcasts []int `yaml:"upcasts,omitempty"`
	// UpcastBuilds records, for an upcaster registered in only some builds,
	// the version it upcasts from and that build. An upcaster this does not
	// list is registered in every build.
	UpcastBuilds []UpcastBuild `yaml:"upcast_builds,omitempty"`
	// Fields is the JSON shape of the type: one "name: shape" per field, with
	// the field's omission options after the name: "?" for omitempty, "?zero"
	// for omitzero, and "?empty,zero" for both, since the three rules omit
	// different values. A literal "?" in the name is doubled so it can't be
	// read as that marker.
	Fields []string `yaml:"fields"`
}

// UpcastBuild is one upcaster's build membership: the version it upcasts from,
// and the constraint selecting the builds that register it.
type UpcastBuild struct {
	Version int    `yaml:"version"`
	Build   string `yaml:"build"`
}

func (c Codec) key() string { return c.Sum + " " + c.Name }

// upcastBuild returns the constraint the builds that register the upcaster
// from version share, and whether the codec has one at all. An upcaster that is
// not listed in UpcastBuilds is registered in every build.
func (c Codec) upcastBuild(from int) (string, bool) {
	if !slices.Contains(c.Upcasts, from) {
		return "", false
	}
	for _, u := range c.UpcastBuilds {
		if u.Version == from {
			return u.Build, true
		}
	}
	return "", true
}

// Table is one fsm table declared as a package-level variable.
type Table struct {
	Name  string `yaml:"name"`
	Edges []Edge `yaml:"edges"`
}

// Edge is one allowed transition.
type Edge struct {
	From string `yaml:"from"`
	On   string `yaml:"on"`
	To   string `yaml:"to"`
}

// Extract loads the packages matching patterns in dir, with their tests, and
// returns their manifest. Anything the manifest can't state exactly is an
// error rather than a guess: a rule, table or codec registration whose values
// aren't constants, a registration whose type comes from a generic helper's
// type parameter, or a rule ID declared twice.
//
// A file the current build context excludes is read in a build that includes it,
// so the manifest is the whole module's spec and not the spec of the platform
// the tool happens to run on. A file that shares no build with the package
// beside it is read with that package hidden, since the go command never
// builds the two together. A file no build this tool can load includes is an
// error naming the file and its constraint. A registration or an upcaster in a
// file that only some builds select records that constraint, so -base can see
// one that moved off a build that already stored its entries. A registration
// written in more than one file no build includes together records the union of
// their constraints, since every build that needs it still registers it.
//
// A stored type's shape must be the module's too, not the host's. Every type a
// shape resolves through is read in each build that reads its file, and every
// rendering of it is compared: one declared differently in two files no build
// includes together, or resolving to a different shape in two builds because a
// constant or a method set is selected per build, is an error naming the type
// and the files whose builds disagree. Two renderings have two shapes and the
// manifest can state one. A rule's fields and a table's edges are held to the
// same rule, since their values come through declarations a build can select. A
// module whose every Go file the inherited build excludes is read in a build
// that includes them, the same as one file.
func Extract(dir string, patterns ...string) (*Manifest, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	cfg := &packages.Config{
		Mode:  packages.NeedName | packages.NeedFiles | packages.NeedSyntax | packages.NeedTypes | packages.NeedTypesInfo,
		Dir:   dir,
		Tests: true,
	}
	pkgs, err := loadPackages(cfg, patterns...)
	// A load that matched no package is not yet an answer: the module may be
	// valid, with every file behind a constraint this host's build does not
	// select. readBuilds reads those files, and the refusal stands only when
	// no build adds one.
	var none noPackagesError
	noPackages := errors.As(err, &none)
	if err != nil && !noPackages {
		return nil, err
	}

	x := &extractor{
		dir: dir, seen: map[string]bool{}, loaded: map[string][]string{},
		ruleAt: map[string]string{}, tableAt: map[string]string{},
		codecs: map[string]*Codec{}, codecAt: map[string][]codecSite{},
		typeDecl: map[typeKey][]typeDecl{}, shapeRef: map[typeKey]map[string]bool{},
		ruleRenders: map[string][]ruleRender{}, tableRenders: map[string][]tableRender{},
		otherSides: map[string]bool{},
	}
	if !noPackages {
		x.extract(pkgs)
	}
	if len(x.errs) == 0 {
		// A file the inherited build context left out declares nothing the
		// manifest can see, so the build-constrained half of the module is
		// read separately. Skipped when the load already found a declaration
		// it cannot read: the error is the answer, and a second load only
		// spends time on it.
		x.readBuilds(dir, patterns)
		// A shape is settled only once every build has been read: a type
		// declared once per platform resolves through one declaration in each
		// build, and the render above saw only the host's. A rule's fields and a
		// table's edges are read through the constants they name, so they are
		// settled the same way.
		x.checkShapeBuilds()
		x.checkRuleBuilds()
		x.checkTableBuilds()
	}
	x.upcastsToCodecs()
	if len(x.errs) > 0 {
		// A file read in several builds reports the same load error once per
		// build, and a sibling of a broken file reports the error its package
		// already reported; identical messages are one problem.
		slices.Sort(x.errs)
		x.errs = slices.Compact(x.errs)
		return nil, fmt.Errorf("%s", strings.Join(x.errs, "\n"))
	}
	if noPackages && len(x.seen) == 0 {
		// Nothing was read and no build adds a file: the load's own message is
		// the answer, not a manifest that says the module declares nothing.
		return nil, err
	}

	// A codec registered once in each of several files no build includes
	// together is one registration, and its membership is the union of those
	// files' builds.
	for key, sites := range x.codecAt {
		x.codecs[key].Build = mergeBuilds(sites)
	}

	m := &Manifest{Rules: x.rules, Tables: x.tables, Codecs: []Codec{}}
	for _, c := range x.codecs {
		slices.Sort(c.Upcasts)
		c.Upcasts = slices.Compact(c.Upcasts) // a version upcast twice is replaced, not chained
		slices.SortFunc(c.UpcastBuilds, func(a, b UpcastBuild) int {
			return cmp.Or(cmp.Compare(a.Version, b.Version), cmp.Compare(a.Build, b.Build))
		})
		m.Codecs = append(m.Codecs, *c)
	}
	if m.Rules == nil {
		m.Rules = []Rule{}
	}
	if m.Tables == nil {
		m.Tables = []Table{}
	}
	slices.SortFunc(m.Rules, func(a, b Rule) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(m.Codecs, func(a, b Codec) int { return cmp.Compare(a.key(), b.key()) })
	slices.SortFunc(m.Tables, func(a, b Table) int { return cmp.Compare(a.Name, b.Name) })
	return m, nil
}

// loadPackages loads patterns and refuses a result the manifest cannot be read
// from: no packages at all, and any package carrying an error. The manifest
// states what the type checker resolved, so a package go/packages reports with
// errors is partial type information and everything read from it would be a
// guess -- an unresolved field renders as "invalid type", and a registration
// the checker could not instantiate has no type arguments at all.
//
// Both loads the tool performs go through here: the inherited build's, and the
// build that includes a file the inherited one left out.
//
// A package carrying errors is reported with the go command's own diagnosis of
// a dependency it could not resolve as well as the type checker's: a go.mod
// with no go.sum entry for an import is a state a developer is in right after
// adding the import, and the loader's text -- "could not import x (invalid
// package name: \"\")" -- names no fix where go names one.
func loadPackages(cfg *packages.Config, patterns ...string) ([]*packages.Package, error) {
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("loading packages: %w", err)
	}
	if len(pkgs) == 0 {
		// go list can fail with its message on stderr and nothing on stdout,
		// and x/tools reports that as no packages and a nil error: a module
		// that declares nothing is indistinguishable from a load that read
		// nothing. A manifest is an error rather than a guess, so ask again
		// in a mode that surfaces the command's error and report its cause.
		cause := &packages.Config{
			Mode:       packages.NeedName | packages.NeedFiles,
			Dir:        cfg.Dir,
			Tests:      cfg.Tests,
			Env:        cfg.Env,
			BuildFlags: cfg.BuildFlags,
		}
		if _, err := packages.Load(cause, patterns...); err != nil {
			return nil, fmt.Errorf("loading packages: %w", err)
		}
		return nil, noPackagesError{fmt.Sprintf("loading packages: no packages match %s in %s", strings.Join(patterns, " "), cfg.Dir)}
	}
	var loadErrs []string
	packages.Visit(pkgs, nil, func(p *packages.Package) {
		for _, e := range p.Errors {
			loadErrs = append(loadErrs, e.Error())
		}
	})
	if len(loadErrs) > 0 {
		loadErrs = append(loadErrs, depDiagnoses(cfg, patterns...)...)
		slices.Sort(loadErrs)
		loadErrs = slices.Compact(loadErrs) // -test and repeated patterns report one problem once
		return nil, fmt.Errorf("loading packages:\n  %s", strings.Join(loadErrs, "\n  "))
	}
	return pkgs, nil
}

// depDiagnoses returns what the go command says about the packages the load
// could not resolve, asked of it directly over the same patterns and build
// context: "missing go.sum entry for module providing package x (imported by
// y); to add: go get y", "no required module provides package x; to add it:
// go get x". go/packages parses those from go list and keeps them in an
// unexported field, so they never reach the package's Errors.
//
// Best effort on the failure path only: a go list that fails or prints
// something other than its JSON returns no diagnoses, and the load's own
// errors are reported as they were.
func depDiagnoses(cfg *packages.Config, patterns ...string) []string {
	args := []string{"list", "-e", "-json=DepsErrors"}
	if cfg.Tests {
		args = append(args, "-test")
	}
	args = append(args, cfg.BuildFlags...)
	args = append(args, patterns...)
	cmd := exec.Command("go", args...)
	cmd.Dir = cfg.Dir
	cmd.Env = cfg.Env
	out, err := cmd.Output()
	if err != nil {
		return nil
	}
	var diagnoses []string
	dec := json.NewDecoder(bytes.NewReader(out))
	for {
		var p struct {
			DepsErrors []struct{ Pos, Err string }
		}
		if err := dec.Decode(&p); err == io.EOF {
			return diagnoses
		} else if err != nil {
			return diagnoses
		}
		for _, e := range p.DepsErrors {
			if e.Pos == "" {
				diagnoses = append(diagnoses, e.Err)
				continue
			}
			diagnoses = append(diagnoses, e.Pos+": "+e.Err)
		}
	}
}

type upcast struct {
	sum, name string
	from      int
	pos       string
	// build is the constraint selecting the builds that register the upcaster,
	// derived from the file the call is written in. Empty means every build.
	build string
}

// noPackagesError is a load that matched no package: what a module with no Go
// files produces, and also what a module whose every file this host's build
// excludes produces. Extract tells the two apart by looking for files a build
// that includes them can read.
type noPackagesError struct{ msg string }

func (e noPackagesError) Error() string { return e.msg }

// typeDecl is one declaration of a named type, as one build's load resolved
// it. A type declared once per platform has one of these per build.
type typeDecl struct {
	at  string // the declaration's position, named the way the module's files are
	typ types.Type
	// files are the files the load that resolved the declaration read, so a
	// render that differs between two builds can name what those builds read
	// differently.
	files []string
}

// ruleRender is one build's reading of a rule: the fields its constants
// resolve to, and the files that build read. A rule's declaration is one, but a
// statement or an enum it names can come from a constant a build selects.
type ruleRender struct {
	rule  Rule
	files []string
}

// tableRender is one build's reading of a table: the edges its constants
// resolve to, and the files that build read. A table's declaration is one, but
// the constants it names can be declared once per platform, so each build can
// have a different table.
type tableRender struct {
	edges []Edge
	files []string
}

// codecSite is one codec.Register call: the build its file selects and where
// it is written. A second call under the same sum and name is a duplicate only
// if a build selects both, so the extractor keeps every call's membership.
type codecSite struct {
	build string
	pos   string
}

// extract adds the declarations in pkgs to x. A package's files appear again in
// its test variant, so each file is read once, and the files its build context
// left out are remembered for readBuilds.
func (x *extractor) extract(pkgs []*packages.Package) {
	for _, p := range pkgs {
		if generatedTestMain(p) {
			continue
		}
		for _, name := range p.IgnoredFiles {
			if strings.HasSuffix(name, ".go") {
				x.ignored = append(x.ignored, name)
			}
		}
		files := x.packageFiles(p)
		for _, f := range p.Syntax {
			name := p.Fset.File(f.Pos()).Name()
			if x.seen[name] {
				// This build reads the file too, so what it resolves is a
				// second answer to compare with the first one's.
				x.reread(p, f, name, files)
				continue
			}
			x.seen[name] = true
			x.file(p, f, name, files)
		}
	}
}

// generatedTestMain reports whether p is the main package the go command
// builds to run another package's tests. Its import path ends in ".test",
// which is also a legal ending for a real package's path, so the path alone
// does not tell them apart: the generated package is named main and has no
// source file of its own in its directory, its one file being generated into
// the build's working directory.
func generatedTestMain(p *packages.Package) bool {
	if p.Name != "main" || !strings.HasSuffix(p.PkgPath, ".test") {
		return false
	}
	for _, name := range p.GoFiles {
		if filepath.Dir(name) == p.Dir {
			return false
		}
	}
	return true
}

type extractor struct {
	dir     string
	seen    map[string]bool
	ignored []string
	// loaded holds, per build and package directory, the errors that build's
	// load reported -- nil when it read the package. A sibling file needing the
	// same build costs no second load, and still learns why the build failed.
	loaded  map[string][]string
	rules   []Rule
	ruleAt  map[string]string
	tables  []Table
	tableAt map[string]string
	codecs  map[string]*Codec
	codecAt map[string][]codecSite
	upcasts []upcast
	// typeDecl holds every reading of each named type, per build, and shapeRef
	// the named types each stored type's shape resolves through. Together they
	// are how a shape a build decides is found rather than taken from whichever
	// build read it last.
	typeDecl map[typeKey][]typeDecl
	shapeRef map[typeKey]map[string]bool
	// ruleRenders and tableRenders hold every build's reading of each rule and
	// table, for the same reason: a value can come from a declaration the build
	// selects. A rule is keyed by the position of its declaration, so two
	// readings of one declaration are compared even when the ID itself differs.
	ruleRenders  map[string][]ruleRender
	tableRenders map[string][]tableRender
	// otherSides holds the package-and-build pairs read to see the side of a
	// constrained file the host's build does not take, so each costs one load.
	otherSides map[string]bool
	errs       []string
}

func (x *extractor) errorf(fset *token.FileSet, pos token.Pos, format string, args ...any) {
	x.errs = append(x.errs, x.position(fset, pos)+": "+fmt.Sprintf(format, args...))
}

func (x *extractor) position(fset *token.FileSet, pos token.Pos) string {
	p := fset.Position(pos)
	return fmt.Sprintf("%s:%d", x.rel(p.Filename), p.Line)
}

// rel names path the way the module's own files are named in errors.
func (x *extractor) rel(path string) string {
	if rel, err := filepath.Rel(x.dir, path); err == nil {
		return rel
	}
	return path
}

// packageFiles names the files one load read for p, so a value two builds
// resolve differently can say which files the builds read differently.
func (x *extractor) packageFiles(p *packages.Package) []string {
	files := make([]string, 0, len(p.Syntax))
	for _, f := range p.Syntax {
		files = append(files, x.rel(p.Fset.File(f.Pos()).Name()))
	}
	slices.Sort(files)
	return files
}

// reread records what a build a file was already read in resolves, when another
// build's load reads that file again: the declarations a stored shape is
// rendered from, and the values a table's edges are rendered from. A file read
// in one build gives one answer, and the manifest records no build for a shape
// or a table, so the answers from every build are compared once all of them
// have been read.
func (x *extractor) reread(p *packages.Package, f *ast.File, name string, files []string) {
	// A test file declares a test's own types, not the module's: a stored type
	// is declared in the code the ledger runs.
	if strings.HasSuffix(name, "_test.go") {
		return
	}
	// A test variant of a package compiles that package's test files into it,
	// where a test may declare a method on a stored type. That method is not
	// part of what the ledger runs; the package's own files are read by the
	// same load's non-test variant, which is the reading that counts.
	if p.ForTest != "" {
		return
	}
	x.declaredTypes(p, f, files)
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, ident := range vs.Names {
				obj := p.TypesInfo.Defs[ident]
				if obj == nil {
					continue
				}
				var value ast.Expr
				if i < len(vs.Values) {
					value = vs.Values[i]
				}
				switch {
				case isNamed(obj.Type(), specPath, "Rule"):
					// A value this build cannot read was reported when the
					// declaration was first read, and that refusal is the answer.
					if r, err := x.ruleValue(p, ident, value); err == nil {
						x.noteRule(x.position(p.Fset, ident.Pos()), r, files)
					}
				case isNamed(obj.Type(), fsmPath, "Table"):
					if _, recorded := x.tableAt[p.PkgPath+"."+ident.Name]; !recorded {
						continue
					}
					call, ok := value.(*ast.CallExpr)
					if !ok || !isFunc(p.TypesInfo, call, fsmPath, "New") {
						continue
					}
					if t, err := x.tableValue(p, ident, call); err == nil {
						x.noteTable(t, files)
					}
				}
			}
		}
	}
}

func (x *extractor) file(p *packages.Package, f *ast.File, name string, files []string) {
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, ident := range vs.Names {
				obj := p.TypesInfo.Defs[ident]
				if obj == nil {
					continue
				}
				var value ast.Expr
				if i < len(vs.Values) {
					value = vs.Values[i]
				}
				switch {
				case isNamed(obj.Type(), specPath, "Rule"):
					x.rule(p, ident, value, files)
				case isNamed(obj.Type(), fsmPath, "Table"):
					x.table(p, ident, value, files)
				}
			}
		}
	}
	// A test file declares a test's own types, not the module's: a stored type
	// is declared in the code the ledger runs.
	if !strings.HasSuffix(name, "_test.go") {
		x.declaredTypes(p, f, files)
	}
	// Codecs registered only in tests never write to the ledger.
	if strings.HasSuffix(name, "_test.go") {
		return
	}
	build := fileBuild(name)
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			x.codecCall(p, call, build)
		}
		return true
	})
}

func (x *extractor) rule(p *packages.Package, ident *ast.Ident, value ast.Expr, files []string) {
	r, err := x.ruleValue(p, ident, value)
	if err != nil {
		x.errs = append(x.errs, err.Error())
		return
	}
	at := x.position(p.Fset, ident.Pos())
	if prev, dup := x.ruleAt[r.ID]; dup {
		x.errorf(p.Fset, ident.Pos(), "rule ID %s is also declared at %s", r.ID, prev)
		return
	}
	x.ruleAt[r.ID] = at
	x.noteRule(at, r, files)
	x.rules = append(x.rules, r)
}

// ruleValue reads a rule literal, or reports what it cannot state exactly. It
// is the one reading of a rule's fields, so the value this build resolves and
// the value another build resolves are read the same way.
func (x *extractor) ruleValue(p *packages.Package, ident *ast.Ident, value ast.Expr) (Rule, error) {
	fail := func(pos token.Pos, format string, args ...any) (Rule, error) {
		return Rule{}, fmt.Errorf("%s: %s", x.position(p.Fset, pos), fmt.Sprintf(format, args...))
	}
	lit, ok := value.(*ast.CompositeLit)
	if !ok {
		return fail(ident.Pos(), "rule %s must be a spec.Rule literal", ident.Name)
	}
	r := Rule{Package: p.PkgPath, Kind: x.enum(p, lit, "Kind", 0), Status: x.enum(p, lit, "Status", 0)}
	for _, elt := range lit.Elts {
		kv, ok := elt.(*ast.KeyValueExpr)
		if !ok {
			return fail(elt.Pos(), "rule %s must name its fields", ident.Name)
		}
		field := kv.Key.(*ast.Ident).Name
		v, ok := x.constant(p, kv.Value)
		if !ok {
			return fail(kv.Value.Pos(), "rule %s: %s is not a constant", ident.Name, field)
		}
		switch field {
		case "ID":
			r.ID = constant.StringVal(v)
		case "Statement":
			r.Statement = constant.StringVal(v)
		case "Kind", "Status":
			n, _ := constant.Int64Val(v)
			name := x.enum(p, lit, field, n)
			if field == "Kind" {
				r.Kind = name
			} else {
				r.Status = name
			}
		}
	}
	if r.ID == "" || r.Statement == "" {
		return fail(ident.Pos(), "rule %s needs an ID and a statement", ident.Name)
	}
	return r, nil
}

// enum names value n of spec's Kind or Status type by its constant, as the
// type's String method does: Never is "never".
func (x *extractor) enum(p *packages.Package, lit *ast.CompositeLit, typeName string, n int64) string {
	// A literal written through an alias of spec.Rule has an *types.Alias, not
	// a *types.Named, so unalias before reaching for the package that holds the
	// type's constants. The fallback below covers an incomplete or unnamed
	// type rather than panicking on the assertion.
	named, ok := types.Unalias(p.TypesInfo.TypeOf(lit)).(*types.Named)
	if !ok || named.Obj().Pkg() == nil {
		return fmt.Sprintf("%s(%d)", typeName, n)
	}
	scope := named.Obj().Pkg().Scope()
	for _, name := range scope.Names() {
		c, ok := scope.Lookup(name).(*types.Const)
		if !ok || !isNamed(c.Type(), specPath, typeName) {
			continue
		}
		if v, _ := constant.Int64Val(c.Val()); v == n {
			return strings.ToLower(name)
		}
	}
	return fmt.Sprintf("%s(%d)", typeName, n)
}

func (x *extractor) table(p *packages.Package, ident *ast.Ident, value ast.Expr, files []string) {
	name := p.PkgPath + "." + ident.Name
	call, ok := value.(*ast.CallExpr)
	if !ok || !isFunc(p.TypesInfo, call, fsmPath, "New") {
		x.errorf(p.Fset, ident.Pos(), "table %s must be built by a direct fsm.New call", ident.Name)
		return
	}
	// Two declarations under one name cannot both be in the manifest: a table
	// carries no build, so a reviewer could not tell which build declares which
	// -- and one of them would be missing from a manifest that only kept the
	// first. Refusing is what the tool does with anything it cannot state
	// exactly, and it names the other declaration's file.
	at := x.position(p.Fset, ident.Pos())
	if prev, dup := x.tableAt[name]; dup {
		x.errorf(p.Fset, ident.Pos(), "table %s is also declared at %s", name, prev)
		return
	}
	x.tableAt[name] = at
	t, err := x.tableValue(p, ident, call)
	if err != nil {
		x.errs = append(x.errs, err.Error())
		return
	}
	x.noteTable(t, files)
	x.tables = append(x.tables, t)
}

// tableValue renders the edges an fsm.New call lists, or reports what it cannot
// state exactly. It is the one reading of a table's values, so an edge this
// build resolves and the same edge another build resolves are read the same way.
func (x *extractor) tableValue(p *packages.Package, ident *ast.Ident, call *ast.CallExpr) (Table, error) {
	t := Table{Name: p.PkgPath + "." + ident.Name, Edges: []Edge{}}
	var errs []string
	add := func(pos token.Pos, format string, args ...any) {
		errs = append(errs, x.position(p.Fset, pos)+": "+fmt.Sprintf(format, args...))
	}
	if call.Ellipsis.IsValid() {
		add(call.Pos(), "table %s must list its edges, not pass a slice", ident.Name)
		return t, errors.New(strings.Join(errs, "\n"))
	}
	for _, arg := range call.Args {
		lit, ok := arg.(*ast.CompositeLit)
		if !ok {
			add(arg.Pos(), "table %s: each edge must be an fsm.Edge literal", ident.Name)
			continue
		}
		var e Edge
		for _, elt := range lit.Elts {
			kv, ok := elt.(*ast.KeyValueExpr)
			if !ok {
				add(elt.Pos(), "table %s: edges must name their fields", ident.Name)
				break
			}
			v, ok := x.constant(p, kv.Value)
			if !ok {
				add(kv.Value.Pos(), "table %s: %s is not a constant", ident.Name, kv.Key.(*ast.Ident).Name)
				continue
			}
			switch kv.Key.(*ast.Ident).Name {
			case "From":
				e.From = render(v)
			case "On":
				e.On = render(v)
			case "To":
				e.To = render(v)
			}
		}
		t.Edges = append(t.Edges, e)
	}
	slices.SortFunc(t.Edges, func(a, b Edge) int {
		return cmp.Or(cmp.Compare(a.From, b.From), cmp.Compare(a.On, b.On), cmp.Compare(a.To, b.To))
	})
	if len(errs) > 0 {
		return t, errors.New(strings.Join(errs, "\n"))
	}
	return t, nil
}

// noteTable records the value this build gave a table. Every build that reads
// the table's file records one, so a table whose edges a build constraint
// decides is refused rather than recorded as whichever build's constants this
// host's load resolved.
func (x *extractor) noteTable(t Table, files []string) {
	x.tableRenders[t.Name] = append(x.tableRenders[t.Name], tableRender{edges: t.Edges, files: files})
}

// noteRule records the value this build gave a rule, keyed by the declaration's
// position so every reading of one declaration is compared even when the ID is
// not the same in all of them.
func (x *extractor) noteRule(at string, r Rule, files []string) {
	x.ruleRenders[at] = append(x.ruleRenders[at], ruleRender{rule: r, files: files})
}

// checkRuleBuilds refuses a rule whose fields differ between builds. A rule
// records no build in the manifest, so a rule whose statement or enum comes
// from a constant a build constraint selects has one value per build and no one
// answer the tool can state: it refuses, naming the files the disagreeing
// builds read differently, the way it refuses a stored shape with two
// renderings.
func (x *extractor) checkRuleBuilds() {
	ats := make([]string, 0, len(x.ruleRenders))
	for at := range x.ruleRenders {
		ats = append(ats, at)
	}
	slices.Sort(ats)
	for _, at := range ats {
		renders := slices.Clone(x.ruleRenders[at])
		// Sorted by the files the build read, so the same tree is refused in
		// the same words on every host, whichever build this host's load made.
		slices.SortFunc(renders, func(a, b ruleRender) int {
			return strings.Compare(strings.Join(a.files, ","), strings.Join(b.files, ","))
		})
		want := renders[0]
		for _, r := range renders[1:] {
			if r.rule == want.rule {
				continue
			}
			x.errs = append(x.errs, fmt.Sprintf(
				"%s: rule %s is %s in a build that reads %s and %s in one that reads %s, so the rule depends on the build and the manifest can't state it",
				at, want.rule.ID, ruleString(want.rule), filesDistinguishing(want.files, r.files), ruleString(r.rule), filesDistinguishing(r.files, want.files)))
			break
		}
	}
}

// ruleString names a rule's fields for an error message.
func ruleString(r Rule) string {
	return fmt.Sprintf("%s (%s, %s): %q", r.ID, r.Kind, r.Status, r.Statement)
}

// checkTableBuilds refuses a table whose edges differ between builds. A table
// records no build in the manifest, so a table whose values come from
// declarations a build constraint selects has one value per build and no one
// answer the tool can state: it refuses, naming the files the disagreeing
// builds read differently, the way it refuses a stored shape with two
// renderings.
func (x *extractor) checkTableBuilds() {
	names := make([]string, 0, len(x.tableRenders))
	for name := range x.tableRenders {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		renders := slices.Clone(x.tableRenders[name])
		// Sorted by the files the build read, so the same tree is refused in
		// the same words on every host, whichever build this host's load made.
		slices.SortFunc(renders, func(a, b tableRender) int {
			return strings.Compare(strings.Join(a.files, ","), strings.Join(b.files, ","))
		})
		want := renders[0]
		for _, r := range renders[1:] {
			if slices.Equal(want.edges, r.edges) {
				continue
			}
			x.errs = append(x.errs, fmt.Sprintf(
				"%s: table %s's edges are [%s] in a build that reads %s and [%s] in one that reads %s, so the table depends on the build and the manifest can't state it",
				x.tableAt[name], name, edgesString(want.edges), filesDistinguishing(want.files, r.files), edgesString(r.edges), filesDistinguishing(r.files, want.files)))
			break
		}
	}
}

// edgesString renders edges for an error message.
func edgesString(edges []Edge) string {
	out := make([]string, len(edges))
	for i, e := range edges {
		out[i] = e.From + " -> " + e.To + " on " + e.On
	}
	return strings.Join(out, ", ")
}

// filesDistinguishing names the files in a that b does not read, which is what
// makes two builds resolve a value differently. It falls back to a's whole list
// when the two read the same files, since the message still needs somewhere to
// look.
func filesDistinguishing(a, b []string) string {
	inB := make(map[string]bool, len(b))
	for _, f := range b {
		inB[f] = true
	}
	var only []string
	for _, f := range a {
		if !inB[f] {
			only = append(only, f)
		}
	}
	if len(only) == 0 {
		return strings.Join(a, ", ")
	}
	return strings.Join(only, ", ")
}

func (x *extractor) codecCall(p *packages.Package, call *ast.CallExpr, build string) {
	info := p.TypesInfo
	switch {
	case isFunc(info, call, codecPath, "Register"):
		inst, ok := info.Instances[callee(call)]
		if !ok || inst.TypeArgs == nil || inst.TypeArgs.Len() < 2 {
			// A registration the type checker could not instantiate has no
			// entry in Instances, and its type arguments are the only place
			// the stored type and the codec are written. There is nothing to
			// record, so this is an error rather than a zero value.
			x.errorf(p.Fset, call.Pos(), "codec.Register: the type checker could not instantiate this call, so the type an entry is stored as cannot be read")
			return
		}
		v, sum := inst.TypeArgs.At(0), inst.TypeArgs.At(1)
		subject := "codec.Register[" + typeString(v) + "]"
		if !x.concrete(p, call.Pos(), v, subject, "the stored shape comes from the caller's type argument") {
			return
		}
		if !x.concrete(p, call.Pos(), sum, subject, "the codec a stored entry names comes from the caller's type argument") {
			return
		}
		name, okName := x.constant(p, call.Args[1])
		version, okVersion := x.constant(p, call.Args[2])
		if !okName || !okVersion {
			x.errorf(p.Fset, call.Pos(), "codec.Register[%s]: the name and version must be constants", types.TypeString(v, nil))
			return
		}
		n, _ := constant.Int64Val(version)
		shape, refs := shapeFields(v)
		x.noteShapeRefs(refs, constant.StringVal(name))
		c := &Codec{
			// reflect resolves an alias, so the runtime names the aliased type;
			// resolve both here or a registration through an alias is recorded
			// under a name the running program does not have, and Sum and Type
			// disagree about which one it is.
			Sum:     typeString(sum),
			Name:    constant.StringVal(name),
			Version: int(n),
			Type:    typeString(v),
			Build:   build,
			Fields:  shape,
		}
		at := x.position(p.Fset, call.Pos())
		key := c.key()
		sites := x.codecAt[key]
		for _, prev := range sites {
			if buildsOverlap(prev.build, c.Build) {
				x.errorf(p.Fset, call.Pos(), "%s is also registered at %s", c.Name, prev.pos)
				return
			}
		}
		if prev, ok := x.codecs[key]; ok {
			if why := codecDisagreement(prev, c); why != "" {
				x.errorf(p.Fset, call.Pos(), "%s is registered at %s, but the two calls disagree: %s", c.Name, sites[0].pos, why)
				return
			}
			x.codecAt[key] = append(sites, codecSite{build: c.Build, pos: at})
			return
		}
		x.codecAt[key] = []codecSite{{build: c.Build, pos: at}}
		x.codecs[key] = c
	case isMethod(info, call, codecPath, "Codec", "Upcast"):
		// The declaring receiver is *codec.Codec[T] whether the caller names it
		// directly, through an alias, or promotes it from an embedded codec;
		// the selection's own receiver is only whatever the caller spelled.
		recv, _ := methodRecv(info, call)
		named, ok := recv.(*types.Named)
		if !ok || named.TypeArgs().Len() != 1 {
			x.errorf(p.Fset, call.Pos(), "Upcast: cannot read which codec this call registers on")
			return
		}
		sum := named.TypeArgs().At(0)
		if !x.concrete(p, call.Pos(), sum, "Upcast", "the codec this upcaster belongs to comes from the caller's type argument") {
			return
		}
		// A method expression passes the codec as its first argument.
		first := 0
		if info.Selections[call.Fun.(*ast.SelectorExpr)].Kind() == types.MethodExpr {
			first = 1
		}
		name, okName := x.constant(p, call.Args[first])
		from, okFrom := x.constant(p, call.Args[first+1])
		if !okName || !okFrom {
			x.errorf(p.Fset, call.Pos(), "Upcast: the name and version must be constants")
			return
		}
		n, _ := constant.Int64Val(from)
		x.upcasts = append(x.upcasts, upcast{
			sum:   typeString(sum),
			name:  constant.StringVal(name),
			from:  int(n),
			pos:   x.position(p.Fset, call.Pos()),
			build: build,
		})
	case unattributedUpcast(info, call):
		x.errorf(p.Fset, call.Pos(), "Upcast: %s declares its own Upcast, so the codec it registers on cannot be read; call Upcast on the codec itself", types.TypeString(info.Selections[call.Fun.(*ast.SelectorExpr)].Recv(), nil))
	}
}

// noteShapeRefs records that codec's shape resolves through refs, so a second
// declaration of any of them is compared once every build has been read.
func (x *extractor) noteShapeRefs(refs map[typeKey]bool, codec string) {
	for ref := range refs {
		if x.shapeRef[ref] == nil {
			x.shapeRef[ref] = map[string]bool{}
		}
		x.shapeRef[ref][codec] = true
	}
}

// declaredTypes records the types f declares, with the type information of the
// load that read it, so every build's reading of one type can be compared after
// all of them have been read. A type declared once per platform gives one entry
// per declaration; a type declared once and resolved differently by two builds
// -- because a constant it names or a method it has is selected per build --
// gives one entry per build, which is the other half of the same guarantee.
func (x *extractor) declaredTypes(p *packages.Package, f *ast.File, files []string) {
	for _, decl := range f.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.TYPE {
			continue
		}
		for _, spec := range gen.Specs {
			ts, ok := spec.(*ast.TypeSpec)
			if !ok {
				continue
			}
			obj, ok := p.TypesInfo.Defs[ts.Name].(*types.TypeName)
			if !ok || obj.Pkg() == nil || obj.Type() == nil {
				continue
			}
			key := typeKey{pkg: obj.Pkg().Path(), name: obj.Name()}
			x.typeDecl[key] = append(x.typeDecl[key], typeDecl{at: x.position(p.Fset, ts.Pos()), typ: obj.Type(), files: files})
		}
	}
}

// checkShapeBuilds refuses a stored type whose shape resolves through a type a
// build decides. Two declarations of one type are necessarily in files no build
// includes together -- a module that could build both would not compile -- and a
// single declaration can still resolve to a different shape in two builds, since
// the constant or method set it names can be selected by a build constraint. The
// manifest states one shape and records no build for it, so a difference is an
// error naming the type and the files whose builds disagree, in the same way as
// a registration the tool cannot state exactly.
func (x *extractor) checkShapeBuilds() {
	var keys []typeKey
	for key := range x.shapeRef {
		if len(x.typeDecl[key]) > 1 {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b typeKey) int {
		return cmp.Or(cmp.Compare(a.pkg, b.pkg), cmp.Compare(a.name, b.name))
	})
	for _, key := range keys {
		x.refuseShapeDifference(key)
	}
}

// refuseShapeDifference compares every reading of one type in the stored shape.
// Two readings that render the same fields are one shape, so a type given the
// same fields on every platform is not refused. Field order is not ignored:
// the manifest records the fields in the order they are declared, so two orders
// are two files and only one of them can be the committed one. The -base
// comparison still ignores order, because decoding does -- here the question is
// which bytes the artifact has, not whether old entries still decode.
func (x *extractor) refuseShapeDifference(key typeKey) {
	decls := slices.Clone(x.typeDecl[key])
	// Sorted by position and then by the files the build read, so the same tree
	// is refused in the same words on every host, whichever reading this host's
	// load made.
	slices.SortFunc(decls, func(a, b typeDecl) int {
		return cmp.Or(cmp.Compare(a.at, b.at), strings.Compare(strings.Join(a.files, ","), strings.Join(b.files, ",")))
	})
	want := fields(decls[0].typ)
	codecs := make([]string, 0, len(x.shapeRef[key]))
	for name := range x.shapeRef[key] {
		codecs = append(codecs, name)
	}
	slices.Sort(codecs)
	for _, d := range decls[1:] {
		got := fields(d.typ)
		if slices.Equal(want, got) {
			continue
		}
		x.errs = append(x.errs, fmt.Sprintf(
			"%s: type %s.%s renders as [%s] in a build that reads %s and as [%s] in one that reads %s, so the shape of the stored type %s depends on the build and the manifest can't state it",
			decls[0].at, key.pkg, key.name, strings.Join(want, ", "), filesDistinguishing(decls[0].files, d.files), strings.Join(got, ", "), filesDistinguishing(d.files, decls[0].files), strings.Join(codecs, ", ")))
	}
}

// codecDisagreement explains why c cannot share a manifest entry with a call
// already recorded under the same sum and name, or "" when the two agree. Calls
// no build includes together are one registration only if they say the same
// thing: one entry cannot carry two versions, types or field shapes.
func codecDisagreement(prev, c *Codec) string {
	switch {
	case prev.Version != c.Version:
		return fmt.Sprintf("version %d there and version %d here", prev.Version, c.Version)
	case prev.Type != c.Type:
		return fmt.Sprintf("type %s there and type %s here", prev.Type, c.Type)
	case !sameFields(prev.Fields, c.Fields):
		return fmt.Sprintf("fields [%s] there and [%s] here", strings.Join(prev.Fields, ", "), strings.Join(c.Fields, ", "))
	}
	return ""
}

// mergeBuilds returns the constraint selecting the builds any of sites selects.
// The builds are sorted first so the same tree records the same union on every
// host.
func mergeBuilds(sites []codecSite) string {
	builds := make([]string, len(sites))
	for i, s := range sites {
		builds[i] = s.build
	}
	slices.Sort(builds)
	builds = slices.Compact(builds)
	if len(builds) == 0 || builds[0] == "" {
		return ""
	}
	union := builds[0]
	for _, b := range builds[1:] {
		union = orBuilds(union, b)
	}
	return union
}

func (x *extractor) upcastsToCodecs() {
	// A version can be upcast from more than one file -- one per build that
	// registers it -- so its membership is the union of those files' builds.
	builds := map[string]map[int]string{}
	for _, u := range x.upcasts {
		c, ok := x.codecs[Codec{Sum: u.sum, Name: u.name}.key()]
		if !ok {
			x.errs = append(x.errs, fmt.Sprintf("%s: upcaster for %s, which is not registered in %s", u.pos, u.name, u.sum))
			continue
		}
		c.Upcasts = append(c.Upcasts, u.from)
		byVersion := builds[c.key()]
		if byVersion == nil {
			byVersion = map[int]string{}
			builds[c.key()] = byVersion
		}
		// A missing entry is not "every build": only a recorded empty
		// constraint is. Combine only with another call's membership.
		if prev, ok := byVersion[u.from]; ok {
			byVersion[u.from] = orBuilds(prev, u.build)
		} else {
			byVersion[u.from] = u.build
		}
	}
	for key, byVersion := range builds {
		c := x.codecs[key]
		for from, build := range byVersion {
			if build == "" { // every build registers it, so there is nothing to record
				continue
			}
			c.UpcastBuilds = append(c.UpcastBuilds, UpcastBuild{Version: from, Build: build})
		}
	}
}

func (x *extractor) constant(p *packages.Package, e ast.Expr) (constant.Value, bool) {
	tv, ok := p.TypesInfo.Types[e]
	return tv.Value, ok && tv.Value != nil
}

// concrete reports whether t may be recorded as a stored type, and records an
// error when it comes from a generic helper's type parameter. subject names the
// declaration, consequence what is recorded in the parameter's place.
//
// codecCall reads the type arguments written at the call site, and inside a
// generic helper those are the helper's own parameters. A parameter's JSON shape
// is its constraint's — "=: any" for an unconstrained one — so every
// instantiation of the helper would be recorded with that same shape and a wire
// change to the type the caller supplies would pass -base. The manifest states
// what is stored or it is an error, so the registration is refused rather than
// recorded under the parameter.
func (x *extractor) concrete(p *packages.Package, pos token.Pos, t types.Type, subject, consequence string) bool {
	param := typeParam(t)
	if param == "" {
		return true
	}
	x.errorf(p.Fset, pos, "%s: %s is a type parameter, so %s, not %s; register the concrete type where this helper is instantiated", subject, param, consequence, param)
	return false
}

// typeParam names a type parameter that t is or contains, or "" when t is
// concrete: Wrapper[V] and []V hold one without being one.
func typeParam(t types.Type) string {
	return typeParamIn(t, map[types.Type]bool{})
}

func typeParamIn(t types.Type, seen map[types.Type]bool) string {
	t = types.Unalias(t)
	if _, ok := t.(*types.TypeParam); ok {
		return types.TypeString(t, nil)
	}
	if seen[t] {
		return ""
	}
	seen[t] = true
	for _, child := range typeChildren(t) {
		if param := typeParamIn(child, seen); param != "" {
			return param
		}
	}
	return ""
}

// typeString renders t as the runtime names it, with every alias resolved and
// the parameter names reflect cannot see dropped. reflect has no aliases, so
// codec.Registration names the aliased type wherever one appears. It also has
// no parameter names — an unnamed interface method or a function type is
// exposed with their types only — so an expression written
// `interface{Accept(x int) string}` is named `interface{Accept(int) string}`
// by the runtime. A codec sum the two halves spell differently is read by
// codec.CheckRegistrations as both missing from the manifest and extra in the
// codecs, so the manifest records the reflection's spelling.
func typeString(t types.Type) string {
	return types.TypeString(unaliased(t), nil)
}

// unaliased returns t as reflect exposes it, including inside a type argument
// or a composite: aliases resolved and the parameter and result names of a
// function or interface method dropped. Names are kept wherever there is
// nothing to drop, so the universe's empty interface stays the `any` go/types
// prints rather than becoming a rebuilt `interface{}`.
func unaliased(t types.Type) types.Type {
	if u := types.Unalias(t); u != nil {
		t = u
	}
	switch u := t.(type) {
	case *types.Named:
		return unaliasedNamed(u)
	case *types.Pointer:
		return types.NewPointer(unaliased(u.Elem()))
	case *types.Slice:
		return types.NewSlice(unaliased(u.Elem()))
	case *types.Array:
		return types.NewArray(unaliased(u.Elem()), u.Len())
	case *types.Map:
		return types.NewMap(unaliased(u.Key()), unaliased(u.Elem()))
	case *types.Chan:
		return types.NewChan(u.Dir(), unaliased(u.Elem()))
	case *types.Signature:
		return withoutParamNames(u)
	case *types.Interface:
		return unaliasedInterface(u)
	case *types.Struct:
		return unaliasedStruct(u)
	}
	return t
}

// unaliasedNamed rebuilds an instantiated generic around its runtime type
// arguments; the runtime type of an instance has them resolved, and
// types.TypeString would otherwise print the alias they were written with.
func unaliasedNamed(n *types.Named) types.Type {
	args := n.TypeArgs()
	if args.Len() == 0 {
		return n
	}
	resolved := make([]types.Type, args.Len())
	for i := range resolved {
		resolved[i] = unaliased(args.At(i))
	}
	inst, err := types.Instantiate(nil, n.Origin(), resolved, false)
	if err != nil {
		return n
	}
	return inst
}

// unaliasedInterface rebuilds an interface with its methods' parameter names
// dropped. The empty interface is returned unchanged: rebuilding it would turn
// the universe's `any` back into an `interface{}`.
func unaliasedInterface(t *types.Interface) types.Type {
	if t.NumMethods() == 0 && t.NumEmbeddeds() == 0 {
		return t
	}
	methods := make([]*types.Func, t.NumExplicitMethods())
	for i := range methods {
		m := t.ExplicitMethod(i)
		methods[i] = types.NewFunc(m.Pos(), m.Pkg(), m.Name(), withoutParamNames(m.Type().(*types.Signature)))
	}
	embeds := make([]types.Type, t.NumEmbeddeds())
	for i := range embeds {
		embeds[i] = unaliased(t.EmbeddedType(i))
	}
	iface := types.NewInterfaceType(methods, embeds)
	iface.Complete()
	return iface
}

// unaliasedStruct rebuilds a struct whose field types hold something reflect
// spells differently, such as a function type with named parameters. The
// field names and tags are kept: reflect exposes both.
func unaliasedStruct(t *types.Struct) types.Type {
	fields := make([]*types.Var, t.NumFields())
	tags := make([]string, t.NumFields())
	for i := range fields {
		f := t.Field(i)
		fields[i] = types.NewField(f.Pos(), f.Pkg(), f.Name(), unaliased(f.Type()), f.Embedded())
		tags[i] = t.Tag(i)
	}
	return types.NewStruct(fields, tags)
}

// withoutParamNames returns sig with its parameter and result names dropped.
// The variadic flag is kept, so the last parameter still prints with `...`.
func withoutParamNames(sig *types.Signature) *types.Signature {
	params := make([]*types.Var, sig.Params().Len())
	for i := range params {
		p := sig.Params().At(i)
		params[i] = types.NewParam(p.Pos(), p.Pkg(), "", unaliased(p.Type()))
	}
	results := make([]*types.Var, sig.Results().Len())
	for i := range results {
		r := sig.Results().At(i)
		results[i] = types.NewParam(r.Pos(), r.Pkg(), "", unaliased(r.Type()))
	}
	return types.NewSignatureType(sig.Recv(), typeParamSlice(sig.RecvTypeParams()), typeParamSlice(sig.TypeParams()), types.NewTuple(params...), types.NewTuple(results...), sig.Variadic())
}

func typeParamSlice(list *types.TypeParamList) []*types.TypeParam {
	if list == nil {
		return nil
	}
	out := make([]*types.TypeParam, list.Len())
	for i := range out {
		out[i] = list.At(i)
	}
	return out
}

// typeChildren lists the types t contains that could hold a type parameter.
func typeChildren(t types.Type) []types.Type {
	switch u := t.(type) {
	case *types.Pointer:
		return []types.Type{u.Elem()}
	case *types.Slice:
		return []types.Type{u.Elem()}
	case *types.Array:
		return []types.Type{u.Elem()}
	case *types.Map:
		return []types.Type{u.Key(), u.Elem()}
	case *types.Named:
		args := u.TypeArgs()
		children := make([]types.Type, args.Len())
		for i := range args.Len() {
			children[i] = args.At(i)
		}
		return children
	case *types.Struct:
		children := make([]types.Type, u.NumFields())
		for i := range u.NumFields() {
			children[i] = u.Field(i).Type()
		}
		return children
	}
	return nil
}

func render(v constant.Value) string {
	if v.Kind() == constant.String {
		return constant.StringVal(v)
	}
	return v.ExactString()
}

func isNamed(t types.Type, pkg, name string) bool {
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == pkg && n.Obj().Name() == name
}

// callee is the identifier a call names, through any package qualifier and
// explicit type arguments.
func callee(call *ast.CallExpr) *ast.Ident {
	fun := call.Fun
	for {
		switch f := fun.(type) {
		case *ast.IndexExpr:
			fun = f.X
		case *ast.IndexListExpr:
			fun = f.X
		case *ast.SelectorExpr:
			return f.Sel
		case *ast.Ident:
			return f
		default:
			return nil
		}
	}
}

func isFunc(info *types.Info, call *ast.CallExpr, pkg, name string) bool {
	id := callee(call)
	if id == nil {
		return false
	}
	fn, ok := info.Uses[id].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == pkg && fn.Name() == name &&
		fn.Type().(*types.Signature).Recv() == nil
}

// methodRecv returns the receiver type a selected method declares, with an
// alias and a pointer resolved. A selection's receiver is the type the caller
// wrote -- an alias, or the outer type of a promoted method -- so it names a
// codec only for the forms the extractor anticipates. The method's own
// receiver names the same codec however the call is written.
func methodRecv(info *types.Info, call *ast.CallExpr) (types.Type, bool) {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return nil, false
	}
	s, ok := info.Selections[sel]
	if !ok {
		return nil, false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok {
		return nil, false
	}
	sig, ok := fn.Type().(*types.Signature)
	if !ok || sig.Recv() == nil {
		return nil, false
	}
	r := types.Unalias(sig.Recv().Type())
	if ptr, ok := r.(*types.Pointer); ok {
		r = types.Unalias(ptr.Elem())
	}
	return r, true
}

func isMethod(info *types.Info, call *ast.CallExpr, pkg, recv, name string) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	s, ok := info.Selections[sel]
	if !ok {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok {
		return false
	}
	r, ok := methodRecv(info, call)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == pkg && fn.Name() == name && isNamed(r, pkg, recv)
}

// unattributedUpcast reports a call to an Upcast method on a type that embeds a
// codec but does not use the codec's method. A promoted call is the codec's own
// method and was read above. A wrapper that declares its own Upcast hides the
// codec's, and only that method knows what it does with the name and version,
// so the extractor refuses rather than silently records nothing.
func unattributedUpcast(info *types.Info, call *ast.CallExpr) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok {
		return false
	}
	s, ok := info.Selections[sel]
	if !ok {
		return false
	}
	fn, ok := s.Obj().(*types.Func)
	if !ok || fn.Name() != "Upcast" {
		return false
	}
	if fn.Pkg() != nil && fn.Pkg().Path() == codecPath {
		return false
	}
	return embedsCodec(s.Recv())
}

// embedsCodec reports whether t carries a *codec.Codec in an embedded field, at
// any depth. It tells a wrapper that declares its own Upcast apart from an
// unrelated type that happens to have a method of that name.
func embedsCodec(t types.Type) bool {
	return embedsCodecIn(t, map[types.Type]bool{})
}

func embedsCodecIn(t types.Type, seen map[types.Type]bool) bool {
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	if isNamed(t, codecPath, "Codec") {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	st, ok := t.Underlying().(*types.Struct)
	if !ok {
		return false
	}
	for i := range st.NumFields() {
		f := st.Field(i)
		if f.Embedded() && embedsCodecIn(f.Type(), seen) {
			return true
		}
	}
	return false
}
