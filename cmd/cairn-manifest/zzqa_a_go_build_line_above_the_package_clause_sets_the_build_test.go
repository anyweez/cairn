package main

// The constraint a file is refused with must be the one the go command applies:
// a "//go:build" line counts anywhere in the leading comment run, including the
// comment group directly above the package clause, while only the legacy
// "// +build" form is separated from the package documentation by a blank line,
// and a legacy line after a block comment is not part of the header at all.
// buildHeader reads the file the way go/build does, so the refusal names the
// build that really selects the file -- and a line that constrains nothing is
// not reported as a constraint.
//
// The same header read decides the refusal itself: a registration in a file
// whose only line is a constraint-shaped string is in the manifest for every
// build, and one whose line is a real constraint is refused. Both cases compare
// fileBuild with go/build's own answer for the file, so a pod can check either.

import (
	"go/build"
	"os"
	"path/filepath"
	"testing"
)

// qaDocBuildFile writes path with src and returns it.
func qaDocBuildFile(t *testing.T, name, src string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestQADocBuildLineIsTheConstraintTheGoCommandApplies holds the recorded
// build to go/build's answer for the file: for every platform the toolchain
// targets, the constraint the refusal names selects the build exactly when the
// go command would build the file in it.
func TestQADocBuildLineIsTheConstraintTheGoCommandApplies(t *testing.T) {
	for _, tc := range []struct {
		name string
		src  string
	}{
		{"a //go:build line directly above the package clause", "//go:build windows\npackage doc\n"},
		{"a legacy +build line after a block comment", "/* Copyright 2026 */\n\n// +build windows\n\npackage doc\n"},
		{"a constraint-shaped line inside a raw string", "package doc\n\nconst s = `\n//go:build windows\n`\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := qaDocBuildFile(t, "platform.go", tc.src)
			recorded := fileBuild(path)
			var wrong []string
			for _, pair := range platformPairs() {
				ctxt := build.Context{GOOS: pair[0], GOARCH: pair[1], Compiler: "gc"}
				built, err := ctxt.MatchFile(filepath.Dir(path), filepath.Base(path))
				if err != nil {
					t.Fatalf("%s/%s: %v", pair[0], pair[1], err)
				}
				if got := qaBuildSelects(t, recorded, pair[0], pair[1]); got != built {
					wrong = append(wrong, pair[0]+"/"+pair[1])
				}
			}
			if len(wrong) > 0 {
				t.Errorf("the tool reads %q for platform.go, which is not the constraint the go command applies on %d of %d platforms", recorded, len(wrong), len(platformPairs()))
			}
		})
	}
}
