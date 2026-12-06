package main

// A rule or table built through a generic helper is still a rule or table: the
// extractor records it from the variable's type where the file is read, and an
// unconstrained file holding one is refused for not being a direct spec.Rule
// literal or fsm.New call. The constrained-file scan classifies a variable from
// the declared type of the call it makes, and a generic helper's declared type
// is its own type parameter, so the file is recognised as neither. It is then
// refused on no host, and the table is silently missing from every manifest
// instead of the tree being refused.

import (
	"fmt"
	"strings"
	"testing"
)

func TestQAAHelperBuiltTableInAConstrainedFileIsRefused(t *testing.T) {
	dir := writeModule(t, fmt.Sprintf("module example.com/genericdecl\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", mustRepoRoot(t)), map[string]string{
		"helpers.go": `package genericdecl

// must is the small identity helper a package writes once to keep a
// declaration tidy. Its result type is its type parameter, not the type the
// caller supplies.
func must[T any](v T) T { return v }
`,
		"events.go": `package genericdecl

type State string

const (
	Start State = "start"
	End   State = "end"
)
`,
		"lifecycle_other.go": `//go:build !linux

package genericdecl

import (
	"github.com/anyweez/cairn/blocks/fsm"
	"github.com/anyweez/cairn/spec"
)

var Lifecycle = must(fsm.New(
	fsm.Edge[State, string]{From: Start, On: "go", To: End},
))

var OtherRule = must(spec.Rule{ID: "L1", Kind: spec.Never, Status: spec.Established, Statement: "Only a build that is not Linux has this one."})
`,
	})

	for _, goos := range []string{"linux", "darwin"} {
		t.Run(goos, func(t *testing.T) {
			t.Setenv("GOOS", goos)
			m, err := Extract(dir, "./...")
			if err == nil {
				var tables []string
				for _, table := range m.Tables {
					tables = append(tables, table.Name)
				}
				t.Fatalf("a rule and a table built through a generic helper in a constrained file were omitted from the manifest instead of refused: rules %v, tables %v", ruleIDs(m), tables)
			}
			for _, want := range []string{"lifecycle_other.go", "//go:build !linux", "Lifecycle", "OtherRule"} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not name %q: %v", want, err)
				}
			}
		})
	}
}
