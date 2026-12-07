package decisions

import (
	"context"
	"testing"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// Erasing a person is an ordinary DELETE in the application's own table: their
// name, the positions they wrote, and the link from the name to their id. The
// ledger never held any of it, so the history still loads and verifies — the
// promise docs/REDACTION.md makes, exercised end to end.
func TestErasingTheWordsLeavesTheHistoryVerifiable(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(true)))

	const (
		member    = "ana.sorensen@example.com"
		question  = "Should we ship the beta to Ana's team?"
		body      = "Ana says her team can support it after the holidays"
		rationale = "Ana's team has the capacity, so we ship on Friday"
	)
	id, err := svc.Create(ctx, member, question, "ship it")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	must(t, svc.SavePosition(ctx, id, member, state.Options[0].ID, body))
	must(t, svc.RecordOutcome(ctx, id, member, state.Options[0].ID, rationale))

	ana := svc.Content.Member(member)
	state, err = svc.Get(ctx, id)
	must(t, err)
	svc.Content.Delete(state.Title, state.Positions[ana].Body, state.Outcome.Rationale,
		state.Options[0].Title)
	svc.Content.Forget(ana)

	if got := svc.Content.Text(state.Title); got != "" {
		t.Fatalf("the question survived deletion: %q", got)
	}
	if got := svc.Content.Name(ana); got != "" {
		t.Fatalf("the name survived deletion: %q", got)
	}

	// The ledger keeps only the refs it always had, and a decision whose words
	// are gone still re-decides to the state it stored.
	divergences, err := svc.Register.VerifyAll(ctx)
	must(t, err)
	if len(divergences) != 0 {
		t.Fatalf("divergences: %v", divergences)
	}
	loaded, err := svc.Get(ctx, id)
	must(t, err)
	if loaded.Status != Decided || loaded.Outcome == nil {
		t.Fatalf("the decision no longer reads back: %+v", loaded)
	}
}

// An edit replaces the question, and the state then names only the new ref.
// The old row is what the edit replaced, so deleting the row the state names
// must release it too; otherwise the words an editor changed stay readable
// under the ref the ledger's Edited event still carries.
func TestErasureRemovesTheTitleAnEditReplaced(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	id, err := svc.Create(ctx, "ana", "Ship the beta?", "yes")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	oldRef := state.Title

	// The shell has no Edit method, so the test mints the replacement the way
	// the shell stores any title and hands the message to the register.
	ben := svc.Content.Member("ben")
	newRef, err := svc.store("the question", titleSlot(id), ben, "Ship the beta now?")
	must(t, err)
	_, err = svc.Register.Handle(ctx, id, Edit{By: ben, Title: newRef})
	must(t, err)

	state, err = svc.Get(ctx, id)
	must(t, err)
	if state.Title != newRef || oldRef == newRef {
		t.Fatalf("the edit did not replace the question: state names %q, the old row is %q", state.Title, oldRef)
	}

	// The row the state names, deleted the way content_test.go's erasure does.
	svc.Content.Delete(state.Title)

	if got := svc.Content.Text(oldRef); got != "" {
		t.Fatalf("after erasing the question, the register's table still holds the title the edit replaced, %q", got)
	}
	if got := svc.Content.Text(newRef); got != "" {
		t.Fatalf("the question the state names survived deletion: %q", got)
	}
}

// A reopen clears the outcome and keeps the ref in its Reopened event, so the
// state no longer names the rationale it cleared. It is still the member's
// words, and forgetting them must reach it: nothing in the current state does.
func TestErasureRemovesARationaleAReopenCleared(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	const member = "ana.sorensen@example.com"
	id, err := svc.Create(ctx, member, "Ship the beta?", "yes")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	must(t, svc.RecordOutcome(ctx, id, member, state.Options[0].ID, "the bugs are cosmetic"))

	state, err = svc.Get(ctx, id)
	must(t, err)
	if state.Outcome == nil || state.Outcome.Rationale == "" {
		t.Fatal("the decision recorded no rationale, so this test proves nothing")
	}
	cleared := state.Outcome.Rationale

	must(t, svc.SetStatus(ctx, id, member, Open))
	state, err = svc.Get(ctx, id)
	must(t, err)
	if state.Outcome != nil {
		t.Fatalf("the reopen did not clear the outcome: %+v", state.Outcome)
	}

	ana := svc.Content.Member(member)
	svc.Content.Delete(state.Title, state.Options[0].Title)
	svc.Content.Forget(ana)

	if got := svc.Content.Text(cleared); got != "" {
		t.Fatalf("after erasing the member, the register's table still holds the rationale the reopen cleared, %q", got)
	}

	divergences, err := svc.Register.VerifyAll(ctx)
	must(t, err)
	if len(divergences) != 0 {
		t.Fatalf("divergences after erasure: %v", divergences)
	}
}

// The rows of a slot are the versions of one field in the order their messages
// were recorded — the order they were stored in, for a row written straight into
// the table — and only the last is a row the decision's state can name: a later
// request replaces an earlier one. Deleting an older version releases only that
// row, whichever member wrote the rows after it; deleting the last still
// releases the versions it replaced.
func TestDeletingAnOlderRowLeavesTheRowsStoredAfterIt(t *testing.T) {
	content := NewContent()
	ana := content.Member("ana")
	ben := content.Member("ben")

	first := content.PutFor("title/d-1", ana, "Ana's first question")
	second := content.PutFor("title/d-1", ana, "Ana's second question")
	third := content.PutFor("title/d-1", ben, "Ben's question")

	// The oldest row was replaced twice; neither replacement is its to erase.
	content.Delete(first)
	if got := content.Text(second); got != "Ana's second question" {
		t.Fatalf("deleting the oldest row removed the row stored after it: %q", got)
	}
	if got := content.Text(third); got != "Ben's question" {
		t.Fatalf("deleting the oldest row removed the current row another member wrote: %q", got)
	}

	// A row replaced by a later one is not the row a state names either.
	content.Delete(second)
	if got := content.Text(third); got != "Ben's question" {
		t.Fatalf("deleting a replaced row removed its replacement: %q", got)
	}

	// The control: the newest row of a slot releases the older rows it
	// replaced, which is how the documented erasure reaches them. A slot of its
	// own, so the deletes above cannot make this pass.
	old := content.PutFor("rationale/d-2", ana, "the old outcome")
	current := content.PutFor("rationale/d-2", ben, "the current outcome")
	content.Delete(current)
	if got := content.Text(old); got != "" {
		t.Fatalf("deleting the current row left the row it replaced behind: %q", got)
	}
	if got := content.Text(current); got != "" {
		t.Fatalf("the row the state named survived deletion: %q", got)
	}
}

// A row with no entry and a row that carries one are not ordered against each
// other by when they were stored: the shell stores a row before the ledger
// records the message that names it, and a row whose COMMIT response was lost
// carries no stamp until the shell asks the ledger again. Deleting the row the
// state names in that window must erase the whole slot. The row it replaced was
// stored second and recorded first, so the stored order would call it the
// replacement.
func TestDeletingAnUnstampedCurrentRowReleasesTheSlot(t *testing.T) {
	content := NewContent()
	ana := content.Member("ana")
	ben := content.Member("ben")

	current := content.PutFor("position/d-1", ana, "the body the state names")
	replaced := content.PutFor("position/d-1", ana, "the body the state replaced")
	content.recorded(9, replaced) // recorded first; current's entry is not stamped yet

	content.Delete(current)

	if got := content.Text(current); got != "" {
		t.Fatalf("the row the state named survived deletion: %q", got)
	}
	if got := content.Text(replaced); got != "" {
		t.Fatalf("deleting an unstamped current row left the row it replaced behind: %q", got)
	}

	// The control: a row with no entry stored after the row being deleted may be
	// a later version another request is still recording, so deleting a
	// replaced row leaves it alone (the shape
	// TestDeletingAReplacedTitleKeepsTheReplacement exercises through the
	// shell).
	old := content.PutFor("rationale/d-2", ana, "the old outcome")
	kept := content.PutFor("rationale/d-2", ben, "the outcome another member stored")
	content.recorded(10, old)
	content.Delete(old)
	if got := content.Text(kept); got != "the outcome another member stored" {
		t.Fatalf("deleting a replaced row removed the later unstamped row another member stored: %q", got)
	}
}

// A slot can hold a third row that carries no entry either: a request stored
// after the one whose row the state names, still waiting to be recorded. That
// row may be the slot's next version, so it is left; every recorded row of the
// slot is a version the erased row replaced, and goes with it.
func TestDeletingAnUnstampedRowReleasesTheRecordedVersionsOfTheSlot(t *testing.T) {
	content := NewContent()
	ana := content.Member("ana")

	oldest := content.PutFor("position/d-1", ana, "the body recorded first")
	current := content.PutFor("position/d-1", ana, "the body the state names")
	pending := content.PutFor("position/d-1", ana, "the body a later request is still recording")
	content.recorded(4, oldest) // recorded before current's entry; current is not stamped yet

	content.Delete(current)

	if got := content.Text(oldest); got != "" {
		t.Fatalf("deleting an unstamped current row left the recorded row it replaced behind: %q", got)
	}
	if got := content.Text(current); got != "" {
		t.Fatalf("the row the state named survived deletion: %q", got)
	}
	if got := content.Text(pending); got != "the body a later request is still recording" {
		t.Fatalf("deleting an unstamped row removed the later row whose order is unknown: %q", got)
	}
}

// A row left behind because it carried no entry is not ordered when the slot's
// current row is erased, so it is left for its own request to stamp or discard.
// When that request stamps it with an entry below the erased row's, the stamp
// proves the row was a version the erasure replaced, and it goes then. A stamp
// above the erased entry is the slot's next version and stays.
func TestAStampAfterErasureReleasesTheRowItProvesReplaced(t *testing.T) {
	content := NewContent()
	ana := content.Member("ana")

	replaced := content.PutFor("position/d-1", ana, "the body recorded first")
	current := content.PutFor("position/d-1", ana, "the body the state names")
	pending := content.PutFor("position/d-1", ana, "the body still being recorded")
	content.recorded(2, replaced)
	content.recorded(5, current)

	content.Delete(current)
	if got := content.Text(pending); got != "the body still being recorded" {
		t.Fatalf("erasing the current row removed the row waiting to be stamped: %q", got)
	}

	content.recorded(4, pending)
	if got := content.Text(pending); got != "" {
		t.Fatalf("a row stamped below the erased entry survived: %q", got)
	}

	// The control: a row whose request stamps above the erased entry is the
	// slot's next version, not one the erasure replaced.
	old := content.PutFor("position/d-2", ana, "the old body")
	current = content.PutFor("position/d-2", ana, "the current body")
	next := content.PutFor("position/d-2", ana, "the next body")
	content.recorded(7, old)
	content.recorded(9, current)
	content.Delete(current)
	content.recorded(10, next)
	if got := content.Text(next); got != "the next body" {
		t.Fatalf("a row stamped after the erased entry was removed: %q", got)
	}
}

// A request whose COMMIT response was lost may still be waiting for the shell's
// second answer when the erasure reaches the slot. Its row carries no entry, so
// the erasure leaves it for that request; when the answer stamps an entry below
// the erased row's, the row was a version the erasure replaced and goes too.
func TestErasingARecordedRowReleasesALostCommitRowBelowIt(t *testing.T) {
	ctx := context.Background()
	verify := ledgertest.NewStore(t, ledger.RequireActor(false))
	svc := NewService(verify)

	id, err := svc.Create(ctx, "ana", "Ship the beta?", "yes")
	must(t, err)
	state, err := svc.Get(ctx, id)
	must(t, err)
	option := state.Options[0].ID
	ana := svc.Content.Member("ana")

	// The ordinary request stores first but is held before it records, so the
	// lost-commit request can record the earlier entry while its own settle is
	// still waiting for the second answer.
	lossy := commitLostRegister(t, verify)
	lossy.Content = svc.Content
	currentEntered, currentRelease := make(chan struct{}), make(chan struct{})
	baseCurrent := svc.Register.Actor
	var currentHeld bool
	svc.Register.Actor = func(m Msg) string {
		if _, ok := m.(SavePosition); ok && !currentHeld {
			currentHeld = true
			close(currentEntered)
			<-currentRelease
		}
		return baseCurrent(m)
	}
	settleEntered, settleRelease := make(chan struct{}), make(chan struct{})
	baseLossy := lossy.Register.Actor
	var lossyCalls int
	lossy.Register.Actor = func(m Msg) string {
		if _, ok := m.(SavePosition); ok {
			lossyCalls++
			if lossyCalls == 2 {
				close(settleEntered)
				<-settleRelease
			}
		}
		return baseLossy(m)
	}

	doneCurrent := make(chan error, 1)
	go func() { doneCurrent <- svc.SavePosition(ctx, id, "ana", option, "the later body") }()
	<-currentEntered
	doneLost := make(chan error, 1)
	go func() { doneLost <- lossy.SavePosition(ctx, id, "ana", option, "the lost body") }()
	<-settleEntered

	// The lost request's entry is recorded; the state names it until the
	// ordinary request records its own, later entry.
	state, err = svc.Get(ctx, id)
	must(t, err)
	if got := svc.Content.Text(state.Positions[ana].Body); got != "the lost body" {
		t.Fatalf("premise: the state names %q, want the lost-commit body", got)
	}

	close(currentRelease)
	must(t, <-doneCurrent)
	state, err = svc.Get(ctx, id)
	must(t, err)
	current := state.Positions[ana].Body
	if got := svc.Content.Text(current); got != "the later body" {
		t.Fatalf("premise: the state names %q, want the later body", got)
	}

	// Erase the current row while the earlier request is still unstamped: its
	// row is left, because it may be the slot's next version, and marked with
	// the entry the erasure destroyed.
	svc.Content.Delete(current)

	// The second answer now stamps the lost row with an entry below the erased
	// one, so it was a version the erasure replaced.
	close(settleRelease)
	if err := <-doneLost; !uncertain(err) {
		t.Fatalf("the lost request returned %v, want an error saying its outcome is unknown", err)
	}

	slot := positionSlot(id, ana)
	svc.Content.mu.Lock()
	defer svc.Content.mu.Unlock()
	for ref, owner := range svc.Content.owner {
		if owner.slot == slot {
			t.Errorf("after erasing the current row, the register's table still holds %q under the ref %q "+
				"the ledger's history names: the lost row stamped an entry below the erased one and was left "+
				"behind", svc.Content.text[ref], ref)
		}
	}
}

// A deletion request destroys the mapping while a request already holds the id
// (resolve), and that request may store more text under it before it finishes.
// Forget keeps the hold, marked erased, so the rows that request stored are
// deleted when it is done — and a request that starts after the deletion mints
// a new id whose mapping the erased hold's done must not touch.
func TestForgetErasesRowsARequestStoresAfterIt(t *testing.T) {
	content := NewContent()
	ana := content.resolve("ana")
	if ana == "" {
		t.Fatal("resolve minted no member id, so this test proves nothing")
	}

	// Stored before the deletion request: gone with it.
	before := content.PutFor("title/d-1", ana, "Ship the beta?")
	content.Forget(ana)
	if got := content.Text(before); got != "" {
		t.Fatalf("the deletion request left the row stored before it: %q", got)
	}

	// The request is still in flight and stores more under the erased id.
	after := content.PutFor("option/d-1/o-1", ana, "yes")

	// A request that starts after the deletion is a different member, and its
	// rows are its own.
	later := content.resolve("ana")
	if later == ana {
		t.Fatalf("a request starting after the deletion was attributed to the erased id %q", ana)
	}
	kept := content.PutFor("position/d-1/"+string(later), later, "she can support it")

	// The erased request records successfully, the outcome that would keep a
	// member row for good if the mapping had not been destroyed.
	content.done(ana, true)

	if got := content.Text(after); got != "" {
		t.Fatalf("the request in flight during the deletion left its row behind: %q", got)
	}
	if got := content.Name(ana); got != "" {
		t.Fatalf("the erased id still resolves to a name: %q", got)
	}
	if got := content.Name(later); got != "ana" {
		t.Fatalf("the erased hold's done destroyed the later request's mapping: %q", got)
	}
	if got := content.Text(kept); got != "she can support it" {
		t.Fatalf("the erased hold's done erased the later request's row: %q", got)
	}
	content.done(later, true)
}

// Two requests of the same person can be in flight when the deletion request
// lands, so the erased hold must outlive the first of them: dropping it there
// would leave the second request's later text sweepless, which is the same
// defect one holder down.
func TestForgetKeepsAnErasedHoldUntilTheLastHolderFinishes(t *testing.T) {
	content := NewContent()
	first := content.resolve("ana")
	second := content.resolve("ana")
	if first == "" || first != second {
		t.Fatalf("the two requests do not share the member id: %q and %q", first, second)
	}

	content.Forget(first)
	content.done(first, true)

	// The second holder is still using the id, so its text is stored under it
	// after the first holder's done has already swept the rows stored so far.
	storedSecond := content.PutFor("option/d-1/o-1", second, "yes")
	if got := content.Text(storedSecond); got != "yes" {
		t.Fatalf("the row stored after the deletion was not stored: %q", got)
	}
	content.done(second, false)

	if got := content.Text(storedSecond); got != "" {
		t.Fatalf("the last holder's done left the row stored after the deletion behind: %q", got)
	}
	if got := content.Name(first); got != "" {
		t.Fatalf("the erased id still resolves to a name: %q", got)
	}
}
