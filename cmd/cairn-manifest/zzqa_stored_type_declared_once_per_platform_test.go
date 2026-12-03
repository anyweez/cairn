package main

// The stored type itself declared once per platform, rather than one of its
// fields' types: the ordinary Go way to give a value a platform-specific
// representation. The registration is unconstrained, so the codec is in the
// manifest on every host, but the shape it records would be whichever
// declaration the host's build selected. One tree would then have two shapes,
// the committed file would be stale on every host that did not generate it, and
// -base would call the other platform's declaration a wire change without a
// version bump.
//
// The extractor refuses it, naming the declarations, rather than picking one
// host's shape.
//
// This is the case t3090's sixth note describes; the reproduction it names
// (zzqa_stored_shape_is_the_same_on_every_host_test.go) took its filename into
// the tree first for the field-type half, so this one carries a different name.

import (
	"strings"
	"testing"
)

// qaPayloadModule writes a module whose stored type is declared once per
// platform, with a different field in each declaration, and registers it in an
// unconstrained file so the codec exists in every build.
func qaPayloadModule(t *testing.T) string {
	t.Helper()
	return writeModule(t, `module example.com/payloadsplit

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package payloadsplit

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Payload, Event](c, "payload.stored", 1)
	return c
}
`,
		"payload_linux.go": `//go:build linux

package payloadsplit

// Payload carries a path in the ledger on this platform.
type Payload struct {
	ID   string ` + "`json:\"id\"`" + `
	Path string ` + "`json:\"path\"`" + `
}

func (Payload) isEvent() {}
`,
		"payload_other.go": `//go:build !linux

package payloadsplit

// Payload carries a name in the ledger on this platform.
type Payload struct {
	ID   string ` + "`json:\"id\"`" + `
	Name string ` + "`json:\"name\"`" + `
}

func (Payload) isEvent() {}
`,
	})
}

func TestQAStoredTypeDeclaredOncePerPlatformIsTheSameOnEveryHost(t *testing.T) {
	dir := qaPayloadModule(t)

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: one declaration's shape for a stored type was recorded as the module's", goos)
		}
		for _, want := range []string{"payload_linux.go", "payload_other.go", "Payload", "payload.stored"} {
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
