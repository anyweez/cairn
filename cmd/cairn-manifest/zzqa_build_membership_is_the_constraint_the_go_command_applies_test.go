package main

// The constraint a file is refused with must be the constraint the go command
// applies to it. A file constrained by more than one legacy "// +build" line is
// ANDed by the go command, and a constraint-shaped line inside a raw string is
// in no header at all: reading only the first line, or the first line that
// parses anywhere in the file, names the wrong build in the refusal -- and
// reports a file as constrained when it is built everywhere.

import (
	"fmt"
	"go/build"
	"os"
	"path/filepath"
	"testing"
)

// qaBuildSelects reports whether the recorded constraint selects the build
// goos/goarch describes. An empty constraint is every build. go/build answers
// it from a file carrying the recorded constraint, so the comparison is with
// the go command's own rule rather than a copy of it.
func qaBuildSelects(t *testing.T, recorded, goos, goarch string) bool {
	t.Helper()
	src := "package probe\n"
	if recorded != "" {
		src = "//go:build " + recorded + "\n\n" + src
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "probe.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	ctxt := build.Context{GOOS: goos, GOARCH: goarch, Compiler: "gc"}
	built, err := ctxt.MatchFile(dir, "probe.go")
	if err != nil {
		t.Fatalf("the constraint this tool reads back is not one go/build accepts: %q: %v", recorded, err)
	}
	return built
}

// TestQABuildMembershipIsTheConstraintTheGoCommandApplies holds the constraint
// to go/build's answer for the file: for every platform the toolchain targets,
// it selects the build exactly when the go command would build the file in it.
func TestQABuildMembershipIsTheConstraintTheGoCommandApplies(t *testing.T) {
	for _, tc := range []struct {
		name, src string
	}{
		{"two legacy +build lines the go command ANDs", "// +build linux\n// +build amd64\n\npackage legacy\n"},
		{"a build line inside a raw string, not the header", "package legacy\n\nconst s = `\n//go:build linux\n`\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "platform.go")
			if err := os.WriteFile(path, []byte(tc.src), 0o644); err != nil {
				t.Fatal(err)
			}
			recorded := fileBuild(path)
			var wrong []string
			for _, pair := range platformPairs() {
				ctxt := build.Context{GOOS: pair[0], GOARCH: pair[1], Compiler: "gc"}
				built, err := ctxt.MatchFile(filepath.Dir(path), filepath.Base(path))
				if err != nil {
					t.Fatalf("%s/%s: %v", pair[0], pair[1], err)
				}
				if got := qaBuildSelects(t, recorded, pair[0], pair[1]); got != built {
					wrong = append(wrong, fmt.Sprintf("%s/%s: the tool says registered = %t, the go command builds the file = %t", pair[0], pair[1], got, built))
				}
			}
			if len(wrong) > 0 {
				t.Errorf("the tool reads %q for platform.go, which is not the constraint the go command applies on %d of %d platforms:\n  %v", recorded, len(wrong), len(platformPairs()), wrong)
			}
		})
	}
}
