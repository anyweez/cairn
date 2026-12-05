package codec_test

// A type defined over time.Time is ordinary Go for a timestamp with an
// application's own name: `type CreatedAt time.Time`. If it declares no methods
// of its own it inherits none of time.Time's, so encoding/json sees a struct
// whose only fields are time.Time's unexported ones and writes `{}`. Decoding
// that leaves the zero time, so the value the caller sent is gone.
//
// codec.CheckStorable is documented as reporting whether a value "can be
// stored in the ledger and read back unchanged", and its time rule already
// recognises "a named type whose underlying type is time.Time"
// (codec.carriedTime). A value of such a type is checked here: Encode either
// refuses it as not storable, or the decoded value is the instant that was
// sent. Today it does neither — Encode succeeds with `{}` and Decode returns
// the zero time — so a message carrying it is recorded as an instant the
// caller never sent, silently, and a replay sees a different one.

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/anyweez/cairn/codec"
)

// zzqaMethodlessTime is a named time with no methods, so it has no JSON
// encoding of its own and does not inherit time.Time's.
type zzqaMethodlessTime time.Time

type zzqaMethodlessTimeHolder struct {
	At zzqaMethodlessTime `json:"at"`
}

func (zzqaMethodlessTimeHolder) area() int { return 0 }

func TestANamedTimeWithNoMethodsIsNotStoredAsAnEmptyObject(t *testing.T) {
	at := zzqaMethodlessTime(time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC))

	// The premise: encoding/json alone drops the value, so there is something
	// for the codec to refuse.
	data, err := json.Marshal(zzqaMethodlessTimeHolder{At: at})
	if err != nil {
		t.Fatalf("encoding/json refuses the value; nothing to refuse here: %v", err)
	}
	var plain zzqaMethodlessTimeHolder
	if err := json.Unmarshal(data, &plain); err != nil {
		t.Fatalf("encoding/json writes %s, which it cannot read back: %v", data, err)
	}
	if !time.Time(plain.At).Equal(time.Time(at)) {
		t.Logf("encoding/json stores %s as %s: the value does not survive JSON", data, time.Time(plain.At))
	}

	c := codec.New[shape]()
	codec.Register[zzqaMethodlessTimeHolder](c, "zzqaMethodlessTimeHolder", 1)

	env, err := c.Encode(zzqaMethodlessTimeHolder{At: at})
	if err != nil {
		var notStorable *codec.NotStorableError
		if !errors.As(err, &notStorable) {
			t.Fatalf("Encode refused with %v, want a NotStorableError", err)
		}
		return
	}
	decoded, err := c.Decode(env)
	if err != nil {
		t.Fatalf("decoding: %v", err)
	}
	back := decoded.(zzqaMethodlessTimeHolder)
	if !time.Time(back.At).Equal(time.Time(at)) {
		t.Fatalf("Encode accepted the message as %s and Decode returned %s, so the ledger would hold an instant the caller never sent",
			env.Data, time.Time(back.At))
	}
	if !codec.EqualRoundTripped(zzqaMethodlessTimeHolder{At: at}, back) {
		t.Fatalf("the decoded value is not the value sent: %v came back as %v",
			zzqaMethodlessTimeHolder{At: at}, back)
	}
}

// The walk reaches a methodless time through a slice element, a map value and a
// pointer as well as a struct field, and encoding/json drops the instant in
// each. Every shape is refused, and the refusal names where the value is.
func TestANamedTimeWithNoMethodsIsRefusedWhereverTheWalkReachesIt(t *testing.T) {
	at := zzqaMethodlessTime(time.Date(2026, time.March, 4, 5, 6, 7, 0, time.UTC))

	shapes := []struct {
		name  string
		path  string
		value any
	}{
		{"struct field", "value.At", zzqaMethodlessTimeHolder{At: at}},
		{"slice of holders", "value[0].At", []zzqaMethodlessTimeHolder{{At: at}}},
		{"map of holders", "value[at].At", map[string]zzqaMethodlessTimeHolder{"at": {At: at}}},
		{"slice element", "value[0]", []zzqaMethodlessTime{at}},
		{"map value", "value[at]", map[string]zzqaMethodlessTime{"at": at}},
		{"interface value", "value[at]", map[string]any{"at": at}},
		{"pointer", "value", &at},
		{"pointer field", "value.At", &zzqaMethodlessTimeHolder{At: at}},
	}
	for _, s := range shapes {
		t.Run(s.name, func(t *testing.T) {
			err := codec.CheckStorable(s.value)
			var notStorable *codec.NotStorableError
			if !errors.As(err, &notStorable) {
				t.Fatalf("CheckStorable(%T) = %v, want a NotStorableError", s.value, err)
			}
			if notStorable.Path != s.path {
				t.Fatalf("path %q, want %q", notStorable.Path, s.path)
			}
			if !strings.Contains(notStorable.Why, "zzqaMethodlessTime") {
				t.Fatalf("the refusal %q does not name the type json drops", notStorable.Why)
			}
		})
	}
}
