package codec_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/anyweez/cairn/codec"
)

// zzqaCollidingKeyMap keys a map by a time.Time. encoding/json writes such a
// key through time.Time's TextMarshaler, so two keys at the same instant and
// the same offset write the same RFC 3339 text whatever zone name they came
// from, and the object they encode has one key where the Go map had two.
type zzqaCollidingKeyMap struct {
	M map[time.Time]int `json:"m"`
}

func (zzqaCollidingKeyMap) area() int { return 0 }

// A map whose two keys render as one JSON object key must not be stored as a
// map with one entry: Encode either refuses it, like text jsonb cannot keep,
// or the decoded map still holds both entries. Today CheckStorable accepts it
// and the round trip quietly keeps one of the two values, so the entry no
// longer says what the caller sent and which value survives is encoding/json's
// business rather than the caller's.
func TestAMapWithTwoKeysOfOneJSONNameIsRefused(t *testing.T) {
	at := time.Date(2024, time.March, 1, 12, 0, 0, 0, time.UTC)
	// The same instant and the same offset in a zone with a different name.
	// time.Time equality for a map key is Go's ==, which compares the
	// *Location, so these are two distinct entries.
	elsewhere := at.In(time.FixedZone("Elsewhere", 0))
	if at == elsewhere {
		t.Fatal("the two keys must be distinct Go map keys")
	}
	first, err := json.Marshal(at)
	if err != nil {
		t.Fatal(err)
	}
	second, err := json.Marshal(elsewhere)
	if err != nil {
		t.Fatal(err)
	}
	if string(first) != string(second) {
		t.Fatalf("the two keys write different JSON (%s, %s); nothing collides to refuse", first, second)
	}

	v := zzqaCollidingKeyMap{M: map[time.Time]int{at: 1, elsewhere: 2}}
	if len(v.M) != 2 {
		t.Fatalf("the value has %d entries, want 2", len(v.M))
	}

	c := codec.New[shape]()
	codec.Register[zzqaCollidingKeyMap](c, "zzqaCollidingKeyMap", 1)

	if err := codec.CheckStorable(v); err != nil {
		// Refusing it is the other way the caller keeps both entries: nothing
		// is stored under one key.
		return
	}
	env, err := c.Encode(v)
	if err != nil {
		// Encode refusing it is the same answer.
		return
	}
	back, err := c.Decode(env)
	if err != nil {
		t.Fatalf("decoding the accepted envelope: %v", err)
	}
	if got := len(back.(zzqaCollidingKeyMap).M); got != 2 {
		t.Fatalf("CheckStorable and Encode accepted a map of two keys that both write %s, so the round trip kept %d of its 2 entries (%s); one caller-sent entry is lost and the other is chosen by encoding/json",
			first, got, env.Data)
	}
}
