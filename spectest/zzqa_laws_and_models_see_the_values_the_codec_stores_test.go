package spectest_test

// Machine.Codecs says the checker hands "Decide, Evolve, the laws and the
// models ... the values the codec stores — the message and each event encoded
// into its own envelope and decoded back". The ledger does the same: it returns
// the result it decoded from the stored envelope, and folds each event it
// decoded from its own envelope.
//
// spectest gives Decide the stored message and Evolve the stored events, but a
// law and a refinement model are still handed the decision exactly as Decide
// returned it. A field the codec changes in a way codec.EqualRoundTripped
// tolerates — a time.Time's zone *name*, which JSON drops while keeping the
// instant and offset — therefore makes a law about the result or an event, and
// a model about the result, pass against a value no stream stores or caller
// receives.
//
// The tests below assert the premise first: the codec really replaces the zone
// name "CET" with the numeric offset "+0100". They then require the check not
// to pass a machine whose own established rule rejects that stored value.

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

// zzqaStoredZone is the time a fixed zone is encoded from. Its offset is a
// whole number of minutes, so the codec keeps what JSON keeps: the instant and
// the offset, not the zone name.
func zzqaStoredZone() time.Time {
	return time.Date(2024, time.January, 2, 3, 4, 5, 0, time.FixedZone("CET", 3600))
}

// zzqaNumericOffset reports whether Format("MST") fell back to an offset.
func zzqaNumericOffset(zone string) bool {
	return strings.HasPrefix(zone, "+") || strings.HasPrefix(zone, "-")
}

func zzqaStoredZoneCodecs() (*codec.Set[int, time.Time, int, struct{}], *codec.Set[int, int, time.Time, struct{}]) {
	msgs := codec.New[int]()
	codec.Register[int](msgs, "zzqa.stored.msg", 1)
	results := codec.New[time.Time]()
	codec.Register[time.Time](results, "zzqa.stored.result", 1)
	events := codec.New[int]()
	codec.Register[int](events, "zzqa.stored.event", 1)
	machine := &codec.Set[int, time.Time, int, struct{}]{
		Messages: msgs, Results: results, Events: events, Effects: codec.New[struct{}](),
	}

	eventMsgs := codec.New[int]()
	codec.Register[int](eventMsgs, "zzqa.stored.event_msg", 1)
	eventResults := codec.New[int]()
	codec.Register[int](eventResults, "zzqa.stored.event_result", 1)
	eventEvents := codec.New[time.Time]()
	codec.Register[time.Time](eventEvents, "zzqa.stored.clock", 1)
	withEvent := &codec.Set[int, int, time.Time, struct{}]{
		Messages: eventMsgs, Results: eventResults, Events: eventEvents, Effects: codec.New[struct{}](),
	}
	return machine, withEvent
}

// TestALawSeesTheResultTheCodecStores is the result-side case.
func TestALawSeesTheResultTheCodecStores(t *testing.T) {
	at := zzqaStoredZone()
	ruleset, _ := zzqaStoredZoneCodecs()
	rule := spec.Rule{ID: "ZZR1", Kind: spec.Never, Status: spec.Established,
		Statement: "A result carries a numeric offset instead of the zone it was returned with."}

	m := spectest.Machine[int, int, time.Time, int, struct{}]{
		Decider: cairn.Decider[int, int, time.Time, int, struct{}]{
			Initial: func() int { return 0 },
			Decide: func(int, int) cairn.Decision[time.Time, int, struct{}] {
				return cairn.Accept[time.Time, int, struct{}](at, []int{1})
			},
			Evolve: func(s int, e int) int { return s + e },
		},
		Messages: func(t *rapid.T, _ int) int { return rapid.IntRange(1, 1).Draw(t, "msg") },
		Codecs:   ruleset,
		Laws: []spec.Law[int, int, time.Time, int, struct{}]{{Rule: rule,
			Check: func(tr spec.Transition[int, int, time.Time, int, struct{}]) spec.Verdict {
				zone := tr.Decision.Result.Format("MST")
				return spec.Check(!zzqaNumericOffset(zone), "the result carries the offset %q", zone)
			}}},
	}

	env, err := ruleset.Results.Encode(at)
	if err != nil {
		t.Fatalf("encoding the result: %v", err)
	}
	stored, err := ruleset.Results.Decode(env)
	if err != nil {
		t.Fatalf("decoding the result: %v", err)
	}
	if got := stored.Format("MST"); got != "+0100" {
		t.Fatalf("the stored result carries the zone %q, so the codec does not drop the name", got)
	}

	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	}
	if !failed {
		t.Fatalf("the check passed a law about a result the caller never receives: the law sees %q, every caller receives %q: %s",
			at.Format("MST"), stored.Format("MST"), msg)
	}
}

// TestALawSeesTheEventTheCodecStores is the event-side case.
func TestALawSeesTheEventTheCodecStores(t *testing.T) {
	at := zzqaStoredZone()
	_, ruleset := zzqaStoredZoneCodecs()
	rule := spec.Rule{ID: "ZZR2", Kind: spec.Never, Status: spec.Established,
		Statement: "An event carries a numeric offset instead of the zone it was decided with."}

	m := spectest.Machine[int, int, int, time.Time, struct{}]{
		Decider: cairn.Decider[int, int, int, time.Time, struct{}]{
			Initial: func() int { return 0 },
			Decide: func(int, int) cairn.Decision[int, time.Time, struct{}] {
				return cairn.Accept[int, time.Time, struct{}](0, []time.Time{at})
			},
			Evolve: func(s int, _ time.Time) int { return s + 1 },
		},
		Messages: func(t *rapid.T, _ int) int { return rapid.IntRange(1, 1).Draw(t, "msg") },
		Codecs:   ruleset,
		Laws: []spec.Law[int, int, int, time.Time, struct{}]{{Rule: rule,
			Check: func(tr spec.Transition[int, int, int, time.Time, struct{}]) spec.Verdict {
				if len(tr.Decision.Events) != 1 {
					return spec.Fail("the decision carries %d events, want 1", len(tr.Decision.Events))
				}
				zone := tr.Decision.Events[0].Format("MST")
				return spec.Check(!zzqaNumericOffset(zone), "the event carries the offset %q", zone)
			}}},
	}

	env, err := ruleset.Events.Encode(at)
	if err != nil {
		t.Fatalf("encoding the event: %v", err)
	}
	stored, err := ruleset.Events.Decode(env)
	if err != nil {
		t.Fatalf("decoding the event: %v", err)
	}
	if got := stored.Format("MST"); got != "+0100" {
		t.Fatalf("the stored event carries the zone %q, so the codec does not drop the name", got)
	}

	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	}
	if !failed {
		t.Fatalf("the check passed a law about an event the stream never stores: the law sees %q, every stored entry holds %q: %s",
			at.Format("MST"), stored.Format("MST"), msg)
	}
}

// TestAModelSeesTheResultTheCodecStores is the model-side case.
func TestAModelSeesTheResultTheCodecStores(t *testing.T) {
	at := zzqaStoredZone()
	ruleset, _ := zzqaStoredZoneCodecs()
	rule := spec.Rule{ID: "ZZR3", Kind: spec.Refines, Status: spec.Established,
		Statement: "A result carries a numeric offset instead of the zone it was returned with."}
	model := spectest.Model[int, int, int, time.Time]{
		Rule:    rule,
		Initial: func() int { return 0 },
		Step: func(total, _ int) (int, time.Time, *cairn.Refusal) {
			return total + 1, at, nil
		},
		Agree: func(impl, model int) spec.Verdict {
			return spec.Check(impl == model, "state %d, model %d", impl, model)
		},
		SameResult: func(impl, _ time.Time) bool {
			return !zzqaNumericOffset(impl.Format("MST"))
		},
	}

	m := spectest.Machine[int, int, time.Time, int, struct{}]{
		Decider: cairn.Decider[int, int, time.Time, int, struct{}]{
			Initial: func() int { return 0 },
			Decide: func(int, int) cairn.Decision[time.Time, int, struct{}] {
				return cairn.Accept[time.Time, int, struct{}](at, []int{1})
			},
			Evolve: func(s int, e int) int { return s + e },
		},
		Messages: func(t *rapid.T, _ int) int { return rapid.IntRange(1, 1).Draw(t, "msg") },
		Codecs:   ruleset,
		Models:   []spectest.Refinement[int, int, time.Time]{spectest.Refines(model)},
	}

	env, err := ruleset.Results.Encode(at)
	if err != nil {
		t.Fatalf("encoding the result: %v", err)
	}
	stored, err := ruleset.Results.Decode(env)
	if err != nil {
		t.Fatalf("decoding the result: %v", err)
	}
	if got := stored.Format("MST"); got != "+0100" {
		t.Fatalf("the stored result carries the zone %q, so the codec does not drop the name", got)
	}

	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	}
	if !failed {
		t.Fatalf("the check passed a model about a result the caller never receives: the model sees %q, every caller receives %q: %s",
			at.Format("MST"), stored.Format("MST"), msg)
	}
}

// TestALawSeesTheEffectTheCodecStores is the effect-side case. The ledger
// stores an accepted decision's effects in the outbox and hands each dispatch
// the value decoded from the envelope, so a law about an effect is judged
// against that value too.
func TestALawSeesTheEffectTheCodecStores(t *testing.T) {
	at := zzqaStoredZone()
	msgs := codec.New[int]()
	codec.Register[int](msgs, "zzqa.effect_msg", 1)
	results := codec.New[int]()
	codec.Register[int](results, "zzqa.effect_result", 1)
	events := codec.New[int]()
	codec.Register[int](events, "zzqa.effect_event", 1)
	effects := codec.New[time.Time]()
	codec.Register[time.Time](effects, "zzqa.effect", 1)
	ruleset := &codec.Set[int, int, int, time.Time]{Messages: msgs, Results: results, Events: events, Effects: effects}

	rule := spec.Rule{ID: "ZZR4", Kind: spec.Never, Status: spec.Established,
		Statement: "An effect carries a numeric offset instead of the zone it was decided with."}

	m := spectest.Machine[int, int, int, int, time.Time]{
		Decider: cairn.Decider[int, int, int, int, time.Time]{
			Initial: func() int { return 0 },
			Decide: func(int, int) cairn.Decision[int, int, time.Time] {
				return cairn.Accept[int, int, time.Time](0, nil, at)
			},
			Evolve: func(s int, _ int) int { return s },
		},
		Messages: func(t *rapid.T, _ int) int { return rapid.IntRange(1, 1).Draw(t, "msg") },
		Codecs:   ruleset,
		Laws: []spec.Law[int, int, int, int, time.Time]{{Rule: rule,
			Check: func(tr spec.Transition[int, int, int, int, time.Time]) spec.Verdict {
				if len(tr.Decision.Effects) != 1 {
					return spec.Fail("the decision carries %d effects, want 1", len(tr.Decision.Effects))
				}
				zone := tr.Decision.Effects[0].Format("MST")
				return spec.Check(!zzqaNumericOffset(zone), "the effect carries the offset %q", zone)
			}}},
	}

	env, err := ruleset.Effects.Encode(at)
	if err != nil {
		t.Fatalf("encoding the effect: %v", err)
	}
	stored, err := ruleset.Effects.Decode(env)
	if err != nil {
		t.Fatalf("decoding the effect: %v", err)
	}
	if got := stored.Format("MST"); got != "+0100" {
		t.Fatalf("the stored effect carries the zone %q, so the codec does not drop the name", got)
	}

	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	}
	if !failed {
		t.Fatalf("the check passed a law about an effect no handler receives: the law sees %q, every dispatch receives %q: %s",
			at.Format("MST"), stored.Format("MST"), msg)
	}
}
