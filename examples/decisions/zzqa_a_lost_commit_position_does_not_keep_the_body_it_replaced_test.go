package decisions

// A position body is stored before the ledger records the message that names
// it, and Content stamps the row with the recording entry's seq only when
// Handle returns. A caller whose commit response is lost is told the outcome is
// unknown, so the row is kept but never stamped — even though the entry may
// exist, and in this test does.
//
// Two concurrent SavePosition requests can then store in one order and record
// in the other. The row stored first is recorded last and is the body the
// state names; the row stored last was recorded first, is the body that row
// replaced, and carries no recorded seq. release orders the unstamped row by
// when it was stored, so it reads the row the state names as the replaced one:
// the documented erasure deletes only that row and leaves the body it replaced
// in the register's table, under a ref the ledger's history still names.

import (
	"context"
	"testing"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

func TestALostCommitPositionDoesNotKeepTheBodyItReplaced(t *testing.T) {
	ctx := context.Background()
	verify := ledgertest.NewStore(t, ledger.RequireActor(false))
	svc := NewService(verify)

	id, err := svc.Create(ctx, "ana", "Ship the beta?", "yes")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	option := state.Options[0].ID
	ana := svc.Content.Member("ana")

	must(t, svc.SavePosition(ctx, id, "ana", option, "before the holidays"))
	state, err = svc.Get(ctx, id)
	must(t, err)
	replaced := state.Positions[ana].Body
	if replaced == "" {
		t.Fatal("the first position stored no body ref, so this test proves nothing")
	}

	// The second request runs over connections that lose the COMMIT's response,
	// so it is recorded but its caller is told the outcome is unknown. Its
	// register shares the first one's Content table, which is where the bodies
	// live.
	lossy := commitLostRegister(t, verify)
	lossy.Content = svc.Content

	// Hold each request where the ledger reads the actor the message names:
	// after the shell has stored its row, before either message is recorded.
	// Releasing the lossy request first makes the row stored second the entry
	// recorded first, and the row stored first the entry recorded last.
	gate := func(register *ledger.Aggregate[State, Msg, Result, Event, Effect]) (entered, release chan struct{}) {
		entered, release = make(chan struct{}), make(chan struct{})
		base := register.Actor
		var once bool
		register.Actor = func(m Msg) string {
			if _, ok := m.(SavePosition); ok && !once {
				once = true
				close(entered)
				<-release
			}
			return base(m)
		}
		return entered, release
	}
	aEntered, aRelease := gate(svc.Register)
	bEntered, bRelease := gate(lossy.Register)

	doneA := make(chan error, 1)
	go func() { doneA <- svc.SavePosition(ctx, id, "ana", option, "after the holidays") }()
	<-aEntered
	doneB := make(chan error, 1)
	go func() { doneB <- lossy.SavePosition(ctx, id, "ana", option, "the lost body") }()
	<-bEntered

	close(bRelease)
	err = <-doneB
	if !uncertain(err) {
		t.Fatalf("the request whose commit response was lost returned %v, want an error saying its outcome is "+
			"unknown; without that its row would have been cleaned and this test proves nothing", err)
	}
	// The premise: the lossy request's entry exists, so its body is a version
	// the later entry replaces.
	state, err = svc.Get(ctx, id)
	must(t, err)
	if got := svc.Content.Text(state.Positions[ana].Body); got != "the lost body" {
		t.Fatalf("premise: the state names %q, want the lossy request's body", got)
	}

	close(aRelease)
	must(t, <-doneA)
	state, err = svc.Get(ctx, id)
	must(t, err)
	current := state.Positions[ana].Body
	if got := svc.Content.Text(current); got != "after the holidays" {
		t.Fatalf("premise: the state names %q, want the body recorded after the lossy one", got)
	}

	// The rows held for the slot are the base body, the lossy body it was
	// replaced by, and the current body. The lossy one was stored last, so it
	// carries the highest stored seq while the entry that recorded it is older
	// than the current one.
	slot := positionSlot(id, ana)
	held := func() map[Ref]string {
		svc.Content.mu.Lock()
		defer svc.Content.mu.Unlock()
		rows := map[Ref]string{}
		for ref, owner := range svc.Content.owner {
			if owner.slot == slot {
				rows[ref] = svc.Content.text[ref]
			}
		}
		return rows
	}
	if got := held(); len(got) != 3 {
		t.Fatalf("premise: the slot holds %v, want all three bodies", got)
	}

	// The erasure content_test.go documents: delete the row the current state
	// names, which releases the versions it replaced.
	svc.Content.Delete(current)

	for ref, text := range held() {
		t.Errorf("after erasing the position body the state named, the register's table still holds %q under "+
			"the ref %q that the ledger's history names: a row whose commit response was lost was never "+
			"stamped with the entry that recorded it, so release treated it as a later version of the slot", text, ref)
	}

	// The words are gone, and the ledger's history still verifies: the entry
	// names refs, not text.
	divergences, err := svc.Register.VerifyAll(ctx)
	must(t, err)
	if len(divergences) != 0 {
		t.Fatalf("divergences after erasure: %v", divergences)
	}
}
