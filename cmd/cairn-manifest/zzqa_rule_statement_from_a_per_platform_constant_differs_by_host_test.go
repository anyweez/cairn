package main

// A rule's statement must be the module's, not the host build's. The README
// promises "A tree therefore produces the same manifest on every host", and a
// rule is one of the three things the manifest exists to show a reviewer. A
// statement written as a constant from another package is still a constant, so
// the extractor accepts it -- but when that package declares the constant once
// per platform, the rule file is read only in the inherited build (readBuilds
// reads only files that build excluded), so each host records its own value and
// both exit 0.
//
// Either answer the extractor gives for values it cannot state module-wide is
// acceptable (one manifest on every host, or a refusal naming the declaration);
// what is not acceptable is a different committed rule on each host.

import (
	"bytes"
	"fmt"
	"testing"
)

func TestQARuleStatementFromAPerPlatformConstantDiffersByHost(t *testing.T) {
	dir := writeModule(t, fmt.Sprintf("module example.com/rulelabel\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", mustRepoRoot(t)), map[string]string{
		"rule.go": `package rulelabel

import (
	"github.com/anyweez/cairn/spec"
	"example.com/rulelabel/meta"
)

var Labelled = spec.Rule{ID: "R1", Kind: spec.Can, Status: spec.Proposed, Statement: meta.Label}
`,
		"meta/label_linux.go": `//go:build linux

package meta

const Label = "the rule as Linux states it"
`,
		"meta/label_other.go": `//go:build !linux

package meta

const Label = "the rule as every other platform states it"
`,
	})

	extract := func(goos string) []byte {
		t.Helper()
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err != nil {
			t.Fatalf("extracting for %s: %v", goos, err)
		}
		data, err := encode(m)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}

	linux := extract("linux")
	darwin := extract("darwin")
	if bytes.Equal(linux, darwin) {
		return
	}
	t.Fatalf("one source tree produced two manifests, one per host, and both runs exited 0:\n--- linux\n%s\n--- darwin\n%s", linux, darwin)
}
