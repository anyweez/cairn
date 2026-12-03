package main

// A registration's name and version are spec values: the name keys every entry
// already in the ledger. They may be written as constants, and a constant can
// be declared once per build. The registration itself is then in every build,
// but the codec's identity is not, so the two hosts write different manifests
// with exit 0. The manifest records no build for a codec, so the files
// declaring the constants must be refused.

import (
	"fmt"
	"strings"
	"testing"
)

func TestQAACodecNameFromAPerPlatformConstantIsRefused(t *testing.T) {
	dir := writeModule(t, fmt.Sprintf(`module example.com/constname

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => %s
`, mustRepoRoot(t)), map[string]string{
		"events.go": `package constname

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Payload struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Payload) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Payload, Event](c, CodecName, Version)
	return c
}
`,
		"name_linux.go": `//go:build linux

package constname

const (
	CodecName = "constname.linux"
	Version   = 1
)
`,
		"name_other.go": `//go:build !linux

package constname

const (
	CodecName = "constname.other"
	Version   = 1
)
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		m, err := extractFor(t, dir, goos)
		if err == nil {
			t.Fatalf("%s: one build's codec name was recorded as the module's: %v", goos, codecNames(m))
		}
		for _, want := range []string{"name_linux.go", "name_other.go", "CodecName", "constname"} {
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
