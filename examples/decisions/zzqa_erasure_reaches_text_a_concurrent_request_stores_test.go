package decisions

import (
	"context"
	"testing"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

// docs/REDACTION.md makes honouring a deletion request the shell's job: delete
// the subject's rows in the application's own table, and destroy the key that
// maps the person to the opaque id. Content.Forget is that step, and its own
// comment promises it "deletes every row of text their requests stored".
//
// A request resolves the sender's member id once, at the start, and stores its
// text as it goes. A deletion request that runs while one of the person's
// requests is between those two points destroys the mapping, and the text that
// request stores afterwards lands under an id no name maps to any more: the
// deletion request has reported success, the person's words are still in the
// table under a ref the ledger's history names, and a second deletion request
// cannot reach them because Content.Member mints a new id for the name.
func TestErasureReachesTextAConcurrentRequestStores(t *testing.T) {
	ctx := context.Background()
	svc := NewService(ledgertest.NewStore(t, ledger.RequireActor(false)))

	// Hold the create between storing its question and storing a seed option's
	// title, which is where the shell has resolved the sender and stored part
	// of one request. NewID is the seam the shell mints ids through, so this is
	// the interleaving a deletion request can land in, not one the test makes
	// the shell perform.
	entered, release := make(chan struct{}), make(chan struct{})
	base := svc.NewID
	var held bool
	svc.NewID = func(prefix string) string {
		if prefix == "o-" && !held {
			held = true
			close(entered)
			<-release
		}
		return base(prefix)
	}

	type created struct {
		id  string
		err error
	}
	done := make(chan created, 1)
	go func() {
		id, err := svc.Create(ctx, "ana", "Ship the beta?", "yes")
		done <- created{id, err}
	}()
	<-entered

	// The deletion request, while that create is in flight: erase the person
	// and the link from their name to their member id.
	ana := svc.Content.Member("ana")
	if ana == "" {
		t.Fatal("the register has no member id for the sender, so this test proves nothing")
	}
	svc.Content.Forget(ana)

	close(release)
	c := <-done
	if c.err != nil {
		t.Fatalf("the create failed: %v", c.err)
	}
	state, err := svc.Get(ctx, c.id)
	if err != nil {
		t.Fatal(err)
	}
	if state.ID != c.id || len(state.Options) != 1 {
		t.Fatalf("the create recorded %+v, so this test proves nothing", state)
	}

	// The erasure did run: the question the create stored before it is gone,
	// and the name no longer maps to the id.
	if got := svc.Content.Text(state.Title); got != "" {
		t.Fatalf("the question was not erased, so the erasure did not run mid-request: %q", got)
	}
	if got := svc.Content.Name(ana); got != "" {
		t.Fatalf("the name still maps to the member id: %q", got)
	}

	// The option's title was stored after the erasure, under the id the name no
	// longer maps to, and is still readable by the ref the entry names. A second
	// deletion request for the same person cannot reach it: the name mints a
	// new id, and nothing maps the old one to the person any more.
	title := state.Options[0].Title
	if got := svc.Content.Text(title); got != "" {
		t.Fatalf("after the deletion request the register's table still holds the person's option title "+
			"%q under the ref %q that the ledger's history names; Content.Member(%q) now mints %q, so a "+
			"second deletion request by name erases nothing", got, title, "ana", svc.Content.Member("ana"))
	}
}
