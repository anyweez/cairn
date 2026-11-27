package main

// A stored type's method set can be split by a build constraint: the type is
// declared once, and a MarshalJSON it uses is declared in a file that only one
// platform builds. encoding/json therefore writes a different value on that
// platform, so the type's JSON shape is not one thing the manifest can record
// from whichever build the host happens to make.
//
// fields() asks the inherited load whether the registered type marshals
// itself, so a marshaler in a platform file is seen on that platform only. The
// extractor reads that file in a build that includes it, but it has already
// recorded the shape from the other build, so both runs exit 0 with different
// Fields. -base then reports the tree's own type as reshaped without a version
// bump, and the committed manifest states one platform's shape for both.
//
// The test extracts the same module as a developer on linux and as one on
// darwin. Refusing is the other acceptable answer, as long as the error names
// the type or the file; what is not acceptable is two manifests that disagree.

import (
	"slices"
	"strings"
	"testing"
)

func qaMarshalerModule(t *testing.T) string {
	t.Helper()
	return writeModule(t, `module example.com/shapecast

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package shapecast

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Stamp struct {
	Raw string ` + "`json:\"raw\"`" + `
}

func (Stamp) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Stamp](c, "shapecast.recorded", 1)
	return c
}
`,
		// The type is declared once in events.go; only this platform's build
		// gives it a marshaler, so encoding/json writes a string there and an
		// object everywhere else.
		"marshal_linux.go": `//go:build linux

package shapecast

func (Stamp) MarshalJSON() ([]byte, error) {
	return []byte("\"stamp\""), nil
}
`,
	})
}

func qaRecordedFields(m *Manifest, name string) []string {
	for _, c := range m.Codecs {
		if c.Name == name {
			return c.Fields
		}
	}
	return nil
}

func TestQAABuildConstrainedMarshalerDoesNotChangeTheRecordedShape(t *testing.T) {
	dir := qaMarshalerModule(t)

	linux, linuxErr := extractFor(t, dir, "linux")
	darwin, darwinErr := extractFor(t, dir, "darwin")
	if linuxErr != nil || darwinErr != nil {
		// Refusing is the other acceptable answer: the tool says which type or
		// file it cannot state rather than writing one host's shape.
		for _, err := range []error{linuxErr, darwinErr} {
			if err != nil && !strings.Contains(err.Error(), "Stamp") && !strings.Contains(err.Error(), "marshal_linux.go") {
				t.Fatalf("refused without naming the type or file it could not read: %v", err)
			}
		}
		return
	}

	lf, df := qaRecordedFields(linux, "shapecast.recorded"), qaRecordedFields(darwin, "shapecast.recorded")
	if !slices.Equal(lf, df) {
		t.Fatalf("one tree records a different shape for a stored type depending on the host's build:\n  linux:  %q\n  darwin: %q", lf, df)
	}

	// The check the manifest exists for: one host's manifest must not report a
	// platform difference as an unversioned wire change.
	if problems := Incompatible(darwin, linux); len(problems) > 0 {
		t.Fatalf("-base reports a correct tree's stored type as broken because the host's build differs:\n  %s",
			strings.Join(problems, "\n  "))
	}
}
