package main

// A stored type declared once per platform with the same fields in a different
// order is "the same shape" to refuseShapeDifference, which ignores field order
// because decoding matches JSON keys by name. But the manifest is rendered from
// whichever declaration the host's build selected, so the two declarations
// produce two different files: the committed manifest is stale on whichever
// host did not generate it.
//
// Extract's doc and the README promise the opposite: "A tree therefore produces
// the same manifest on every host". As with every other declaration the tool
// cannot state exactly, either answer is acceptable: the same manifest on every
// host, or a refusal naming the declarations. Picking one host's field order and
// exiting 0 is not.

import (
	"bytes"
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

// qaNamesReorderedDeclaration reports whether err names the type declared per
// platform, or either file that declares it.
func qaNamesReorderedDeclaration(err error) bool {
	msg := err.Error()
	for _, want := range []string{"Meta", "meta_linux.go", "meta_other.go"} {
		if strings.Contains(msg, want) {
			return true
		}
	}
	return false
}

func TestQAReorderedPlatformDeclarationsProduceOneManifest(t *testing.T) {
	dir := qaReorderedMetaModule(t)

	extract := func(goos string) ([]byte, error) {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err != nil {
			return nil, err
		}
		return encode(m)
	}

	linux, linuxErr := extract("linux")
	darwin, darwinErr := extract("darwin")

	if linuxErr != nil || darwinErr != nil {
		// Refusing is the other acceptable answer: the tool says what it could
		// not state rather than committing one platform's field order.
		for _, err := range []error{linuxErr, darwinErr} {
			if err != nil && !qaNamesReorderedDeclaration(err) {
				t.Fatalf("refused without naming the reordered platform declarations it could not state: %v", err)
			}
		}
		return
	}

	if !bytes.Equal(linux, darwin) {
		t.Fatalf("one source tree produced two manifests for a stored type whose platform declarations hold the same fields in a different order, and both runs exited 0:\n%s\n---\n%s", linux, darwin)
	}
}
