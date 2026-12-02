package main

// omitzero omits a value when its IsZero method reports zero. Adding that
// method to a type used by an omitzero field therefore changes what
// encoding/json writes, but the method is not part of the rendered shape: the
// two inner structs below render as the same inline fields, so -base sees no
// change and accepts the new wire format at the same version.

import (
	"encoding/json"
	"testing"
)

type qaIsZeroInnerBefore struct {
	X int `json:"x"`
}

type qaIsZeroInnerAfter struct {
	X int `json:"x"`
}

func (qaIsZeroInnerAfter) IsZero() bool { return true }

type qaIsZeroBefore struct {
	A qaIsZeroInnerBefore `json:"a,omitzero"`
}

type qaIsZeroAfter struct {
	A qaIsZeroInnerAfter `json:"a,omitzero"`
}

func TestQAAnOmitzeroTypesIsZeroMethodIsPartOfTheStoredShape(t *testing.T) {
	before, err := json.Marshal(qaIsZeroBefore{A: qaIsZeroInnerBefore{X: 1}})
	if err != nil {
		t.Fatal(err)
	}
	after, err := json.Marshal(qaIsZeroAfter{A: qaIsZeroInnerAfter{X: 1}})
	if err != nil {
		t.Fatal(err)
	}
	if string(before) == string(after) {
		t.Fatalf("adding IsZero did not change the stored JSON (%s both times), so this fixture does not exercise the difference", before)
	}

	declared := loadDeclaredTypes(t)
	beforeFields := fields(declared.get(t, "qaIsZeroBefore"))
	afterFields := fields(declared.get(t, "qaIsZeroAfter"))
	old := &Manifest{Codecs: []Codec{{
		Sum:     "example.com/qaIsZero.Event",
		Name:    "qaIsZero.changed",
		Version: 1,
		Fields:  beforeFields,
	}}}
	now := &Manifest{Codecs: []Codec{{
		Sum:     "example.com/qaIsZero.Event",
		Name:    "qaIsZero.changed",
		Version: 1,
		Fields:  afterFields,
	}}}
	// The promise: adding the method changes what is stored, and -base rejects
	// it at the unchanged version. Checking Incompatible rather than only the
	// rendering keeps a comparison that stopped reading the marker from passing
	// this test.
	if problems := Incompatible(old, now); len(problems) == 0 {
		t.Fatalf("adding IsZero to the omitzero field's type changed the stored JSON from %s to %s, but the manifest renders the field as %q before and %q after and Incompatible reports no change", before, after, beforeFields, afterFields)
	}
}
