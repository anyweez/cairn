package main

// The manifest is the module's spec, not the spec of the platform the tool runs
// on: a declaration behind a build constraint is read in a build that includes
// it, and a file no build includes is an error rather than a silent omission.

import (
	"bytes"
	"fmt"
	"go/build"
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

// TestABuildConstrainedDeclarationIsInTheManifestOnEveryPlatform holds the
// manifest to the whole module: every codec, rule and table the source declares
// is in it whichever platform generated it, and the two manifests are the same
// file, so -base can never see the other platform's stored type as removed.
func TestABuildConstrainedDeclarationIsInTheManifestOnEveryPlatform(t *testing.T) {
	dir := constrainedModule(t)

	manifests := map[string]*Manifest{}
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err != nil {
			t.Fatalf("extracting for %s: %v", goos, err)
		}
		manifests[goos] = m
	}

	wantCodecs := []string{"constrained.common", "constrained.darwin_only", "constrained.linux", "constrained.other"}
	wantRules := []string{"C1", "L1", "O1", "T1"}
	for _, goos := range []string{"linux", "darwin"} {
		m := manifests[goos]
		if got := codecNames(m); !slices.Equal(got, wantCodecs) {
			t.Errorf("the manifest generated on %s has codecs %v, want %v", goos, got, wantCodecs)
		}
		if got := ruleIDs(m); !slices.Equal(got, wantRules) {
			t.Errorf("the manifest generated on %s has rules %v, want %v", goos, got, wantRules)
		}
		if len(m.Tables) != 1 || m.Tables[0].Name != "example.com/constrained.Lifecycle" {
			t.Errorf("the manifest generated on %s has tables %+v, want the one declared behind //go:build linux", goos, m.Tables)
		}
	}

	linux, err := encode(manifests["linux"])
	if err != nil {
		t.Fatal(err)
	}
	darwin, err := encode(manifests["darwin"])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(linux, darwin) {
		t.Errorf("one source tree produced two manifests:\n--- linux\n%s\n--- darwin\n%s", linux, darwin)
	}
}

// TestTheManifestRecordsTheBuildsThatRegisterAStoredType holds the manifest to
// the other half of the build search: reading every declaration is not enough
// when a stored type moves off a platform, because the module-wide list is then
// unchanged and -base would see no removal. Each codec records the builds its
// registration is written for, taken from the file so every host agrees.
func TestTheManifestRecordsTheBuildsThatRegisterAStoredType(t *testing.T) {
	dir := constrainedModule(t)
	want := map[string]string{
		"constrained.common":      "",       // an unconstrained file is in every build
		"constrained.linux":       "linux",  // //go:build linux
		"constrained.other":       "!linux", // //go:build !linux
		"constrained.darwin_only": "darwin",
	}
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err != nil {
			t.Fatalf("extracting for %s: %v", goos, err)
		}
		for _, c := range m.Codecs {
			if w, ok := want[c.Name]; ok && c.Build != w {
				t.Errorf("%s extracted on %s records build %q, want %q", c.Name, goos, c.Build, w)
			}
		}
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

// extraTags feeds the build search: a custom tag that only a later legacy
// // +build line names must still be offered, or the file is never read.
func TestExtraTagsReadsEveryLegacyBuildLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foo.go")
	src := "// +build linux\n// +build cairnqa\n\npackage x\n"
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := extraTags(path); !slices.Equal(got, []string{"cairnqa"}) {
		t.Errorf("extra tags %v, want [cairnqa]", got)
	}
}

// The tags a build satisfies are the go command's rule, not this tool's: the
// target's GOOS and GOARCH, the OS they imply, and "unix" for a unix-like
// GOOS. buildTags carries a copy of go/build's unix table because the module
// cannot import it, so this compares that copy with go/build itself rather
// than with a second reading of the same docs.
func TestBuildTagsMatchTheGoCommand(t *testing.T) {
	goosTags, goarchTags := knownPlatformTags()
	probes := []string{"unix"}
	for tag := range goosTags {
		probes = append(probes, tag)
	}
	for tag := range goarchTags {
		probes = append(probes, tag)
	}
	slices.Sort(probes)

	// The tag is not the last _segment of the name, so the file name states no
	// constraint of its own and only the build line decides.
	dir := t.TempDir()
	for _, tag := range probes {
		src := "//go:build " + tag + "\n\npackage probe\n"
		if err := os.WriteFile(filepath.Join(dir, tag+"_probe.go"), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, pair := range platformPairs() {
		ctxt := build.Context{GOOS: pair[0], GOARCH: pair[1], Compiler: "gc"}
		tags := buildTags(pair[0], pair[1])
		for _, tag := range probes {
			match, err := ctxt.MatchFile(dir, tag+"_probe.go")
			if err != nil {
				t.Fatalf("%s/%s: %v", pair[0], pair[1], err)
			}
			if match != tags[tag] {
				t.Errorf("%s/%s: go/build says %q is %t, buildTags says %t", pair[0], pair[1], tag, match, tags[tag])
			}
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

// A build that fails is not the whole answer: the same file is in other builds,
// and the one it belongs to may be later in the search. Here a_use.go is
// selected by either tag but only type-checks with both, so the first builds
// tried report an error and a later one reads it.
func TestABuildThatFailsDoesNotStopAnotherReadingTheFile(t *testing.T) {
	dir := writeModule(t, `module example.com/fallback

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package events

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Common struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Common) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Common](c, "constrained.common", 1)
	return c
}
`,
		// Sorted before z_def.go, so it is the file whose search has to survive
		// the builds that select it without the declaration it uses.
		"a_use.go": `//go:build cairnqa || cairnqa2

package events

import "github.com/anyweez/cairn/codec"

type Tagged struct {
	Path Detail ` + "`json:\"path\"`" + `
}

func (Tagged) isEvent() {}

func init() {
	codec.Register[Tagged](Codecs(), "constrained.tagged", 1)
}
`,
		"z_def.go": `//go:build cairnqa && cairnqa2

package events

type Detail struct {
	Text string ` + "`json:\"text\"`" + `
}
`,
	})

	m, err := Extract(dir, "./...")
	if err != nil {
		t.Fatalf("a file that type-checks in one build was refused because another build failed: %v", err)
	}
	if got := codecNames(m); !slices.Equal(got, []string{"constrained.common", "constrained.tagged"}) {
		t.Errorf("codecs: %v", got)
	}
	for _, c := range m.Codecs {
		if c.Name == "constrained.tagged" && !slices.Equal(c.Fields, []string{"path: {text: string}"}) {
			t.Errorf("the tagged type's shape: %v", c.Fields)
		}
	}
}

// A file that declares a package its directory's other files do not is in no
// build of that directory: the generator behind //go:build ignore, the tools
// file in a package of its own. The go command keeps it out of every build of
// the package beside it and go build ./... accepts the module, so the load that
// enables its tag can only ever fail. The file is read with the other package
// hidden: the module gets its manifest, and a rule declared in the file is in it
// rather than dropped with a load that could never work.
func TestAFileBesideAnotherPackageIsRead(t *testing.T) {
	for _, tc := range []struct{ name, constraint string }{
		{"a generator behind the ignore tag", "//go:build ignore\n\npackage main\n"},
		{"a tools file in its own package", "//go:build tools\n\npackage tools\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeModule(t, `module example.com/beside

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
				"lib.go": `package beside

import "github.com/anyweez/cairn/spec"

var GoodRule = spec.Rule{ID: "G1", Kind: spec.Can, Status: spec.Proposed, Statement: "Read from the package."}
`,
				"lib_test.go": `package beside_test

import (
	"testing"

	"example.com/beside"
)

func TestNothing(t *testing.T) { _ = beside.GoodRule }
`,
				"never.go": tc.constraint + `
import "github.com/anyweez/cairn/spec"

var NeverBuiltRule = spec.Rule{ID: "N1", Kind: spec.Can, Status: spec.Proposed, Statement: "Declared in a file no build includes."}
`,
			})

			m, err := Extract(dir, "./...")
			if err != nil {
				t.Fatalf("a module with %s cannot produce a manifest: %v", tc.name, err)
			}
			if got := ruleIDs(m); !slices.Equal(got, []string{"G1", "N1"}) {
				t.Errorf("rules: %v, want the package's rule and the one declared beside it", got)
			}
		})
	}
}

// The search tries the builds that read most of the file's package first. A
// file whose own line names only a tag can use a declaration a sibling declares
// for one platform, so it type-checks only in the build that reads that
// sibling. Here a_use.go is in every build that enables the tag, but only the
// freebsd ones also read bsd.go. Sorting the candidates must put those first,
// or the budget is spent on platforms where the declaration is missing.
func TestContextsTryTheBuildThatReadsMostOfThePackage(t *testing.T) {
	dir := writeModule(t, `module example.com/order

go 1.26.0
`, map[string]string{
		"events.go": "package events\n",
		"a_use.go":  "//go:build cairnqa\n\npackage events\n\nconst _ = BSDOnly\n",
		"bsd.go":    "//go:build cairnqa && freebsd\n\npackage events\n\nconst BSDOnly = 1\n",
	})

	contexts := contexts(filepath.Join(dir, "a_use.go"))
	if len(contexts) == 0 {
		t.Fatal("no build selects a file tagged cairnqa")
	}
	if got := contexts[0].goos; got != "freebsd" {
		t.Fatalf("the first build tried is %s; want freebsd, the only one that reads bsd.go as well", got)
	}
}

// A search that stopped at maxBuildsPerFile has not shown the file to be in no
// build, so its error must not say so. It names the file and its constraint,
// says the search stopped, and carries the loader's messages for the builds it
// did try -- the file may still be readable, and the next reader must be able to
// tell that from a broken file's error.
func TestASearchThatStoppedEarlySaysSo(t *testing.T) {
	err := searchFailure("a_use.go", "//go:build cairnqa", 8, true, []string{"loading packages:\n  ./a_use.go:14:6: undefined: BSDOnly"})
	for _, want := range []string{"a_use.go", "//go:build cairnqa", "the search stopped after trying 8 builds", "builds that select it were left untried", "undefined: BSDOnly"} {
		if !strings.Contains(err, want) {
			t.Errorf("the error does not say %q:\n%s", want, err)
		}
	}
	if strings.Contains(err, "no build this tool can load includes the file") {
		t.Errorf("an incomplete search claims the file is in no build:\n%s", err)
	}
}

// A codec is a duplicate only when one build selects both its files. The
// recorded constraints are go build constraints, so two files can be exclusive
// without naming opposite tags: linux and windows never meet, while linux and
// amd64 do on every linux/amd64 build.
func TestBuildsOverlap(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b string
		want bool
	}{
		{"every build and a platform", "", "linux", true},
		{"two platforms", "linux", "windows", false},
		{"a platform and a narrower build", "linux", "linux && amd64", true},
		{"an OS and an architecture", "linux", "amd64", true},
		{"an OS the other implies", "linux", "android", true},
		{"a build and its negation", "linux", "!linux", false},
		{"two disjoint narrow builds", "linux && amd64", "windows || darwin", false},
		{"a free tag and a narrower build", "tools", "tools && linux", true},
		{"one free tag on two platforms", "tools && linux", "tools && windows", false},
		{"the unix tag and windows", "unix", "windows", false},
		{"the unix tag and a unix OS", "unix", "darwin", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := buildsOverlap(tc.a, tc.b); got != tc.want {
				t.Errorf("buildsOverlap(%q, %q) = %t, want %t", tc.a, tc.b, got, tc.want)
			}
		})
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

func mustRepoRoot(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	return root
}
