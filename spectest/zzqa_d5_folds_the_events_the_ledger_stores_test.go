package spectest_test

// D5's promise is that folding a run's events reproduces the run. The ledger's
// fold is not of the events Decide returned: the ledger encodes each event,
// decodes it back, and folds what came out ("the decoded events are the ones
// folded and handed to entry views", ledger/aggregate.go), so the state a
// stream reaches is the state of the *stored* event. A value the codec changes
// without changing the instant — the zone name of a time — is therefore folded
// as one value by the check and another by the ledger.
//
// This machine makes that difference observable: Evolve records the zone name
// of the event's time in the state, and NZ1 says the state never falls back to
// the numeric offset. The check folds "CET", which holds NZ1. The ledger folds
// what the codec stored, "+0100", which violates it. The check passes, so the
// rule that is meant to hold for every state a stream reaches is never checked
// against the state the stream actually reaches.

import (
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/spec"
	"github.com/anyweez/cairn/spectest"
)

type zoneState struct {
	// Zone is the zone name of the last recorded time, as Evolve read it.
	Zone string
}

type zoneMsg struct{}

type zoneEvent struct {
	At time.Time
}

// zoneRule is a fixture rule, declared here so it stays out of the manifest.
func zoneRule() spec.Rule {
	return spec.Rule{ID: "NZ1", Kind: spec.Never, Status: spec.Established,
		Statement: "A recorded time falls back to a numeric offset instead of the zone it was sent in."}
}

// zoneInvariant is NZ1's check: once a time is recorded, its zone must still
// have the name the event carried.
func zoneInvariant() spec.Invariant[zoneState] {
	return spec.Invariant[zoneState]{Rule: zoneRule(), Check: func(s zoneState) spec.Verdict {
		if s.Zone == "" {
			return spec.NA // no time recorded yet
		}
		return spec.Check(!numericOffset(s.Zone), "the state records the offset %q, not a zone", s.Zone)
	}}
}

// numericOffset reports whether a zone formatted with "MST" is the fallback
// time.Format writes when the zone has no name: "+0100", or "-0700".
func numericOffset(zone string) bool {
	return strings.HasPrefix(zone, "+") || strings.HasPrefix(zone, "-")
}

func zoneMachine() spectest.Machine[zoneState, zoneMsg, int, zoneEvent, int] {
	msgs := codec.New[zoneMsg]()
	codec.Register[zoneMsg](msgs, "zone.msg", 1)
	events := codec.New[zoneEvent]()
	codec.Register[zoneEvent](events, "zone.event", 1)
	results := codec.New[int]()
	codec.Register[int](results, "zone.result", 1)

	return spectest.Machine[zoneState, zoneMsg, int, zoneEvent, int]{
		Decider: cairn.Decider[zoneState, zoneMsg, int, zoneEvent, int]{
			Initial: func() zoneState { return zoneState{} },
			Decide: func(zoneState, zoneMsg) cairn.Decision[int, zoneEvent, int] {
				// A time with a named zone, as a caller in a named zone sends
				// it: the offset is whole minutes, so the codec keeps the
				// instant and the offset and drops only the name.
				at := time.Date(2023, 11, 14, 22, 13, 20, 0, time.FixedZone("CET", 3600))
				return cairn.Accept[int, zoneEvent, int](0, []zoneEvent{{At: at}})
			},
			Evolve: func(s zoneState, e zoneEvent) zoneState {
				s.Zone = e.At.Format("MST")
				return s
			},
		},
		Messages: func(*rapid.T, zoneState) zoneMsg { return zoneMsg{} },
		Codecs: &codec.Set[zoneMsg, int, zoneEvent, int]{
			Messages: msgs, Results: results, Events: events, Effects: codec.New[int](),
		},
		Invariants: []spec.Invariant[zoneState]{zoneInvariant()},
	}
}

// TestD5FoldsTheEventsTheLedgerStores asserts the property a stream depends on:
// a machine whose state the ledger rebuilds as something other than the state
// the check folded must not pass its spec check.
func TestD5FoldsTheEventsTheLedgerStores(t *testing.T) {
	m := zoneMachine()

	// The premises, asserted first so the test cannot pass or fail for another
	// reason: Decide's event carries a zone name, the event as the ledger
	// stores it does not, and folding the stored event reaches a state NZ1
	// rejects while the run's own fold reaches one it accepts.
	decided := m.Decider.Decide(m.Decider.Initial(), zoneMsg{})
	if len(decided.Events) != 1 {
		t.Fatalf("the fixture decides %d events, want 1", len(decided.Events))
	}
	ran := m.Decider.Fold(m.Decider.Initial(), decided.Events)
	env, err := m.Codecs.Events.Encode(decided.Events[0])
	if err != nil {
		t.Fatalf("encoding the event: %v", err)
	}
	stored, err := m.Codecs.Events.Decode(env)
	if err != nil {
		t.Fatalf("decoding the event: %v", err)
	}
	rebuilt := m.Decider.Fold(m.Decider.Initial(), []zoneEvent{stored})

	if ran.Zone != "CET" {
		t.Fatalf("the run folded the zone %q, want the name the event was decided with", ran.Zone)
	}
	if !numericOffset(rebuilt.Zone) {
		t.Fatalf("the stored event kept the zone name %q, so the fixture no longer shows a value the codec drops", rebuilt.Zone)
	}
	if _, failed := zoneInvariant().Check(ran).Failed(); failed {
		t.Fatalf("NZ1 rejects the state the run reached (%q), so the fixture is not the case this asserts", ran.Zone)
	}
	if _, failed := zoneInvariant().Check(rebuilt).Failed(); !failed {
		t.Fatalf("NZ1 accepts the state the ledger rebuilds (%q), so no rule is broken by the difference", rebuilt.Zone)
	}

	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	}
	if !failed {
		t.Fatalf("the check passed a machine whose state the ledger rebuilds as NZ1 forbids: "+
			"the run folds the zone %q, the stored event folds %q, and D5 replays the decided events rather than the stored ones: %s",
			ran.Zone, rebuilt.Zone, msg)
	}
}
