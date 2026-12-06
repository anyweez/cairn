package main

// A rule declared in a build-constrained file must be refused with the file
// and its constraint, because the manifest states one spec for the module and
// records no build for a rule. The constrained-file scan follows a helper
// declared in the same module, but a helper in another module is not in its
// declaration index, so the rule is neither recorded nor refused: the tool
// exits 0 with a manifest that says the module has no such rule.

import (
	"strings"
	"testing"
)

func TestQAManifestRefusesARuleBuiltByAnImportedHelper(t *testing.T) {
	root := mustRepoRoot(t)
	helper := writeModule(t, `module example.com/helper

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+root+`
`, map[string]string{
		"rule/rule.go": `package rule

import "github.com/anyweez/cairn/spec"

func New() spec.Rule {
	return spec.Rule{ID: "H1", Kind: spec.Never, Status: spec.Established, Statement: "A helper declares this."}
}
`,
	})
	dir := writeModule(t, `module example.com/app

go 1.26.0

require (
	example.com/helper v0.0.0
	github.com/anyweez/cairn v0.0.0
)

replace example.com/helper => `+helper+`

replace github.com/anyweez/cairn => `+root+`
`, map[string]string{
		"base.go": `package app
`,
		"tagged.go": `//go:build cairnqa

package app

import "example.com/helper/rule"

var FromHelper = rule.New()
`,
	})

	_, err := Extract(dir, "./...")
	if err == nil {
		t.Fatalf("a rule declared in tagged.go was neither recorded nor refused; the manifest says the module declares no such rule")
	}
	for _, want := range []string{"tagged.go", "//go:build cairnqa"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal does not name %q: %v", want, err)
		}
	}
}
