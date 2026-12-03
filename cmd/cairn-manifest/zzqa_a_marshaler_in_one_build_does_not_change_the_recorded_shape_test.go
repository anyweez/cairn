package main

// A stored type's method set can be split by a build constraint: the type is
// declared once, and a MarshalJSON it uses is declared in a file that only one
// platform builds. encoding/json therefore writes a different value on that
// platform, so the type's JSON shape is not one thing the manifest can record
// from whichever build the host happens to make.
//
// The extractor refuses the file that declares the marshaler, naming the method
// and the stored type whose shape it decides. Recording one host's shape would
// leave the committed manifest stale on the others, and -base would report the
// tree's own type as reshaped without a version bump.

import (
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

func TestQAABuildConstrainedMarshalerDoesNotChangeTheRecordedShape(t *testing.T) {
	dir := qaMarshalerModule(t)

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		_, err := extractFor(t, dir, goos)
		if err == nil {
			t.Fatalf("%s: one build's method set for a stored type was recorded as the module's", goos)
		}
		for _, want := range []string{"marshal_linux.go", "//go:build linux", "Stamp", "MarshalJSON", "shapecast.recorded"} {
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
