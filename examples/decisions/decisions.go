// Package decisions re-expresses lore's decision register on cairn.
//
// The register records what a team decided and why: the question, the options
// considered, one position per member, and the outcome. Its credibility rests
// on three properties, which lore enforces with row locks, status guards and a
// CHECK constraint, and which here are rules a spec checks:
//
//   - A decided decision carries its outcome.
//   - Positions and options freeze once a decision leaves open.
//   - A recorded outcome is never rewritten in place; changing it means
//     reopening, which clears the outcome and records what it cleared.
//
// Everything nondeterministic arrives in the message: the actor, the time, the
// IDs of new options, and — for Supersede — what the replacing decision looked
// like when it was read under lock.
//
// A decision is identified by the stream it is recorded on: a Create names that
// stream, and the ledger refuses it anywhere else, so State.ID and the stream
// are one identifier rather than two that happen to agree.
//
// The register's words — the question, option titles, position bodies and the
// outcome's rationale — live in the application's own mutable table (Content),
// and the ledger records only the Ref that names each row. So do the names
// behind the Member ids. Entries are append-only, so a name or a comment
// written into one could never be erased; the data stays outside the log,
// where a deletion request is an ordinary DELETE. See README.md ("Personal
// data") and docs/REDACTION.md. Everything a message, event, effect or state
// carries here is a reference or an id, never the text it names: read a
// decision's words back from the same table, by the refs its state carries
// (Content.Text), never by looking for them in an entry.
package decisions

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/blocks/fsm"
	"github.com/anyweez/cairn/codec"
)

// Status is where a decision is in its lifecycle. The zero value is a decision
// that has not been created.
type Status string

const (
	Uncreated  Status = ""
	Open       Status = "open"
	Decided    Status = "decided"
	Deferred   Status = "deferred"
	Dropped    Status = "dropped"
	Superseded Status = "superseded"
)

// Settled reports whether the status carries an outcome.
func (s Status) Settled() bool { return s == Decided || s == Superseded }

// Ref names a row in the register's own mutable table (Content), which holds
// the text. The ledger stores the reference and never the words: entries are
// append-only, so anything an entry held could never be erased. Read a
// decision's question, position bodies and rationale by looking up the refs
// its state carries.
type Ref string

// Member is a person's opaque id. The name it was minted for lives in the
// register's own table (Content), never in the ledger: entries are append-only
// and an entry's Actor is permanent, so a name or an address there could not be
// erased.
type Member string

type Option struct {
	ID    string `json:"id"`
	Title Ref    `json:"title"`
}

// Position is where one member stands. An empty Option means they weighed in
// without endorsing any option.
type Position struct {
	Option string `json:"option,omitempty"`
	Body   Ref    `json:"body"`
	// Committed is the member's answer to the outcome: committing to it, or
	// maintaining their objection. Nil until they answer.
	Committed *bool `json:"committed,omitempty"`
}

type Outcome struct {
	Chosen    string    `json:"chosen"`
	Rationale Ref       `json:"rationale"`
	DecidedBy Member    `json:"decided_by"`
	DecidedAt time.Time `json:"decided_at"`
}

// State is one decision.
type State struct {
	ID           string              `json:"id"`
	Title        Ref                 `json:"title"`
	Status       Status              `json:"status"`
	Options      []Option            `json:"options"`
	Positions    map[Member]Position `json:"positions"`
	Outcome      *Outcome            `json:"outcome,omitempty"`
	SupersededBy string              `json:"superseded_by,omitempty"`
}

func (s State) option(id string) bool {
	return slices.ContainsFunc(s.Options, func(o Option) bool { return o.ID == id })
}

// ---- messages ----------------------------------------------------------------

// Trigger names what a message asks of the lifecycle. The messages and the
// table's edges are written from the same constants, so the word a message
// asks with and the word an edge answers to cannot drift apart.
type Trigger string

const (
	onCreate        Trigger = "create"
	onEdit          Trigger = "edit"
	onAddOption     Trigger = "add_option"
	onSavePosition  Trigger = "save_position"
	onRecordOutcome Trigger = "record_outcome"
	onSetStatus     Trigger = "set_status"
	onSupersede     Trigger = "supersede"
	onAcknowledge   Trigger = "acknowledge"
)

// setStatusTrigger is the trigger a move to a status asks for. A status change
// is one message for several edges, so the trigger carries the destination,
// and Lifecycle spells those edges as the same expression.
func setStatusTrigger(to Status) Trigger { return onSetStatus + ":" + Trigger(to) }

type Msg interface{ trigger() Trigger }

type Create struct {
	ID      string    `json:"id"`
	By      Member    `json:"by"`
	At      time.Time `json:"at"`
	Title   Ref       `json:"title"`
	Options []Option  `json:"options"`
}

type Edit struct {
	By    Member `json:"by"`
	Title Ref    `json:"title"`
}

type AddOption struct {
	By     Member `json:"by"`
	Option Option `json:"option"`
}

type SavePosition struct {
	By     Member `json:"by"`
	Option string `json:"option,omitempty"`
	Body   Ref    `json:"body"`
}

type RecordOutcome struct {
	By        Member    `json:"by"`
	At        time.Time `json:"at"`
	Chosen    string    `json:"chosen"`
	Rationale Ref       `json:"rationale"`
}

type SetStatus struct {
	By Member `json:"by"`
	To Status `json:"to"`
}

// Supersede marks this decision replaced by another. The shell locks both
// streams and copies what it read of the replacement into the message, so the
// decision is made — and replayed — from facts in the ledger. With is the
// replacement decision's ID, which is the stream it is recorded on, so the
// self-supersede guard and DR3 compare it against this decision's ID like for
// like. WithStatus is the replacement's status as the shell read it: Uncreated
// means the stream holds no decision, which decide refuses as not found.
type Supersede struct {
	By               Member `json:"by"`
	With             string `json:"with"`
	WithStatus       Status `json:"with_status"`
	WithSupersededBy string `json:"with_superseded_by,omitempty"`
}

type Acknowledge struct {
	By        Member `json:"by"`
	Committed bool   `json:"committed"`
}

func (Create) trigger() Trigger        { return onCreate }
func (Edit) trigger() Trigger          { return onEdit }
func (AddOption) trigger() Trigger     { return onAddOption }
func (SavePosition) trigger() Trigger  { return onSavePosition }
func (RecordOutcome) trigger() Trigger { return onRecordOutcome }
func (m SetStatus) trigger() Trigger   { return setStatusTrigger(m.To) }
func (Supersede) trigger() Trigger     { return onSupersede }
func (Acknowledge) trigger() Trigger   { return onAcknowledge }

// TriggerOf names what a message asks of the lifecycle.
func TriggerOf(m Msg) Trigger { return m.trigger() }

// ---- events and effects --------------------------------------------------------

type Event interface{ isEvent() }

type Created struct {
	ID      string    `json:"id"`
	Title   Ref       `json:"title"`
	Options []Option  `json:"options"`
	By      Member    `json:"by"`
	At      time.Time `json:"at"`
}

type Edited struct {
	Title Ref `json:"title"`
}

type OptionAdded struct {
	Option Option `json:"option"`
}

type PositionSaved struct {
	Member Member `json:"member"`
	Option string `json:"option,omitempty"`
	Body   Ref    `json:"body"`
}

type DecisionRecorded struct {
	Outcome Outcome `json:"outcome"`
}

type StatusChanged struct {
	From Status `json:"from"`
	To   Status `json:"to"`
}

// Reopened erases a settled outcome, and keeps what it erased.
type Reopened struct {
	From                Status   `json:"from"`
	ClearedOutcome      *Outcome `json:"cleared_outcome,omitempty"`
	ClearedSupersededBy string   `json:"cleared_superseded_by,omitempty"`
}

type SupersededBy struct {
	By string `json:"by"`
}

type Acknowledged struct {
	Member    Member `json:"member"`
	Committed bool   `json:"committed"`
}

func (Created) isEvent()          {}
func (Edited) isEvent()           {}
func (OptionAdded) isEvent()      {}
func (PositionSaved) isEvent()    {}
func (DecisionRecorded) isEvent() {}
func (StatusChanged) isEvent()    {}
func (Reopened) isEvent()         {}
func (SupersededBy) isEvent()     {}
func (Acknowledged) isEvent()     {}

type Effect interface{ isEffect() }

// IndexReferences asks the reference index to re-read the decision's text.
// The effect names the rows in the application's own table that hold it — the
// question, and the rationale once an outcome is recorded — and never the
// words themselves: entries are append-only. It is an effect rather than a
// write in the transaction because the index is another service; the outbox
// delivers it at least once and not in order, so a consumer must ignore a
// delivery older than the text it holds. The delivery carries the producing
// entry's seq for that; see ReferenceIndex.
type IndexReferences struct {
	Decision  string `json:"decision"`
	Title     Ref    `json:"title"`
	Rationale Ref    `json:"rationale,omitempty"`
}

func (IndexReferences) isEffect() {}

// Result is what a successful message returns.
type Result struct {
	Status Status `json:"status"`
}

// ---- the lifecycle -------------------------------------------------------------

// Lifecycle is every status change the register allows. A settled decision
// moves only by being superseded or explicitly reopened.
var Lifecycle = fsm.New(
	fsm.Edge[Status, Trigger]{From: Uncreated, On: onCreate, To: Open},
	fsm.Edge[Status, Trigger]{From: Open, On: onRecordOutcome, To: Decided},
	fsm.Edge[Status, Trigger]{From: Open, On: onSetStatus + ":" + Trigger(Deferred), To: Deferred},
	fsm.Edge[Status, Trigger]{From: Open, On: onSetStatus + ":" + Trigger(Dropped), To: Dropped},
	fsm.Edge[Status, Trigger]{From: Deferred, On: onSetStatus + ":" + Trigger(Open), To: Open},
	fsm.Edge[Status, Trigger]{From: Deferred, On: onSetStatus + ":" + Trigger(Dropped), To: Dropped},
	fsm.Edge[Status, Trigger]{From: Dropped, On: onSetStatus + ":" + Trigger(Open), To: Open},
	fsm.Edge[Status, Trigger]{From: Dropped, On: onSetStatus + ":" + Trigger(Deferred), To: Deferred},
	fsm.Edge[Status, Trigger]{From: Decided, On: onSupersede, To: Superseded},
	fsm.Edge[Status, Trigger]{From: Decided, On: onSetStatus + ":" + Trigger(Open), To: Open},
	fsm.Edge[Status, Trigger]{From: Superseded, On: onSetStatus + ":" + Trigger(Open), To: Open},
)

// ---- the decider ---------------------------------------------------------------

type decision = cairn.Decision[Result, Event, Effect]

// Refusal codes. They are compared across releases by replay, so they are
// part of the register's contract.
const (
	NotFound      = "not_found"
	Exists        = "exists"
	Invalid       = "invalid"
	Frozen        = "frozen"
	UnknownOption = "unknown_option"
	NotAllowed    = "not_allowed"
	Circular      = "circular"
	NotDecided    = "not_decided"
	NoPosition    = "no_position"
)

// noSuchDecision is the message every not_found refusal carries, on a read or
// a write, so the same fact is answered with the same words.
const noSuchDecision = "no such decision"

func refuse(code, format string, args ...any) decision {
	return cairn.Refuse[Result, Event, Effect](code, format, args...)
}

func accept(s State, events ...Event) decision {
	return cairn.Accept[Result, Event, Effect](Result{Status: s.Status}, events)
}

// indexOf is the reference index's view of a decision: the refs naming its
// question, and its rationale once an outcome is recorded. Every message that
// changes that text derives the effect from the state it produces, so the
// index is told the rows the decision now names. Delivery order is not the
// decider's to give: a retried effect can arrive after a newer one, so the
// consumer drops a delivery older than the text it holds (ReferenceIndex).
func indexOf(s State) IndexReferences {
	ir := IndexReferences{Decision: s.ID, Title: s.Title}
	if s.Outcome != nil {
		ir.Rationale = s.Outcome.Rationale
	}
	return ir
}

// Decider is the register.
var Decider = cairn.Decider[State, Msg, Result, Event, Effect]{
	Initial: func() State { return State{} },
	Decide:  decide,
	Evolve:  evolve,
}

func decide(s State, m Msg) decision {
	// The ledger stores text as UTF-8 and jsonb, so text it cannot hold must be
	// refused before the message is recorded. Otherwise the codec would replace
	// the offending bytes with U+FFFD and the caller would be told it succeeded.
	// A time it cannot carry as the same instant is refused for the same
	// reason: time.Time.MarshalJSON writes a zone offset only to the minute, so
	// an offset with seconds in it (every tzdata zone before about 1900) would
	// store a different instant, and a year outside [0,9999] cannot be written
	// at all. The ledger encodes the message the caller sent, not this copy, so
	// the check is on the message as sent rather than on a normalised one.
	if err := codec.CheckStorable(m); err != nil {
		return refuse(Invalid, "%v", err)
	}
	if _, ok := m.(Create); !ok && s.Status == Uncreated {
		return refuse(NotFound, noSuchDecision)
	}
	// The shell stamps the entry's actor and time; it does not fill in the
	// message the caller sent. A message that names no sender — empty, or only
	// whitespace — would be recorded in the log under the request's actor while
	// the state it evolves names nobody, so it is refused here. Create and
	// RecordOutcome check their own time where they store it.
	if sender(m) == "" {
		return refuse(Invalid, "a message needs a sender")
	}

	switch m := m.(type) {
	case Create:
		if s.Status != Uncreated {
			return refuse(Exists, "decision %s already exists", s.ID)
		}
		if m.ID == "" {
			return refuse(Invalid, "a decision needs an ID")
		}
		title := Ref(strings.TrimSpace(string(m.Title)))
		if title == "" {
			return refuse(Invalid, "a decision needs a question")
		}
		if m.At.IsZero() {
			return refuse(Invalid, "a decision needs a creation time")
		}
		options := []Option{}
		seen := map[string]bool{}
		for _, o := range m.Options {
			if o.ID == "" {
				return refuse(Invalid, "an option needs an ID")
			}
			title := Ref(strings.TrimSpace(string(o.Title)))
			if title == "" {
				return refuse(Invalid, "an option needs a title")
			}
			if seen[o.ID] {
				return refuse(Invalid, "option %s already exists", o.ID)
			}
			seen[o.ID] = true
			options = append(options, Option{ID: o.ID, Title: title})
		}
		created := Created{ID: m.ID, Title: title, Options: options, By: m.By, At: m.At}
		return decision{
			Result:  Result{Status: Open},
			Events:  []Event{created},
			Effects: []Effect{indexOf(evolve(s, created))},
		}

	case Edit:
		title := Ref(strings.TrimSpace(string(m.Title)))
		if title == "" {
			return refuse(Invalid, "a decision needs a question")
		}
		if title == s.Title {
			return accept(s)
		}
		edited := Edited{Title: title}
		return decision{
			Result:  Result{Status: s.Status},
			Events:  []Event{edited},
			Effects: []Effect{indexOf(evolve(s, edited))},
		}

	case AddOption:
		if s.Status != Open {
			return refuse(Frozen, "this decision is %s, so its options can no longer change", s.Status)
		}
		if m.Option.ID == "" {
			return refuse(Invalid, "an option needs an ID")
		}
		title := Ref(strings.TrimSpace(string(m.Option.Title)))
		if title == "" {
			return refuse(Invalid, "an option needs a title")
		}
		if s.option(m.Option.ID) {
			return refuse(Invalid, "option %s already exists", m.Option.ID)
		}
		return accept(s, OptionAdded{Option: Option{ID: m.Option.ID, Title: title}})

	case SavePosition:
		body := Ref(strings.TrimSpace(string(m.Body)))
		if body == "" {
			return refuse(Invalid, "a position needs a body")
		}
		if s.Status != Open {
			return refuse(Frozen, "this decision is %s, so positions can no longer be changed", s.Status)
		}
		if m.Option != "" && !s.option(m.Option) {
			return refuse(UnknownOption, "that option does not belong to this decision")
		}
		return accept(s, PositionSaved{Member: m.By, Option: m.Option, Body: body})

	case RecordOutcome:
		rationale := Ref(strings.TrimSpace(string(m.Rationale)))
		if rationale == "" || m.Chosen == "" {
			return refuse(Invalid, "recording a decision requires a chosen option and a rationale")
		}
		if m.At.IsZero() {
			return refuse(Invalid, "recording a decision requires a time")
		}
		if !s.option(m.Chosen) {
			return refuse(UnknownOption, "that option does not belong to this decision")
		}
		if _, ok := Lifecycle.Next(s.Status, m.trigger()); !ok {
			return refuse(NotAllowed, "this decision is no longer open")
		}
		outcome := Outcome{Chosen: m.Chosen, Rationale: rationale, DecidedBy: m.By, DecidedAt: m.At}
		recorded := DecisionRecorded{Outcome: outcome}
		return decision{
			Result:  Result{Status: Decided},
			Events:  []Event{recorded},
			Effects: []Effect{indexOf(evolve(s, recorded))},
		}

	case SetStatus:
		if m.To != Open && m.To != Deferred && m.To != Dropped {
			return refuse(Invalid, "status must be open, deferred or dropped")
		}
		if m.To == s.Status {
			return accept(s)
		}
		to, ok := Lifecycle.Next(s.Status, m.trigger())
		if !ok {
			return refuse(NotAllowed, "a %s decision cannot be moved to %s; reopen it first", s.Status, m.To)
		}
		if s.Status.Settled() {
			reopened := Reopened{From: s.Status, ClearedOutcome: s.Outcome, ClearedSupersededBy: s.SupersededBy}
			return decision{Result: Result{Status: to}, Events: []Event{reopened},
				Effects: []Effect{indexOf(evolve(s, reopened))}}
		}
		return decision{Result: Result{Status: to}, Events: []Event{StatusChanged{From: s.Status, To: to}}}

	case Supersede:
		// WithStatus is what the shell read of the replacement under lock. A
		// stream with no Create on it reads as the zero state, so Uncreated
		// means there is no such decision — not a lifecycle conflict — and is
		// answered the way every other message on a missing stream is.
		switch {
		case m.With == "":
			return refuse(Invalid, "a supersede needs the replacement decision's ID")
		case m.With == s.ID:
			return refuse(Invalid, "a decision cannot supersede itself")
		case m.WithStatus == Uncreated:
			return refuse(NotFound, noSuchDecision)
		case m.WithStatus != Decided:
			return refuse(NotAllowed, "only a decided decision can supersede another one")
		case m.WithSupersededBy == s.ID:
			return refuse(Circular, "that decision was itself replaced by this one")
		}
		to, ok := Lifecycle.Next(s.Status, m.trigger())
		if !ok {
			return refuse(NotAllowed, "only a decided decision can be superseded")
		}
		return decision{Result: Result{Status: to}, Events: []Event{SupersededBy{By: m.With}}}

	case Acknowledge:
		// A superseded decision was recorded and has since been replaced, so
		// it is not one to go looking for: only a status that never carried an
		// outcome is described as not recorded yet.
		if s.Status == Superseded {
			return refuse(NotDecided, "this decision was recorded and then superseded by %s, so its outcome can no longer be answered", s.SupersededBy)
		}
		if s.Status != Decided {
			return refuse(NotDecided, "this decision has not been recorded yet")
		}
		if _, ok := s.Positions[m.By]; !ok {
			return refuse(NoPosition, "you did not record a position on this decision")
		}
		return accept(s, Acknowledged{Member: m.By, Committed: m.Committed})
	}
	return refuse(Invalid, "unknown message %T", m)
}

func evolve(s State, e Event) State {
	switch e := e.(type) {
	case Created:
		s.ID, s.Title, s.Status = e.ID, e.Title, Open
		s.Options = slices.Clone(e.Options)
		s.Positions = map[Member]Position{}
	case Edited:
		s.Title = e.Title
	case OptionAdded:
		s.Options = append(slices.Clone(s.Options), e.Option)
	case PositionSaved:
		s.Positions = cloneMap(s.Positions)
		s.Positions[e.Member] = Position{Option: e.Option, Body: e.Body}
	case DecisionRecorded:
		outcome := e.Outcome
		s.Outcome, s.Status = &outcome, Decided
	case StatusChanged:
		s.Status = e.To
	case Reopened:
		s.Status, s.Outcome, s.SupersededBy = Open, nil, ""
		positions := make(map[Member]Position, len(s.Positions))
		for member, p := range s.Positions {
			p.Committed = nil
			positions[member] = p
		}
		s.Positions = positions
	case SupersededBy:
		s.Status, s.SupersededBy = Superseded, e.By
	case Acknowledged:
		s.Positions = cloneMap(s.Positions)
		p := s.Positions[e.Member]
		committed := e.Committed
		p.Committed = &committed
		s.Positions[e.Member] = p
	}
	return s
}

func cloneMap[K comparable, V any](m map[K]V) map[K]V {
	out := make(map[K]V, len(m)+1)
	for k, v := range m {
		out[k] = v
	}
	return out
}

// ---- codecs --------------------------------------------------------------------

// Codecs are the register's stored types.
func Codecs() *codec.Set[Msg, Result, Event, Effect] {
	msgs := codec.New[Msg]()
	codec.Register[Create](msgs, "decision.create", 1)
	codec.Register[Edit](msgs, "decision.edit", 1)
	codec.Register[AddOption](msgs, "decision.add_option", 1)
	codec.Register[SavePosition](msgs, "decision.save_position", 1)
	codec.Register[RecordOutcome](msgs, "decision.record_outcome", 1)
	codec.Register[SetStatus](msgs, "decision.set_status", 1)
	codec.Register[Supersede](msgs, "decision.supersede", 1)
	codec.Register[Acknowledge](msgs, "decision.acknowledge", 1)

	results := codec.New[Result]()
	codec.Register[Result](results, "decision.result", 1)

	events := codec.New[Event]()
	codec.Register[Created](events, "decision.created", 1)
	codec.Register[Edited](events, "decision.edited", 1)
	codec.Register[OptionAdded](events, "decision.option_added", 1)
	codec.Register[PositionSaved](events, "decision.position_saved", 1)
	codec.Register[DecisionRecorded](events, "decision.recorded", 1)
	codec.Register[StatusChanged](events, "decision.status_changed", 1)
	codec.Register[Reopened](events, "decision.reopened", 1)
	codec.Register[SupersededBy](events, "decision.superseded", 1)
	codec.Register[Acknowledged](events, "decision.acknowledged", 1)

	effects := codec.New[Effect]()
	codec.Register[IndexReferences](effects, "decision.index_references", 2)
	// Version 1 stored the decision's text in one field: the words themselves.
	// Version 2 names the rows in the application's table that hold them, and
	// there is no such row for text an entry wrote before that table existed.
	// The old value is kept as the title's reference rather than dropped, so a
	// stored entry still decodes to what the index was last told; it names a row
	// the index cannot resolve, which is visible rather than silent.
	effects.Upcast("decision.index_references", 1, func(old json.RawMessage) (json.RawMessage, error) {
		var v1 struct {
			Decision string `json:"decision"`
			Text     string `json:"text"`
		}
		if err := json.Unmarshal(old, &v1); err != nil {
			return nil, err
		}
		return json.Marshal(IndexReferences{Decision: v1.Decision, Title: Ref(v1.Text)})
	})
	return &codec.Set[Msg, Result, Event, Effect]{Messages: msgs, Results: results, Events: events, Effects: effects}
}
