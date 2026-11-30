package main

// encoding/json writes an integer map key as its decimal string, so
// map[int]int and map[int64]int produce the same JSON object and an entry
// stored under one decodes unchanged under the other. The manifest renders
// the key's Go type instead, so widening the key changes the recorded shape
// and -base reports a wire-format break that did not happen.
//
// This is the false-positive direction: every entry stays readable, but a PR
// that cannot affect stored data fails the stored-type check and a person has
// to clear it by hand.

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
)

const qaMapKeyModule = `package mapkey

import "github.com/anyweez/cairn/codec"

type Event interface{ isEvent() }

type Wide struct {
	Counts map[%s]int ` + "`json:\"counts\"`" + `
}

func (Wide) isEvent() {}

func Codecs() *codec.Codec[Event] {
	c := codec.New[Event]()
	codec.Register[Wide](c, "mapkey.wide", 1)
	return c
}
`

func qaWriteMapKeyModule(t *testing.T, key string) string {
	t.Helper()
	return writeModule(t, `module example.com/mapkey

go 1.26.0

require github.com/anyweez/cairn v0.0.0

replace github.com/anyweez/cairn => `+mustRepoRoot(t)+`
`, map[string]string{
		"events.go": fmt.Sprintf(qaMapKeyModule, key),
	})
}

func TestQAAnIntegerMapKeyWidenedIsNotAnIncompatibleChange(t *testing.T) {
	// What encoding/json writes for both key types: the same object.
	before, err := json.Marshal(struct {
		Counts map[int]int `json:"counts"`
	}{map[int]int{1: 2}})
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(struct {
		Counts map[int64]int `json:"counts"`
	}{map[int64]int{1: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("the fixture does not exercise equal wire formats: %s vs %s", before, after)
	}

	oldDir := qaWriteMapKeyModule(t, "int")
	if err := run(oldDir, "before.yaml", "", []string{"./..."}); err != nil {
		t.Fatalf("writing the base manifest: %v", err)
	}
	base := filepath.Join(oldDir, "before.yaml")

	newDir := qaWriteMapKeyModule(t, "int64")
	if err := run(newDir, "after.yaml", base, []string{"./..."}); err != nil {
		t.Fatalf("widening an integer map key was reported as an incompatible stored-type change: %v", err)
	}
}
