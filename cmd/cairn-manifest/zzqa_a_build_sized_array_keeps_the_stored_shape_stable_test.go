package main

// An array field whose length comes from a build-dependent constant is a
// different JSON shape on each platform. The registered type is declared once,
// so the declarations the shape resolves through are identical; only the
// constant that sizes the array differs. Extract records the inherited build's
// shape and never compares it with the shape another build gives the same
// registration, so one tree produces two manifests and -base reports the
// platform difference as an unversioned wire change.

import (
	"fmt"
	"slices"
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

	linux, linuxErr := extractFor(t, dir, "linux")
	darwin, darwinErr := extractFor(t, dir, "darwin")
	if linuxErr != nil || darwinErr != nil {
		// Refusing is the other correct answer: the tool says what it could not
		// state rather than writing a manifest that only describes one host.
		for _, err := range []error{linuxErr, darwinErr} {
			if err != nil && !strings.Contains(err.Error(), "size_linux.go") &&
				!strings.Contains(err.Error(), "size_other.go") &&
				!strings.Contains(err.Error(), "Size") {
				t.Fatalf("refused without naming the declaration it could not state: %v", err)
			}
		}
		return
	}

	fields := func(m *Manifest) []string {
		t.Helper()
		for _, c := range m.Codecs {
			if c.Name == "sizecast.recorded" {
				return c.Fields
			}
		}
		t.Fatal("the manifest does not record sizecast.recorded")
		return nil
	}
	linuxFields, darwinFields := fields(linux), fields(darwin)
	if !slices.Equal(linuxFields, darwinFields) {
		t.Fatalf("one tree records a different stored shape on each host:\n  linux:  %q\n  darwin: %q", linuxFields, darwinFields)
	}
}
