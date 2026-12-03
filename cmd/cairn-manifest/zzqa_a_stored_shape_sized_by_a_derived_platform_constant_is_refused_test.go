package main

// A stored shape's array length is read from a constant, and that constant can
// be computed from another constant declared once per platform. The type
// declaration names only the computed constant, so tracking the name in the
// array length does not reach the declaration that actually differs: both hosts
// write the shape, with a different length. The manifest records no build for a
// shape, so the files declaring the per-platform constant must be refused.

import (
	"fmt"
	"strings"
	"testing"
)

func TestQAStoredShapeSizedByADerivedPlatformConstantIsRefused(t *testing.T) {
	dir := writeModule(t, fmt.Sprintf(`module example.com/derivedsize

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => %s
`, mustRepoRoot(t)), map[string]string{
		"events.go": `package derivedsize

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

const Size = base * 2

type Payload struct {
	ID [Size]byte ` + "`json:\"id\"`" + `
}

func (Payload) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Payload](c, "derivedsize.recorded", 1)
	return c
}
`,
		"base_linux.go": `//go:build linux

package derivedsize

const base = 4
`,
		"base_other.go": `//go:build !linux

package derivedsize

const base = 8
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		m, err := extractFor(t, dir, goos)
		if err == nil {
			t.Fatalf("%s: one build's array length was recorded as the module's stored shape: %v", goos, m.Codecs)
		}
		for _, want := range []string{"base_linux.go", "base_other.go", "base", "derivedsize.recorded"} {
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
