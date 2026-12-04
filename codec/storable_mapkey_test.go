package codec_test

import (
	"encoding"
	"errors"
	"testing"
	"time"

	"github.com/anyweez/cairn/codec"
)

// A map key whose Go kind is not a string is rendered by encoding/json through
// the key type's MarshalText, and the bytes it returns become the JSON object
// key. That text can carry what jsonb cannot hold (a NUL) or what json.Marshal
// coerces (invalid UTF-8), so Encode has to check it like any other string.
type renderedKey int

func (k renderedKey) MarshalText() ([]byte, error) {
	if k == 1 {
		return []byte("a\x00b"), nil // a NUL, which jsonb rejects with 22P05
	}
	return []byte("a\xffb"), nil // invalid UTF-8, which json.Marshal rewrites
}

type keyHolder struct {
	M map[renderedKey]string `json:"m"`
}

func (keyHolder) area() int { return 0 }

// A string-kind key whose MarshalText would return text the ledger cannot keep.
// json renders this key from the string and never calls MarshalText, so the
// walk must check the string too, in both directions.
type stringKey string

func (stringKey) MarshalText() ([]byte, error) { return []byte("a\x00b"), nil }

type stringKeyHolder struct {
	M map[stringKey]string `json:"m"`
}

func (stringKeyHolder) area() int { return 0 }

// A key whose MarshalText is storable must still be accepted.
type fineKey int

func (fineKey) MarshalText() ([]byte, error) { return []byte("fine"), nil }

type fineKeyHolder struct {
	M map[fineKey]string `json:"m"`
}

func (fineKeyHolder) area() int { return 0 }

// Encode refuses a map key rendered through MarshalText as text the ledger
// cannot store, rather than storing it and letting Postgres reject it or
// json.Marshal replace bytes the caller sent.
func TestEncodeRefusesAKeyThatIsNotStorable(t *testing.T) {
	c := codec.New[shape]()
	codec.Register[keyHolder](c, "keyHolder", 1)

	for name, key := range map[string]renderedKey{
		"a NUL":         1,
		"invalid UTF-8": 2,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := c.Encode(keyHolder{M: map[renderedKey]string{key: "v"}})
			if err == nil {
				t.Fatal("a map key the ledger cannot store was encoded")
			}
			var notStorable *codec.NotStorableError
			if !errors.As(err, &notStorable) {
				t.Fatalf("got %v, want a NotStorableError", err)
			}
		})
	}
}

// A key rendered through MarshalText is checked against what the ledger can
// keep: storable text passes, and a string-kind key is judged by its string
// because that is what json writes.
func TestEncodeChecksAStorableKeyAsJSONRendersIt(t *testing.T) {
	for name, check := range map[string]func(t *testing.T){
		"a storable MarshalText key is accepted": func(t *testing.T) {
			c := codec.New[shape]()
			codec.Register[fineKeyHolder](c, "fineKeyHolder", 1)
			if _, err := c.Encode(fineKeyHolder{M: map[fineKey]string{1: "v"}}); err != nil {
				t.Fatalf("a storable key was refused: %v", err)
			}
		},
		"a string-kind key is checked as its string, not its MarshalText": func(t *testing.T) {
			c := codec.New[shape]()
			codec.Register[stringKeyHolder](c, "stringKeyHolder", 1)
			if _, err := c.Encode(stringKeyHolder{M: map[stringKey]string{"fine": "v"}}); err != nil {
				t.Fatalf("a storable string key was refused: %v", err)
			}
			if _, err := c.Encode(stringKeyHolder{M: map[stringKey]string{"bad\xff": "v"}}); err == nil {
				t.Fatal("an unstorable string key was encoded")
			}
		},
	} {
		t.Run(name, check)
	}
}

// A key rendered through MarshalText writes whatever text it returns, so two
// distinct keys can write one object name. json.Unmarshal and jsonb both keep
// one member where the map had two, whether the key is a time.Time, a named
// type over one, or any other TextMarshaler.
type collidingTextKey int

func (k collidingTextKey) MarshalText() ([]byte, error) {
	if k == 1 || k == 2 {
		return []byte("one name"), nil
	}
	return []byte{byte('a' + k)}, nil
}

type collidingKeyHolder struct {
	M map[collidingTextKey]int `json:"m"`
}

func (collidingKeyHolder) area() int { return 0 }

type collidingTimeKeyHolder struct {
	M map[time.Time]int `json:"m"`
}

func (collidingTimeKeyHolder) area() int { return 0 }

// collidingKeyMap is a map that is itself the encoded sum value.
type collidingKeyMap map[time.Time]int

func (collidingKeyMap) area() int { return 0 }

// textKeyer is an interface key type json supports: its static type implements
// TextMarshaler, unlike `any`, which json.Marshal refuses outright.
type textKeyer interface{ encoding.TextMarshaler }

// A map whose keys write one JSON name must be refused wherever it sits in the
// value, not only at the top or in a struct field: a map value, a slice or
// interface element, and the sum value itself all reach the same walk.
func TestAMapKeyThatWritesARepeatedJSONNameIsRefused(t *testing.T) {
	at := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
	// The same instant and offset in a differently named zone: distinct Go
	// map keys that write the same RFC 3339 text.
	elsewhere := at.In(time.FixedZone("Elsewhere", 0))
	collidingTimes := map[time.Time]int{at: 1, elsewhere: 2}

	for name, value := range map[string]any{
		"a TextMarshaler key field":         collidingKeyHolder{M: map[collidingTextKey]int{1: 1, 2: 2}},
		"a time.Time key field":             collidingTimeKeyHolder{M: collidingTimes},
		"a map value":                       map[string]map[time.Time]int{"outer": collidingTimes},
		"a slice element":                   []map[time.Time]int{collidingTimes},
		"an interface element":              []any{collidingTimes},
		"a named type over a time.Time key": map[namedTimeKey]int{namedTimeKey(at): 1, namedTimeKey(elsewhere): 2},
		"a pointer to a time.Time key":      map[*time.Time]int{&at: 1, &elsewhere: 2},
		"a TextMarshaler interface key":     map[textKeyer]int{at: 1, elsewhere: 2},
		"the encoded sum value itself":      collidingKeyMap(collidingTimes),
	} {
		t.Run(name, func(t *testing.T) {
			if err := codec.CheckStorable(value); err == nil {
				t.Fatalf("CheckStorable(%v) accepted a map whose two keys write one JSON name, so the entry would keep one member", value)
			}
		})
	}
}

// The refusal names the map's field path, like every other refusal from this
// walk, so errors.As and the ledger's not-storable handling keep working.
func TestACollidingMapKeyRefusalNamesTheField(t *testing.T) {
	err := codec.CheckStorable(collidingKeyHolder{M: map[collidingTextKey]int{1: 1, 2: 2}})
	var notStorable *codec.NotStorableError
	if !errors.As(err, &notStorable) {
		t.Fatalf("got %v, want a NotStorableError", err)
	}
	if notStorable.Path != "value.M" {
		t.Fatalf("path %q, want %q", notStorable.Path, "value.M")
	}
}

// Encode refuses the same map the walk does, including one that is the encoded
// sum value rather than a field of it.
func TestEncodeRefusesAMapWhoseKeysWriteOneJSONName(t *testing.T) {
	at := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
	elsewhere := at.In(time.FixedZone("Elsewhere", 0))

	c := codec.New[shape]()
	codec.Register[collidingKeyMap](c, "collidingKeyMap", 1)
	_, err := c.Encode(collidingKeyMap{at: 1, elsewhere: 2})
	var notStorable *codec.NotStorableError
	if !errors.As(err, &notStorable) {
		t.Fatalf("got %v, want a NotStorableError", err)
	}
}

// Keys that write distinct names are still storable, including several keys of
// one instant at different offsets and keys whose text differs.
func TestMapKeysThatWriteDistinctJSONNamesAreStorable(t *testing.T) {
	at := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
	later := at.Add(time.Second)
	otherOffset := at.In(time.FixedZone("Elsewhere", 60*60))

	for name, value := range map[string]any{
		"one time key":                   map[time.Time]int{at: 1},
		"two instants":                   map[time.Time]int{at: 1, later: 2},
		"one instant at two offsets":     map[time.Time]int{at: 1, otherOffset: 2},
		"a named type over a time key":   map[namedTimeKey]int{namedTimeKey(at): 1, namedTimeKey(later): 2},
		"a pointer to a time key":        map[*time.Time]int{&at: 1, &later: 2},
		"a text key with distinct names": map[collidingTextKey]int{1: 1, 3: 2},
		"a string key":                   map[string]int{"a": 1, "b": 2},
		"an integer key":                 map[int]int{1: 1, 2: 2},
	} {
		t.Run(name, func(t *testing.T) {
			if err := codec.CheckStorable(value); err != nil {
				t.Fatalf("CheckStorable(%v) = %v, want storable", value, err)
			}
		})
	}
}
