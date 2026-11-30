package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// A table can be declared once, in an unconstrained file, with its edge values
// named by constants declared once per platform. Every build then has a table,
// but not the same one. A table records no build in the manifest, so the tool
// has to state the module's table or refuse; writing the host's table makes one
// source tree produce two manifests and lets a change on the other platform
// pass review unseen.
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

	var manifests [][]byte
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err != nil {
			// Refusing is the other acceptable answer: no manifest is written
			// that silently states one platform's table for the whole module.
			if !strings.Contains(err.Error(), "state_linux.go") && !strings.Contains(err.Error(), "state_other.go") {
				t.Fatalf("extracting for %s refused without naming a platform file: %v", goos, err)
			}
			return
		}
		b, err := encode(m)
		if err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, b)
	}
	if !bytes.Equal(manifests[0], manifests[1]) {
		t.Fatalf("one source tree produced two manifests:\n--- linux\n%s\n--- darwin\n%s", manifests[0], manifests[1])
	}
}
