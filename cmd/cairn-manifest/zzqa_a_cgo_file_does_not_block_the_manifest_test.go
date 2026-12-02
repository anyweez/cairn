package main

// A module may hold a file that imports "C". The go command reads such a file
// through a cgo-generated copy of it, so packages.Load's syntax tree names the
// generated file and never the original: the file's rule is in the manifest,
// but the original path is not in the extractor's `seen` set. The whole-module
// walk that finds constrained packages then lists it as unread, and
// readInBuild tries to load it — and no build type-checks a file whose body is
//
//	import "C"
//
// because go/packages has no metadata for the pseudo-package C. The search
// spends its eight builds and the module is refused:
//
//	native.go: file name "native.go": the search stopped after trying 8 builds
//	without one that type-checks the file, and builds that select it were left
//	untried
//
// The file declares no build constraint, so no build was left untried: every
// build on a cgo-enabled host includes it, and the tool cannot read it there.
// With cgo disabled the loads succeed and never read the file at all, and the
// same refusal comes with no load error to explain it. Either way a module
// that `go build ./...` and `go vet ./...` accept cannot produce its manifest,
// and no flag clears it.
//
// The premise below is what separates this from "the module is broken": a
// pattern that does not walk the whole module reads the file's declarations
// through the load, cgo's generated copy included, so the rule declared beside
// the cgo preamble is in the manifest.

import (
	"go/build"
	"slices"
	"testing"
)

func TestQAAPlainCgoFileDoesNotBlockTheManifest(t *testing.T) {
	dir := writeModule(t, `module example.com/cgofile

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package cgofile

import "github.com/anyweez/cairn/spec"

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Declared in ordinary Go."}
`,
		// Ordinary cgo code that also declares a rule, so the premise can show
		// that the load reads the file's declarations even though it names the
		// cgo-generated copy.
		"native.go": `package cgofile

/*
#include <stdlib.h>
*/
import "C"

import (
	"unsafe"

	"github.com/anyweez/cairn/spec"
)

var NativeRule = spec.Rule{ID: "N1", Kind: spec.Never, Status: spec.Established, Statement: "Declared beside a cgo preamble."}

func Hash(s string) int {
	p := C.CString(s)
	defer C.free(unsafe.Pointer(p))
	return len(s)
}
`,
	})

	// Premise: the module's own package reads, with its cgo file, when the
	// extractor does not walk the module. A host that cannot build cgo cannot
	// be asked this question, so it cannot reproduce this defect either.
	narrow, err := Extract(dir, "./")
	if err != nil {
		t.Skipf("this host cannot load a cgo package, so the fixture does not build here: %v", err)
	}
	if got := ruleIDs(narrow); !slices.Contains(got, "C1") {
		t.Fatalf("premise: the plain rule is missing from a one-package read: %v", got)
	}
	if build.Default.CgoEnabled && !slices.Contains(ruleIDs(narrow), "N1") {
		t.Fatalf("premise: the rule declared beside the cgo preamble is not read through the load: %v", ruleIDs(narrow))
	}

	// The documented invocation reads the whole module, which walks every Go
	// file it holds. A cgo file needs no second read: the load already read it.
	m, err := Extract(dir, "./...")
	if err != nil {
		t.Fatalf("a module holding an ordinary cgo file cannot produce its manifest: %v", err)
	}
	got := ruleIDs(m)
	for _, want := range []string{"C1", "N1"} {
		if !slices.Contains(got, want) {
			t.Errorf("the manifest is missing rule %s: %v", want, got)
		}
	}
}
