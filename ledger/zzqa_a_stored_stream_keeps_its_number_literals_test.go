package ledger_test

import (
	"encoding/json"
	"testing"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// A stored type may carry a number literal verbatim: a json.Number written with
// an exponent reaches the decider as it was sent, because the ledger encodes the
// caller's message, decodes that envelope back in Go, and decides on it. It does
// not survive the column the entry keeps it in: cairn.entries.message and
// cairn.entries.events are jsonb, and jsonb re-serialises a number, so 1e2 is
// stored as 100.
//
// So the state the decider produced and the state the stored stream folds to are
// different, and Verify re-decides a message the caller never sent. Nothing
// reports it: spectest's D6 round-trips through encoding/json, never through the
// column.
//
// The reproduction records one message that carries json.Number("1e2"), then
// reads the stream back from the database.

type qaNumberState struct {
	N json.Number `json:"n"`
}

type qaNumberMsg struct {
	N json.Number `json:"n"`
}

type qaNumberResult struct{}

type qaNumberEvent struct {
	N json.Number `json:"n"`
}

type qaNumberEffect struct{}

func qaNumberAggregate(t *testing.T) *ledger.Aggregate[qaNumberState, qaNumberMsg, qaNumberResult, qaNumberEvent, qaNumberEffect] {
	t.Helper()
	msgs := codec.New[qaNumberMsg]()
	codec.Register[qaNumberMsg](msgs, "qa.number", 1)
	results := codec.New[qaNumberResult]()
	codec.Register[qaNumberResult](results, "qa.number_result", 1)
	events := codec.New[qaNumberEvent]()
	codec.Register[qaNumberEvent](events, "qa.number_event", 1)
	effects := codec.New[qaNumberEffect]()
	codec.Register[qaNumberEffect](effects, "qa.number_effect", 1)
	return &ledger.Aggregate[qaNumberState, qaNumberMsg, qaNumberResult, qaNumberEvent, qaNumberEffect]{
		Store:  ledgertest.NewStore(t, ledger.RequireActor(false)),
		Kind:   "qa-number",
		Codecs: &codec.Set[qaNumberMsg, qaNumberResult, qaNumberEvent, qaNumberEffect]{Messages: msgs, Results: results, Events: events, Effects: effects},
		Decider: cairn.Decider[qaNumberState, qaNumberMsg, qaNumberResult, qaNumberEvent, qaNumberEffect]{
			Initial: func() qaNumberState { return qaNumberState{} },
			Decide: func(_ qaNumberState, m qaNumberMsg) cairn.Decision[qaNumberResult, qaNumberEvent, qaNumberEffect] {
				return cairn.Accept[qaNumberResult, qaNumberEvent, qaNumberEffect](
					qaNumberResult{}, []qaNumberEvent{{N: m.N}})
			},
			Evolve: func(s qaNumberState, e qaNumberEvent) qaNumberState {
				s.N = e.N
				return s
			},
		},
	}
}

func TestQAAStoredStreamKeepsTheNumberLiteralItWasSent(t *testing.T) {
	t.Parallel()
	agg := qaNumberAggregate(t)
	const literal = json.Number("1e2")

	if _, err := agg.Handle(ctx, "a", qaNumberMsg{N: literal}); err != nil {
		t.Fatal(err)
	}

	// The message and the event an entry stores are what a replay and Verify
	// read back, so they must be the values the caller and the decider gave.
	entries, _, err := agg.Store.ReadAll(ctx, ledger.Cursor{}, 10, "qa-number")
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	stored, err := agg.Codecs.Messages.Decode(entries[0].Message)
	if err != nil {
		t.Fatal(err)
	}
	if stored.N != literal {
		t.Errorf("the stored message carries %q, but the caller sent %q", stored.N, literal)
	}
	storedEvents, err := agg.Codecs.Events.DecodeAll(entries[0].Events)
	if err != nil {
		t.Fatal(err)
	}
	if len(storedEvents) != 1 || storedEvents[0].N != literal {
		t.Errorf("the stored events carry %+v, but the decider emitted %q", storedEvents, literal)
	}

	// The stream's state, folded from what the database holds, is the state the
	// decider produced.
	loaded, err := agg.Load(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	if loaded.State.N != literal {
		t.Errorf("the stream loads to %q, but the decider produced %q", loaded.State.N, literal)
	}
}
