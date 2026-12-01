package main

// A feature-tagged file that registers a stored type is a registration only
// some builds have. The manifest states one spec for the module and records no
// build for a stored shape, so the file is refused with the tag it carries:
// recording it as the module's would make the committed manifest claim a type
// no host's build stores, and dropping it would leave a type -base cannot see
// removed. A module with an ordinary tag beside a spec-free file is not
// affected, which TestAConstrainedFileThatHoldsNoSpecIsNotRefused holds.

import (
	"strings"
	"testing"
)

func TestQABuildPastTheSearchBudgetIsStillRead(t *testing.T) {
	dir := writeModule(t, `module example.com/budget

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": `package events

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Common struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Common) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Common, Event](c, "budget.common", 1)
	return c
}
`,
		"a_use.go": `//go:build cairnqa

package events

import "github.com/anyweez/cairn/codec"

type Tagged struct {
	Path string ` + "`json:\"path\"`" + `
}

func (Tagged) isEvent() {}

func init() {
	codec.Register[Tagged, Event](Codecs(), "budget.tagged", 1)
}
`,
		"bsd.go": `//go:build cairnqa && freebsd

package events

const BSDOnly = 1
`,
	})

	_, err := Extract(dir, "./...")
	if err == nil {
		t.Fatalf("a registration in a file only a tagged build selects was recorded as the module's spec")
	}
	for _, want := range []string{"a_use.go", "//go:build cairnqa", "budget.tagged"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}
