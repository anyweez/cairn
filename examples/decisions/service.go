package decisions

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/ledger"
)

// Service is the register's shell: it turns a request into a fully resolved
// message — stamping the time, minting IDs, reading other streams under lock —
// and hands it to the ledger. It is also where the register's words live: a
// caller types a name, a question or a body, the shell stores it in the
// application's own table (Content), and the message carries the opaque ref
// that names it. Nothing here decides anything.
type Service struct {
	Register *ledger.Aggregate[State, Msg, Result, Event, Effect]
	// Content is the application's own table. The ledger never sees it, so
	// deleting a row erases the data while the decision history keeps the ref.
	Content *Content
	Now     func() time.Time
	NewID   func(prefix string) string
}

// NewService builds a service over a store.
func NewService(store *ledger.Store) *Service {
	return &Service{
		Register: &ledger.Aggregate[State, Msg, Result, Event, Effect]{
			Store: store, Kind: "decision", Decider: Decider,
			Codecs:       Codecs(),
			StateVersion: "decision/1",
			Actor:        sender,
			StreamOf:     decisionOf,
		},
		Content: NewContent(),
		Now:     time.Now,
		// Random, so a restarted process never mints an ID already in the ledger.
		NewID: func(prefix string) string { return prefix + rand.Text()[:16] },
	}
}

// sender is the member a message names as its sender. The shell puts the
// member's opaque id there, never their name, and the ledger records it as the
// entry's actor: entries are append-only, so an actor can never be erased. A
// sender that is only whitespace trims to nothing, so it names nobody; it is
// reported as empty, and decide refuses it the way it refuses an empty one.
func sender(m Msg) string {
	var by Member
	switch m := m.(type) {
	case Create:
		by = m.By
	case Edit:
		by = m.By
	case AddOption:
		by = m.By
	case SavePosition:
		by = m.By
	case RecordOutcome:
		by = m.By
	case SetStatus:
		by = m.By
	case Supersede:
		by = m.By
	case Acknowledge:
		by = m.By
	}
	if strings.TrimSpace(string(by)) == "" {
		return ""
	}
	return string(by)
}

// decisionOf is the decision a message names for itself: a Create names the
// decision it opens, and every other message is addressed to a stream the
// caller already has. The ledger records a Create only on the stream it names,
// so a decision's ID and its stream are one identifier — Supersede and the
// reference index rely on that.
func decisionOf(m Msg) string {
	if c, ok := m.(Create); ok {
		return c.ID
	}
	return ""
}

// The slot a row of text belongs to: the decision field whose state names it.
// A row is stored before the message that names it is recorded, so the slot is
// how Content finds the row again when a later state names a replacement.
func titleSlot(id string) string               { return "title/" + id }
func optionSlot(id, option string) string      { return "option/" + id + "/" + option }
func positionSlot(id string, by Member) string { return "position/" + id + "/" + string(by) }
func rationaleSlot(id string) string           { return "rationale/" + id }

// store puts text in the application's own table and returns the ref the
// ledger records. The ledger never sees the words, so its codec cannot notice
// text it could not keep; the shell refuses it here instead. Blank text is
// stored under no ref, so the decider refuses the message exactly as it did
// when the text travelled in it. The slot and the member are recorded with the
// row so an erasure can find every version of it later.
func (s *Service) store(what, slot string, by Member, text string) (Ref, error) {
	// The trim decides only whether there is any text to store. The caller's
	// text is stored as sent, whitespace and all.
	if strings.TrimSpace(text) == "" {
		return "", nil
	}
	if !cairn.StorableText(text) {
		return "", &cairn.Refusal{Code: Invalid,
			Message: fmt.Sprintf("%s is not valid UTF-8 or contains a NUL, so it cannot be stored", what)}
	}
	return s.Content.PutFor(slot, by, text), nil
}

// forget removes exactly the text a message stored when the ledger did not
// record it, so a failed or refused request leaves no rows behind. It deletes
// the request's own rows rather than the slots they were stored for, because an
// earlier row in the same slot is still named by the decision's state.
func (s *Service) forget(refs ...Ref) {
	s.Content.discard(refs...)
}

// replayTimeout bounds the question send asks after a lost COMMIT response.
// The caller has already been told its outcome is unknown, so this is not work
// it is waiting for, and asking must not hold its goroutine open on a
// connection that may be gone.
const replayTimeout = 5 * time.Second

// send records msg and stamps every row it stored with the seq of the entry
// that recorded it. That order, not the order the rows were stored in, is what
// makes a row the one a decision's current state names; see Content.recorded.
//
// A request is sent under an idempotency key of its own so the ledger can be
// asked about it after the fact. A request whose COMMIT response was lost is
// told the outcome is unknown, and the shell keeps the row it stored because an
// entry may name it (see forgetUnlessRecorded) — but it has no entry to stamp
// the row with, so release cannot order it by the entry that recorded it, and
// the order it was stored in is not the order the ledger recorded the rows of
// that slot in. Asking again under the same key settles it: the ledger answers
// from the entry the first attempt recorded, or records the message if it never
// landed, so the row is ordered by an entry either way. The caller still gets
// the error saying its own attempt's outcome is unknown.
func (s *Service) send(ctx context.Context, id string, msg Msg, refs ...Ref) error {
	key := s.NewID("k-")
	h, err := s.Register.Handle(ctx, id, msg, ledger.IdempotencyKey(key))
	if !uncertain(err) {
		// The key is new, so the ledger answered from an entry only if it was
		// already used; that entry is not this request's to stamp with.
		if !h.Duplicate {
			s.stamp(h.Entry.Seq, refs...)
		}
		return err
	}
	// The caller may have given up, which is one way the outcome became
	// unknown, so the question runs detached from its cancellation. The
	// connection that carried the commit may also still be gone; either way the
	// answer is best effort, and a row left unstamped is kept and ordered, among
	// rows that carry no entry, by when it was stored.
	settle, cancel := context.WithTimeout(context.WithoutCancel(ctx), replayTimeout)
	defer cancel()
	settled, _ := s.Register.Handle(settle, id, msg, ledger.IdempotencyKey(key))
	if settled.Entry.Seq == 0 {
		return err
	}
	if settled.Refusal != nil {
		// The message is refused in the ledger, an outcome the request's own
		// attempt never reported. Nothing will read text a refusal names, which
		// is why a refusal Handle returned leaves none behind either.
		s.forget(refs...)
		return err
	}
	s.stamp(settled.Entry.Seq, refs...)
	return err
}

// stamp orders the rows a request stored by the entry that recorded them. No
// entry means nothing was recorded, so they keep the order they were stored in.
func (s *Service) stamp(entry int64, refs ...Ref) {
	if entry == 0 {
		return
	}
	s.Content.recorded(entry, refs...)
}

// uncertain reports the two ledger errors that leave it open whether the
// message was recorded: ErrRecorded says the transaction committed but its
// result could not be read, and ErrUnknownOutcome says the connection went away
// before the COMMIT's response arrived.
func uncertain(err error) bool {
	return errors.Is(err, ledger.ErrRecorded) || errors.Is(err, ledger.ErrUnknownOutcome)
}

// mayHaveRecorded reports whether err leaves open that the message was recorded:
// nil means it was, the uncertain errors say it may have been, and a refusal is
// an entry like any other. Any other error was refused before anything was
// sent, so nothing names the sender's member row.
func mayHaveRecorded(err error) bool {
	if err == nil || uncertain(err) {
		return true
	}
	var refusal *cairn.Refusal
	return errors.As(err, &refusal)
}

// forgetUnlessRecorded keeps the text a message stored unless the error proves
// nothing was recorded. Either uncertain error leaves that open: the entry may
// name these refs, and nothing else holds the words, so deleting them would
// leave a decision nothing can answer with. Every other error — a refusal, a
// guard, a validation failure, a transaction the database rolled back — means
// no entry names them, so the cleanup runs.
func (s *Service) forgetUnlessRecorded(err error, refs ...Ref) {
	if uncertain(err) {
		return
	}
	s.forget(refs...)
}

// Create files a decision with its seed options and returns its ID.
func (s *Service) Create(ctx context.Context, by, title string, options ...string) (string, error) {
	id := s.NewID("d-")
	byID := s.Content.resolve(by)
	recorded := false
	defer func() { s.Content.done(byID, recorded) }()

	titleRef, err := s.store("the question", titleSlot(id), byID, title)
	if err != nil {
		return id, err
	}
	refs := []Ref{titleRef}
	seeded := make([]Option, len(options))
	for i, option := range options {
		optionID := s.NewID("o-")
		ref, err := s.store("an option's title", optionSlot(id, optionID), byID, option)
		if err != nil {
			s.forget(refs...)
			return id, err
		}
		refs = append(refs, ref)
		seeded[i] = Option{ID: optionID, Title: ref}
	}
	err = s.send(ctx, id, Create{ID: id, By: byID, At: s.Now().UTC(), Title: titleRef, Options: seeded}, refs...)
	recorded = mayHaveRecorded(err)
	if err != nil {
		s.forgetUnlessRecorded(err, refs...)
		return id, err
	}
	return id, nil
}

// AddOption adds an option to an open decision and returns its ID.
func (s *Service) AddOption(ctx context.Context, id, by, title string) (string, error) {
	option := s.NewID("o-")
	byID := s.Content.resolve(by)
	recorded := false
	defer func() { s.Content.done(byID, recorded) }()

	ref, err := s.store("an option's title", optionSlot(id, option), byID, title)
	if err != nil {
		return option, err
	}
	err = s.send(ctx, id, AddOption{By: byID, Option: Option{ID: option, Title: ref}}, ref)
	recorded = mayHaveRecorded(err)
	if err != nil {
		s.forgetUnlessRecorded(err, ref)
		return option, err
	}
	return option, nil
}

// SavePosition records where a member stands.
func (s *Service) SavePosition(ctx context.Context, id, by, option, body string) error {
	byID := s.Content.resolve(by)
	recorded := false
	defer func() { s.Content.done(byID, recorded) }()

	ref, err := s.store("a position's body", positionSlot(id, byID), byID, body)
	if err != nil {
		return err
	}
	err = s.send(ctx, id, SavePosition{By: byID, Option: option, Body: ref}, ref)
	recorded = mayHaveRecorded(err)
	if err != nil {
		s.forgetUnlessRecorded(err, ref)
		return err
	}
	return nil
}

// RecordOutcome settles an open decision.
func (s *Service) RecordOutcome(ctx context.Context, id, by, chosen, rationale string) error {
	byID := s.Content.resolve(by)
	recorded := false
	defer func() { s.Content.done(byID, recorded) }()

	ref, err := s.store("the outcome's rationale", rationaleSlot(id), byID, rationale)
	if err != nil {
		return err
	}
	err = s.send(ctx, id, RecordOutcome{By: byID, At: s.Now().UTC(), Chosen: chosen, Rationale: ref}, ref)
	recorded = mayHaveRecorded(err)
	if err != nil {
		s.forgetUnlessRecorded(err, ref)
		return err
	}
	return nil
}

// SetStatus defers, drops or reopens a decision.
func (s *Service) SetStatus(ctx context.Context, id, by string, to Status) error {
	byID := s.Content.resolve(by)
	recorded := false
	defer func() { s.Content.done(byID, recorded) }()

	_, err := s.Register.Handle(ctx, id, SetStatus{By: byID, To: to})
	recorded = mayHaveRecorded(err)
	return err
}

// Acknowledge records a member's answer to the outcome.
func (s *Service) Acknowledge(ctx context.Context, id, by string, committed bool) error {
	byID := s.Content.resolve(by)
	recorded := false
	defer func() { s.Content.done(byID, recorded) }()

	_, err := s.Register.Handle(ctx, id, Acknowledge{By: byID, Committed: committed})
	recorded = mayHaveRecorded(err)
	return err
}

// Supersede marks id replaced by with. Both streams are locked in one
// transaction, so the replacement cannot be reopened or superseded back while
// this decides; what was read of it travels in the message, so replay sees
// exactly the facts the decision was made on. Since a decision's stream is its
// ID (see decisionOf), with names the replacement as both.
func (s *Service) Supersede(ctx context.Context, id, with, by string) error {
	byID := s.Content.resolve(by)
	recorded := false
	defer func() { s.Content.done(byID, recorded) }()

	var refusal *cairn.Refusal
	streams := []ledger.Stream{s.Register.Stream(id)}
	if with != "" { // an empty replacement is the decider's to refuse
		streams = append(streams, s.Register.Stream(with))
	}
	err := s.Register.Store.Transact(ctx, streams, func(tx *ledger.Tx) error {
		target, err := s.Register.LoadLocked(ctx, tx, id)
		if err != nil {
			return err
		}
		msg := Supersede{By: byID, With: with}
		if with != "" {
			replacement, err := s.Register.LoadLocked(ctx, tx, with)
			if err != nil {
				return err
			}
			// with is the replacement's stream, and a decision's stream is its
			// ID, so With names the decision the self-supersede guard and DR3
			// compare against.
			msg.WithStatus, msg.WithSupersededBy = replacement.State.Status, replacement.State.SupersededBy
		}
		h, err := s.Register.Apply(ctx, tx, &target, msg)
		refusal = h.Refusal
		return err
	})
	if err != nil {
		recorded = mayHaveRecorded(err)
		return err
	}
	// The transaction committed, so a refusal in it is an entry like any other.
	recorded = true
	if refusal != nil {
		return refusal
	}
	return nil
}

// Get returns a decision's current state. Its words are not in the ledger: the
// refs the state carries name rows of the register's own table, so read them
// with Content.Text.
//
// A stream with no decision on it reads as the zero state, because Create and
// Supersede need that reading internally. Here it means the id names no
// decision — whether the stream does not exist or holds only refusals — so Get
// answers with the register's NotFound refusal rather than an empty decision
// and a nil error.
func (s *Service) Get(ctx context.Context, id string) (State, error) {
	loaded, err := s.Register.Load(ctx, id)
	if err != nil {
		return loaded.State, err
	}
	if loaded.State.Status == Uncreated {
		return loaded.State, &cairn.Refusal{Code: NotFound, Message: noSuchDecision}
	}
	return loaded.State, nil
}
