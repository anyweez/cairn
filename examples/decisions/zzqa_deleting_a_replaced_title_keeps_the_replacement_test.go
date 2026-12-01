package decisions

import (
	"context"
	"testing"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// A deletion request is answered by deleting the rows of Content that hold a
// person's words. When another member edits the question, the old row and the
// replacement share the title slot, and the old ref is still named by the
// ledger's Edited event. Deleting the old row -- the one the request is about --
// must not take the replacement with it: the current state names the
// replacement, and another member wrote it.
func TestDeletingAReplacedTitleKeepsTheReplacement(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	id, err := svc.Create(ctx, "ana", "Ana's question?", "yes")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	oldRef := state.Title

	// A different member replaces the question. The shell has no Edit method,
	// so the replacement is stored the way the shell stores any title and the
	// message is handed to the register directly.
	ben := svc.Content.Member("ben")
	newRef, err := svc.store("the question", titleSlot(id), ben, "Ben's question?")
	must(t, err)
	_, err = svc.Register.Handle(ctx, id, Edit{By: ben, Title: newRef})
	must(t, err)
	state, err = svc.Get(ctx, id)
	must(t, err)
	if state.Title != newRef || newRef == oldRef {
		t.Fatalf("the edit did not replace the question: state names %q, the old row is %q", state.Title, oldRef)
	}

	// The deletion request erases Ana's old question by the ref the ledger's
	// history still names. It must not delete the row Ben wrote.
	svc.Content.Delete(oldRef)

	if got := svc.Content.Text(state.Title); got != "Ben's question?" {
		t.Fatalf("deleting the replaced question removed the replacement another member wrote: "+
			"the state names %q, which now resolves to %q", state.Title, got)
	}
}
