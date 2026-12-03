package main

// A registration in a file a build constraint selects is a different spec on
// the platform that file is built for: the type is stored in that platform's
// ledger and not in another's. The manifest states one spec for the module and
// records no build for a stored shape, so the tool must refuse the file rather
// than commit one build's answer -- a manifest that omitted it would let a
// shape change to that type pass -base on the host that does not build it, and
// two hosts' manifests would disagree about which stored types exist.
//
// A constrained file that declares nothing the manifest records is ordinary
// platform code and is not refused.

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// qaPlatformModule writes a module whose registrations are split by GOOS: one
// file registers on every platform, one only on Linux, one on everything else.
func qaPlatformModule(t *testing.T) string {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	files := map[string]string{
		"go.mod": fmt.Sprintf("module example.com/platform\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", root),
		"events.go": `package platform

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Common struct {
	ID string ` + "`json:\"id\"`" + `
}

func (Common) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Common, Event](c, "platform.common", 1)
	return c
}
`,
		"linux.go": `//go:build linux

package platform

import "github.com/anyweez/cairn/codec"

type LinuxPath struct {
	Path string ` + "`json:\"path\"`" + `
}

func (LinuxPath) isEvent() {}

func init() {
	codec.Register[LinuxPath, Event](Codecs(), "platform.linux_path", 1)
}
`,
		"other.go": `//go:build !linux

package platform

import "github.com/anyweez/cairn/codec"

type OtherPath struct {
	Path string ` + "`json:\"path\"`" + `
}

func (OtherPath) isEvent() {}

func init() {
	codec.Register[OtherPath, Event](Codecs(), "platform.other_path", 1)
}
`,
	}
	for name, src := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// extractFor loads dir as a build for goos, which is what a developer on that
// platform gets: the extractor passes no build configuration of its own.
func extractFor(t *testing.T, dir, goos string) (*Manifest, error) {
	t.Helper()
	t.Setenv("GOOS", goos)
	return Extract(dir, "./...")
}

func TestQABuildConstrainedRegistrationsAreRefusedOnEveryHost(t *testing.T) {
	dir := qaPlatformModule(t)

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		m, err := extractFor(t, dir, goos)
		if err == nil {
			t.Fatalf("%s: a registration in a file a build constraint selects was recorded as the module's spec", goos)
		}
		if m != nil {
			t.Errorf("%s: a refused extraction returned a manifest", goos)
		}
		for _, want := range []string{
			"linux.go: //go:build linux", "other.go: //go:build !linux",
			"platform.linux_path", "platform.other_path",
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
