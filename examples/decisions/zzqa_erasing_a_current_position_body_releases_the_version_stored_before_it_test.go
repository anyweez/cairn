package decisions

import (
	"context"
	"testing"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// A text slot's rows are versions of one field: the newest is the row a
// decision's state names, and deleting it must take the versions it replaced
// with it (content_test.go, and content.go's `release`).
//
// "Newest" there means the last row stored, because `Content.seq` orders rows
// as they are written. The shell stores a request's text before the ledger
// records the message that names it, so two requests in flight for one slot
// store their rows in one order and can be recorded in the other: the state
// then names the row stored first, while the row it replaced is the one stored
// last. `release` reads that as "the row I was handed was replaced", so the
// documented erasure — delete the rows the current state names — deletes only
// the current row and leaves the words the state replaced in the table.
//
// This is the everyday path: nothing serialises two SavePosition requests, and
// a client that double-submits one sends exactly this pair.
func TestErasingACurrentPositionBodyReleasesTheVersionStoredBeforeIt(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	// save and record are the two halves of one Service.SavePosition call: the
	// shell stores the body and names it in the message, then the ledger
	// records the message.
	save := func(id, body string, by Member) Ref {
		t.Helper()
		ref, err := svc.store("a position's body", positionSlot(id, by), by, body)
		must(t, err)
		return ref
	}
	record := func(id, option string, by Member, ref Ref) {
		t.Helper()
		if _, err := svc.Register.Handle(ctx, id, SavePosition{By: by, Option: option, Body: ref}); err != nil {
			t.Fatalf("recording the position: %v", err)
		}
	}
	open := func() (string, string, Member) {
		t.Helper()
		id, err := svc.Create(ctx, "ana", "Ship the beta?", "ship it")
		must(t, err)
		state, err := svc.Get(ctx, id)
		must(t, err)
		return id, state.Options[0].ID, svc.Content.Member("ana")
	}

	// The control: one request at a time, so the stored order is the recorded
	// order. Deleting the row the state names releases the one it replaced.
	control, controlOption, ana := open()
	replaced := save(control, "before the holidays", ana)
	record(control, controlOption, ana, replaced)
	current := save(control, "after the holidays", ana)
	record(control, controlOption, ana, current)
	state, err := svc.Get(ctx, control)
	must(t, err)
	if state.Positions[ana].Body != current {
		t.Fatalf("premise: the control's state names %q, want %q", state.Positions[ana].Body, current)
	}
	svc.Content.Delete(state.Positions[ana].Body)
	if got := svc.Content.Text(replaced); got != "" {
		t.Fatalf("premise: the control left the replaced body %q behind, so this test proves nothing", got)
	}

	// Two requests in flight: both store before either is recorded, and the
	// second to store is recorded first. The state ends up naming the row
	// stored first, and the row it replaced is the one stored last.
	id, option, ana := open()
	storedFirst := save(id, "before the holidays", ana)
	storedSecond := save(id, "after the holidays", ana)
	record(id, option, ana, storedSecond)
	record(id, option, ana, storedFirst)

	state, err = svc.Get(ctx, id)
	must(t, err)
	if state.Positions[ana].Body != storedFirst {
		t.Fatalf("premise: the state names %q, want the row stored first, %q", state.Positions[ana].Body, storedFirst)
	}

	// The erasure content_test.go documents: the rows the current state names.
	svc.Content.Delete(state.Positions[ana].Body)

	if got := svc.Content.Text(storedSecond); got != "" {
		t.Fatalf("after erasing the position body the state names, the register's table still holds the body it replaced, %q, under the ref %q the ledger's history names",
			got, storedSecond)
	}
}
