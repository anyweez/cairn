package ledger_test

// A state a snapshot cannot store is refused in queueSnapshot (ledger/
// aggregate.go) while the group's batch is being built, before anything is
// sent: nothing is recorded and every message of the group can be decided
// again. That is exactly what retryable (ledger/cache.go) exists to answer,
// and it answers it for a view's Write returning an error ("a view failed
// before anything was sent") and for a batch pgx cannot build, so that
// docs/PERFORMANCE.md's "A failure that spoils a shared transaction is
// narrowed down by halving the group" holds. It does not answer it for a
// snapshot the ledger refuses to store, so the group is handed the error as
// a whole.
//
// One message's state is therefore enough to fail every message recorded with
// it: each caller of the burst is told its message failed, and nothing is
// recorded for any of them, although every other message would commit alone.

import (
	"sync"
	"testing"
	"time"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// qaBurstState is snapshottable until qaBurstMsg{Poison: true} folds into it:
// the NUL that message leaves in Note is text the ledger refuses to store in a
// snapshot, so a snapshot of it is refused before the batch is sent.
type qaBurstState struct {
	Total int
	Note  string
}

type qaBurstMsg struct{ Poison bool }

type qaBurstEvent struct{ Poison bool }

func qaBurstAggregate(t *testing.T) *ledger.Aggregate[qaBurstState, qaBurstMsg, int, qaBurstEvent, struct{}] {
	t.Helper()
	msgs := codec.New[qaBurstMsg]()
	codec.Register[qaBurstMsg](msgs, "qa_burst.msg", 1)
	events := codec.New[qaBurstEvent]()
	codec.Register[qaBurstEvent](events, "qa_burst.event", 1)
	results := codec.New[int]()
	codec.Register[int](results, "qa_burst.total", 1)
	return &ledger.Aggregate[qaBurstState, qaBurstMsg, int, qaBurstEvent, struct{}]{
		Store: ledgertest.NewStore(t), Kind: "qa_burst",
		Decider: cairn.Decider[qaBurstState, qaBurstMsg, int, qaBurstEvent, struct{}]{
			Initial: func() qaBurstState { return qaBurstState{} },
			Decide: func(s qaBurstState, m qaBurstMsg) cairn.Decision[int, qaBurstEvent, struct{}] {
				return cairn.Accept[int, qaBurstEvent, struct{}](s.Total+1, []qaBurstEvent{{Poison: m.Poison}})
			},
			Evolve: func(s qaBurstState, e qaBurstEvent) qaBurstState {
				s.Total++
				if e.Poison {
					s.Note = "a\x00b"
				}
				return s
			},
		},
		Codecs: &codec.Set[qaBurstMsg, int, qaBurstEvent, struct{}]{
			Messages: msgs, Results: results, Events: events, Effects: codec.New[struct{}](),
		},
		// Snapshots are due for every message, so a transaction's final state
		// is checked and stored (or refused) on every write.
		StateVersion:  "v1",
		SnapshotEvery: 1,
	}
}

// A message whose state a snapshot cannot store fails only itself: the
// messages recorded with it in the same transaction are recorded, as halving
// the group would do. The burst is made one transaction the way the other
// burst tests make it one: the first message's view holds the stream's lane
// open until the burst has queued behind it.
func TestAMessageWhoseSnapshotStateCannotBeStoredDoesNotSpoilItsBurst(t *testing.T) {
	// Not parallel: it holds the stream's lane open while the burst queues.
	agg := qaBurstAggregate(t)
	holding := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	agg.Views = []ledger.View[qaBurstState]{{Name: "qa_burst_hold",
		Write: func(b *ledger.Batch, at ledger.Loaded[qaBurstState], _ ledger.Entry) error {
			if at.State.Total == 1 {
				once.Do(func() { close(holding) })
				<-release
			}
			return nil
		}}}

	var wg sync.WaitGroup
	wg.Go(func() {
		if _, err := agg.Handle(ctx, "a", qaBurstMsg{}); err != nil {
			t.Error(err)
		}
	})
	<-holding

	// Both messages queue behind the one whose transaction is in flight, so
	// they are decided and recorded together.
	errs := make([]error, 2)
	wg.Go(func() { _, errs[0] = agg.Handle(ctx, "a", qaBurstMsg{}) })
	wg.Go(func() { _, errs[1] = agg.Handle(ctx, "a", qaBurstMsg{Poison: true}) })
	time.Sleep(100 * time.Millisecond)
	close(release)
	wg.Wait()

	if errs[1] == nil {
		t.Fatal("the message whose state a snapshot cannot store was recorded")
	}
	if errs[0] != nil {
		t.Fatalf("a message that would commit alone was failed with the message whose snapshot state cannot be stored: %v; "+
			"the group was not halved, so nothing was recorded for it", errs[0])
	}

	entries, err := agg.Store.ReadStream(ctx, agg.Stream("a"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("%d entries, want 2: the message held in the lane and the plain one recorded with the poisoned message", len(entries))
	}
}
