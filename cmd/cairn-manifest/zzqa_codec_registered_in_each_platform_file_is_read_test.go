package main

// A module may declare a stored type in one file per platform: the type and its
// codec.Register call live together in event_linux.go and event_windows.go, and
// each build sees exactly one of them. `go build ./...` and `go vet ./...`
// accept the module on either platform.
//
// The manifest states one spec for the whole module and records no build for a
// stored shape, so the two registrations cannot both be stated as one entry and
// neither may be the module's: the extractor refuses both files, naming each
// constraint and the codec, and refuses identically on either host.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestQACodecRegisteredInEachPlatformFileIsRead(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	gomod := fmt.Sprintf("module example.com/dupb\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", root)
	shared := `package dupb

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

func Codecs() *codec.Codec[Event] { return codecs }

var codecs = codec.New[Event]()
`
	platform := func(build string) string {
		return "//go:build " + build + "\n\n" + `package dupb

import "github.com/anyweez/cairn/codec"

type Created struct {
	Path string ` + "`json:\"path\"`" + `
}

func (Created) isEvent() {}

func init() {
	codec.Register[Created, Event](Codecs(), "platform.created", 1)
}
`
	}
	for name, src := range map[string]string{
		"go.mod":           gomod,
		"events.go":        shared,
		"event_linux.go":   platform("linux"),
		"event_windows.go": platform("windows"),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		_, err := extractFor(t, dir, goos)
		if err == nil {
			t.Fatalf("%s: one platform's registration was recorded as the module's", goos)
		}
		for _, want := range []string{
			"event_linux.go: //go:build linux", "event_windows.go: //go:build windows",
			"platform.created",
		} {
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
