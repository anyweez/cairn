package ledger_test

// A snapshot must hold the state that was snapshotted. queueSnapshot says so
// and the README promises it: "a load returns exactly the state that was
// snapshotted; a state that could not be read back unchanged ... is refused
// with a cairn error when the snapshot is due, rather than stored as
// something else".
//
// The check it runs before writing is codec.CheckStorable (text json.Marshal
// would rewrite, a time its encoding cannot carry) plus a decode of the bytes
// it is about to store. That decode proves the state's type can read the bytes
// at all; it does not prove it reads them back as the same value. A field
// encoding/json cannot see - an unexported field, or one tagged json:"-" - is
// written by neither, so the snapshot stores the state without it, Load
// returns a state the stream never had, and nothing reports it.

import (
	"encoding/json"
	"testing"

	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/ledger"
)

// zzqaHiddenState is a state with a field encoding/json cannot encode: an
// unexported name is invisible to it, and there is no tag that would make it
// visible. Nothing about this state is text json.Marshal would rewrite.
type zzqaHiddenState struct {
	Note string
	kept string
}

// TestASnapshotStateThatCannotBeReadBackUnchangedIsRefused is the
// reproduction. Handle must refuse a state a snapshot cannot return unchanged
// - before writing it, naming the state - or else Load must return the state
// the stream's events fold to. Today it does neither: the message is recorded,
// the snapshot is written without the field, and Load returns a state missing
// it.
func TestASnapshotStateThatCannotBeReadBackUnchangedIsRefused(t *testing.T) {
	t.Parallel()
	state := zzqaHiddenState{Note: "kept", kept: "secret"}
	agg := snapshotEveryMessage(t, "qa-snap-hidden", state)
	want := agg.Decider.Fold(state, []snapEvent{{}})

	// The premise: this state is one the ledger's existing checks accept, so
	// nothing else in this test is refusing it for another reason.
	if err := codec.CheckStorable(state); err != nil {
		t.Fatalf("the ledger already refuses this state, so it is not the case under test: %v", err)
	}
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("the state cannot be marshalled, so it is not the case under test: %v", err)
	}
	var back zzqaHiddenState
	if err := json.Unmarshal(raw, &back); err != nil {
		t.Fatalf("the state's own type cannot read the bytes a snapshot stores, so it is not the case under test: %v", err)
	}
	if back == state {
		t.Fatalf("the JSON round trip already keeps every field (%s), so it is not the case under test", raw)
	}

	if _, err := agg.Handle(ctx, "a", snapMsg{}); err != nil {
		// Refused before the snapshot was written, which is what the README
		// promises. A fix may report it this way.
		return
	}
	loaded, err := agg.Load(ctx, "a")
	if err != nil {
		t.Fatalf("loading the stream the snapshot was just written for: %v", err)
	}
	if loaded.State != want {
		t.Fatalf("Handle returned no error and Load returned %+v, but the state this stream's events fold to is %+v: the snapshot stored a state that cannot be read back unchanged",
			loaded.State, want)
	}
}

// Keep the ledger import used even if the fixture changes shape.
var _ = ledger.Loaded[zzqaHiddenState]{}
