package main

// The manifest describes a module, not the host that generated it. A stored
// type's field may have a type each platform declares differently -- the
// ordinary Go way to give a value a platform-specific representation -- so the
// same registration has one JSON shape per build, and the manifest records no
// build for a shape.
//
// The extractor must refuse it, naming the platform-specific declaration, rather
// than commit whichever shape this host's build resolved: the committed file
// would be stale everywhere else, and -base would read the other platform's
// shape as a version-bump violation on a tree that is correct on both.

import (
	"fmt"
	"strings"
	"testing"
)

// qaStampModule writes a module whose stored event has a field of a type each
// platform declares differently. The registration itself is unconstrained, so
// the codec is read on every host; only its shape comes from the build.
func qaStampModule(t *testing.T) string {
	t.Helper()
	return writeModule(t, fmt.Sprintf("module example.com/stamp\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", mustRepoRoot(t)), map[string]string{
		"events.go": `package stamp

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Created struct {
	ID string ` + "`json:\"id\"`" + `
	At Stamp  ` + "`json:\"at\"`" + `
}

func (Created) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Created, Event](c, "stamp.created", 1)
	return c
}
`,
		"stamp_linux.go": `//go:build linux

package stamp

// Stamp is a number in the ledger on this platform.
type Stamp int64
`,
		"stamp_other.go": `//go:build !linux

package stamp

// Stamp is a string in the ledger on this platform.
type Stamp string
`,
	})
}

func TestQAStoredShapeIsTheSameOnEveryHost(t *testing.T) {
	dir := qaStampModule(t)

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: one build's shape for a stored type was recorded as the module's", goos)
		}
		for _, want := range []string{"stamp_linux.go", "stamp_other.go", "Stamp", "stamp.created"} {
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
