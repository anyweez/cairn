package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A table can be declared once, in an unconstrained file, with its edge values
// named by constants declared once per platform. Every build then has a table,
// but not the same one. A table records no build in the manifest, so the tool
// refuses the files that declare the constants, naming them and the table's
// edges they decide; recording the host's table would make one source tree
// produce two manifests and let a change on the other platform pass review
// unseen.
func TestATableWhoseEdgesComeFromPlatformConstantsDoesNotProduceTwoManifests(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := writeModule(t, fmt.Sprintf("module example.com/platformtable\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", root), map[string]string{
		"lifecycle.go": `package platformtable

import "github.com/anyweez/cairn/blocks/fsm"

var Lifecycle = fsm.New(
	fsm.Edge[State, string]{From: Start, On: "go", To: End},
)
`,
		"state_linux.go": `//go:build linux

package platformtable

type State string

const (
	Start State = "linux-start"
	End   State = "linux-end"
)
`,
		"state_other.go": `//go:build !linux

package platformtable

type State string

const (
	Start State = "other-start"
	End   State = "other-end"
)
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		_, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: one platform's table was recorded as the module's", goos)
		}
		for _, want := range []string{"state_linux.go", "state_other.go", "Start", "example.com/platformtable.Lifecycle"} {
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
