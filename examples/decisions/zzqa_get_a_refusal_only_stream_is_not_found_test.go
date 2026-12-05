package decisions

import (
	"context"
	"errors"
	"testing"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// Service.Get must answer an id that names no decision with the register's
// not_found refusal, the way every write method does. t3649 reports the absent
// stream; a stream can also exist and still hold no decision, because a refused
// message is an entry like any other and creates the stream it was refused on.
// A read that only asks Aggregate.Loaded.Seq == 0 therefore passes over this
// one: the stream has entries, and Get still returns State{} with a nil error.
//
// The everyday path is a client that tried to write to an id before creating
// it — AddOption here — and then reads the id back. The register saved a
// refusal entry for that stream, but no decision was ever created on it.
func TestGetARefusalOnlyStreamIsNotFound(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	const id = "d-refused-before-created"
	if _, err := svc.AddOption(ctx, id, "ana", "an option"); err == nil {
		t.Fatal("AddOption on a missing decision was accepted")
	}

	// The premise: the stream exists and holds the refusal, so this is not the
	// absent-stream case t3649 reproduces.
	entries, err := svc.Register.Store.ReadStream(ctx, svc.Register.Stream(id), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("the refusal was not recorded, so this test proves nothing")
	}

	// The read path must still say the id names no decision.
	state, err := svc.Get(ctx, id)
	if !errors.Is(err, &cairn.Refusal{Code: NotFound}) {
		t.Fatalf("Get(%q) read back %+v with err=%v; the stream holds only a refusal, so the id names no decision and the caller cannot tell that from a real one", id, state, err)
	}
}
