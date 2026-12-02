package ledger_test

import (
	"context"
	"strings"
	"testing"

	"github.com/anyweez/cairn/ledger"
)

// A Projection's Kinds is the filter it applies the global log with, and
// readAll refuses a kind that is empty, contains a slash, or is text the
// ledger cannot store. That refusal happens on every CatchUp, after the
// checkpoint has been read, and names no projection — so a Kinds list built
// from configuration (strings.Split(os.Getenv("KINDS"), ",") is [""] when the
// variable is unset) passes the startup check Validate exists for and then
// fails every poll for the life of the process, leaving the read model empty.
//
// Aggregate.Validate refuses a Kind the same checks reject, and
// Dispatcher.Validate was changed to as well, so Validate must refuse it here.
func TestAProjectionValidateRefusesAKindTheLedgerCannotFilter(t *testing.T) {
	t.Parallel()
	agg := newCounter(t)
	if _, err := agg.Handle(ctx, "a", add{1, 10}); err != nil {
		t.Fatal(err)
	}
	for name, kinds := range map[string][]string{
		"empty":        {""},
		"slash":        {"counter/extra"},
		"NUL":          {"counter\x00extra"},
		"invalid utf8": {"counter\xffextra"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := ledger.Projection{
				Store: agg.Store, Name: "kinds_" + name, Kinds: kinds,
				Apply: func(context.Context, *ledger.Batch, ledger.Entry) error { return nil },
			}
			if err := p.Validate(); err == nil {
				t.Fatalf("Validate accepted Kinds %q, which readAll refuses; every CatchUp then fails", kinds)
			} else if !strings.Contains(err.Error(), "Kinds") {
				t.Fatalf("the error does not say Kinds is what is wrong: %v", err)
			}
			if _, err := p.CatchUp(ctx); err == nil {
				t.Fatalf("CatchUp accepted Kinds %q", kinds)
			}
		})
	}

	// A Kinds list the ledger can filter by still validates and still applies.
	p := ledger.Projection{
		Store: agg.Store, Name: "kinds_ok", Kinds: []string{"counter"},
		Apply: func(_ context.Context, b *ledger.Batch, e ledger.Entry) error {
			b.Queue(`SELECT $1::text`, e.Stream.String())
			return nil
		},
	}
	if err := p.Validate(); err != nil {
		t.Fatalf("a valid Kinds list did not validate: %v", err)
	}
	if n, err := p.CatchUp(ctx); err != nil || n != 1 {
		t.Fatalf("applied %d entries, %v; want the counter's one", n, err)
	}
}
