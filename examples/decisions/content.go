package decisions

import (
	"crypto/rand"
	"strings"
	"sync"
)

// Content is the register's own mutable table: the words of a decision, and
// the names behind the member ids. The ledger stores only the Ref or Member
// that names a row here, so a deletion request is an ordinary DELETE and the
// append-only log keeps nothing that needed erasing. In an application this is
// a table (or two) in its own schema, keyed by the same ids; here it is a map
// so the example runs without a second database.
//
// Erasing a person means deleting the rows that name them — everything they
// wrote, and the mapping from their name to their id. A text row also records
// the slot it belongs to (a decision's question, one member's position on it)
// and the member whose request stored it, so deleting the row a state names
// releases the versions it replaced, and forgetting a member releases every
// row they wrote. The ledger's history still loads and verifies, because it
// only ever held the id. See docs/REDACTION.md.
type Content struct {
	mu    sync.Mutex
	newID func(prefix string) string

	text  map[Ref]string
	names map[Member]string
	ids   map[string]Member

	// owner records what names each row of text: the slot the state names it
	// under, the member whose request stored it, and its order among the rows
	// of that slot. All three are how a row is found again; see Delete and
	// Forget.
	owner map[Ref]rowOwner
	// seq counts the rows stored for a slot whose entry is not known yet, so
	// release can still order them. A row the shell stored carries the seq of
	// the ledger entry that recorded it instead (see recorded): two requests can
	// store their rows in one order and be recorded in the other, and the row a
	// state names is the one recorded last.
	seq uint64
	// held is the member row each request using it is holding, so a name
	// minted for a request that records nothing is released when the last
	// request holding it finishes.
	held map[Member]*memberHold
}

// rowOwner is what names a row of text: the slot whose state names it, the
// member whose request stored it, and a sequence that orders it against the
// other rows of the slot. A row the ledger has recorded carries the seq of the
// entry that recorded it, which is the order a decision's state names it in;
// see Content.recorded and Content.seq.
type rowOwner struct {
	slot     string
	member   Member
	seq      uint64
	recorded int64
	// replacedBy is the entry of a row that was erased while this row carried
	// no entry. A later stamp below it proves this row was a version that
	// erased row replaced; see Content.recorded. It is zero otherwise.
	replacedBy int64
}

// after reports whether o's entry was recorded after p's, which is the order a
// decision's state names the rows in. A row with no entry cannot be ordered
// against one that carries an entry: it may be any version, so it neither
// replaces nor is replaced by it; see Content.release.
func (o rowOwner) after(p rowOwner) bool {
	return o.recorded > 0 && p.recorded > 0 && o.recorded > p.recorded
}

// memberHold is one member mapping while requests are using it. A row no
// recorded request has ever named is released when users reaches zero; one a
// recorded entry names is kept for good.
type memberHold struct {
	name    string
	users   int
	durable bool
	// erased records that a deletion request destroyed the mapping while
	// requests were still holding it. They may store text under the id after
	// that, so the rows go when the last of them finishes; see Forget and done.
	erased bool
}

// NewContent returns an empty table.
func NewContent() *Content {
	return &Content{
		// Random, so two processes sharing a table never mint the same id.
		newID: func(prefix string) string { return prefix + rand.Text()[:16] },
		text:  map[Ref]string{},
		names: map[Member]string{},
		ids:   map[string]Member{},
		owner: map[Ref]rowOwner{},
		held:  map[Member]*memberHold{},
	}
}

// Put stores text and returns the ref that names it. Text that is only
// whitespace is stored under no ref, so a message carrying "" is refused by
// the decider the way a blank title always was.
func (c *Content) Put(text string) Ref {
	return c.put("", "", text)
}

// PutFor stores text and returns the ref that names it, recording the slot the
// decision's state will name it under and the member whose request stored it.
// A stored message goes through here; Put is for a row no decision names.
func (c *Content) PutFor(slot string, by Member, text string) Ref {
	return c.put(slot, by, text)
}

func (c *Content) put(slot string, by Member, text string) Ref {
	// Whitespace is how a blank row is detected, not something to rewrite:
	// the text the caller sent is the text the row keeps.
	if strings.TrimSpace(text) == "" {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	ref := Ref(c.newID("t-"))
	c.text[ref] = text
	if slot != "" {
		c.seq++
		c.owner[ref] = rowOwner{slot: slot, member: by, seq: c.seq}
	}
	return ref
}

// Text returns the text a ref names, or "" when the row has been deleted.
func (c *Content) Text(ref Ref) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.text[ref]
}

// IndexedText returns the text the reference index answers with for a
// decision: its question, and the rationale once an outcome is recorded. The
// index keeps the refs IndexReferences delivered and resolves them through
// here when it is read, so a deleted row contributes nothing.
func (c *Content) IndexedText(title, rationale Ref) string {
	text := c.Text(title)
	if rationale == "" {
		return text
	}
	if rationaleText := c.Text(rationale); text == "" {
		return rationaleText
	} else if rationaleText != "" {
		return text + "\n" + rationaleText
	}
	return text
}

// Delete removes rows of text, along with the rows they replaced. It is
// ordinary deletion, and it is the reason the words are kept here: the
// ledger's entries still name the refs and the stream still loads and
// verifies, because it never held what was deleted.
//
// The row a decision's current state names — the one the ledger recorded last
// in its slot — releases the rows that slot replaced: the old question an edit
// replaced, the earlier body a member overwrote. Deleting an older row releases
// only that row: a later row was not replaced by it, and may be another member's
// text that the current state still names. A row the ledger has not stamped yet
// may be the row the state names, so deleting it releases the slot's recorded
// rows too; see release.
func (c *Content) Delete(refs ...Ref) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ref := range refs {
		c.release(ref)
	}
}

// recorded stamps rows with the seq of the ledger entry that recorded them.
// That entry, not the order the rows were stored in, is what makes a row the
// one a decision's current state names: the shell stores a request's text
// before the ledger records the message that names it, so two requests for one
// slot can store in one order and be recorded in the other. The shell calls
// this with the entry the ledger recorded, including one it had to ask for
// again after a lost COMMIT response; a row no entry names keeps the order it
// was stored in.
//
// A row that was left unstamped when the erasure destroyed its slot may stamp
// now. A stamp below the entry that erased the slot proves the row was one of
// the versions that erasure replaced, so the row is deleted rather than kept;
// a stamp at or above it is the slot's next version and is kept.
func (c *Content) recorded(entry int64, refs ...Ref) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ref := range refs {
		owner, ok := c.owner[ref]
		if !ok {
			continue
		}
		if entry > 0 && entry < owner.replacedBy {
			delete(c.text, ref)
			delete(c.owner, ref)
			continue
		}
		owner.recorded = entry
		c.owner[ref] = owner
	}
}

// release deletes ref and, when ref is the row a decision's state names, the
// recorded rows of its slot that ref replaced. A row whose entry was recorded
// after ref replaces it rather than being replaced by it, so it is left for
// whoever the state names to erase. c.mu must be held.
//
// A row with no entry may be a later version whose request is still recording,
// so it is never taken as a replacement of ref and never releases the slot: it
// is left for its own request to stamp or discard. When ref itself has no
// entry it may be the row the state names — the entry that recorded it may be
// the last one the ledger recorded for the slot — so every recorded row of the
// slot is a version ref replaced and goes with it, and only a row that also
// carries no entry and was stored after ref is left.
//
// A row left because it carries no entry is marked with the entry that erased
// the slot. If its own request later stamps it below that entry, the stamp
// proves it was a version the erasure replaced, and recorded deletes it then.
func (c *Content) release(ref Ref) {
	if ref == "" {
		return
	}
	owner, ok := c.owner[ref]
	delete(c.text, ref)
	delete(c.owner, ref)
	if !ok || owner.slot == "" {
		return
	}
	if owner.recorded > 0 {
		for _, o := range c.owner {
			if o.slot == owner.slot && o.after(owner) {
				// ref was replaced, so it is not the row a state can name; the
				// rows it superseded are still this later row's to release.
				return
			}
		}
		c.markReplaced(owner.slot, owner.recorded)
		for other, o := range c.owner {
			if o.slot == owner.slot && o.recorded > 0 {
				delete(c.text, other)
				delete(c.owner, other)
			}
		}
		return
	}
	var highest int64
	for other, o := range c.owner {
		if o.slot != owner.slot {
			continue
		}
		if o.recorded == 0 && o.seq > owner.seq {
			continue
		}
		if o.recorded > highest {
			highest = o.recorded
		}
		delete(c.text, other)
		delete(c.owner, other)
	}
	c.markReplaced(owner.slot, highest)
}

// markReplaced records on every row of slot that still carries no entry that a
// row recorded at entry was erased. Its own stamp can then prove it was one of
// the versions the erasure replaced; see Content.recorded. c.mu must be held.
func (c *Content) markReplaced(slot string, entry int64) {
	if entry == 0 {
		return
	}
	for ref, owner := range c.owner {
		if owner.slot != slot || owner.recorded > 0 || owner.replacedBy >= entry {
			continue
		}
		owner.replacedBy = entry
		c.owner[ref] = owner
	}
}

// discard removes exactly the rows a request stored for a message it did not
// record. It does not release their slots: an earlier row in the same slot is
// still named by the decision's state.
func (c *Content) discard(refs ...Ref) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ref := range refs {
		if ref != "" {
			delete(c.text, ref)
			delete(c.owner, ref)
		}
	}
}

// Member returns the opaque id for a person's name, minting one on first
// sight. A name that is only whitespace names nobody, and gets "", which the
// decider refuses.
func (c *Content) Member(name string) Member {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, _ := c.mint(name)
	return id
}

// resolve returns the member id a request names as its sender and holds the
// row until done is called for it, so a row minted for a request that records
// nothing can be released once the request is over.
func (c *Content) resolve(name string) Member {
	c.mu.Lock()
	defer c.mu.Unlock()
	id, _ := c.mint(name)
	if id != "" {
		c.held[id].users++
	}
	return id
}

// mint returns the id for name, minting it on first sight, and reports whether
// it minted it. c.mu must be held.
func (c *Content) mint(name string) (Member, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}
	if id, ok := c.ids[name]; ok {
		if c.held[id] == nil {
			c.held[id] = &memberHold{name: name}
		}
		return id, false
	}
	id := Member(c.newID("m-"))
	c.ids[name] = id
	c.names[id] = name
	c.held[id] = &memberHold{name: name}
	return id, true
}

// done finishes one request's hold on a member row. A row a recorded request
// has used — a success, a recorded refusal, or a ledger error that leaves the
// outcome open — is kept for good; a row only unrecorded requests have held is
// released when the last of them finishes.
//
// A hold a deletion request erased is different: the mapping is already gone,
// and this request may have stored text after that under the erased id. Those
// rows are erased too, because nothing else points at them; see Forget.
func (c *Content) done(id Member, recorded bool) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	row, ok := c.held[id]
	if !ok {
		return
	}
	if row.erased {
		c.forgetRows(id)
		row.users--
		if row.users == 0 {
			delete(c.held, id)
		}
		return
	}
	if recorded {
		row.durable = true
	}
	row.users--
	if row.users > 0 || row.durable {
		return
	}
	delete(c.ids, row.name)
	delete(c.names, id)
	delete(c.held, id)
}

// Name returns the name a member id was minted for, or "" once it is
// forgotten.
func (c *Content) Name(id Member) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.names[id]
}

// Forget erases a person: it deletes every row of text their requests stored,
// the link from their name to their id, and the name itself. The ledger is
// untouched and keeps the member id it always had, which is the arrangement
// docs/REDACTION.md describes.
//
// A request that had already resolved the id still holds it, and may store more
// text under it before it finishes (see resolve). The mapping is destroyed
// now — a request that starts later mints a new id — and the hold is kept,
// marked erased, so those rows are deleted when the last holder finishes rather
// than left under an id no name maps to.
func (c *Content) Forget(id Member) {
	if id == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if name, ok := c.names[id]; ok {
		delete(c.ids, name)
		delete(c.names, id)
	}
	c.forgetRows(id)
	if row, ok := c.held[id]; ok {
		row.erased = true
		if row.users == 0 {
			delete(c.held, id)
		}
	}
}

// forgetRows deletes every row of text a member's requests stored. It does not
// release the slots the rows belong to: the other members' rows of a slot are
// theirs, and an erased row is not the version a state names. c.mu must be
// held.
func (c *Content) forgetRows(id Member) {
	for ref, owner := range c.owner {
		if owner.member == id {
			delete(c.text, ref)
			delete(c.owner, ref)
		}
	}
}
