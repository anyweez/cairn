package ledger_test

import (
	"context"
	"encoding/json"
	"math"
	"reflect"
	"testing"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

type zzqaDeliveredEffect interface{ isZZQADeliveredEffect() }

// zzqaDeliveredEffectValue carries the three shapes jsonb rewrites: opaque JSON
// bytes, a number's own text, and the sign of zero.
type zzqaDeliveredEffectValue struct {
	Raw json.RawMessage `json:"raw"`
	Num json.Number     `json:"num"`
	Neg float64         `json:"neg"`
}

func (zzqaDeliveredEffectValue) isZZQADeliveredEffect() {}

// An effect is written to cairn.outbox.effect, a jsonb column, and the
// dispatcher decodes it from there before handing it to the handler. jsonb
// parses the envelope and re-serialises it, reordering object keys and
// rewriting numbers (1e2 becomes 100, -0 becomes 0). So the handler is given an
// effect different from the one the decider returned, with no error anywhere,
// and a handler that hashes or parses the payload, compares the number as text
// or branches on math.Signbit acts on something the decision never emitted.
//
// The effect is returned by a decider that accepts every message, so the value
// the dispatcher hands over is compared with the exact value Decide produced.
func TestAnEffectHandlerGetsTheEffectTheDeciderReturned(t *testing.T) {
	store := ledgertest.NewStore(t, ledger.RequireActor(false))

	messages := codec.New[msg]()
	codec.Register[add](messages, "add", 1)
	results := codec.New[int]()
	codec.Register[int](results, "total", 1)
	events := codec.New[event]()
	codec.Register[added](events, "added", 1)
	effects := codec.New[zzqaDeliveredEffect]()
	codec.Register[zzqaDeliveredEffectValue](effects, "zzqa_effect", 1)

	want := zzqaDeliveredEffectValue{
		Raw: json.RawMessage(`{"b":2,"a":1}`),
		Num: json.Number("1e2"),
		Neg: math.Copysign(0, -1),
	}
	decider := cairn.Decider[counter, msg, int, event, zzqaDeliveredEffect]{
		Initial: func() counter { return counter{} },
		Decide: func(_ counter, _ msg) cairn.Decision[int, event, zzqaDeliveredEffect] {
			return cairn.Accept[int, event, zzqaDeliveredEffect](1, []event{added{1}}, want)
		},
		Evolve: func(s counter, _ event) counter { return s },
	}
	agg := &ledger.Aggregate[counter, msg, int, event, zzqaDeliveredEffect]{
		Store: store, Kind: "zzqa-outbox", Decider: decider,
		Codecs: &codec.Set[msg, int, event, zzqaDeliveredEffect]{
			Messages: messages, Results: results, Events: events, Effects: effects,
		},
	}
	if _, err := agg.Handle(context.Background(), "a", add{1, 100}); err != nil {
		t.Fatal(err)
	}

	var got zzqaDeliveredEffectValue
	d := &ledger.Dispatcher[zzqaDeliveredEffect]{
		Store: store, Kind: "zzqa-outbox", Effects: effects,
		Handle: func(_ context.Context, d ledger.Delivery[zzqaDeliveredEffect]) error {
			got = d.Effect.(zzqaDeliveredEffectValue)
			return nil
		},
	}
	if n, err := d.DrainOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("draining the outbox returned %d effects and %v", n, err)
	}

	if !reflect.DeepEqual(want, got) {
		t.Fatalf("the handler was given a different effect than the decider returned:\n want %+v\n  got %+v", want, got)
	}
}
