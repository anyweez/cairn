package decisions

import (
	"context"
	"errors"
	"testing"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// A caller reads a decision by an id that came from outside: a URL path, a
// form field, an old bookmark. When that id names no decision, the register's
// own code for "there is no such decision" is the NotFound refusal, and every
// message sent to such a stream answers with it. Get is the one read path that
// does not: Aggregate.Load reads a missing stream as the zero state, and
// Service.Get passes that state through with a nil error.
//
// The caller therefore cannot tell a typo from a decision that exists, and the
// zero State it gets back is the one the type documents as "a decision that
// has not been created" — a decision presented as if it were real, with every
// field empty. A read that cannot find its subject must say so.
func TestGetAMissingDecisionIsNotFound(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	// A real decision, so the test proves the missing-id read is the only one
	// that fails rather than that Get is broken for everything.
	id, err := svc.Create(ctx, "ana", "Ship the beta?", "yes")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	if state.ID != id || state.Status != Open {
		t.Fatalf("Get(%q) read back %+v, want the open decision that was created", id, state)
	}

	for name, missing := range map[string]string{
		"never created":       "d-does-not-exist",
		"a typo of a real id": id + "-typo",
	} {
		t.Run(name, func(t *testing.T) {
			read, err := svc.Get(ctx, missing)
			if err == nil {
				t.Fatalf("Get(%q) read back %+v with no error; a caller cannot tell this id names no decision", missing, read)
			}
			if !errors.Is(err, &cairn.Refusal{Code: NotFound}) {
				t.Fatalf("Get(%q) returned %v, want the register's %q refusal", missing, err, NotFound)
			}
		})
	}
}
