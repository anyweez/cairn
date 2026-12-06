package main

// The manifest is the module's spec, not the spec of the platform the tool runs
// on. A file a build constraint selects may not declare or contribute to
// anything the manifest records, because the manifest states one spec and
// records no build for a rule, a table or a shape; such a file is refused with
// its constraint and the item. A constrained file that declares nothing here is
// ordinary platform code.

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// constrainedModule writes a module whose declarations are split by build
// constraint: one of everything in every file, so a manifest that reads only
// the platform it was generated on is caught in each column.
func constrainedModule(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return writeModule(t, fmt.Sprintf("module example.com/constrained\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", root), map[string]string{
		"events.go": `package events

import (
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/spec"
)

type Event interface{ isEvent() }

type Common struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Common) isEvent() {}

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Every build stores this."}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Common](c, "constrained.common", 1)
	return c
}
`,
		"linux.go": `//go:build linux

package events

import (
	"github.com/anyweez/cairn/blocks/fsm"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/spec"
)

type State string

const (
	Draft     State = "draft"
	Published State = "published"
)

var Lifecycle = fsm.New(
	fsm.Edge[State, string]{From: Draft, On: "publish", To: Published},
)

type LinuxPath struct {
	Path string ` + "`json:\"path\"`" + `
}

func (LinuxPath) isEvent() {}

var LinuxRule = spec.Rule{ID: "L1", Kind: spec.Never, Status: spec.Established, Statement: "Only a Linux build stores this."}

func init() {
	codec.Register[LinuxPath](Codecs(), "constrained.linux", 1)
}
`,
		"other.go": `//go:build !linux

package events

import (
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/spec"
)

type OtherPath struct {
	Path string ` + "`json:\"path\"`" + `
}

func (OtherPath) isEvent() {}

var OtherRule = spec.Rule{ID: "O1", Kind: spec.Never, Status: spec.Established, Statement: "Only a build that is not Linux stores this."}

func init() {
	codec.Register[OtherPath](Codecs(), "constrained.other", 1)
}
`,
		// A package whose only file is behind a tag: no ./... load on any
		// platform returns it, and no package names it as ignored.
		"tools/tools.go": `//go:build tools

package tools

import "github.com/anyweez/cairn/spec"

var ToolsRule = spec.Rule{ID: "T1", Kind: spec.Can, Status: spec.Proposed, Statement: "A tagged build stores this."}
`,
		// A package whose only file is for another platform than the one that
		// generates the manifest half the time.
		"onlydarwin/only.go": `//go:build darwin

package onlydarwin

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Path struct {
	Path string ` + "`json:\"path\"`" + `
}

func (Path) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Path](c, "constrained.darwin_only", 1)
	return c
}
`,
	})
}

func writeModule(t *testing.T, gomod string, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	files["go.mod"] = gomod
	for name, src := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func codecNames(m *Manifest) []string {
	names := make([]string, 0, len(m.Codecs))
	for _, c := range m.Codecs {
		names = append(names, c.Name)
	}
	slices.Sort(names)
	return names
}

func ruleIDs(m *Manifest) []string {
	ids := make([]string, 0, len(m.Rules))
	for _, r := range m.Rules {
		ids = append(ids, r.ID)
	}
	slices.Sort(ids)
	return ids
}

// TestABuildConstrainedSpecIsRefusedOnEveryPlatform holds the refusal to the
// whole module: a codec, rule or table declared in a file a constraint selects
// is refused, naming the file, its constraint and the item, and the same tree is
// refused in the same words on either host. A manifest that kept one build's
// declaration would be stale on the other, and -base would read the difference
// as a stored type removed.
func TestABuildConstrainedSpecIsRefusedOnEveryPlatform(t *testing.T) {
	dir := constrainedModule(t)

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("extracting for %s recorded one build's spec for a module whose declarations a constraint selects", goos)
		}
		for _, want := range []string{
			"linux.go: //go:build linux: declares rule LinuxRule",
			"linux.go: //go:build linux: declares table example.com/constrained.Lifecycle",
			"linux.go: //go:build linux: declares a codec registration (constrained.linux)",
			"other.go: //go:build !linux: declares rule OtherRule",
			"other.go: //go:build !linux: declares a codec registration (constrained.other)",
			"tools/tools.go: //go:build tools: declares rule ToolsRule",
			"onlydarwin/only.go: //go:build darwin: declares a codec registration (constrained.darwin_only)",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusing on %s does not name %q:\n%s", goos, want, err)
			}
		}
		if m != nil {
			t.Errorf("a refused extraction returned a manifest on %s", goos)
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// A file name ties a file to a build only after a non-empty prefix: the go
// command reads foo_linux.go as Linux-only, and linux.go as a file for every
// build. A build line narrows the name further.
func TestFileBuildReadsTheFileNameAndTheBuildLine(t *testing.T) {
	for _, tc := range []struct{ name, src, want string }{
		{"foo_linux.go", "package x\n", "linux"},
		{"foo_linux_amd64.go", "package x\n", "linux && amd64"},
		{"foo_linux_test.go", "package x\n", "linux"},
		{"linux.go", "package x\n", ""},
		{"foo.go", "//go:build linux || darwin\n\npackage x\n", "linux || darwin"},
		{"foo_linux.go", "//go:build linux\n\npackage x\n", "linux"},
		// The go command ANDs every legacy // +build line in the header.
		{"foo.go", "// +build linux\n// +build amd64\n\npackage x\n", "linux && amd64"},
		// A constraint-looking line after the package clause is not one.
		{"foo.go", "package x\n\nconst s = `\n//go:build linux\n`\n", ""},
		// Nor is one inside a block comment, and a BOM is not source.
		{"foo.go", "/*\n//go:build linux\n*/\n\npackage x\n", ""},
		// go/build ignores a legacy line that follows a block comment.
		{"foo.go", "/* c */\n// +build linux\n\npackage x\n", ""},
		// A blank line does not bring a legacy line after a block comment back.
		{"foo.go", "/* c */\n\n// +build linux\n\npackage x\n", ""},
		// A legacy line in the package documentation group is not a header.
		{"foo.go", "// +build linux\npackage x\n", ""},
		// A //go:build line is, even with no blank line before the clause.
		{"foo.go", "//go:build linux\npackage x\n", "linux"},
		{"foo.go", "\ufeff//go:build linux\n\npackage x\n", "linux"},
	} {
		path := filepath.Join(t.TempDir(), tc.name)
		if err := os.WriteFile(path, []byte(tc.src), 0o644); err != nil {
			t.Fatal(err)
		}
		if got := fileBuild(path); got != tc.want {
			t.Errorf("%s: build %q, want %q", tc.name, got, tc.want)
		}
	}
}

// TestAFileNoBuildIncludesIsRefused holds the other half of the contract: a
// constrained file the tool cannot read is an error naming the file and the
// constraint, and no manifest is written from it.
func TestAFileNoBuildIncludesIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/unreadable

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"good.go": `package x

import "github.com/anyweez/cairn/spec"

var GoodRule = spec.Rule{ID: "G1", Kind: spec.Can, Status: spec.Proposed, Statement: "Read on every platform."}
`,
		"never.go": `//go:build never && !never

package x

import "github.com/anyweez/cairn/spec"

var NeverRule = spec.Rule{ID: "N1", Kind: spec.Can, Status: spec.Proposed, Statement: "No build reads this file."}
`,
	})

	err := run(dir, "spec.manifest.yaml", "", []string{"./..."})
	if err == nil {
		t.Fatal("a file no build includes was left out of the manifest instead of refused")
	}
	for _, want := range []string{"never.go", "//go:build never && !never"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
	if _, statErr := os.Stat(filepath.Join(dir, "spec.manifest.yaml")); !os.IsNotExist(statErr) {
		t.Errorf("a refused extraction wrote a manifest: %v", statErr)
	}
}

// A file a build constraint selects is only a problem when it declares or
// contributes to something the manifest records. Ordinary platform code -- a
// syscall wrapper, a path separator -- is not, and refusing it would make every
// module with platform files unextractable. The helper here is called from
// unconstrained code, so the package needs it in the build that includes it.
func TestAConstrainedFileThatHoldsNoSpecIsNotRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/platformcode

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package platformcode

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Created struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Created) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Created, Event](c, "platformcode.created", 1)
	return c
}

var Separator = pathSeparator()
`,
		"sys_linux.go": `//go:build linux

package platformcode

func pathSeparator() string { return "/" }
`,
		"sys_other.go": `//go:build !linux

package platformcode

func pathSeparator() string { return "_" }
`,
	})

	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err != nil {
			t.Fatalf("a module whose platform files hold no spec was refused on %s: %v", goos, err)
		}
		if got := codecNames(m); !slices.Equal(got, []string{"platformcode.created"}) {
			t.Errorf("codecs on %s: %v", goos, got)
		}
	}
}

// A rule is recorded from a test file too -- a machine's rules usually live
// with its spec test -- so a rule in a constrained test file is one build's spec
// like any other, and so is a rule written through an alias of spec.Rule. Both
// are refused, naming the file, its constraint and the declaration.
func TestARuleInAConstrainedTestFileOrAliasIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/testrule

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package testrule

import "github.com/anyweez/cairn/spec"

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Every build has this one."}
`,
		"rules_linux_test.go": `//go:build linux

package testrule

import (
	"testing"

	"github.com/anyweez/cairn/spec"
)

var LinuxTestRule = spec.Rule{ID: "T1", Kind: spec.Can, Status: spec.Proposed, Statement: "Only a Linux test declares this."}

func TestNothing(t *testing.T) { _ = LinuxTestRule }
`,
		"alias_other_test.go": `//go:build !linux

package testrule

import "github.com/anyweez/cairn/spec"

type Alias = spec.Rule

var AliasRule = Alias{ID: "T2", Kind: spec.Can, Status: spec.Proposed, Statement: "Written through an alias of spec.Rule."}
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a rule in a constrained test file was recorded as the module's spec", goos)
		}
		for _, want := range []string{
			"rules_linux_test.go: //go:build linux", "declares rule LinuxTestRule",
			"alias_other_test.go: //go:build !linux", "declares rule AliasRule",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// An alias is package-scoped: a rule written through one declared in another
// file is still a rule, and the extractor records it from any build that reads
// both. A constrained file that writes a rule through a sibling's alias, or
// through an alias of that alias, is therefore refused like the direct form, on
// every host.
func TestARuleThroughAnAliasInAnotherFileIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/faralias

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package faralias

import "github.com/anyweez/cairn/spec"

type Rule2 = spec.Rule

type Rule3 = Rule2

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Every build has this one."}
`,
		"rule_linux.go": `//go:build linux

package faralias

import "github.com/anyweez/cairn/spec"

var LinuxRule = Rule2{ID: "L1", Kind: spec.Never, Status: spec.Established, Statement: "Written through another file's alias."}

var ChainedRule = Rule3{ID: "L2", Kind: spec.Never, Status: spec.Established, Statement: "Through an alias of an alias."}
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a rule in a constrained file was recorded as the module's spec", goos)
		}
		for _, want := range []string{
			"rule_linux.go: //go:build linux", "declares rule LinuxRule", "declares rule ChainedRule",
		} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// A file this build does not read need not be a file with a build constraint:
// a cgo file is left out when cgo is off, and a host that reads it writes a
// spec this one would not. The refusal names the file and the declaration
// rather than writing a manifest that states less than the module declares.
func TestASpecInAFileThisBuildDidNotReadIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/unread

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package unread

import "github.com/anyweez/cairn/spec"

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Declared in ordinary Go."}
`,
		"native.go": `package unread

/*
#include <stdlib.h>
*/
import "C"

import "github.com/anyweez/cairn/spec"

var NativeRule = spec.Rule{ID: "N1", Kind: spec.Never, Status: spec.Established, Statement: "Declared beside a cgo preamble."}
`,
	})

	// The premise is that this host can read the cgo file at all: with cgo on
	// the load reads it through cmd/cgo's generated copy. A host with no cgo
	// toolchain skips rather than reading a refusal it did not cause.
	m, err := Extract(dir, "./...")
	if err != nil {
		t.Skipf("this host cannot read a cgo package: %v", err)
	}
	if !slices.Contains(ruleIDs(m), "N1") {
		t.Skipf("this host does not read the cgo file: %v", ruleIDs(m))
	}

	t.Setenv("CGO_ENABLED", "0")
	_, err = Extract(dir, "./...")
	if err == nil {
		t.Fatal("a rule in a file this build did not read was silently left out of the manifest")
	}
	for _, want := range []string{"native.go", "absent from this build", "declares rule NativeRule"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}

// A cgo file is read through cmd/cgo's generated copy of it, so it needs no
// second read even when it is the only file in its package and declares
// nothing the manifest lists. A host with cgo off reads no such file at all,
// and it declares nothing the manifest records, so no manifest differs by it.
func TestACgoFileInItsOwnPackageIsReadWithCgoOff(t *testing.T) {
	dir := writeModule(t, `module example.com/ownpackage

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package ownpackage

import "github.com/anyweez/cairn/spec"

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Declared in ordinary Go."}
`,
		"native/helper.go": `package native

/*
#include <stdlib.h>
*/
import "C"

import "unsafe"

func Hash(s string) int {
	p := C.CString(s)
	defer C.free(unsafe.Pointer(p))
	return len(s)
}
`,
	})

	// A host with no working cgo toolchain cannot read the package at all, and
	// this is asked before cgo is turned off so a skip means the toolchain, not
	// the defect: the package alone does not walk the module, and the load reads
	// the cgo file through its generated copy either way.
	if _, err := Extract(dir, "./native"); err != nil {
		t.Skipf("this host cannot read a cgo package: %v", err)
	}

	t.Setenv("CGO_ENABLED", "0")
	m, err := Extract(dir, "./...")
	if err != nil {
		t.Fatalf("a module holding a cgo file in its own package cannot produce its manifest with cgo off: %v", err)
	}
	if got := ruleIDs(m); !slices.Equal(got, []string{"C1"}) {
		t.Errorf("rules: %v, want the plain package's rule", got)
	}
}

// A table carries no build in the manifest, so two declarations under one name
// cannot both be stated: one would be dropped, and a reviewer could not tell
// which build declares which. The tool refuses and names the other file, the
// way it refuses a duplicate rule ID.
func TestATableDeclaredInTwoBuildsFilesIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/duptable

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"lifecycle_linux.go": `//go:build linux

package duptable

import "github.com/anyweez/cairn/blocks/fsm"

type State string

var Lifecycle = fsm.New(
	fsm.Edge[State, string]{From: "open", On: "close", To: "closed"},
)
`,
		"lifecycle_other.go": `//go:build !linux

package duptable

import "github.com/anyweez/cairn/blocks/fsm"

type State string

var Lifecycle = fsm.New(
	fsm.Edge[State, string]{From: "closed", On: "reopen", To: "open"},
)
`,
	})

	_, err := Extract(dir, "./...")
	if err == nil {
		t.Fatal("two tables declared under one name must be refused, not listed twice")
	}
	for _, want := range []string{"duptable.Lifecycle", "lifecycle_linux.go", "lifecycle_other.go"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal must name %s, got: %v", want, err)
		}
	}
}

// A pattern that selects part of the module records only that part: the walk
// that finds a package no build this host makes can see is the whole module's,
// so it must not pull in a package the pattern did not ask for.
func TestANarrowPatternDoesNotReadTheRestOfTheModule(t *testing.T) {
	dir := writeModule(t, `module example.com/narrow

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"pkg/events.go": `package pkg

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Pkg struct{ A int }

func (Pkg) isEvent() {}

var Events = codec.New[Event]()

func init() { codec.Register[Pkg](Events, "narrow.pkg", 1) }
`,
		"other/events_darwin.go": `//go:build darwin

package other

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Other struct{ B int }

func (Other) isEvent() {}

var Events = codec.New[Event]()

func init() { codec.Register[Other](Events, "narrow.other", 1) }
`,
	})

	m, err := Extract(dir, "./pkg/...")
	if err != nil {
		t.Fatal(err)
	}
	if got := codecNames(m); !slices.Equal(got, []string{"narrow.pkg"}) {
		t.Errorf("a pattern selecting one package recorded %v, want only narrow.pkg", got)
	}
}

// The two sides of a file's constraint matter even when only one side has a
// file. A MarshalJSON declared in a linux-only file makes a stored type a
// string on linux and an object elsewhere, with no file declaring the
// elsewhere. A search that reads only the files this host excludes records the
// method's shape on a linux host and refuses the tree on any other, so one
// correct-looking tree produces a manifest on one host and an error on the
// next. Both hosts read both sides, and both refuse.
func TestAValueOneSideOfAFileDecidesIsRefusedOnEveryHost(t *testing.T) {
	dir := writeModule(t, `module example.com/marshalone

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package marshalone

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Stamp struct {
	Raw string ` + "`json:\"raw\"`" + `
}

func (Stamp) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Stamp](c, "marshalone.recorded", 1)
	return c
}
`,
		"marshal_linux.go": `//go:build linux

package marshalone

func (Stamp) MarshalJSON() ([]byte, error) { return []byte("\"stamp\""), nil }
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("extracting for %s recorded one build's shape for a type whose method set depends on the build", goos)
		}
		for _, want := range []string{"Stamp", "marshal_linux.go"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusing on %s does not name %s: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// A rule's fields are constants too, and a constant can be declared once per
// platform: one declaration is then two different rules. A rule records no
// build in the manifest, so both hosts must refuse rather than record the one
// their build resolved.
func TestARuleWhoseFieldsComeFromPlatformConstantsIsRefusedOnEveryHost(t *testing.T) {
	dir := writeModule(t, `module example.com/platformrule

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"rules.go": `package platformrule

import "github.com/anyweez/cairn/spec"

var Open = spec.Rule{ID: "R1", Kind: spec.Can, Status: spec.Proposed, Statement: start}
`,
		"start_linux.go": `//go:build linux

package platformrule

const start = "opening on linux"
`,
		"start_other.go": `//go:build !linux

package platformrule

const start = "opening elsewhere"
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("extracting for %s recorded one build's statement for a rule whose constant is declared per platform", goos)
		}
		for _, want := range []string{"R1", "start_linux.go", "start_other.go"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("refusing on %s does not name %s: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// The declaration index is what lets the constrained scan name a declaration
// reached through another: a constant through a file or package that computes
// it, a helper through the result type it returns. The files are parsed the way
// refuseConstrainedSpec parses them, so this is the index a refusal reads.
func TestDeclIndexFollowsNamesAcrossFilesAndPackages(t *testing.T) {
	dir := writeModule(t, `module example.com/cross

go 1.26.0
`, map[string]string{
		"base/one.go": `package base

import "github.com/anyweez/cairn/spec"

type RuleAlias = spec.Rule

const Base = 2
`,
		"base/two.go": `package base

const Doubled = Base * 2

func MakeRule() RuleAlias { return RuleAlias{} }
`,
		"app/events.go": `package app

import (
	"github.com/anyweez/cairn/spec"

	"example.com/cross/base"
)

const Size = base.Doubled + 1

type LocalRule = base.RuleAlias

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Every build has this one."}
`,
		"app/rule_other.go": `//go:build !linux

package app

import "example.com/cross/base"

var OtherRule = base.MakeRule()
`,
	})

	x := &extractor{dir: dir, seen: map[string]bool{}, dirPkg: map[string]string{}}
	files := []string{
		filepath.Join(dir, "app", "events.go"),
		filepath.Join(dir, "app", "rule_other.go"),
		filepath.Join(dir, "base", "one.go"),
		filepath.Join(dir, "base", "two.go"),
	}
	trees := map[string]*ast.File{}
	for _, path := range files {
		f, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		trees[path] = f
	}
	idx := x.declIndex(files, trees)

	if got, want := idx.constDeps(constKey{pkg: "example.com/cross/app", name: "Size"}), []constKey{{pkg: "example.com/cross/base", name: "Doubled"}}; !slices.Equal(got, want) {
		t.Errorf("a constant read through another package: got %v, want %v", got, want)
	}
	if got, want := idx.constDeps(constKey{pkg: "example.com/cross/base", name: "Doubled"}), []constKey{{pkg: "example.com/cross/base", name: "Base"}}; !slices.Equal(got, want) {
		t.Errorf("a constant computed in a sibling file: got %v, want %v", got, want)
	}

	appKey := packageKey(files[0], trees[files[0]])
	local := localImports(trees[files[0]])
	if got := idx.specKind(appKey, local, &ast.Ident{Name: "LocalRule"}); got != "rule" {
		t.Errorf("an alias of another package's alias: got %q, want rule", got)
	}

	var call *ast.CallExpr
	ast.Inspect(trees[files[1]], func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			call = c
		}
		return true
	})
	if call == nil {
		t.Fatal("the module has no helper call to read")
	}
	otherKey := packageKey(files[1], trees[files[1]])
	d, ok := idx.funcResult(otherKey, localImports(trees[files[1]]), call.Fun, &declWalk{seen: map[string]bool{}})
	if !ok {
		t.Fatal("the helper call did not resolve to its declaration")
	}
	if got := idx.specKind(d.pkg, d.local, d.typ); got != "rule" {
		t.Errorf("a helper returning another package's alias: got %q, want rule", got)
	}
}

// An upcaster's name and version decide how an entry already in the ledger is
// read, so the constants behind them are part of the recorded spec too. A pair
// declared once per platform is two different histories, and the tool refuses
// the declarations rather than write one host's answer.
func TestAUpcastWhoseVersionsComeFromPlatformConstantsIsRefusedOnEveryHost(t *testing.T) {
	dir := writeModule(t, `module example.com/upcastconst

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package upcastconst

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Payload struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Payload) isEvent() {}

var Codecs = codec.New[Event]()

func init() {
	codec.Register[Payload](Codecs, "upcastconst.payload", 2)
	Codecs.Upcast(UpcastName, UpcastFrom, nil)
}
`,
		"name_linux.go": `//go:build linux

package upcastconst

const (
	UpcastName = "upcastconst.payload"
	UpcastFrom = 1
)
`,
		"name_other.go": `//go:build !linux

package upcastconst

const (
	UpcastName = "upcastconst.payload"
	UpcastFrom = 2
)
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: one build's upcast version was recorded as the module's", goos)
		}
		for _, want := range []string{"name_linux.go", "name_other.go", "UpcastName", "UpcastFrom"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// A helper can be a method or a dot-imported function as easily as a
// package-qualified one, and a rule it builds in a constrained file is still
// that build's rule. The scan follows the receiver's type and the dot-imported
// package, so neither form is silently accepted.
func TestAHelperMethodOrDotImportedRuleInAConstrainedFileIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/methodhelper

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"base/base.go": `package base

import "github.com/anyweez/cairn/spec"

type RuleAlias = spec.Rule

type Builder struct{}

func (Builder) MakeRule() RuleAlias { return RuleAlias{} }

func MakeRule() RuleAlias { return RuleAlias{} }
`,
		"app/events.go": `package app

import (
	"github.com/anyweez/cairn/spec"

	"example.com/methodhelper/base"
)

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Every build has this one."}

var B = base.Builder{}
`,
		"app/rule_other.go": `//go:build !linux

package app

import . "example.com/methodhelper/base"

var MethodRule = B.MakeRule()

var DotRule = MakeRule()
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a rule built by a method or a dot-imported helper was omitted from the manifest", goos)
		}
		for _, want := range []string{"rule_other.go", "//go:build !linux", "MethodRule", "DotRule"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// A constrained file is read without a type checker, so a package-level var can
// take its type from an initializer that calls a method on itself. The checker
// rejects that initialization cycle in an ordinary load; the constrained scan
// must refuse the file rather than follow the one declaration forever.
func TestAnInitializationCycleInAConstrainedVarIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/cyclic

go 1.26.0
`, map[string]string{
		"base.go": `package cyclic

type T struct{}
`,
		"tagged.go": `//go:build cairnqa

package cyclic

func (t T) A() T { return t }

var X = X.A()
`,
	})

	m, err := Extract(dir, "./...")
	if err == nil {
		t.Fatal("a constrained var whose initializer calls a method on itself was read instead of refused")
	}
	if m != nil {
		t.Error("a refused extraction returned a manifest")
	}
	for _, want := range []string{"tagged.go", "//go:build cairnqa", "X"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}

// A constant declared once per build has one value expression per build, and
// the recorded value depends on every one of them. Following only the last
// file read would leave the other build's deeper dependency unrefused.
func TestAConstantVariantIsFollowedThroughEveryBuild(t *testing.T) {
	dir := writeModule(t, `module example.com/variantconst

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"rule.go": `package variantconst

import "github.com/anyweez/cairn/spec"

var Open = spec.Rule{ID: "R1", Kind: spec.Can, Status: spec.Proposed, Statement: sentence}
`,
		"size.go": `package variantconst

const sentence = derived
`,
		"size_linux.go": `//go:build linux

package variantconst

const derived = linuxText
`,
		"size_other.go": `//go:build !linux

package variantconst

const derived = otherText
`,
		"text_linux.go": `//go:build linux

package variantconst

const linuxText = "opening on linux"
`,
		"text_other.go": `//go:build !linux

package variantconst

const otherText = "opening elsewhere"
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: one build's statement was recorded as the module's rule", goos)
		}
		for _, want := range []string{"size_linux.go", "size_other.go", "text_linux.go", "text_other.go"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}

// A dependency's helper can itself be declared once per platform. The scan
// reads every ordinary file of the dependency, so the declaration that names a
// rule must win over the one that does not: a constrained file calling the
// helper declares a rule in the build that selects it, and dropping that
// reading would write a manifest without the rule.
func TestAnImportedHelperDeclaredPerPlatformIsRefused(t *testing.T) {
	root := mustRepoRoot(t)
	helper := writeModule(t, `module example.com/platformhelper

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+root+`
`, map[string]string{
		"helper/helper_linux.go": `//go:build linux

package helper

import "github.com/anyweez/cairn/spec"

func Make() spec.Rule {
	return spec.Rule{ID: "P1", Kind: spec.Never, Status: spec.Established, Statement: "Only Linux's helper declares a rule."}
}
`,
		"helper/helper_other.go": `//go:build !linux

package helper

func Make() string { return "not a rule" }
`,
	})
	dir := writeModule(t, `module example.com/platformapp

go 1.26.0

require (
	example.com/platformhelper v0.0.0
	github.com/anyweez/cairn v0.0.0
)

replace example.com/platformhelper => `+helper+`

replace github.com/anyweez/cairn => `+root+`
`, map[string]string{
		"base.go": `package platformapp
`,
		"spec_linux.go": `//go:build linux

package platformapp

import "example.com/platformhelper/helper"

var FromPlatformHelper = helper.Make()
`,
	})

	_, err := Extract(dir, "./...")
	if err == nil {
		t.Fatal("a rule built through a helper that declares one on this platform was omitted instead of refused")
	}
	for _, want := range []string{"spec_linux.go", "//go:build linux", "FromPlatformHelper"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}

func mustRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}

// A constrained file's helper need not be declared in the module being read.
// A dependency's function whose result is a spec.Rule or an fsm.Table declares
// the same thing as a local one, and a table is the column a rule-only fixture
// would leave untested: both must be refused, naming the file and constraint.
func TestAHelperFromAnotherModuleInAConstrainedFileIsRefused(t *testing.T) {
	root := mustRepoRoot(t)
	helper := writeModule(t, `module example.com/importedhelper

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+root+`
`, map[string]string{
		"helper/helper.go": `package helper

import (
	"github.com/anyweez/cairn/blocks/fsm"
	"github.com/anyweez/cairn/spec"
)

type State string

const (
	Start State = "start"
	End   State = "end"
)

type TableAlias = fsm.Table[State, string]

func MakeRule() spec.Rule {
	return spec.Rule{ID: "H1", Kind: spec.Never, Status: spec.Established, Statement: "A dependency declares this."}
}

func MakeTable() TableAlias {
	return fsm.New(fsm.Edge[State, string]{From: Start, On: "go", To: End})
}
`,
	})
	dir := writeModule(t, `module example.com/importedapp

go 1.26.0

require (
	example.com/importedhelper v0.0.0
	github.com/anyweez/cairn v0.0.0
)

replace example.com/importedhelper => `+helper+`

replace github.com/anyweez/cairn => `+root+`
`, map[string]string{
		"base.go": `package importedapp
`,
		"spec_other.go": `//go:build !linux

package importedapp

import "example.com/importedhelper/helper"

var OtherRule = helper.MakeRule()

var OtherTable = helper.MakeTable()
`,
	})

	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a rule and a table built by a dependency's helpers in a constrained file were omitted instead of refused", goos)
		}
		for _, want := range []string{"spec_other.go", "//go:build !linux", "OtherRule", "OtherTable"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
	}
}

// A generic helper whose result is its own type parameter is classified from
// the argument the caller supplies. When the helper takes no such argument the
// scan knows the result is a type parameter and nothing more, which is a value
// the manifest cannot state: refusing it is the answer, not recording the
// declaration as nothing and writing a manifest without it.
func TestAnUnclassifiableGenericHelperInAConstrainedFileIsRefused(t *testing.T) {
	dir := writeModule(t, `module example.com/genericunknown

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"base.go": `package genericunknown

func zero[T any]() T {
	var v T
	return v
}
`,
		"spec_other.go": `//go:build !linux

package genericunknown

type Thing struct{ N int }

var FromGeneric = zero[Thing]()
`,
	})

	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a declaration built through a generic helper the scan cannot classify was omitted instead of refused", goos)
		}
		for _, want := range []string{"spec_other.go", "//go:build !linux", "FromGeneric"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
	}
}
