package main

// A stored type can be registered in a platform's file rather than in every
// build. The manifest states one spec for the module and records no build for a
// stored shape, so the tool refuses that file: a manifest that listed the type
// as the module's would claim a spec no single host has, and one that dropped it
// would let -base miss the type's removal. The same tree is refused in the same
// words on either host, so -base never compares two hosts' answers.

import (
	"path/filepath"
	"strings"
	"testing"
)

const qaMovedEvents = `package moved

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type PlatformPath struct {
	Path string ` + "`json:\"path\"`" + `
}

func (PlatformPath) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	return c
}
`

const qaMovedLinux = `//go:build linux

package moved

import "github.com/anyweez/cairn/codec"

func init() {
	codec.Register[PlatformPath, Event](Codecs(), "moved.path", 1)
}
`

// qaWriteMovedModule writes the module with the registration in linux.go.
func qaWriteMovedModule(t *testing.T) string {
	t.Helper()
	return writeModule(t, `module example.com/moved

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": qaMovedEvents,
		"linux.go":  qaMovedLinux,
	})
}

func TestQACodecMovedBetweenBuildsFailsTheBaseCheck(t *testing.T) {
	dir := qaWriteMovedModule(t)

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a registration in one platform's file was recorded as the module's spec", goos)
		}
		for _, want := range []string{"linux.go", "//go:build linux", "moved.path"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
		msgs = append(msgs, err.Error())
	}
	if msgs[0] != msgs[1] {
		t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", msgs[0], msgs[1])
	}

	// The control: with the registration in an unconstrained file the tree
	// produces a manifest, and -base still compares it with an unchanged base.
	flat := writeModule(t, `module example.com/moved

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": strings.Replace(qaMovedEvents, `type Event interface{ isEvent() }`,
			`type Event interface{ isEvent() }

func init() {
	codec.Register[PlatformPath, Event](Codecs(), "moved.path", 1)
}`, 1),
	})
	base := filepath.Join(flat, "before.yaml")
	if err := run(flat, base, "", []string{"./..."}); err != nil {
		t.Fatalf("writing the control's manifest: %v", err)
	}
	if err := run(flat, filepath.Join(flat, "after.yaml"), base, []string{"./..."}); err != nil {
		t.Fatalf("an unchanged tree must pass its own base: %v", err)
	}
}
