package main

import (
	"strings"
	"testing"
)

// A package whose only files a build constraint selects has its registrations
// in those files, so the manifest cannot state them for the module: on a host
// whose build excludes the package the codec is missing, and on one whose build
// includes it the same tree records a different spec. The refusal must not
// depend on how the pattern that selected the module is spelled: "./..." and the
// module's own import-path wildcard both see the same files, and both must
// refuse them naming the constrained file.
//
// A pattern that deliberately selects part of the module keeps recording only
// that part, which TestANarrowPatternDoesNotReadTheRestOfTheModule holds.
func TestQAImportPathPatternReadsBuildConstrainedPackage(t *testing.T) {
	dir := writeModule(t, `module example.com/pattern

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"common.go": `package pattern

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Common struct{ A int }

func (Common) isEvent() {}

var Events = codec.New[Event]()

func init() { codec.Register[Common](Events, "pattern.common", 1) }
`,
		"platform/event_darwin.go": `//go:build darwin

package platform

import "github.com/anyweez/cairn/codec"

type Event interface{ isPlatformEvent() }

type Native struct{ N int }

func (Native) isPlatformEvent() {}

var Events = codec.New[Event]()

func init() { codec.Register[Native](Events, "pattern.platform", 1) }
`,
	})

	var msgs []string
	for _, pattern := range []string{"./...", "example.com/pattern/..."} {
		_, err := Extract(dir, pattern)
		if err == nil {
			t.Fatalf("%s recorded a package's spec as the module's although a build constraint selects its only file", pattern)
		}
		for _, want := range []string{"platform/event_darwin.go", "//go:build darwin", "pattern.platform"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", pattern, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the two spellings of the whole-module pattern refuse differently:\n%s\n---\n%s", msgs[0], msgs[1])
	}
}
