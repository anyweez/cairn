package spectest_test

// The ledger encodes a decision's result, decodes it, and returns the decoded
// value to the caller (ledger/aggregate.go: decision.Result is replaced by
// decodeResult's value before the batch runs). spectest instead hands a law
// the result exactly as Decide returned it, so a result field the codec changes
// in a way codec.EqualRoundTripped tolerates — a time.Time's zone name — is
// checked as a value the caller never receives.
//
// This is the result-side case of the same pre-codec hand-off as t3785 (the
// message Decide is given) and t3434 (the events D5 folds). It does not depend
// on either: the result here is a constant the decider returns, so decoding the
// message or folding stored events does not reach it; only fixing the result
// hand-off or making D6 report the change does.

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

type zzqaResultZoneState struct{}

type zzqaResultZoneMsg struct{}

type zzqaResultZoneResult struct {
	At time.Time `json:"at"`
}

type zzqaResultZoneEvent struct{}

type zzqaResultZoneEffect struct{}

func zzqaResultZoneCodecs() *codec.Set[zzqaResultZoneMsg, zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect] {
	msgs := codec.New[zzqaResultZoneMsg]()
	codec.Register[zzqaResultZoneMsg](msgs, "zzqaResultZoneMsg", 1)
	results := codec.New[zzqaResultZoneResult]()
	codec.Register[zzqaResultZoneResult](results, "zzqaResultZoneResult", 1)
	return &codec.Set[zzqaResultZoneMsg, zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect]{
		Messages: msgs,
		Results:  results,
	}
}

// TestAResultTimeZoneTheCodecDropsIsCheckedAsTheCallerReceivesIt asserts both
// premises and then requires the check not to pass. The decider always returns
// the same CET-stamped result, so the law holds for the value the checker sees;
// the ledger returns the same result decoded from JSON, whose zone name is
// "+0100", so the law is false for every value a caller actually receives.
func TestAResultTimeZoneTheCodecDropsIsCheckedAsTheCallerReceivesIt(t *testing.T) {
	at := time.Date(2026, time.March, 4, 5, 6, 7, 0, time.FixedZone("CET", 60*60))

	// A fixture rule, declared in the function so the manifest tool does not
	// read it as a rule of the library.
	zzqaResultZoneRule := spec.Rule{ID: "ZZ1", Kind: spec.Never, Status: spec.Established,
		Statement: "A result records a time zone other than the one it returns with."}

	// Premise one: the checker really does hand the law the result Decide
	// returned, and that result names CET.
	m := spectest.Machine[zzqaResultZoneState, zzqaResultZoneMsg, zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect]{
		Decider: cairn.Decider[zzqaResultZoneState, zzqaResultZoneMsg, zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect]{
			Initial: func() zzqaResultZoneState { return zzqaResultZoneState{} },
			Decide: func(zzqaResultZoneState, zzqaResultZoneMsg) cairn.Decision[zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect] {
				return cairn.Accept[zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect](zzqaResultZoneResult{At: at}, nil)
			},
			Evolve: func(s zzqaResultZoneState, _ zzqaResultZoneEvent) zzqaResultZoneState { return s },
		},
		Messages: func(*rapid.T, zzqaResultZoneState) zzqaResultZoneMsg { return zzqaResultZoneMsg{} },
		Codecs:   zzqaResultZoneCodecs(),
		Laws: []spec.Law[zzqaResultZoneState, zzqaResultZoneMsg, zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect]{
			{Rule: zzqaResultZoneRule, Check: func(tr spec.Transition[zzqaResultZoneState, zzqaResultZoneMsg, zzqaResultZoneResult, zzqaResultZoneEvent, zzqaResultZoneEffect]) spec.Verdict {
				return spec.Check(tr.Decision.Result.At.Format("MST") == "CET",
					"result names zone %q", tr.Decision.Result.At.Format("MST"))
			}},
		},
	}

	// Premise two: the value the ledger returns is the result decoded through
	// its codec, and the zone name is gone. The law is false for it.
	env, err := m.Codecs.Results.Encode(zzqaResultZoneResult{At: at})
	if err != nil {
		t.Fatalf("encoding the result: %v", err)
	}
	received, err := m.Codecs.Results.Decode(env)
	if err != nil {
		t.Fatalf("decoding the result: %v", err)
	}
	if got := received.At.Format("MST"); got == "CET" {
		t.Fatalf("the codec kept the zone name %q; this is not the case under test", got)
	}

	// The check must not pass: its law is true only for a result the caller
	// never receives.
	if msg, failed, err := spectest.Fails(t, m.Check); err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	} else if !failed {
		t.Fatalf("the check passed a machine whose result names zone CET, but every caller receives the decoded result with zone %q",
			received.At.Format("MST"))
	} else if !strings.Contains(msg, "ZZ1 violated") {
		t.Fatalf("the check failed, but not for the result's zone name: %s", msg)
	}
}
