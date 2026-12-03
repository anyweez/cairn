package main

// An array field whose length comes from a build-dependent constant is a
// different JSON shape on each platform. The registered type is declared once,
// so the declaration is identical; only the constant that sizes the array
// differs. The manifest records no build for a shape, so the extractor refuses
// the files that declare the constant, naming it and the stored type it sizes,
// rather than recording the host's length.

import (
	"fmt"
	"strings"
	"testing"
)

func TestQAABuildSizedArrayKeepsTheStoredShapeStable(t *testing.T) {
	dir := writeModule(t, fmt.Sprintf(`module example.com/sizecast

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => %s
`, mustRepoRoot(t)), map[string]string{
		"events.go": `package sizecast

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Payload struct {
	ID [Size]byte ` + "`json:\"id\"`" + `
}

func (Payload) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Payload](c, "sizecast.recorded", 1)
	return c
}
`,
		"size_linux.go": `//go:build linux

package sizecast

const Size = 4
`,
		"size_other.go": `//go:build !linux

package sizecast

const Size = 8
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		_, err := extractFor(t, dir, goos)
		if err == nil {
			t.Fatalf("%s: one build's array length was recorded as the module's stored shape", goos)
		}
		for _, want := range []string{"size_linux.go", "size_other.go", "Size", "sizecast.recorded"} {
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
