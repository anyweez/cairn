package main

// A constrained file can declare a rule through a type alias imported from
// another module. The source still declares a package-level spec.Rule, so the
// manifest cannot be one spec for the module: the constrained-file scan must
// refuse the file. It resolves an alias only in the files it walks under the
// module being read, so an alias that lives in a dependency is invisible and
// the rule is silently omitted on every host.

import (
	"fmt"
	"strings"
	"testing"
)

func TestQARuleBehindAnAliasedTypeFromAnotherModuleIsRefused(t *testing.T) {
	root := mustRepoRoot(t)
	helper := writeModule(t, fmt.Sprintf("module example.com/rulealias\n\ngo 1.26.0\n\nrequire github.com/anyweez/cairn v0.0.0\n\nreplace github.com/anyweez/cairn => %s\n", root), map[string]string{
		"rule.go": `package rulealias

import "github.com/anyweez/cairn/spec"

// Rule is what a package-level rule variable is declared with.
type Rule = spec.Rule
`,
	})
	dir := writeModule(t, fmt.Sprintf(`module example.com/aliasdecl

go 1.26.0

require (
	github.com/anyweez/cairn v0.0.0
	example.com/rulealias v0.0.0
)

replace github.com/anyweez/cairn => %s

replace example.com/rulealias => %s
`, root, helper), map[string]string{
		"rule_other.go": `//go:build !linux

package aliasdecl

import (
	"github.com/anyweez/cairn/spec"
	"example.com/rulealias"
)

var OtherRule = rulealias.Rule{ID: "A1", Kind: spec.Never, Status: spec.Established, Statement: "Only a build that is not Linux has this one."}
`,
	})

	for _, goos := range []string{"linux", "darwin"} {
		t.Setenv("GOOS", goos)
		m, err := Extract(dir, "./...")
		if err == nil {
			t.Fatalf("%s: a rule declared through an alias from another module in a constrained file was omitted instead of refused: rules %v", goos, ruleIDs(m))
		}
		for _, want := range []string{"rule_other.go", "//go:build !linux", "OtherRule"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s: the refusal does not name %q: %v", goos, want, err)
			}
		}
	}
}
