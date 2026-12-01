package main

// A file a build constraint selects is refused when it declares a codec
// registration, whether or not it would type-check in the build that selects
// it. The refusal names the file, its constraint and the registration, and no
// manifest is written: a spec read from a build the host does not make is the
// guess the refusal exists to avoid, and the tool never loads that build to
// find out what the file would have said.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// qaTaggedModule writes a module with one registration in an unconstrained file
// and plat as the tagged file the host's build excludes. The tag is not a
// platform tag, so the file is refused whatever host the test runs on.
func qaTaggedModule(t *testing.T, plat string) string {
	t.Helper()
	return writeModule(t, `module example.com/tagged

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
	codec.Register[Common, Event](c, "tagged.common", 1)
	return c
}
`,
		"plat.go": plat,
	})
}

func TestQABuildConstrainedFileThatDoesNotTypeCheckIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, plat, item string
	}{
		{
			"an unresolvable field type",
			`//go:build cairnqa

package events

import "github.com/anyweez/cairn/codec"

type PlatformPath struct {
	Path MissingType ` + "`" + `json:"path"` + "`" + `
}

func (PlatformPath) isEvent() {}

func init() {
	codec.Register[PlatformPath, Event](Codecs(), "tagged.platform", 1)
}
`,
			"tagged.platform",
		},
		{
			"an unresolvable type argument",
			`//go:build cairnqa

package events

import "github.com/anyweez/cairn/codec"

func init() {
	codec.Register[MissingType, Event](Codecs(), "tagged.platform", 1)
}
`,
			"tagged.platform",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := qaTaggedModule(t, tc.plat)
			err := run(dir, "spec.manifest.yaml", "", []string{"./..."})
			if err == nil {
				t.Fatalf("a registration in a file the host's build excludes was accepted instead of reported")
			}
			for _, want := range []string{"plat.go", "//go:build cairnqa", tc.item} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
			if _, statErr := os.Stat(filepath.Join(dir, "spec.manifest.yaml")); !os.IsNotExist(statErr) {
				t.Errorf("a refused extraction wrote a manifest anyway: %v", statErr)
			}
		})
	}
}
