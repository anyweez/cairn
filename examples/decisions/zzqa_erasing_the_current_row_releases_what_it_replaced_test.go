package decisions

import "testing"

// A deletion request erases the row the decision's current state names, and
// that row's erasure must release the versions it replaced. A later request
// that stored a newer body but has not been recorded yet must not stop that:
// it is not the row the state names, and it may never be recorded at all.
func TestErasingTheCurrentRowReleasesTheVersionsItReplaced(t *testing.T) {
	content := NewContent()
	ana := content.resolve("ana")

	oldest := content.PutFor("position/d-1", ana, "the body recorded first")
	content.recorded(1, oldest)
	current := content.PutFor("position/d-1", ana, "the body the state names")
	content.recorded(2, current)

	// A later SavePosition is in flight: its body is stored, but its entry is
	// not recorded yet, so the decision's current state still names current.
	pending := content.PutFor("position/d-1", ana, "a body the state does not name yet")

	// The erasure deletes the row the state names, as content_test.go documents.
	content.Delete(current)

	if got := content.Text(current); got != "" {
		t.Fatalf("the row the state named survived deletion: %q", got)
	}
	if got := content.Text(oldest); got != "" {
		t.Fatalf("erasing the current row left the body it replaced, %q, in the register's table", got)
	}
	if got := content.Text(pending); got != "a body the state does not name yet" {
		t.Fatalf("erasing the current row removed the body a later request stored and has not recorded: %q", got)
	}
}
