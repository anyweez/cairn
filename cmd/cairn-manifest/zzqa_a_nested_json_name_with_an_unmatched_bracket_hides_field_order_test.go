package main

import "testing"

// A JSON name may hold an unmatched bracket: encoding/json's isValidTag allows
// "(" and "[". The manifest renders a nested field as "name: shape" inside its
// parent's shape, and the -base check sorts the members of every struct in that
// entry so a harmless reorder compares equal. canonicalEntry only finds the
// shape when the remainder after a ": " is a whole shape, so a nested key
// holding "(" makes the whole entry ambiguous and canonicalShape compares it
// literally. Reordering the nested struct's fields is then reported as a
// stored-shape change, though both declarations write the same JSON object.
type bracketNestedOrderA struct {
	Meta struct {
		A int `json:"a("`
		B int `json:"b"`
	} `json:"meta"`
}

type bracketNestedOrderB struct {
	Meta struct {
		B int `json:"b"`
		A int `json:"a("`
	} `json:"meta"`
}

func TestANestedJSONNameWithAnUnmatchedBracketDoesNotHideFieldOrder(t *testing.T) {
	declared := loadDeclaredTypes(t)
	old := fields(declared.get(t, "bracketNestedOrderA"))
	now := fields(declared.get(t, "bracketNestedOrderB"))
	if len(old) == 0 || len(now) == 0 {
		t.Fatal("fields() returned no shape for the fixtures")
	}
	problems := Incompatible(
		&Manifest{Codecs: []Codec{{Sum: "example.com/x.Event", Name: "x.bracketed", Version: 1, Fields: old}}},
		&Manifest{Codecs: []Codec{{Sum: "example.com/x.Event", Name: "x.bracketed", Version: 1, Fields: now}}},
	)
	if len(problems) > 0 {
		t.Fatalf("reordering a nested struct's fields behind the JSON key %q was reported as a stored-shape change: %v; the two declarations write the same JSON, so a safe change fails -base", "a(", problems)
	}
}
