// Package spectest checks a Decider against its rules by generating message
// sequences with rapid and judging every transition.
//
// Besides the rules a machine declares, every machine is held to the
// framework's own rules (the D-series below). They are what make the ledger
// trustworthy: a decision that is not deterministic cannot be replayed, and an
// Evolve that mutates its input makes the state a stream rebuilds differ from
// the one it ran with.
package spectest

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"sync"

	"pgregory.net/rapid"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/spec"
)

// The framework's rules. Every machine is held to them.
var (
	Deterministic = spec.Rule{ID: "D1", Kind: spec.Never, Status: spec.Established,
		Statement: "The same state and message produce two different decisions."}
	Total = spec.Rule{ID: "D2", Kind: spec.Never, Status: spec.Established,
		Statement: "Initial, Decide or Evolve panics."}
	RefusalInert = spec.Rule{ID: "D3", Kind: spec.Never, Status: spec.Established,
		Statement: "A refused decision carries events or effects."}
	Isolated = spec.Rule{ID: "D4", Kind: spec.Never, Status: spec.Established,
		Statement: "Decide or Evolve modifies the state it was given."}
	Replayable = spec.Rule{ID: "D5", Kind: spec.Never, Status: spec.Established,
		Statement: "Folding a run's events from the initial state ends anywhere but where the run did."}
	Encodable = spec.Rule{ID: "D6", Kind: spec.Never, Status: spec.Established,
		Statement: "A message, result, event or effect does not survive encoding and decoding unchanged."}
	Snapshottable = spec.Rule{ID: "D7", Kind: spec.Never, Status: spec.Established,
		Statement: "A state does not survive a JSON snapshot round trip unchanged."}
)

// Machine is a Decider with everything needed to check it.
type Machine[S, M, R, Ev, Ef any] struct {
	Decider cairn.Decider[S, M, R, Ev, Ef]

	// Messages draws the next message for the current state. Draw from the
	// state (an existing option, a member who has a position) to reach deep
	// states, and draw unconstrained values too, or refusals go untested.
	Messages func(t *rapid.T, state S) M

	Laws       []spec.Law[S, M, R, Ev, Ef]
	Changes    []spec.Change[S, M]
	Invariants []spec.Invariant[S]
	Models     []Refinement[S, M, R]

	// Equal compares states, for the replay (D5) and the snapshot round trip
	// (D7). Defaults to codec.EqualRoundTripped, which compares a time by its
	// instant and offset — what JSON keeps and the ledger stores — rather than
	// by the monotonic clock reading and *Location it drops, and treats two
	// NaNs of the same float type as the same value.
	Equal func(a, b S) bool

	// Steps caps the messages in one run. Defaults to 40.
	Steps int

	// Codecs, when given, are round-tripped on every message, accepted result,
	// event and effect. A nil codec in the set is not checked. Decide, Evolve,
	// the laws and the models are handed the values the codec stores — the
	// message, each event in its own envelope, each effect, and the accepted
	// result, each encoded and decoded back — so a codec that changes a value is
	// judged as the ledger judges it, not against a state no stream reaches. A
	// message the decider refused is not round-tripped when the codec cannot
	// store it: the ledger answers the refusal without writing an entry, so the
	// message never has to survive a codec.
	Codecs *codec.Set[M, R, Ev, Ef]

	// Snapshots says the state is persisted as JSON, so it must round-trip.
	Snapshots bool

	// AllowVacuous lists the IDs of established rules that may pass without
	// ever applying. Any other established rule that never applies in a full
	// Check fails it: the generator never reaches the rule, so it proves
	// nothing.
	//
	// An ID may name only one rule. An entry whose ID two different rules
	// carry is refused rather than exempting both, since the checker cannot
	// tell which of them was meant. The same rule value reached by more than
	// one check is one rule, so listing its ID is unambiguous.
	AllowVacuous []string
}

// vacuityRuns is how many runs a Check needs before an established rule that
// never applied fails it. It is rapid's default check count. Shorter checks
// (-short, a lowered -rapid.checks, a test deadline) only report vacuity,
// since a rarely applied rule can miss a few runs by chance.
const vacuityRuns = 100

// Check runs the machine under rapid. Established rules fail the test, with a
// shrunk counterexample, as does an established rule that never applies;
// proposed rules and rule health are reported in the log.
func (m Machine[S, M, R, Ev, Ef]) Check(t rapid.TB) {
	t.Helper()
	m.CheckReport(t)
}

func (m Machine[S, M, R, Ev, Ef]) rules() []spec.Rule {
	rules := []spec.Rule{Deterministic, Total, RefusalInert, Isolated, Replayable}
	if m.Codecs != nil {
		rules = append(rules, Encodable)
	}
	if m.Snapshots {
		rules = append(rules, Snapshottable)
	}
	for _, l := range m.Laws {
		rules = append(rules, l.Rule)
	}
	for _, c := range m.Changes {
		rules = append(rules, c.Rule)
	}
	for _, i := range m.Invariants {
		rules = append(rules, i.Rule)
	}
	for _, r := range m.Models {
		rules = append(rules, r.rule())
	}
	return rules
}

// judge records a verdict. An established failure stops the run so rapid can
// shrink it; a proposed one is noted and the run goes on.
func judge(rt *rapid.T, outer rapid.TB, rep *report, trace *[]string, rule spec.Rule, v spec.Verdict) {
	rep.count(rule, v)
	detail, failed := v.Failed()
	if !failed {
		return
	}
	if rule.Status == spec.Proposed {
		rep.proposed(rule, detail, *trace)
		return
	}
	// Under Fails, record the first violation instead of failing rapid: a rapid
	// failure would shrink it and save a fail file, both of which read the
	// process-wide rapid flags Fails would have to change — a data race with a
	// concurrent Check. See recorder.recordViolation. The recorder is found
	// through rt's context, so a caller that nested this check in its own
	// rapid.Check is still caught.
	if c := failsRecorder(rt); c != nil {
		c.recordViolation(rule, detail)
		return
	}
	markViolation(outer)
	rt.Fatalf("%s violated: %s\n  rule: %s", rule.ID, detail, rule.Statement)
}

// collectorStopped reports that Fails has already recorded a rule violation
// or a check that died, so the rest of the check proves nothing and can be
// skipped.
func collectorStopped(t rapid.TB) bool {
	if r := failsRecorder(t); r != nil {
		return r.stopping()
	}
	return false
}

func (m Machine[S, M, R, Ev, Ef]) run(rt *rapid.T, outer rapid.TB, rep *report) {
	if collectorStopped(outer) {
		return
	}
	var trace []string
	j := func(rule spec.Rule, v spec.Verdict) {
		if collectorStopped(outer) {
			return
		}
		judge(rt, outer, rep, &trace, rule, v)
	}

	initial, ok := guard(func() S { return m.Decider.Initial() })
	j(Total, spec.Check(ok, "Initial panicked: %v", initial.panic))
	state := initial.value

	models := make([]refinementRun[S, M, R], len(m.Models))
	for i, r := range m.Models {
		models[i] = r.start()
		j(r.rule(), models[i].agrees(state))
	}
	m.checkState(j, state)
	m.checkSnapshot(j, state)

	// D1 is judged at two spans. Within a step Decide is called twice on one
	// state and message, which catches an input that moves between two calls.
	// An input that moves only between messages — a clock read once per
	// request, a counter the generator bumps, a cache the decider owns — agrees
	// across that pair and differs a message later, so the previous step's
	// state and message are decided once more at the start of each step. Every
	// step's pair is thus decided at two instants, and the spans they cover run
	// from the first message to the last, so an input that moves at least once
	// while the run runs is compared and fails. An input that moves more slowly
	// than the whole run — a wall clock ticking once a second across a check
	// that takes microseconds — is beyond a fast check however often it samples
	// the run, and shows up as an Emitted divergence in Verify against stored
	// history instead.
	var (
		priorState    S
		priorMsg      M
		priorDecision cairn.Decision[R, Ev, Ef]
		havePrior     bool
	)

	var events []Ev
	steps := rapid.IntRange(1, m.Steps).Draw(rt, "steps")
	for step := 1; step <= steps; step++ {
		if collectorStopped(outer) {
			return
		}
		// Every user callback below is handed a copy of what the run owns, the
		// way the ledger hands Decide the value it decoded. A state, message or
		// decision holds slices, maps and pointers, so passing the run's own
		// value would let a check that sorts one — an ordinary way to write
		// "these are in order" — change what later messages are decided from
		// and what D5 folds, and report the checker's write as a divergence in
		// the machine.
		msg := m.Messages(rt, clone(state))
		trace = append(trace, fmt.Sprintf("%d. %s", step, describe(msg)))

		// D1's wider span: the previous step's state and message, decided again
		// after a message has passed. Each call gets its own copy of the
		// message, as the pair below does, so a decider that normalises its
		// input is judged on the value the ledger hands it and not on the one
		// the earlier call left behind.
		if havePrior {
			again, againOK := guard(func() cairn.Decision[R, Ev, Ef] {
				return m.Decider.Decide(clone(priorState), clone(priorMsg))
			})
			j(Total, spec.Check(againOK, "Decide panicked when called again with %+v: %v", priorMsg, again.panic))
			if againOK {
				j(Deterministic, spec.Check(codec.EqualRoundTripped(priorDecision, again.value),
					"decided %+v, then %+v a message later", priorDecision, again.value))
			}
		}

		before := fingerprint(state)
		// Decide is handed the message the ledger hands it: the value decoded
		// back from the envelope the entry stores, which is also the message a
		// replay reads. A codec changes a message without changing the instant
		// — it keeps a time's offset and drops its zone name — and D6 tolerates
		// that, so a decider that reads the name would otherwise be judged
		// against a state no stream reaches. msg stays as sent for the trace and
		// for D6, which judges the message the caller sent and the entry holds;
		// the laws, changes and models get the same value Decide did, so a
		// transition is one the ledger can produce.
		on, recorded := m.storedMessage(msg)
		// Each call gets its own copy of that value: one live value shared by
		// both calls would answer "did the first call change its input?" under
		// D1's name.
		first, ok := guard(func() cairn.Decision[R, Ev, Ef] { return m.Decider.Decide(state, clone(on)) })
		j(Total, spec.Check(ok, "Decide panicked on %+v: %v", on, first.panic))
		decision := first.value
		j(Isolated, spec.Check(fingerprint(state) == before, "Decide modified its state for %+v", on))

		second, secondOK := guard(func() cairn.Decision[R, Ev, Ef] { return m.Decider.Decide(state, clone(on)) })
		j(Total, spec.Check(secondOK, "Decide panicked on its second call with %+v: %v", on, second.panic))
		j(Isolated, spec.Check(fingerprint(state) == before, "Decide modified its state on its second call for %+v", on))
		if ok && secondOK {
			j(Deterministic, spec.Check(codec.EqualRoundTripped(decision, second.value),
				"decided %+v, then %+v", decision, second.value))
		}
		if ok {
			// The decision is copied: the run goes on to hand it to the codecs and
			// the laws, and a write through one of those would otherwise look like
			// a decider whose answer moved between messages.
			priorState, priorMsg, priorDecision, havePrior = clone(state), clone(on), clone(decision), true
		}

		j(RefusalInert, spec.Check(!decision.Refused() || (len(decision.Events) == 0 && len(decision.Effects) == 0),
			"refused %s but carried %d events and %d effects", decision.Refusal, len(decision.Events), len(decision.Effects)))

		after := state
		// The states the message's events pass through. Folding a stream's
		// events from a snapshot passes through them one at a time too, so each
		// is reached, and each is checked against the invariants — not only the
		// state the whole message nets to.
		var folded []S
		// The ledger stores a decision's events before it folds them, and folds
		// the values it reads back: every event in its own envelope, decoded on
		// its own. So two events that name one pointer, map or slice reach
		// Evolve as two values, and a value the codec changes reaches it as the
		// stored value. The decided events stay the ones D6 round-trips.
		for _, e := range m.storedEvents(decision.Events) {
			mark := fingerprint(after)
			next, ok := guard(func() S { return m.Decider.Evolve(after, e) })
			j(Total, spec.Check(ok, "Evolve panicked on %+v: %v", e, next.panic))
			j(Isolated, spec.Check(fingerprint(after) == mark, "Evolve modified its state for %+v", e))
			after = next.value
			folded = append(folded, after)
		}

		if decision.Refused() {
			trace[len(trace)-1] += fmt.Sprintf(" → refused %s", decision.Refusal.Code)
		} else {
			trace[len(trace)-1] += " → " + describeAll(decision.Events)
		}
		rt.Log(trace[len(trace)-1])

		m.checkCodecs(j, msg, decision)

		// The ledger stores the accepted result, each event and each effect in
		// its own envelope and hands the decoded values back, so a law or a model
		// is judged on a transition a stream can produce: the result a caller
		// receives, the events the stream stores and reloads, and the effects the
		// outbox delivers. The events are decoded afresh here, not shared with
		// the fold above, so a fold's write cannot reach a law or the replay.
		stored := m.storedDecision(decision, recorded)
		tr := spec.Transition[S, M, R, Ev, Ef]{Before: state, Msg: on, Decision: stored, After: after}
		for _, l := range m.Laws {
			j(l.Rule, checked(func() spec.Verdict { return l.Check(clone(tr)) }))
		}
		for _, c := range m.Changes {
			j(c.Rule, checked(func() spec.Verdict { return c.Check(clone(state), clone(on), clone(after)) }))
		}
		for i, r := range models {
			for _, v := range r.step(on, stored.Result, stored.Refusal, after) {
				j(m.Models[i].rule(), v)
			}
		}

		// D5 replays the history the ledger stores, decoded again as a reload
		// decodes it: every event in its own envelope, so no two events share a
		// value a fold can write through, and the replayed value is the stored
		// one rather than the event the fold above left behind.
		events = append(events, m.storedEvents(decision.Events)...)
		state = after
		// Checked where they always were, after the laws and changes, so a
		// transition a law already rejects stays attributed to that law. A
		// message with no events adds the state it leaves unchanged, so each
		// state a message reaches is judged once, not a second time at the
		// boundary when the last event already reached it.
		if len(folded) == 0 {
			folded = []S{state}
		}
		for _, s := range folded {
			m.checkState(j, s)
		}
		// The ledger snapshots the state after the whole message, not the
		// states the fold passed through, so the round trip is checked here.
		m.checkSnapshot(j, state)
	}

	// The replay is the call Replayable exists to judge, so a panic in it is
	// attributed to D5 rather than escaping to rapid as an unnamed harness
	// panic.
	replayed, ok := guard(func() S { return m.Decider.Fold(m.Decider.Initial(), events) })
	if !ok {
		j(Replayable, spec.Fail("replaying the run's events panicked: %v", replayed.panic))
		return
	}
	same, equalOK := guard(func() bool { return m.Equal(replayed.value, state) })
	if !equalOK {
		j(Replayable, spec.Fail("comparing the replayed state panicked: %v", same.panic))
		return
	}
	j(Replayable, spec.Check(same.value, "folded %+v, ran to %+v", replayed.value, state))
	rep.ran()
}

// checkState checks every invariant against one state.
func (m Machine[S, M, R, Ev, Ef]) checkState(j func(spec.Rule, spec.Verdict), state S) {
	for _, inv := range m.Invariants {
		j(inv.Rule, checked(func() spec.Verdict { return inv.Check(clone(state)) }))
	}
}

// checkSnapshot checks D7 against one state: it must survive the JSON round
// trip the ledger stores snapshots through. The ledger snapshots the state
// after a whole message, so this is a message-boundary guarantee rather than
// one about every state a fold passes through.
func (m Machine[S, M, R, Ev, Ef]) checkSnapshot(j func(spec.Rule, spec.Verdict), state S) {
	if !m.Snapshots {
		return
	}
	j(Snapshottable, checked(func() spec.Verdict {
		data, err := json.Marshal(state)
		var back S
		if err == nil {
			err = json.Unmarshal(data, &back)
		}
		if err == nil && m.Equal(state, back) {
			return spec.Pass
		}
		return spec.Fail("state %s came back as %s (%v)", describeRoundTrip(state), describeRoundTrip(back), err)
	}))
}

// storedMessage is the message the ledger hands Decide: the value decoded back
// from the envelope the entry stores, which is what a replay reads. Without a
// message codec there is no stored copy, so the message as sent is all the
// checker has; a message the codec cannot store is decided as it was sent too,
// exactly as the ledger decides a message it cannot encode, and D6 reports it.
// A codec that panics is reported by D6 when checkCodecs runs the same round
// trip, so the run goes on with the message as sent.
//
// The second result says whether the ledger records an entry for the message,
// which decides what the refusal of it carries: a message the codec cannot
// store and read back is answered without an entry, so its refusal is returned
// as the decider made it. A machine with no message codec cannot tell, and the
// refusal's own text is all that is left to go on.
func (m Machine[S, M, R, Ev, Ef]) storedMessage(msg M) (M, bool) {
	if m.Codecs == nil {
		return msg, true
	}
	var storable bool
	stored, ok := guard(func() M {
		v, s := storedAs(m.Codecs.Messages, msg)
		storable = s
		return v
	})
	if !ok || !storable {
		return msg, false
	}
	return stored.value, true
}

// storedDecision is the decision as the ledger records and returns it: an
// accepted result decoded back from the envelope the entry stores, each event
// decoded back from its own envelope, and each effect as the outbox stores and
// delivers it. A refusal stores no result, so the zero R is what a caller
// receives for it, and its text is the text the ledger rewrites and returns,
// unless the message itself was never recorded. A value the codec cannot store
// is copied as Decide produced it, so the run goes on and D6 reports the one
// that cannot be stored.
func (m Machine[S, M, R, Ev, Ef]) storedDecision(d cairn.Decision[R, Ev, Ef], recorded bool) cairn.Decision[R, Ev, Ef] {
	stored := d
	if d.Refused() {
		var zero R
		stored.Result = zero
		stored.Refusal = storedRefusal(d.Refusal, recorded)
		return stored
	}
	stored.Result = m.storedResult(d.Result)
	stored.Events = m.storedEvents(d.Events)
	stored.Effects = m.storedEffects(d.Effects)
	return stored
}

// storedRefusal is the refusal a caller receives for an entry the ledger
// records: json.Marshal rewrites text that is not valid UTF-8 to U+FFFD, and
// the ledger stores and returns that rewritten text. A refusal the ledger
// answers without recording — a message it could not store, an unstorable code,
// or a NUL in its message — is returned as the decider made it, so it is left
// alone.
func storedRefusal(r *cairn.Refusal, recorded bool) *cairn.Refusal {
	if !recorded || r == nil || !cairn.StorableText(r.Code) || strings.ContainsRune(r.Message, 0) {
		return r
	}
	data, err := json.Marshal(r)
	if err != nil {
		return r
	}
	out := &cairn.Refusal{}
	if err := json.Unmarshal(data, out); err != nil {
		return r
	}
	return out
}

// storedResult is the result the ledger returns: the value decoded back from
// the envelope the entry stores, through the same upcasters a retry reads.
func (m Machine[S, M, R, Ev, Ef]) storedResult(result R) R {
	var c *codec.Codec[R]
	if m.Codecs != nil {
		c = m.Codecs.Results
	}
	stored, ok := guard(func() R { v, _ := storedAs(c, result); return v })
	if !ok {
		return clone(result)
	}
	return stored.value
}

// storedEvents is the decision's events as the ledger folds them: each encoded
// and decoded on its own, so a value the codec changes and two events that
// share one object both arrive as the values a stream stores and reloads. An
// event the codec cannot store is copied as Decide produced it, so the run
// still folds a value and D6 reports the one that cannot be stored. Each call
// decodes afresh, so a fold's write cannot reach a later replay.
func (m Machine[S, M, R, Ev, Ef]) storedEvents(decided []Ev) []Ev {
	var c *codec.Codec[Ev]
	if m.Codecs != nil {
		c = m.Codecs.Events
	}
	return storedValues(c, decided)
}

// storedEffects is the decision's effects as the outbox stores and delivers
// them: each encoded into its own envelope and decoded back, so a law reads
// the effect a dispatcher receives. An effect the codec cannot store is copied
// as Decide produced it, so the run goes on and D6 reports it.
func (m Machine[S, M, R, Ev, Ef]) storedEffects(decided []Ef) []Ef {
	var c *codec.Codec[Ef]
	if m.Codecs != nil {
		c = m.Codecs.Effects
	}
	return storedValues(c, decided)
}

func storedValues[T any](c *codec.Codec[T], decided []T) []T {
	out := make([]T, len(decided))
	for i, e := range decided {
		stored, ok := guard(func() T { v, _ := storedAs(c, e); return v })
		if !ok {
			out[i] = clone(e)
			continue
		}
		out[i] = stored.value
	}
	return out
}

// storedAs is the round trip the ledger writes for one message or event: v
// encoded into its own envelope and decoded back out of it. ok is false when
// there is no codec or it cannot store v; the value returned is then a copy of
// v, which the run goes on with so that D6 can report the value that could not
// be stored.
func storedAs[T any](c *codec.Codec[T], v T) (T, bool) {
	if c == nil {
		return clone(v), false
	}
	env, err := c.Encode(v)
	if err != nil {
		return clone(v), false
	}
	back, err := c.Decode(env)
	if err != nil {
		return clone(v), false
	}
	return back, true
}

func (m Machine[S, M, R, Ev, Ef]) checkCodecs(j func(spec.Rule, spec.Verdict), msg M, d cairn.Decision[R, Ev, Ef]) {
	if m.Codecs == nil {
		return
	}
	// A codec calls the value's own marshaller, which is user code, so the
	// round trip is wrapped like the laws and changes: a panic is a D6
	// violation rather than an unnamed crash of the whole run.
	encodable := func(check func() spec.Verdict) { j(Encodable, checked(check)) }
	encodable(func() spec.Verdict { return roundTripMaybeRefused(m.Codecs.Messages, msg, d.Refused()) })
	if !d.Refused() {
		encodable(func() spec.Verdict { return roundTrip(m.Codecs.Results, d.Result) })
	}
	for _, e := range d.Events {
		encodable(func() spec.Verdict { return roundTrip(m.Codecs.Events, e) })
	}
	for _, e := range d.Effects {
		encodable(func() spec.Verdict { return roundTrip(m.Codecs.Effects, e) })
	}
}

func roundTrip[T any](c *codec.Codec[T], v T) spec.Verdict {
	return roundTripMaybeRefused(c, v, false)
}

// roundTripMaybeRefused is roundTrip for the generated message. When the
// decider refused the message and the codec rejects it as not storable, the
// rule does not apply: the ledger answers the refusal without recording an
// entry, so the message never has to survive a codec. A message that is
// accepted, or a refusal whose message encodes, still must round-trip, because
// the ledger either stores it or errors. A message the codec rejects for any
// other reason is a machine fault even when refused: the ledger answers a
// refusal without an entry only for a NotStorableError.
func roundTripMaybeRefused[T any](c *codec.Codec[T], v T, refused bool) spec.Verdict {
	if c == nil {
		return spec.NA
	}
	env, err := c.Encode(v)
	if err != nil {
		var notStorable *codec.NotStorableError
		if refused && errors.As(err, &notStorable) {
			return spec.NA
		}
		return spec.Fail("%v", err)
	}
	// Through bytes, as the ledger stores it.
	raw, err := json.Marshal(env)
	if err != nil {
		return spec.Fail("%v", err)
	}
	var stored codec.Envelope
	if err := json.Unmarshal(raw, &stored); err != nil {
		return spec.Fail("%v", err)
	}
	back, err := c.Decode(stored)
	if err != nil {
		return spec.Fail("%v", err)
	}
	if codec.EqualRoundTripped(v, back) {
		return spec.Pass
	}
	return spec.Fail("%s came back as %s", describeRoundTrip(v), describeRoundTrip(back))
}

// describe renders a value with its type's short name, so a trace reads
// "SavePosition{By:ana ...}" rather than an anonymous "{By:ana ...}".
func describe(v any) string {
	name := fmt.Sprintf("%T", v)
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		name = name[i+1:]
	}
	return name + fmt.Sprintf("%+v", v)
}

func describeAll[T any](vs []T) string {
	if len(vs) == 0 {
		return "no events"
	}
	parts := make([]string, len(vs))
	for i, v := range vs {
		parts[i] = describe(v)
	}
	return strings.Join(parts, ", ")
}

// checked runs a rule's check, turning a panic in the check itself into a
// violation of that rule rather than a crash of the whole run.
func checked(check func() spec.Verdict) spec.Verdict {
	v, ok := guard(check)
	if !ok {
		return spec.Fail("the check panicked: %v", v.panic)
	}
	return v.value
}

type guarded[T any] struct {
	value T
	panic any
}

func guard[T any](f func() T) (g guarded[T], ok bool) {
	defer func() {
		if p := recover(); p != nil {
			g.panic, ok = p, false
		}
	}()
	return guarded[T]{value: f()}, true
}

// ---- refinement -------------------------------------------------------------

// Model is a reference model: a second, simpler statement of what the machine
// does, over its own state. It is written without looking at the
// implementation, and the check is that the two agree on every message.
type Model[MS, S, M, R any] struct {
	Rule    spec.Rule
	Initial func() MS
	// Step is the model's answer to a message: its next state, the result it
	// expects, and the refusal it expects (nil to accept). Only refusal codes
	// are compared.
	Step func(model MS, msg M) (MS, R, *cairn.Refusal)
	// Agree is the abstraction function and its comparison in one: Pass when
	// the implementation's state matches the model's.
	Agree func(impl S, model MS) spec.Verdict
	// SameResult compares results. Defaults to reflect.DeepEqual.
	SameResult func(impl, model R) bool
}

// Refinement is a model the runner checks a machine against.
type Refinement[S, M, R any] interface {
	rule() spec.Rule
	start() refinementRun[S, M, R]
}

type refinementRun[S, M, R any] interface {
	agrees(impl S) spec.Verdict
	step(msg M, result R, refusal *cairn.Refusal, after S) []spec.Verdict
}

// Refines turns a model into a refinement check.
func Refines[MS, S, M, R any](m Model[MS, S, M, R]) Refinement[S, M, R] {
	if m.SameResult == nil {
		m.SameResult = func(a, b R) bool { return reflect.DeepEqual(a, b) }
	}
	return model[MS, S, M, R]{m}
}

type model[MS, S, M, R any] struct{ def Model[MS, S, M, R] }

func (m model[MS, S, M, R]) rule() spec.Rule { return m.def.Rule }

func (m model[MS, S, M, R]) start() refinementRun[S, M, R] {
	r := &modelRun[MS, S, M, R]{def: m.def}
	initial, ok := guard(func() MS { return m.def.Initial() })
	if !ok {
		r.initial = spec.Fail("the model's Initial panicked: %v", initial.panic)
		r.diverged = true
		return r
	}
	r.state = initial.value
	return r
}

// modelStep is one answer from a model's Step, so the call can be guarded as a
// single value.
type modelStep[MS, R any] struct {
	next    MS
	want    R
	refusal *cairn.Refusal
}

type modelRun[MS, S, M, R any] struct {
	def   Model[MS, S, M, R]
	state MS
	// initial is a failure to build the model's starting state. It is judged
	// as the model's first comparison, so a Proposed model reports it and an
	// Established one fails, rather than the panic escaping to rapid.
	initial spec.Verdict
	// diverged is set at the model's first disagreement. A proposed model's run
	// goes on, but there is no mapping back from the machine's state, so every
	// later comparison would only repeat the first.
	diverged bool
}

func (r *modelRun[MS, S, M, R]) agrees(impl S) spec.Verdict {
	if _, failed := r.initial.Failed(); failed {
		return r.initial
	}
	// The model's state is the checker's, not the callback's: Agree is the
	// natural place to sort a slice so two states compare as multisets, and a
	// write through it must not change what the next Step computes.
	v := modelChecked("Agree", func() spec.Verdict { return r.def.Agree(clone(impl), clone(r.state)) })
	_, r.diverged = v.Failed()
	return v
}

// modelChecked runs a model's own function, turning a panic in it into a
// violation of the model's rule, as checked does for a law, change or
// invariant.
func modelChecked(what string, check func() spec.Verdict) spec.Verdict {
	v, ok := guard(check)
	if !ok {
		return spec.Fail("the model's %s panicked: %v", what, v.panic)
	}
	return v.value
}

func (r *modelRun[MS, S, M, R]) step(msg M, result R, refusal *cairn.Refusal, after S) []spec.Verdict {
	if r.diverged {
		return nil
	}
	verdicts := r.compare(msg, result, refusal, after)
	for _, v := range verdicts {
		if _, failed := v.Failed(); failed {
			r.diverged = true
		}
	}
	return verdicts
}

func (r *modelRun[MS, S, M, R]) compare(msg M, result R, refusal *cairn.Refusal, after S) []spec.Verdict {
	step, ok := guard(func() modelStep[MS, R] {
		next, want, wantRefusal := r.def.Step(clone(r.state), clone(msg))
		return modelStep[MS, R]{next: next, want: want, refusal: wantRefusal}
	})
	if !ok {
		return []spec.Verdict{spec.Fail("the model's Step panicked on %s: %v", describe(msg), step.panic)}
	}
	next, want, wantRefusal := step.value.next, step.value.want, step.value.refusal
	code := func(r *cairn.Refusal) string {
		if r == nil {
			return "accepted"
		}
		return "refused " + r.Code
	}
	verdicts := []spec.Verdict{
		spec.Check(code(refusal) == code(wantRefusal), "machine %s, model %s", code(refusal), code(wantRefusal)),
	}
	if refusal == nil && wantRefusal == nil {
		verdicts = append(verdicts, modelChecked("SameResult", func() spec.Verdict {
			// want can share a slice or map with the state Step returned, so
			// comparing it must not rewrite the model's next state either.
			return spec.Check(r.def.SameResult(clone(result), clone(want)), "machine returned %+v, model %+v", result, want)
		}))
	}
	if wantRefusal == nil {
		r.state = next
	}
	return append(verdicts, modelChecked("Agree", func() spec.Verdict { return r.def.Agree(clone(after), clone(r.state)) }))
}

// ---- report -----------------------------------------------------------------

type tally struct {
	rule              spec.Rule
	judged, applied   int
	failures          int
	haveFailure       bool
	firstFailure      string
	firstFailureTrace []string
}

// report keys a tally by the whole rule value rather than by its ID. Two
// different rules that share an ID are then separate rules, so a vacuous one is
// reported even when the other applies; the same rule value used by more than
// one check still shares one tally, because it is the same rule.
type report struct {
	mu    sync.Mutex
	runs  int
	order []spec.Rule
	rules map[spec.Rule]*tally
}

func newReport() *report { return &report{rules: map[spec.Rule]*tally{}} }

// ran records a run rapid completed. A draw rejected with rapid.T.Skip unwinds
// the generator before this, so the count matches rapid's valid runs rather
// than its attempts; a short check therefore stays under vacuityRuns however
// many draws the generator rejects.
func (r *report) ran() {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs++
}

func (r *report) declare(rule spec.Rule) {
	if _, ok := r.rules[rule]; ok {
		return
	}
	r.order = append(r.order, rule)
	r.rules[rule] = &tally{rule: rule}
}

func (r *report) count(rule spec.Rule, v spec.Verdict) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.rules[rule]
	t.judged++
	if v.Applies() {
		t.applied++
	}
}

func (r *report) proposed(rule spec.Rule, detail string, trace []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.rules[rule]
	t.failures++
	if !t.haveFailure || len(trace) < len(t.firstFailureTrace) {
		t.haveFailure = true
		t.firstFailure = detail
		t.firstFailureTrace = append([]string(nil), trace...)
	}
}

func (r *report) log(t rapid.TB) {
	t.Helper()
	var b strings.Builder
	b.WriteString("rule health (applied / judged):\n")
	rules := append([]spec.Rule(nil), r.order...)
	sort.SliceStable(rules, func(i, j int) bool { return rules[i].Status < rules[j].Status })
	for _, rule := range rules {
		tl := r.rules[rule]
		note := ""
		switch {
		case tl.applied == 0:
			note = "  VACUOUS: never applied"
		case tl.failures > 0:
			note = fmt.Sprintf("  %d violations", tl.failures)
		}
		fmt.Fprintf(&b, "  %-6s %-11s %7d / %-7d%s\n", rule.ID, tl.rule.Status, tl.applied, tl.judged, note)
	}
	t.Log(b.String())

	for _, rule := range rules {
		tl := r.rules[rule]
		if tl.failures == 0 {
			continue
		}
		t.Logf("proposed rule %s would fail: %s\n  rule: %s\n  shortest trace seen:\n    %s",
			rule.ID, tl.firstFailure, tl.rule.Statement, strings.Join(tl.firstFailureTrace, "\n    "))
	}
}

// kindsMatch fails t for a rule whose Kind disagrees with how it is checked:
// a model's rule must be Refines, and a law, change or invariant's must not
// be, since nothing compares it with a model.
func (m Machine[S, M, R, Ev, Ef]) kindsMatch(t rapid.TB) bool {
	t.Helper()
	ok := true
	notRefines := func(r spec.Rule, how string) {
		if r.Kind == spec.Refines {
			markViolation(t)
			t.Errorf("%s is checked by %s, not a model, so its Kind cannot be Refines", r.ID, how)
			ok = false
		}
	}
	for _, l := range m.Laws {
		notRefines(l.Rule, "a law")
	}
	for _, c := range m.Changes {
		notRefines(c.Rule, "a change")
	}
	for _, i := range m.Invariants {
		notRefines(i.Rule, "an invariant")
	}
	for _, r := range m.Models {
		if r.rule().Kind != spec.Refines {
			markViolation(t)
			t.Errorf("%s is checked by a model, so its Kind must be Refines", r.rule().ID)
			ok = false
		}
	}
	return ok
}

// declares returns the rules the machine declares under this ID, one per
// distinct rule value, in declaration order.
func (r *report) declares(id string) []spec.Rule {
	var declared []spec.Rule
	for _, rule := range r.order {
		if rule.ID == id {
			declared = append(declared, rule)
		}
	}
	return declared
}

// gateVacuity fails t for every established rule that never applied, unless
// allowed names it. Proposed rules only report, so their vacuity does too.
//
// A rule is identified by its whole value, so an AllowVacuous entry is only an
// exemption when it names exactly one of the machine's rules. An entry whose
// ID two different rules carry is refused, because exempting both would report
// neither and silently prove less than the check claims.
func (r *report) gateVacuity(t rapid.TB, allowed []string) {
	t.Helper()
	exempt := make(map[string]bool, len(allowed))
	for _, id := range allowed {
		switch declared := r.declares(id); len(declared) {
		case 0:
			markViolation(t)
			t.Errorf("AllowVacuous names %s, which is not one of the machine's rules", id)
		case 1:
			exempt[id] = true
		default:
			markViolation(t)
			t.Errorf("AllowVacuous names %s, which %d different rules declare, so it cannot say which one may go unapplied (a rule is identified by its whole declaration, not only its ID)",
				id, len(declared))
		}
	}
	var vacuous []*tally
	for _, rule := range r.order {
		tl := r.rules[rule]
		if tl.applied == 0 && tl.rule.Status == spec.Established && !exempt[rule.ID] {
			vacuous = append(vacuous, tl)
		}
	}
	if len(vacuous) == 0 {
		return
	}
	if r.runs < vacuityRuns {
		t.Logf("vacuity not enforced: %d runs, fewer than %d", r.runs, vacuityRuns)
		return
	}
	for _, tl := range vacuous {
		markViolation(t)
		t.Errorf("%s is vacuous: it never applied in %d runs, so the generator never reaches it (list it in AllowVacuous if that is expected)\n  rule: %s",
			tl.rule.ID, r.runs, tl.rule.Statement)
	}
}

// Violation is a proposed rule's first counterexample.
type Violation struct {
	Rule   spec.Rule
	Detail string
	Trace  []string
}

// CheckReport runs Check and also returns the proposed rules that failed, for
// tests that assert a proposed rule is (or is not yet) satisfied.
func (m Machine[S, M, R, Ev, Ef]) CheckReport(t rapid.TB) []Violation {
	t.Helper()
	if m.Equal == nil {
		m.Equal = func(a, b S) bool { return codec.EqualRoundTripped(a, b) }
	}
	if m.Steps == 0 {
		m.Steps = 40
	}
	if !m.kindsMatch(t) {
		return nil
	}
	rep := newReport()
	for _, r := range m.rules() {
		rep.declare(r)
	}
	rapid.Check(t, func(rt *rapid.T) { m.run(rt, t, rep) })
	rep.log(t)
	rep.gateVacuity(t, m.AllowVacuous)

	var out []Violation
	for _, rule := range rep.order {
		tl := rep.rules[rule]
		if tl.failures > 0 {
			out = append(out, Violation{Rule: tl.rule, Detail: tl.firstFailure, Trace: tl.firstFailureTrace})
		}
	}
	return out
}
