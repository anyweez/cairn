package spectest_test

// D1 is "The same state and message produce two different decisions." The
// checker judged it by calling Decide twice, one after the other, with the same
// state and message, and comparing the two results. A decision that was stable
// across those two adjacent calls passed however it was produced, so a decider
// that stamps a clock into what it emits — the case the rule exists for, and
// the one README.md warns about ("Never let Decide or Evolve see time,
// randomness, I/O") — passed the check, because a clock does not move between
// two calls a few microseconds apart. The checker now also decides each step's
// state and message once more a message later, so the run below is compared
// with itself and fails.
//
// The machine below is that decider, made deterministic so the check is
// reproducible: the clock ticks once per message, between the calls of one
// step and never inside a step — a clock coarser than the gap between two
// calls. Its state does not fold the stamp (an event that is recorded for an
// entry view but changes nothing), so the run decides the same state and the
// same message forty times over and gets forty different events — a decision
// that depends on something outside its inputs, which the adjacent pair alone
// judged as a pass.

import (
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/spectest"
)

type stampedState struct{ Count int }

// tick is the only message, and it carries nothing: what the decider emits
// depends on the clock alone.
type tick struct{}

// noted is recorded and handed to entry views, and deliberately not folded, so
// the state the next message is decided from never moves.
type noted struct{ At int64 }

type (
	stampedMachine  = spectest.Machine[stampedState, tick, int, noted, struct{}]
	stampedDecision = cairn.Decision[int, noted, struct{}]
)

func stamped(now *int64) cairn.Decider[stampedState, tick, int, noted, struct{}] {
	return cairn.Decider[stampedState, tick, int, noted, struct{}]{
		Initial: func() stampedState { return stampedState{} },
		// The decider stamps the clock it sees into every event it emits. In an
		// application the clock is time.Now().Unix() or similar; here it is a
		// variable the test advances, so the reproduction is deterministic.
		Decide: func(stampedState, tick) stampedDecision {
			return cairn.Accept[int, noted, struct{}](0, []noted{{At: *now}})
		},
		Evolve: func(s stampedState, _ noted) stampedState { return s },
	}
}

// tickOncePerMessage advances the clock between messages, never between the two
// calls one message gets.
func tickOncePerMessage(now *int64) func(*rapid.T, stampedState) tick {
	return func(*rapid.T, stampedState) tick {
		*now++
		return tick{}
	}
}

// A decider whose decision depends on a clock is nondeterministic for the same
// state and message however slowly the clock moves, and D1 must catch it.
func TestDeterminismIsJudgedAcrossTheRunAndNotOnlyWithinOneCallPair(t *testing.T) {
	now := int64(0)
	m := stampedMachine{Decider: stamped(&now), Messages: tickOncePerMessage(&now)}
	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check died instead of judging the machine: %v", err)
	}
	if !failed || !strings.Contains(msg, spectest.Deterministic.ID+" violated") {
		t.Fatalf("the run decided the same state and message with a moving clock, yet no %s violation was reported:\n%s",
			spectest.Deterministic.ID, msg)
	}
}

// The control: the same machine with the stamp taken from its inputs is
// deterministic and must keep passing, so the fix judges the clock rather than
// failing every machine that emits a value it does not fold.
func TestADecisionThatDependsOnItsInputsAloneStillPasses(t *testing.T) {
	m := stampedMachine{
		Decider: cairn.Decider[stampedState, tick, int, noted, struct{}]{
			Initial: func() stampedState { return stampedState{Count: 3} },
			Decide: func(s stampedState, _ tick) stampedDecision {
				return cairn.Accept[int, noted, struct{}](0, []noted{{At: int64(s.Count)}})
			},
			Evolve: func(s stampedState, _ noted) stampedState { return s },
		},
		Messages: tickOncePerMessage(new(int64)),
	}
	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil || failed {
		t.Fatalf("a decider that decides from its inputs alone must pass: err=%v %s", err, msg)
	}
}
