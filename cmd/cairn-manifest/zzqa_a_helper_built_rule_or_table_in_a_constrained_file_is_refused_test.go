package main

// A rule or table built by a helper call is a rule or table: the extractor
// records it through the declared type of the variable, so a file a build
// constraint selects that holds one is a different spec on each build. The
// constrained-file scan classifies a variable only from a literal or a direct
// fsm.New call, so it misses the helper form and one host writes a manifest
// that omits the declaration while the other refuses the tree.

import (
	"fmt"
	"strings"
	"testing"
)

func TestQAAHelperBuiltRuleOrTableInAConstrainedFileIsRefused(t *testing.T) {
	dir := writeModule(t, fmt.Sprintf("module example.com/helperdecl\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", mustRepoRoot(t)), map[string]string{
		"events.go": `package helperdecl

import (
	"github.com/anyweez/cairn/blocks/fsm"
	"github.com/anyweez/cairn/spec"
)

type State string

const (
	Start State = "start"
	End   State = "end"
)

var CommonRule = spec.Rule{ID: "C1", Kind: spec.Can, Status: spec.Proposed, Statement: "Every build has this one."}

func makeRule() spec.Rule {
	return spec.Rule{ID: "L1", Kind: spec.Never, Status: spec.Established, Statement: "Only a build that is not Linux has this one."}
}

func makeTable() fsm.Table[State, string] {
	return fsm.New(fsm.Edge[State, string]{From: Start, On: "go", To: End})
}
`,
		"rule_other.go": `//go:build !linux

package helperdecl

var OtherRule = makeRule()

var Lifecycle = makeTable()
`,
	})

	var msgs []string
	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a rule and a table built by a helper in a constrained file were omitted from the manifest instead of refused: rules %v, tables %v", goos, ruleIDs(m), tableNames(m))
		}
		for _, want := range []string{"rule_other.go", "//go:build !linux", "OtherRule", "Lifecycle"} {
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

func tableNames(m *Manifest) []string {
	names := make([]string, 0, len(m.Tables))
	for _, table := range m.Tables {
		names = append(names, table.Name)
	}
	return names
}
