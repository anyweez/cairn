package main

// A stored type declared once per platform with the same fields in a different
// order is compatible by -base's reading, which ignores field order because
// decoding matches JSON keys by name. But the manifest records the fields in the
// order they are declared, so the two declarations would produce two different
// files: the committed manifest stale on whichever host did not generate it.
//
// The extractor refuses the declarations instead, naming both, rather than
// committing one host's field order.

import (
	"strings"
	"testing"
)

// qaReorderedMetaModule writes a module whose stored event nests a type each
// platform declares with the same fields in a different order. The registration
// is unconstrained, so the codec is read on every host; only the nested shape's
// field order comes from the build.
func qaReorderedMetaModule(t *testing.T) string {
	t.Helper()
	return writeModule(t, `module example.com/reordered

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package reordered

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Created struct {
	Meta Meta ` + "`json:\"meta\"`" + `
}

func (Created) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Created, Event](c, "reordered.created", 1)
	return c
}
`,
		"meta_linux.go": `//go:build linux

package reordered

type Meta struct {
	Beta  int    ` + "`json:\"beta\"`" + `
	Alpha string ` + "`json:\"alpha\"`" + `
}
`,
		"meta_other.go": `//go:build !linux

package reordered

type Meta struct {
	Alpha string ` + "`json:\"alpha\"`" + `
	Beta  int    ` + "`json:\"beta\"`" + `
}
`,
	})
}

func TestQAReorderedPlatformDeclarationsProduceOneManifest(t *testing.T) {
	dir := qaReorderedMetaModule(t)

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: one platform declaration's field order was recorded as the module's", goos)
		}
		for _, want := range []string{"meta_linux.go", "meta_other.go", "Meta", "reordered.created"} {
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
