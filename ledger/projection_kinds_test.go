package ledger_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anyweez/cairn/ledger"
)

// A projection's Kinds is the filter readAll applies the global log with, and
// readAll refuses a kind that is empty, contains a slash, or is text Postgres
// cannot store. That check only runs inside CatchUp, after the checkpoint has
// been read, and its error names neither the projection nor Kinds — so a Kinds
// list built from configuration (strings.Split(os.Getenv("KINDS"), ",") is
// [""] when the variable is unset) passed Validate and then failed on every
// poll for the life of the process, leaving the read model empty.
func TestAProjectionKindsTheLedgerCannotFilterIsRefused(t *testing.T) {
	t.Parallel()
	apply := func(context.Context, *ledger.Batch, ledger.Entry) error { return nil }
	for name, kinds := range map[string][]string{
		"empty":        {""},
		"slash":        {"counter/extra"},
		"NUL":          {"counter\x00extra"},
		"invalid utf8": {"counter\xffextra"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := ledger.Projection{Store: ledger.New(nil), Name: "kinds_" + name, Kinds: kinds, Apply: apply}
			err := p.Validate()
			if err == nil {
				t.Fatalf("Validate accepted Kinds %q, which readAll refuses", kinds)
			}
			if !strings.Contains(err.Error(), "Kinds") || !strings.Contains(err.Error(), "kinds_"+name) {
				t.Fatalf("the error names neither Kinds nor the projection: %v", err)
			}
		})
	}

	// Run validates before it polls, so with OnError set a setup mistake is
	// returned rather than reported at every interval for ever.
	p := ledger.Projection{
		Store: ledger.New(nil), Name: "kinds_run", Kinds: []string{"counter/extra"}, Apply: apply,
		OnError: func(error) { t.Error("Run reported a setup mistake through OnError instead of returning it") },
	}
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("Run panicked on a Kinds entry the ledger refuses; want the setup error: %v", r)
			}
		}()
		if err := p.Run(context.Background(), time.Millisecond); err == nil {
			t.Fatal("Run accepted a Kinds entry the ledger refuses")
		}
	}()

	// Nil and empty Kinds still mean every kind, and any list readAll accepts
	// still validates.
	for name, kinds := range map[string][]string{
		"nil":         nil,
		"empty slice": {},
		"valid":       {"counter", "other"},
	} {
		p := ledger.Projection{Store: ledger.New(nil), Name: "kinds_ok_" + name, Kinds: kinds, Apply: apply}
		if err := p.Validate(); err != nil {
			t.Fatalf("Kinds %q did not validate: %v", kinds, err)
		}
	}
}
