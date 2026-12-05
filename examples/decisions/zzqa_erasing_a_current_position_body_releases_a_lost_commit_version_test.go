package decisions

import (
	"context"
	"testing"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// A person's erasure can run while one of their requests is still in flight.
// A lost COMMIT response leaves the request's row unstamped until the shell
// asks the ledger again under its idempotency key, and the state already names
// that row. Deleting the row the state names before that second answer stamps
// it orders the slot by storage: the row whose entry was recorded first looks
// like the replacement, so release stops early and leaves the body it replaced
// in the register's table under a ref the ledger's history names.
func TestErasingACurrentPositionBodyReleasesALostCommitVersion(t *testing.T) {
	ctx := context.Background()
	verify := ledgertest.NewStore(t, ledger.RequireActor(false))
	svc := NewService(verify)

	id, err := svc.Create(ctx, "ana", "Ship the beta?", "yes")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	option := state.Options[0].ID
	ana := svc.Content.Member("ana")

	// The lost-commit request stores its row first and is held before its
	// message is recorded, so the ordinary request that follows stores second
	// and records first.
	lossy := commitLostRegister(t, verify)
	lossy.Content = svc.Content
	var calls int
	firstEntered, firstRelease := make(chan struct{}), make(chan struct{})
	settleEntered, settleRelease := make(chan struct{}), make(chan struct{})
	base := lossy.Register.Actor
	lossy.Register.Actor = func(m Msg) string {
		if _, ok := m.(SavePosition); ok {
			calls++
			switch calls {
			case 1:
				close(firstEntered)
				<-firstRelease
			case 2:
				close(settleEntered)
				<-settleRelease
			}
		}
		return base(m)
	}

	doneA := make(chan error, 1)
	go func() { doneA <- lossy.SavePosition(ctx, id, "ana", option, "the lost body") }()
	<-firstEntered

	// The ordinary request records while the lost one is held.
	must(t, svc.SavePosition(ctx, id, "ana", option, "the later body"))

	// Let the lost request record; its state now names its row, but the row is
	// not stamped until the shell's second answer.
	close(firstRelease)
	<-settleEntered

	state, err = svc.Get(ctx, id)
	must(t, err)
	current := state.Positions[ana].Body
	if got := svc.Content.Text(current); got != "the lost body" {
		t.Fatalf("premise: the state names %q, want the lost-commit body", got)
	}

	// The erasure deletes the row the current state names while the row is
	// still unstamped, then the shell's second answer arrives.
	svc.Content.Delete(current)
	close(settleRelease)
	if err := <-doneA; !uncertain(err) {
		t.Fatalf("the held request returned %v, want an error saying its outcome is unknown", err)
	}

	slot := positionSlot(id, ana)
	svc.Content.mu.Lock()
	defer svc.Content.mu.Unlock()
	for ref, owner := range svc.Content.owner {
		if owner.slot != slot {
			continue
		}
		t.Errorf("after erasing the position body the state named, the register's table still holds %q under "+
			"the ref %q the ledger's history names: the row was unstamped when the erasure reached it", svc.Content.text[ref], ref)
	}
}
