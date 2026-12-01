package main

// An upcaster is where a stored type's old entries stay readable. The manifest
// records a codec's upcasters and no build for them, so an Upcast call in a file
// a build constraint selects cannot be stated as the module's: it would claim a
// path no single host has. The extractor refuses that file, naming the call and
// its constraint, and refuses identically on either host.

import (
	"strings"
	"testing"
)

func TestQAUpcasterMovedBetweenBuildsFailsTheBaseCheck(t *testing.T) {
	events := `package upcastmoved

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Created struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Created) isEvent() {}

var codecs = NewCodecs()

func Codecs() *codec.Codec[Event] { return codecs }

func NewCodecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Created](c, "moved.created", 2)
	return c
}
`

	upcast := func(constraint string) string {
		return constraint + `package upcastmoved

import "encoding/json"

func init() {
	Codecs().Upcast("moved.created", 1, func(raw json.RawMessage) (json.RawMessage, error) {
		return raw, nil
	})
}
`
	}

	dir := writeModule(t, `module example.com/upcastmoved

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go":         events,
		"upcast_windows.go": upcast("//go:build windows\n\n"),
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: an upcaster in a Windows-only file was recorded as the module's", goos)
		}
		for _, want := range []string{"upcast_windows.go", "//go:build windows", "moved.created"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}

	// The control: the same upcaster in an unconstrained file extracts, so the
	// refusal is about the constraint and not about the call.
	flat := writeModule(t, `module example.com/upcastmoved

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": events,
		"upcast.go": upcast(""),
	})
	m, err := Extract(flat, "./...")
	if err != nil {
		t.Fatalf("an unconstrained upcaster must be recorded: %v", err)
	}
	var found bool
	for _, c := range m.Codecs {
		for _, u := range c.Upcasts {
			found = found || u == 1
		}
	}
	if !found {
		t.Errorf("the unconstrained upcaster is missing from the manifest: %+v", m.Codecs)
	}
}
