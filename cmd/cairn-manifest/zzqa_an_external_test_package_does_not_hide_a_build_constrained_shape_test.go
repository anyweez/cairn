package main

// A package directory that holds an external test package -- `package x_test`
// beside `package x` -- is ordinary Go, and it must not change what the
// manifest says about the package. A stored type whose declaration is split by
// a build constraint has one JSON shape on the build that selects the file and
// another everywhere else, so the README's promise that "a tree therefore
// produces the same manifest on every host" depends on the constrained-file
// scan finding that declaration in the directory.
//
// Either answer the extractor gives for a value it cannot state module-wide is
// acceptable -- one manifest on every host, or a refusal naming the
// declaration -- but two manifests for one tree is not: the committed file is
// stale on the other host, and -base reads the difference the way it reads a
// stored type that was reshaped.

import (
	"bytes"
	"fmt"
	"strings"
	"testing"
)

func TestZZQAAnExternalTestPackageDoesNotHideABuildConstrainedShape(t *testing.T) {
	dir := writeModule(t, fmt.Sprintf("module example.com/extpkg\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", mustRepoRoot(t)), map[string]string{
		"events.go": `package extpkg

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Recorded struct {
	Meta Meta ` + "`json:\"meta\"`" + `
}

func (Recorded) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Recorded](c, "extpkg.recorded", 1)
	return c
}
`,
		"meta_linux.go": `//go:build linux

package extpkg

type Meta struct {
	Linux string ` + "`json:\"linux\"`" + `
}
`,
		"meta_other.go": `//go:build !linux

package extpkg

type Meta struct {
	Other string ` + "`json:\"other\"`" + `
}
`,
		// The external test package alone. It declares nothing the manifest
		// records; its presence in the directory is the whole fixture.
		"events_test.go": `package extpkg_test

import "testing"

func TestNothing(t *testing.T) {}
`,
	})

	extract := func(goos string) ([]byte, error) {
		t.Helper()
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err != nil {
			return nil, err
		}
		data, err := encode(m)
		if err != nil {
			t.Fatal(err)
		}
		return data, nil
	}

	linux, linuxErr := extract("linux")
	darwin, darwinErr := extract("darwin")
	if linuxErr != nil || darwinErr != nil {
		// The declaration is the build's, so the tool refuses the tree rather
		// than commit one host's shape. Both hosts must say so, naming the
		// declarations.
		if linuxErr == nil || darwinErr == nil {
			t.Fatalf("one host refused the tree and the other wrote a manifest: linux %v, darwin %v", linuxErr, darwinErr)
		}
		for _, want := range []string{"meta_linux.go", "meta_other.go", "Meta", "extpkg.recorded"} {
			if !strings.Contains(darwinErr.Error(), want) {
				t.Errorf("the refusal does not name %q: %v", want, darwinErr)
			}
		}
		if linuxErr.Error() != darwinErr.Error() {
			t.Errorf("the same tree is refused differently on each host:\n%s\n---\n%s", linuxErr, darwinErr)
		}
		return
	}
	if !bytes.Equal(linux, darwin) {
		t.Fatalf("one source tree produced two manifests, one per host, and both runs exited 0:\n--- linux\n%s\n--- darwin\n%s", linux, darwin)
	}
}
