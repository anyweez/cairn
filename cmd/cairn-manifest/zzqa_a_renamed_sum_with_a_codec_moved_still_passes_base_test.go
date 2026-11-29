package main

// -base follows a codec whose sum path was renamed by pairing it with the one
// codec of the same name in the new manifest, provided the base's sum appears
// nowhere in it. That fallback assumes the rename carried every codec of the
// old sum into one new sum. When the same edit also moves one codec to a
// different sum, the old sum still appears nowhere and each moved codec is
// paired on its own, so the check passes even though the sum the entries were
// stored through no longer exists and cannot decode them.
//
// A pure rename puts every codec of the old sum in one new sum; a rename plus a
// move spreads them over more than one. That difference is in the two
// manifests, so the check can tell them apart.

import (
	"path/filepath"
	"strings"
	"testing"
)

const qaRenamedMovedBoth = `package renamedmoved

import "github.com/anyweez/cairn/codec"

type Message interface{ isMessage() }

type Published struct {
	Title string ` + "`json:\"title\"`" + `
}

func (Published) isMessage() {}

type Drafted struct {
	Title string ` + "`json:\"title\"`" + `
}

func (Drafted) isMessage() {}

func Codecs() *codec.Codec[Message] {
	c := codec.New[Message]()
	codec.Register[Published](c, "renamedmoved.published", 1)
	codec.Register[Drafted](c, "renamedmoved.drafted", 1)
	return c
}
`

const qaRenamedMovedAfter = `package renamedmoved

import "github.com/anyweez/cairn/codec"

// The old sum Message is renamed Events, but Published is also moved to Admin:
// an entry stored through Message.published cannot be decoded by either new
// sum's codec as the stream that wrote it.
type Events interface{ isEvent() }

type Admin interface{ isAdmin() }

type Published struct {
	Title string ` + "`json:\"title\"`" + `
}

func (Published) isAdmin() {}

type Drafted struct {
	Title string ` + "`json:\"title\"`" + `
}

func (Drafted) isEvent() {}

func EventCodecs() *codec.Codec[Events] {
	c := codec.New[Events]()
	codec.Register[Drafted](c, "renamedmoved.drafted", 1)
	return c
}

func AdminCodecs() *codec.Codec[Admin] {
	c := codec.New[Admin]()
	codec.Register[Published](c, "renamedmoved.published", 1)
	return c
}
`

func TestQARenamedSumWithACodecMovedFailsTheBaseCheck(t *testing.T) {
	base := writeModule(t, qaMovedSumsGoMod+mustRepoRoot(t)+"\n", map[string]string{
		"events.go": qaRenamedMovedBoth,
	})
	basePath := filepath.Join(base, "before.yaml")
	if err := run(base, "before.yaml", "", []string{"./..."}); err != nil {
		t.Fatalf("writing the base manifest: %v", err)
	}

	after := writeModule(t, qaMovedSumsGoMod+mustRepoRoot(t)+"\n", map[string]string{
		"events.go": qaRenamedMovedAfter,
	})
	err := run(after, "after.yaml", basePath, []string{"./..."})
	if err == nil {
		t.Fatal("renaming the sum and moving one of its codecs to a second sum passed -base, though the sum the entries were stored through no longer exists")
	}
	if !strings.Contains(err.Error(), "renamedmoved.published") {
		t.Errorf("the base check failed for a different reason: %v", err)
	}
}
