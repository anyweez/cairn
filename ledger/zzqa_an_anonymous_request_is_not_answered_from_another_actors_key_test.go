package ledger_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// A store requires an actor by default, and refuses a message that arrives
// without one (ErrNoActor). An idempotency key must not stand in for that
// identity check: a request with no actor at all that presents a key another
// actor's entry already holds is answered from that entry — the stored result,
// or the refusal and its text — instead of being refused.
func TestAnAnonymousRequestIsNotAnsweredFromAnotherActorsKey(t *testing.T) {
	t.Parallel()
	for _, cache := range []int{0, 100} {
		t.Run(fmt.Sprintf("cache=%d", cache), func(t *testing.T) {
			t.Parallel()
			agg := newCounter(t)
			agg.Store = ledgertest.NewStore(t, ledger.RequireActor(true), ledger.StateCacheSize(cache))

			// The store refuses the same request when it carries no key, so
			// this is a store that requires an actor.
			if _, err := agg.Handle(context.Background(), "a", add{1, 10}); !errors.Is(err, ledger.ErrNoActor) {
				t.Fatalf("the store did not refuse a request with no actor: %v", err)
			}

			// u_ana records add{1,10} with key k.
			ana := ledger.ContextWithMeta(context.Background(), ledger.Meta{Actor: "u_ana"})
			if _, err := agg.Handle(ana, "a", add{1, 10}, ledger.IdempotencyKey("k")); err != nil {
				t.Fatalf("recording the first request: %v", err)
			}

			// A request carrying no actor replays u_ana's key. The store
			// requires an actor, so this is a request it refuses — the answer
			// belongs to the actor that recorded it.
			h, err := agg.Handle(context.Background(), "a", add{1, 10}, ledger.IdempotencyKey("k"))
			if !errors.Is(err, ledger.ErrNoActor) {
				t.Fatalf("an anonymous request was answered from u_ana's entry: result %d, entry %s#%d recorded by %q, err %v; want ErrNoActor",
					h.Result, h.Entry.Stream, h.Entry.Seq, h.Entry.Meta.Actor, err)
			}
		})
	}
}

// Apply carries the same predicate in its own duplicate branch: an anonymous
// request replaying another actor's key inside a composed transaction is
// refused for having no actor, not handed the stored answer.
func TestAnAnonymousRequestIsNotAnsweredByApply(t *testing.T) {
	t.Parallel()
	agg := newCounter(t)
	agg.Store = ledgertest.NewStore(t, ledger.RequireActor(true))

	apply := func(ctx context.Context, m msg, opts ...ledger.Option) (ledger.Handled[int], error) {
		var h ledger.Handled[int]
		err := agg.Store.Transact(ctx, []ledger.Stream{agg.Stream("a")}, func(tx *ledger.Tx) error {
			at, err := agg.LoadLocked(ctx, tx, "a")
			if err != nil {
				return err
			}
			h, err = agg.Apply(ctx, tx, &at, m, opts...)
			return err
		})
		return h, err
	}

	// The control: the same request with no key is refused, so this is a store
	// that requires an actor.
	if _, err := apply(context.Background(), add{1, 10}); !errors.Is(err, ledger.ErrNoActor) {
		t.Fatalf("the store did not refuse a request with no actor: %v", err)
	}

	ana := ledger.ContextWithMeta(context.Background(), ledger.Meta{Actor: "u_ana"})
	if _, err := apply(ana, add{1, 10}, ledger.IdempotencyKey("k")); err != nil {
		t.Fatalf("recording the first request: %v", err)
	}

	h, err := apply(context.Background(), add{1, 10}, ledger.IdempotencyKey("k"))
	if !errors.Is(err, ledger.ErrNoActor) {
		t.Fatalf("an anonymous Apply was answered from u_ana's entry: result %d, entry %s#%d recorded by %q, err %v; want ErrNoActor",
			h.Result, h.Entry.Stream, h.Entry.Seq, h.Entry.Meta.Actor, err)
	}
}

// The same hole, read through a refusal: the anonymous request is handed the
// stored refusal, text included, instead of being refused for having no actor.
func TestAnAnonymousRequestIsNotAnsweredWithAnotherActorsRefusal(t *testing.T) {
	t.Parallel()
	agg := newCounter(t)
	agg.Store = ledgertest.NewStore(t, ledger.RequireActor(true))

	// The control: the same request with no key is refused.
	if _, err := agg.Handle(context.Background(), "a", add{5, 3}); !errors.Is(err, ledger.ErrNoActor) {
		t.Fatalf("the store did not refuse a request with no actor: %v", err)
	}

	ana := ledger.ContextWithMeta(context.Background(), ledger.Meta{Actor: "u_ana"})
	_, err := agg.Handle(ana, "a", add{5, 3}, ledger.IdempotencyKey("r"))
	if !errors.Is(err, &cairn.Refusal{Code: "over_cap"}) {
		t.Fatalf("the first request was not refused: %v", err)
	}

	h, err := agg.Handle(context.Background(), "a", add{5, 3}, ledger.IdempotencyKey("r"))
	if !errors.Is(err, ledger.ErrNoActor) {
		t.Fatalf("an anonymous request was answered with u_ana's refusal %v (entry %s#%d, actor %q), err %v; want ErrNoActor",
			h.Refusal, h.Entry.Stream, h.Entry.Seq, h.Entry.Meta.Actor, err)
	}
}
