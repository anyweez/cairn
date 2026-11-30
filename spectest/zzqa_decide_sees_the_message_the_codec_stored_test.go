package spectest_test

// The ledger encodes a caller's message, decodes it, and hands Decide the
// decoded value (ledger/aggregate.go: "Decide is given the message decoded back
// from that envelope, which is the message a replay reads"). spectest instead
// calls Decide on a clone of the message as sent (Machine.run), so a message
// field that the codec changes in a way codec.EqualRoundTripped deliberately
// tolerates — a time.Time's zone *name*, which sameInstant drops — is visible to
// Decide under the checker and not in the ledger.
//
// A decider that records the abbreviation a time carries is therefore checked
// against a state the stream never reaches: the checker folds "CET", while every
// entry the ledger writes and every replay of it carries "+0100". The invariant
// below holds for the checker's state and fails for the stored one.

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

type zzqaZoneMsg struct{ At time.Time }
type zzqaZoneEvent struct{ Zone string }
type zzqaZoneState struct{ Zone string }

type zzqaZoneSum interface{ isZZQAZone() }

func (zzqaZoneMsg) isZZQAZone()   {}
func (zzqaZoneEvent) isZZQAZone() {}

func zzqaZoneCodecs() *codec.Set[zzqaZoneSum, int, zzqaZoneEvent, struct{}] {
	msgs := codec.New[zzqaZoneSum]()
	codec.Register[zzqaZoneMsg](msgs, "zzqa.zone.msg", 1)
	events := codec.New[zzqaZoneEvent]()
	codec.Register[zzqaZoneEvent](events, "zzqa.zone.event", 1)
	return &codec.Set[zzqaZoneSum, int, zzqaZoneEvent, struct{}]{Messages: msgs, Events: events}
}

func zzqaZoneMachine() spectest.Machine[zzqaZoneState, zzqaZoneSum, int, zzqaZoneEvent, struct{}] {
	return spectest.Machine[zzqaZoneState, zzqaZoneSum, int, zzqaZoneEvent, struct{}]{
		Decider: cairn.Decider[zzqaZoneState, zzqaZoneSum, int, zzqaZoneEvent, struct{}]{
			Initial: func() zzqaZoneState { return zzqaZoneState{Zone: "CET"} },
			Decide: func(_ zzqaZoneState, m zzqaZoneSum) cairn.Decision[int, zzqaZoneEvent, struct{}] {
				at := m.(zzqaZoneMsg).At
				return cairn.Accept[int, zzqaZoneEvent, struct{}](0, []zzqaZoneEvent{{Zone: at.Format("MST")}})
			},
			Evolve: func(_ zzqaZoneState, e zzqaZoneEvent) zzqaZoneState {
				return zzqaZoneState{Zone: e.Zone}
			},
		},
		Messages: func(t *rapid.T, _ zzqaZoneState) zzqaZoneSum {
			return zzqaZoneMsg{At: time.Date(2026, time.March, 4, 5, 6, 7, 0, time.FixedZone("CET", 3600))}
		},
		Invariants: []spec.Invariant[zzqaZoneState]{{
			Rule: spec.Rule{ID: "ZZ1", Kind: spec.Never, Status: spec.Established,
				Statement: "The recorded zone is the zone the message carries."},
			Check: func(s zzqaZoneState) spec.Verdict {
				return spec.Check(s.Zone == "CET", "the recorded zone is %q, not CET", s.Zone)
			},
		}},
		Codecs: zzqaZoneCodecs(),
	}
}

// TestDecideSeesTheMessageTheCodecStores is the reproduction. The premise is
// that the codec drops the zone name: Decide on the value as sent records
// "CET", and Decide on the value the ledger decodes records "+0100", which the
// declared invariant rejects. The checker must therefore not pass the machine.
func TestDecideSeesTheMessageTheCodecStores(t *testing.T) {
	m := zzqaZoneMachine()
	sent := zzqaZoneMsg{At: time.Date(2026, time.March, 4, 5, 6, 7, 0, time.FixedZone("CET", 3600))}

	env, err := m.Codecs.Messages.Encode(sent)
	if err != nil {
		t.Fatalf("the message is not storable, so it is not the case under test: %v", err)
	}
	stored, err := m.Codecs.Messages.Decode(env)
	if err != nil {
		t.Fatalf("the stored message does not decode, so it is not the case under test: %v", err)
	}
	if got := stored.(zzqaZoneMsg).At.Format("MST"); got != "+0100" {
		t.Fatalf("the codec kept the zone name as %q; this test needs the stored value to carry the offset", got)
	}

	// The state the ledger reaches, folded from the message it decoded, violates
	// the declared rule.
	decision := m.Decider.Decide(zzqaZoneState{}, stored)
	after := m.Decider.Fold(zzqaZoneState{}, decision.Events)
	if detail, failed := m.Invariants[0].Check(after).Failed(); !failed {
		t.Fatalf("the stored message reaches a state the rule accepts (%s), so it is not the case under test", detail)
	}

	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	}
	if !failed {
		t.Fatalf("the check passed a machine whose stored message reaches a state ZZ1 forbids:\n%s", msg)
	}
	if !strings.Contains(msg, "ZZ1") {
		t.Fatalf("the failure does not name the rule the stored state violates:\n%s", msg)
	}
}
