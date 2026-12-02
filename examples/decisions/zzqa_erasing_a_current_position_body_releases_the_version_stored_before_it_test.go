package decisions

import (
	"context"
	"testing"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// A text slot's rows are versions of one field: the row a decision's current
// state names is the one the ledger recorded last, and deleting it must take
// the versions it replaced with it (content_test.go, and content.go's
// `release`). The shell stores a request's text before the ledger records the
// message that names it, so two requests in flight for one slot can store their
// rows in one order and be recorded in the other: the state then names the row
// stored first, while the row it replaced is the one stored last. Reading the
// stored order as the recorded one, `release` takes the row the state names for
// a replaced row, so the documented erasure — delete the rows the current state
// names — deletes only that row and leaves the words the state replaced in the
// table.
//
// This is the everyday path: nothing serialises two SavePosition requests, and
// a client that double-submits one sends exactly this pair.
func TestErasingACurrentPositionBodyReleasesTheVersionStoredBeforeIt(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	open := func() (string, string, Member) {
		t.Helper()
		id, err := svc.Create(ctx, "ana", "Ship the beta?", "ship it")
		must(t, err)
		state, err := svc.Get(ctx, id)
		must(t, err)
		return id, state.Options[0].ID, svc.Content.Member("ana")
	}
	// rows is what the register's table still holds for one member's position,
	// by ref: the whole slot, so a leftover version cannot hide behind a ref the
	// test did not think to ask for.
	rows := func(id string, by Member) map[Ref]string {
		t.Helper()
		slot := positionSlot(id, by)
		svc.Content.mu.Lock()
		defer svc.Content.mu.Unlock()
		held := map[Ref]string{}
		for ref, owner := range svc.Content.owner {
			if owner.slot == slot {
				held[ref] = svc.Content.text[ref]
			}
		}
		return held
	}

	// The control: one request at a time, so the stored order is the recorded
	// order. Deleting the row the state names releases the one it replaced.
	control, controlOption, ana := open()
	must(t, svc.SavePosition(ctx, control, "ana", controlOption, "before the holidays"))
	must(t, svc.SavePosition(ctx, control, "ana", controlOption, "after the holidays"))
	state, err := svc.Get(ctx, control)
	must(t, err)
	if got := svc.Content.Text(state.Positions[ana].Body); got != "after the holidays" {
		t.Fatalf("premise: the control's state names %q, want the body stored last", got)
	}
	svc.Content.Delete(state.Positions[ana].Body)
	if held := rows(control, ana); len(held) != 0 {
		t.Fatalf("premise: the control left the body it replaced behind, %v, so this test proves nothing", held)
	}

	// Two requests in flight for one slot. Hold each at the point the ledger
	// reads the actor the message names — after the shell has stored its row,
	// before the message is recorded — and release them in the other order, so
	// the row stored first is recorded last. That is the order a double submit
	// produces, and the one the ledger's history decides.
	id, option, ana := open()
	arrived := make(chan chan struct{}, 2)
	base := svc.Register.Actor
	svc.Register.Actor = func(m Msg) string {
		if _, ok := m.(SavePosition); ok {
			gate := make(chan struct{})
			arrived <- gate
			<-gate
		}
		return base(m)
	}
	done := make(chan error, 2)
	save := func(body string) { done <- svc.SavePosition(ctx, id, "ana", option, body) }
	go save("before the holidays")
	storedFirst := <-arrived
	go save("after the holidays")
	storedSecond := <-arrived
	close(storedSecond)
	if err := <-done; err != nil {
		t.Fatalf("recording the row stored second: %v", err)
	}
	close(storedFirst)
	if err := <-done; err != nil {
		t.Fatalf("recording the row stored first: %v", err)
	}

	state, err = svc.Get(ctx, id)
	must(t, err)
	if got := svc.Content.Text(state.Positions[ana].Body); got != "before the holidays" {
		t.Fatalf("premise: the state names %q, want the row stored first", got)
	}
	if held := rows(id, ana); len(held) != 2 {
		t.Fatalf("premise: the slot holds %v, want both rows in flight", held)
	}

	// The erasure content_test.go documents: the rows the current state names.
	svc.Content.Delete(state.Positions[ana].Body)

	if held := rows(id, ana); len(held) != 0 {
		t.Fatalf("after erasing the position body the state names, the register's table still holds the rows it replaced, %v, under refs the ledger's history names", held)
	}
}
