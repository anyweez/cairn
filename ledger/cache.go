package ledger

import (
	"container/list"
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgconn"
)

// A store keeps the state of recently used streams in memory between
// messages (see StateCacheSize and StateCacheBytes), and lines up the
// messages each stream receives in this process.
//
// A message for a stream whose state is cached is decided as soon as it is
// its turn, and recorded in one round trip. The transaction locks the stream
// on the condition that it is still at the seq the cache holds, and writes the
// entry in the same batch, so the lock is held for no round trip at all. If
// another process has written the stream since, the condition fails, nothing
// is recorded, and the message is decided again from the stream's stored
// state. Whatever the cache holds, every decision is checked against the
// stored seq under the stream's lock before it is recorded.
//
// Every message shows whether the cached state would have been right: decided
// from the cache, it succeeds or goes stale; read first, the stored seq
// matches the cached one or not. A stream whose cache is right less than
// trustAbove of the time, because other processes write it too, is read
// before each decision, and costs what it would with no cache.
//
// Messages that arrive for a stream while one of its transactions is in
// flight wait for it, and are then decided in order and recorded together, in
// one transaction. Each caller still returns only once its own message is
// committed, but one stream takes many messages per commit.
// Views and snapshots are written once per transaction, from the state after
// its last message.
//
// Nothing hands the cached state to a caller: Handled carries no state, and
// Load reads the stream. Decide, Evolve and views are handed it, and must not
// change it, which spectest holds deciders to.
type stateCache struct {
	mu      sync.Mutex
	size    int        // most streams to keep
	bytes   int        // most snapshot bytes to keep, or 0 for no byte limit
	held    int        // bytes the states in order were last measured at
	order   *list.List // of *cachedState, most recently used first
	entries map[string]*list.Element
	lanes   map[laneKey][]any // messages waiting, for each lane with a worker
}

type cachedState struct {
	key   string
	state any // a Loaded[S]
	bytes int // the state's size when it was cached
	// right is a moving average of how often the cached state turned out to
	// be the stream's: every message shows it, whether it was decided from
	// the cache or from a read.
	right float64
}

// laneKey names one aggregate's lane for one stream. Messages are only
// recorded together when they come through the same Aggregate.
type laneKey struct {
	agg  any
	name string
}

// trustAbove is how often a stream's cached state must have been right for
// the next message to be decided from it. A right guess costs one round trip
// and a wrong one four, against two for reading first, so guessing pays above
// two in three; the margin covers the lock waits a wrong guess adds for others.
const trustAbove = 0.75

// rightWeight is how much one message moves a stream's average: from a
// trusted 1, three wrong messages take a stream below trustAbove, and from 0
// eleven right ones bring it back.
const rightWeight = 1.0 / 8

func newStateCache(streams, bytes int) *stateCache {
	if streams <= 0 {
		return nil
	}
	return &stateCache{
		size:    streams,
		bytes:   max(bytes, 0),
		order:   list.New(),
		entries: map[string]*list.Element{},
		lanes:   map[laneKey][]any{},
	}
}

// begin returns the state cached for key, if any, and whether to decide from
// it now rather than from the stored state.
func (c *stateCache) begin(key string) (state any, trust bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(e)
	cs := e.Value.(*cachedState)
	return cs.state, cs.right >= trustAbove
}

// observe records whether the state cached for key turned out to be the
// stream's.
func (c *stateCache) observe(key string, right bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		cs := e.Value.(*cachedState)
		o := 0.0
		if right {
			o = 1
		}
		cs.right += rightWeight * (o - cs.right)
	}
}

// put caches state for key, which is bytes large. A stream new to the cache
// is trusted until it proves otherwise. The least recently used streams are
// evicted while the cache holds more streams than its size, or more bytes
// than its byte budget.
func (c *stateCache) put(key string, state any, bytes int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		cs := e.Value.(*cachedState)
		c.held += bytes - cs.bytes
		cs.state, cs.bytes = state, bytes
		c.order.MoveToFront(e)
	} else {
		c.entries[key] = c.order.PushFront(&cachedState{key: key, state: state, bytes: bytes, right: 1})
		c.held += bytes
	}
	for c.order.Len() > c.size || (c.bytes > 0 && c.held > c.bytes) {
		oldest := c.order.Back()
		cs := oldest.Value.(*cachedState)
		c.order.Remove(oldest)
		delete(c.entries, cs.key)
		c.held -= cs.bytes
	}
}

func (c *stateCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		c.held -= e.Value.(*cachedState).bytes
		c.order.Remove(e)
		delete(c.entries, key)
	}
}

// enqueue adds item to a lane. It reports whether the lane had no worker, in
// which case the caller must start one.
func (c *stateCache) enqueue(lane laneKey, item any) (start bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	waiting, running := c.lanes[lane]
	c.lanes[lane] = append(waiting, item)
	return !running
}

// take removes up to n of a lane's waiting items, oldest first. When none are
// waiting it closes the lane and returns nil, and the worker must stop.
func (c *stateCache) take(lane laneKey, n int) []any {
	c.mu.Lock()
	defer c.mu.Unlock()
	waiting := c.lanes[lane]
	if len(waiting) == 0 {
		delete(c.lanes, lane)
		return nil
	}
	n = min(n, len(waiting))
	taken := append([]any(nil), waiting[:n]...)
	c.lanes[lane] = waiting[n:]
	return taken
}

// groupMax is the most messages one transaction records.
const groupMax = 100

// cacheKey names a stream's cached state. A snapshot's seq is only meaningful
// to the StateVersion that took it, so each version has its own.
func (a *Aggregate[S, M, R, Ev, Ef]) cacheKey(stream Stream) string {
	return stream.String() + "\x00" + a.StateVersion
}

// requestFate is who decides a message's outcome when its caller gives up:
// the lane claims it for a recording group first, or the caller abandons it
// first. Both are a compare-and-swap from fateWaiting, so exactly one of them
// wins, and a caller that gives up is never told a message it is still waiting
// to record was dropped.
type requestFate struct{ state atomic.Int32 }

const (
	fateWaiting   int32 = iota // in the lane, claimed by neither
	fateGrouped                // a recording group holds it; it may be recorded
	fateAbandoned              // its caller gave up first; it never will be
)

// claim takes the request for a recording group. It reports false when the
// caller has already abandoned it, in which case the message is not recorded.
func (f *requestFate) claim() bool {
	return f.state.CompareAndSwap(fateWaiting, fateGrouped)
}

// abandon gives up on the request's result for a caller whose context has
// ended. It reports whether no group holds the message: true means nothing
// will record it, and false means one may still do so.
func (f *requestFate) abandon() bool {
	return f.state.CompareAndSwap(fateWaiting, fateAbandoned)
}

// handleCached hands r to the stream's lane and waits for its result. A
// caller whose context ends while its message is in flight returns at once,
// and whether the message may still be recorded depends on whether the lane
// has taken it into a group. If it has, the group may still commit it, so the
// caller gets an error wrapping ErrUnknownOutcome; if it has not, the message
// is dropped from the lane and the caller gets its own context error. The
// lane and the caller decide that with a compare-and-swap (see requestFate),
// so neither can answer on the other's behalf.
func (a *Aggregate[S, M, R, Ev, Ef]) handleCached(ctx context.Context, stream Stream, r *request[M, R]) result[R] {
	r.done = make(chan result[R], 1)
	lane := laneKey{agg: a, name: stream.String()}
	if a.Store.cache.enqueue(lane, r) {
		go a.drain(stream, lane)
	}
	select {
	case res := <-r.done:
		return res
	case <-ctx.Done():
		if r.fate.abandon() {
			return result[R]{err: ctx.Err()}
		}
		return result[R]{err: &unknownOutcomeError{err: ctx.Err()}}
	}
}

// drain records a lane's waiting messages until none are left.
func (a *Aggregate[S, M, R, Ev, Ef]) drain(stream Stream, lane laneKey) {
	for {
		taken := a.Store.cache.take(lane, groupMax)
		if taken == nil {
			return
		}
		var reqs []*request[M, R]
		for _, item := range taken {
			r := item.(*request[M, R])
			if !r.fate.claim() {
				// Its caller gave up while it was still waiting in the lane, and
				// has been told nothing was recorded. Nothing is.
				continue
			}
			if err := r.ctx.Err(); err != nil {
				r.done <- result[R]{err: err}
				continue
			}
			reqs = append(reqs, r)
		}
		for len(reqs) > 0 {
			n := groupLen(reqs)
			a.record(stream, reqs[:n], true)
			reqs = reqs[n:]
		}
	}
}

// groupLen is how many of reqs, from the first, can share a transaction: up
// to one that repeats an idempotency key, which must find the first one
// recorded.
func groupLen[M, R any](reqs []*request[M, R]) int {
	keys := map[string]bool{}
	for i, r := range reqs {
		if r.o.key == "" {
			continue
		}
		if keys[r.o.key] {
			return i
		}
		keys[r.o.key] = true
	}
	return len(reqs)
}

// record records reqs in one transaction, from the cached state when
// fromCache is set and the cache trusts what it holds, and delivers every
// result.
func (a *Aggregate[S, M, R, Ev, Ef]) record(stream Stream, reqs []*request[M, R], fromCache bool) {
	cache, key := a.Store.cache, a.cacheKey(stream)
	ctx, stop := groupContext(reqs)
	defer stop()
	var results []result[R] // set once the transaction has committed
	defer func() {
		// A panic in the decider would otherwise end the process
		// from a goroutine no caller can recover in. Callers not yet answered
		// learn whether their messages were recorded, so that one without an
		// idempotency key isn't recorded twice by a retry.
		if p := recover(); p != nil {
			cache.drop(key)
			for i, r := range reqs {
				err := fmt.Errorf("cairn: panic recording a message to %s: %v", stream, p)
				switch {
				case results != nil && results[i].err != nil:
					err = results[i].err
				case results != nil:
					// The transaction committed before the panic, so the message is
					// in the ledger. Say so in the class a caller acts on, or it reads
					// a recorded message as a rollback and replays it.
					err = &recordedError{err: fmt.Errorf("cairn: returning the result to %s: panic: %v", stream, p)}
				}
				deliver(r, result[R]{err: err})
			}
		}
	}()

	var prev, cached *Loaded[S]
	if fromCache {
		if v, trust := cache.begin(key); v != nil {
			if at, ok := v.(Loaded[S]); ok {
				prev = &at
				if trust {
					cached = prev
				}
			}
		}
	}
	attempt, before, after, err := a.runGroup(ctx, stream, reqs, cached)
	switch {
	case cached != nil && err == nil:
		cache.observe(key, true)
	case cached != nil && retryable(err):
		// Stale, or a duplicate key: nothing was recorded. Decide again from
		// the stored state.
		if errors.Is(err, errStale) {
			cache.observe(key, false)
		}
		attempt, before, after, err = a.runGroup(ctx, stream, reqs, nil)
	case prev != nil && err == nil:
		// Read first, which shows whether the cache would have been right.
		cache.observe(key, before.Seq == prev.Seq)
	}
	if err != nil {
		cache.drop(key)
		if len(reqs) > 1 && retryable(err) {
			// One message spoiled the transaction for all. Halve the group
			// rather than take it one message at a time: a half the database
			// accepts is recorded whole, and only a half that fails is halved
			// again, so one bad message costs a few transactions rather than
			// one per message. The halves are recorded in order, so each one
			// is decided from the state every message before it left.
			half := len(reqs) / 2
			a.record(stream, reqs[:half], false)
			a.record(stream, reqs[half:], false)
			return
		}
		for _, r := range reqs {
			deliver(r, result[R]{err: err})
		}
		return
	}

	results = attempt
	cache.put(key, after, after.snapshotBytes)
	for i, r := range reqs {
		if errors.Is(results[i].err, errUnchecked) {
			a.record(stream, []*request[M, R]{r}, false)
			continue
		}
		deliver(r, results[i])
	}
}

func deliver[M, R any](r *request[M, R], res result[R]) {
	select {
	case r.done <- res:
	default: // already answered
	}
}

// retryable reports whether a transaction failed in a way that recorded
// nothing, so its messages can be decided again: the database refused a
// statement, which aborts every statement after it including the commit, or
// the batch failed before it was sent — pgx could not build one of its
// statements, a stream view's Write failed, or the ledger refused a snapshot's
// state. Any other failure, such as a connection lost while committing, leaves
// it unknown whether the commit happened, and is returned to the callers
// instead.
func retryable(err error) bool {
	// A recorded message is never retried: the transaction committed, and a
	// second attempt would record it again.
	if errors.Is(err, ErrRecorded) {
		return false
	}
	var (
		pgErr   *pgconn.PgError
		view    *viewFailure
		notSent *notSentError
	)
	return errors.As(err, &pgErr) || errors.As(err, &view) || errors.As(err, &notSent)
}

// groupContext is a context for recording reqs together, which ends once every
// one of their callers has given up.
func groupContext[M, R any](reqs []*request[M, R]) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.WithoutCancel(reqs[0].ctx))
	var waiting atomic.Int64
	waiting.Store(int64(len(reqs)))
	stops := make([]func() bool, len(reqs))
	for i, r := range reqs {
		stops[i] = context.AfterFunc(r.ctx, func() {
			if waiting.Add(-1) == 0 {
				cancel()
			}
		})
	}
	return ctx, func() {
		for _, stop := range stops {
			stop()
		}
		cancel()
	}
}
