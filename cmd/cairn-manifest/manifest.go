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
	// Upcasts lists the versions that have an upcaster to the next one.
	Upcasts []int `yaml:"upcasts,omitempty"`
	// Fields is the JSON shape of the type: one "name: shape" per field, with
	// the field's omission options after the name: "?" for omitempty, "?zero"
	// for omitzero, and "?empty,zero" for both, since the three rules omit
	// different values. An omitzero field whose type has an IsZero() bool
	// method adds ",iszero", because that method decides omission before
	// reflect.Value.IsZero does. A literal "?" in the name is doubled so it
	// can't be read as that marker.
	Fields []string `yaml:"fields"`
}

func (c Codec) key() string { return c.Sum + " " + c.Name }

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
// A file a build constraint selects is read too, but only to be refused: the
// manifest states one spec for the whole module and records no build for a
// rule, a table or a stored shape, so a declaration a constraint could make
// differ has no one answer. A constrained file that declares none of those is
// ordinary platform code and is not an error, and a module whose every Go file
// is behind a constraint this build leaves out declares nothing here. A module
// with no Go file at all is still an error carrying the load's own message.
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
	// select, which declares nothing here. The refusal below is the answer for
	// any such file that does declare something.
	var none noPackagesError
	noPackages := errors.As(err, &none)
	if err != nil && !noPackages {
		return nil, err
	}

	x := &extractor{
		dir: dir, seen: map[string]bool{}, dirPkg: map[string]string{},
		ruleAt: map[string]string{}, tableAt: map[string]string{},
		codecs: map[string]*Codec{}, codecAt: map[string]string{},
		shapeRef: map[typeKey]map[string]bool{}, constUses: map[constKey]map[string]bool{},
		typeConsts: map[typeKey][]constKey{},
	}
	if !noPackages {
		x.extract(pkgs)
	}
	if len(x.errs) == 0 {
		// A rule's, a table's and a stored shape's values come through
		// declarations a build can select, so what those declarations are is
		// collected before the constrained files are refused.
		x.shapeConsts()
		x.refuseConstrainedSpec(dir, patterns)
	}
	// Upcasters are attributed whether or not extraction has already failed: an
	// upcaster on a codec the manifest does not have is one of the answers a
	// refused module needs.
	x.upcastsToCodecs()
	if len(x.errs) > 0 {
		// A package read in several variants reports the same item once per
		// variant, and identical messages are one problem.
		slices.Sort(x.errs)
		x.errs = slices.Compact(x.errs)
		return nil, fmt.Errorf("%s", strings.Join(x.errs, "\n"))
	}
	if noPackages {
		// The load matched nothing. A module with no Go file at all is the
		// load's own error; one whose files all exist behind constraints this
		// build leaves out declares nothing here, and the refusals above have
		// already answered for any of them that declares something.
		if !wholeModule(dir, patterns) {
			return nil, err
		}
		files, walkErr := moduleGoFiles(dir)
		if walkErr != nil || len(files) == 0 {
			return nil, err
		}
	}

	m := &Manifest{Rules: x.rules, Tables: x.tables, Codecs: []Codec{}}
	for _, c := range x.codecs {
		slices.Sort(c.Upcasts)
		c.Upcasts = slices.Compact(c.Upcasts) // a version upcast twice is replaced, not chained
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
// Only the inherited build is loaded. A file a build constraint excludes is read
// without a type checker by refuseConstrainedSpec, which refuses one that
// declares anything the manifest records; its type errors never reach here.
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
}

// noPackagesError is a load that matched no package: what a module with no Go
// files produces, and also what a module whose every file this host's build
// excludes produces. Extract tells the two apart by looking for files a build
// that includes them can read.
type noPackagesError struct{ msg string }

func (e noPackagesError) Error() string { return e.msg }

// constKey names a declared constant the way a build compares it: its package
// path and the name it is declared under. One constant declared per platform is
// one key with one declaration in each build.
type constKey struct{ pkg, name string }

// extract adds the declarations in pkgs to x. A package's files appear again in
// its test variant, so each file is read once, and the files its build context
// left out are remembered for the constrained-file refusal.
func (x *extractor) extract(pkgs []*packages.Package) {
	for _, p := range pkgs {
		if generatedTestMain(p) {
			continue
		}
		if p.ForTest == "" && p.Dir != "" && !externalTestPackage(p) {
			// A directory's declarations belong to the package its ordinary
			// files declare, not to the synthetic `package x_test` the loader
			// builds from the same directory. Attributing the directory to the
			// test package's path would make every key the constrained-file
			// scan builds miss the ones the type checker recorded.
			x.dirPkg[p.Dir] = p.PkgPath
		}
		for _, name := range p.IgnoredFiles {
			if strings.HasSuffix(name, ".go") {
				x.ignored = append(x.ignored, name)
			}
		}
		for _, f := range p.Syntax {
			name := sourceFile(p, f)
			if x.seen[name] {
				// The package's test variant reads the file too, and one
				// reading is the answer.
				continue
			}
			x.seen[name] = true
			x.file(p, f, name)
		}
	}
}

// sourceFile names the source file f was written from. A cgo package is read
// through the copies cmd/cgo generates into the build cache, and those copies
// are the only syntax trees the load has: each copy's line directives name the
// file it was generated from. Naming the copy instead would leave the source
// looking unread to the module walk, and go/packages cannot type-check a file
// importing "C" from its original text, so the copy is the only tree there is.
// A generated file that names no source in the package -- cgo's own
// _cgo_gotypes.go -- keeps its generated name, since it is not a module file
// the walk looks for.
func sourceFile(p *packages.Package, f *ast.File) string {
	name := p.Fset.File(f.Pos()).Name()
	if slices.Contains(p.GoFiles, name) {
		return name
	}
	if orig := p.Fset.Position(f.Pos()).Filename; slices.Contains(p.GoFiles, orig) {
		return orig
	}
	return name
}

// externalTestPackage reports whether p is the synthetic package go/packages
// builds from a directory's `package x_test` files. Its import path ends in
// _test and every source file it holds is a test file, which is what tells it
// apart from a real package whose directory happens to end the same way.
func externalTestPackage(p *packages.Package) bool {
	if !strings.HasSuffix(p.PkgPath, "_test") || len(p.GoFiles) == 0 {
		return false
	}
	for _, name := range p.GoFiles {
		if !strings.HasSuffix(name, "_test.go") {
			return false
		}
	}
	return true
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
	// dirPkg names the package each loaded directory declares, so a file a
	// build constraint selects is refused with the package its items belong to.
	dirPkg  map[string]string
	rules   []Rule
	ruleAt  map[string]string
	tables  []Table
	tableAt map[string]string
	codecs  map[string]*Codec
	codecAt map[string]string
	upcasts []upcast
	// shapeRef names the declared types each stored type's shape resolves
	// through, and typeConsts the constants each type declaration names as an
	// array length. Together they say which declarations a constrained file may
	// not hold.
	shapeRef   map[typeKey]map[string]bool
	typeConsts map[typeKey][]constKey
	// constUses names what each constant the spec reads is used by: a rule's
	// fields, a table's edges, or a stored shape's array length. A constrained
	// file that declares one is refused with that use.
	constUses map[constKey]map[string]bool
	// pkgDirs caches the directory the go command resolves an imported package
	// to, so a constrained file's helper or alias in another module is read
	// once however many declarations name it.
	pkgDirs map[string]string
	errs    []string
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

// typeConstsOf records the constants a file's type declarations name as array
// lengths, keyed by the type. A stored shape sized by a constant a build
// constraint selects is as build-dependent as one whose field type is declared
// per platform, and the constant need not sit in the same file: the render has
// the length, not the name, so the declaration is what the refusal names.
func (x *extractor) typeConstsOf(p *packages.Package, f *ast.File) {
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
			if !ok || obj.Pkg() == nil {
				continue
			}
			key := typeKey{pkg: obj.Pkg().Path(), name: obj.Name()}
			ast.Inspect(ts.Type, func(n ast.Node) bool {
				at, ok := n.(*ast.ArrayType)
				if !ok || at.Len == nil {
					return true
				}
				ast.Inspect(at.Len, func(m ast.Node) bool {
					if c := x.constOf(p, m); c != nil {
						x.typeConsts[key] = append(x.typeConsts[key], constKey{pkg: c.Pkg().Path(), name: c.Name()})
					}
					return true
				})
				return true
			})
		}
	}
}

// constOf returns the constant n names, or nil when it names none.
func (x *extractor) constOf(p *packages.Package, n ast.Node) *types.Const {
	id, ok := n.(*ast.Ident)
	if !ok {
		return nil
	}
	c, ok := p.TypesInfo.Uses[id].(*types.Const)
	if !ok || c.Pkg() == nil {
		return nil
	}
	return c
}

// noteConsts records the constants e names, so a file a build constraint
// selects that declares one is refused with what reads it: the value is that
// build's, and the manifest records none.
func (x *extractor) noteConsts(p *packages.Package, e ast.Expr, what string) {
	ast.Inspect(e, func(n ast.Node) bool {
		if c := x.constOf(p, n); c != nil {
			x.noteConst(constKey{pkg: c.Pkg().Path(), name: c.Name()}, what)
		}
		return true
	})
}

// noteConst records that what reads the constant c.
func (x *extractor) noteConst(c constKey, what string) {
	if x.constUses[c] == nil {
		x.constUses[c] = map[string]bool{}
	}
	x.constUses[c][what] = true
}

// shapeConsts records the constants a stored shape's array lengths name, and is
// called once every registration has been read: the shape's declarations are
// recorded before the registrations that reach them are.
func (x *extractor) shapeConsts() {
	for key, codecs := range x.shapeRef {
		what := "an array in the stored shape of " + strings.Join(sortedKeys(codecs), ", ")
		for _, c := range x.typeConsts[key] {
			x.noteConst(c, what)
		}
	}
}

func (x *extractor) file(p *packages.Package, f *ast.File, name string) {
	if fileBuild(name) != "" {
		// A file a build constraint selects is never the module's spec, so
		// refuseConstrainedSpec refuses it by name with its constraint. Reading
		// its values here would record one build's answer and report a helper
		// it builds as an extraction error on the host that includes it, which
		// is a different answer from the host that does not.
		return
	}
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
					x.rule(p, ident, value)
				case isNamed(obj.Type(), fsmPath, "Table"):
					x.table(p, ident, value)
				}
			}
		}
	}
	// A test file declares a test's own types, not the module's: a stored type
	// is declared in the code the ledger runs.
	if !strings.HasSuffix(name, "_test.go") {
		x.typeConstsOf(p, f)
	}
	// Codecs registered only in tests never write to the ledger.
	if strings.HasSuffix(name, "_test.go") {
		return
	}
	ast.Inspect(f, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			x.codecCall(p, call)
		}
		return true
	})
}

func (x *extractor) rule(p *packages.Package, ident *ast.Ident, value ast.Expr) {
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
	x.rules = append(x.rules, r)
	x.noteConsts(p, value, "the fields of rule "+r.ID)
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

func (x *extractor) table(p *packages.Package, ident *ast.Ident, value ast.Expr) {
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
	x.tables = append(x.tables, t)
	x.noteConsts(p, call, "the edges of table "+t.Name)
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

func (x *extractor) codecCall(p *packages.Package, call *ast.CallExpr) {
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
		// The name keys every entry already in the ledger and the version
		// decides how it is decoded, so both are part of the recorded spec and
		// the constants behind them are followed like a rule's fields.
		x.noteConsts(p, call.Args[1], "the name of the codec registered for "+typeString(sum))
		x.noteConsts(p, call.Args[2], "the version of the codec registered for "+typeString(sum))
		c := &Codec{
			// reflect resolves an alias, so the runtime names the aliased type;
			// resolve both here or a registration through an alias is recorded
			// under a name the running program does not have, and Sum and Type
			// disagree about which one it is.
			Sum:     typeString(sum),
			Name:    constant.StringVal(name),
			Version: int(n),
			Type:    typeString(v),
			Fields:  shape,
		}
		key := c.key()
		// A registration a build constraint selects is refused with its file,
		// so a registration that reaches here is in every build and a second
		// call under the same sum and name can only be a duplicate.
		if prev, ok := x.codecAt[key]; ok {
			x.errorf(p.Fset, call.Pos(), "%s is also registered at %s", c.Name, prev)
			return
		}
		x.codecAt[key] = x.position(p.Fset, call.Pos())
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
		x.noteConsts(p, call.Args[first], "the name of the upcaster for "+typeString(sum))
		x.noteConsts(p, call.Args[first+1], "the from version of the upcaster for "+typeString(sum))
		x.upcasts = append(x.upcasts, upcast{
			sum:  typeString(sum),
			name: constant.StringVal(name),
			from: int(n),
			pos:  x.position(p.Fset, call.Pos()),
		})
	case unattributedUpcast(info, call):
		x.errorf(p.Fset, call.Pos(), "Upcast: %s declares its own Upcast, so the codec it registers on cannot be read; call Upcast on the codec itself", types.TypeString(info.Selections[call.Fun.(*ast.SelectorExpr)].Recv(), nil))
	}
}

// noteShapeRefs records the declared types a codec's shape resolves through, so
// a constrained file that declares one is refused with the stored type it
// shapes.
func (x *extractor) noteShapeRefs(refs map[typeKey]bool, codec string) {
	for ref := range refs {
		if x.shapeRef[ref] == nil {
			x.shapeRef[ref] = map[string]bool{}
		}
		x.shapeRef[ref][codec] = true
	}
}

// upcastsToCodecs attaches each upcaster to the codec it is registered on. An
// upcaster in a file a build constraint selects is refused with that file, so
// one that reaches here is registered in every build.
func (x *extractor) upcastsToCodecs() {
	for _, u := range x.upcasts {
		c, ok := x.codecs[Codec{Sum: u.sum, Name: u.name}.key()]
		if !ok {
			x.errs = append(x.errs, fmt.Sprintf("%s: upcaster for %s, which is not registered in %s", u.pos, u.name, u.sum))
			continue
		}
		c.Upcasts = append(c.Upcasts, u.from)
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

// unaliasedInterface rebuilds an interface as reflect exposes it: its method
// set is flat and its methods' parameter names are dropped. reflect has already
// flattened an embedded interface into the methods it contributes, so a sum
// written `interface{fmt.Stringer}` is `interface{String() string}` to the
// runtime; keeping the embed here would name one correct codec two ways and
// fail codec.CheckRegistrations in both directions. The empty interface is
// returned unchanged: rebuilding it would turn the universe's `any` back into
// an `interface{}`.
func unaliasedInterface(t *types.Interface) types.Type {
	if t.NumMethods() == 0 && t.NumEmbeddeds() == 0 {
		return t
	}
	t.Complete()
	methods := make([]*types.Func, t.NumMethods())
	for i := range methods {
		m := t.Method(i)
		methods[i] = types.NewFunc(m.Pos(), m.Pkg(), m.Name(), withoutParamNames(m.Type().(*types.Signature)))
	}
	iface := types.NewInterfaceType(methods, nil)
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
