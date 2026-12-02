package decisions

import "testing"

// The rationale a decision's current state names is a row in the register's
// own table, stored under the decision's rationale slot. Another member may
// replace it: ana records the outcome, ben reopens and records a new one, so
// ben's rationale is the row the state now names. Erasing ana's replaced
// rationale is an ordinary deletion of the row her request stored — it is in
// the ledger's history, in the Reopened event's ClearedOutcome — and must not
// take ben's current rationale with it. Content.Delete releases every row that
// shares the deleted row's slot, so it reaches forward into the replacement.
func TestDeletingAReplacedRationaleKeepsTheReplacement(t *testing.T) {
	content := NewContent()
	ana := content.Member("ana")
	ben := content.Member("ben")

	// ana records the first rationale, ben replaces it in the same slot.
	old := content.PutFor("rationale/d-1", ana, "the first outcome")
	current := content.PutFor("rationale/d-1", ben, "the second outcome")
	if old == "" || current == "" || old == current {
		t.Fatalf("premise: both rationales must be stored under distinct refs, got %q and %q", old, current)
	}

	// Erase the replaced rationale, as the documented erasure does for a row a
	// deletion request names.
	content.Delete(old)

	if got := content.Text(current); got != "the second outcome" {
		t.Fatalf("deleting the replaced rationale removed the replacement ben wrote: the current ref %q now resolves to %q, want %q", current, got, "the second outcome")
	}

	// The control: deleting the row the current state names still takes the
	// replaced rows of that slot with it, which is what the erasure procedure
	// requires.
	content.Delete(current)
	if got := content.Text(old); got != "" {
		t.Fatalf("deleting the current rationale left the row it replaced behind: %q", got)
	}
}
