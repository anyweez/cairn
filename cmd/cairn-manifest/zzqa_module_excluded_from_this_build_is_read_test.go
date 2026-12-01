package main

// The tag here is a plain custom one rather than another GOOS so the test does
// not depend on the host: no host sets qa_specs by itself, and `go build -tags
// qa_specs ./...` builds the module on every host.
//
// A module whose every file is behind such a constraint declares its rules,
// tables and codecs in files no build this host makes selects. The manifest
// states one spec for the module and records no build for a rule or a shape, so
// the files are refused with the tag they carry -- not read as one build's spec
// and not silently dropped as an empty manifest. A module with no Go file at all
// keeps the load's own "no packages match" message, which is what tells the two
// apart.

import (
	"strings"
	"testing"
)

func TestQAModuleExcludedFromThisBuildIsRead(t *testing.T) {
	// The tag is the whole module's selection, so a GOFLAGS that happens to
	// enable it must not decide whether this test sees the defect.
	t.Setenv("GOFLAGS", "")

	dir := writeModule(t, `module example.com/hostexcluded

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		// The module's only file: no build this host makes by itself includes
		// it, and the build that does include it is valid.
		"events.go": `//go:build qa_specs

package events

import (
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/spec"
)

type Event interface{ isEvent() }

type Tagged struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Tagged) isEvent() {}

var TaggedRule = spec.Rule{ID: "Q1", Kind: spec.Can, Status: spec.Proposed, Statement: "Only a build with qa_specs stores this."}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Tagged](c, "hostexcluded.tagged", 1)
	return c
}
`,
	})

	_, err := Extract(dir, "./...")
	if err == nil {
		t.Fatalf("a module whose every file is behind the tag qa_specs recorded that build's spec as the module's")
	}
	for _, want := range []string{"events.go", "//go:build qa_specs", "TaggedRule", "hostexcluded.tagged"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}

	// A module with no Go files at all is the case the refusal exists for: the
	// load read nothing, and there is no file that would declare anything. It
	// must keep failing with the load's own message, so the two cases stay
	// apart.
	_, err = Extract("testdata/nopackages", "./...")
	if err == nil || !strings.Contains(err.Error(), "no packages match") {
		t.Errorf("a module with no Go files must still be refused with go's message, got: %v", err)
	}
}
