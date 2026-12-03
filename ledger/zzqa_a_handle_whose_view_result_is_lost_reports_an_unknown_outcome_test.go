package ledger_test

// A connection lost while the client is reading a *view's* statement result
// leaves a message that is already committed reported as a definite failure.
//
// Batch.send classifies that failure correctly: the COMMIT was sent, the
// connection cannot be inspected, so the batch may have committed and the
// error wraps ErrUnknownOutcome (see ledger/batch.go, neverCommitted and
// committed). Aggregate.runGroup then passes that error through viewError,
// which finds the *batchError inside the wrapper, re-wraps only that, and
// drops the recorded/unknown marker. The caller of Handle reads a recorded
// message as rolled back, and is free to delete the data its entry names or to
// replay the message without an idempotency key.
//
// The connection below parses the PostgreSQL wire protocol so it can fail
// exactly one message: the CommandComplete of the view's own statement. It
// delivers every earlier result first, so the failure is attributed to the
// view's item, and it waits until it has seen the COMMIT's CommandComplete
// on the wire before failing, so the transaction is definitely durable on the
// server when the client is told it failed.

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

var errQALostViewResult = errors.New("qa: the connection was lost reading the view statement's result")

// qaLostViewConn is a connection whose reads stop at one CommandComplete: the
// body named by target. Every message before it is delivered whole and one at
// a time, so pgx fails on the statement that message belongs to. Before
// failing, it waits for the COMMIT's CommandComplete so the server has
// certainly committed.
type qaLostViewConn struct {
	net.Conn
	mu      sync.Mutex
	pending []byte // wire bytes read from the server but not yet handed to pgx
	cur     []byte // the current message, partly delivered
	off     int
	lost    bool
}

func (c *qaLostViewConn) fill() error {
	buf := make([]byte, 4096)
	n, err := c.Conn.Read(buf)
	if n > 0 {
		c.pending = append(c.pending, buf[:n]...)
	}
	return err
}

// next yields the next whole message from pending, reading more as needed.
func (c *qaLostViewConn) next() (typ byte, body []byte, msg []byte, err error) {
	for {
		if len(c.pending) >= 5 {
			size := int(binary.BigEndian.Uint32(c.pending[1:5]))
			total := 1 + size
			if size >= 4 && len(c.pending) >= total {
				return c.pending[0], c.pending[5:total], c.pending[:total], nil
			}
		}
		if err := c.fill(); err != nil {
			return 0, nil, nil, err
		}
	}
}

func (c *qaLostViewConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.lost {
		return 0, errQALostViewResult
	}
	if c.off < len(c.cur) {
		n := copy(p, c.cur[c.off:])
		c.off += n
		return n, nil
	}
	c.cur, c.off = nil, 0
	typ, body, msg, err := c.next()
	if err != nil {
		c.lost = true
		return 0, err
	}
	if typ == 'C' && bytes.Equal(body, []byte("SET\x00")) {
		// The view's statement was the one this batch was told to lose. Wait
		// until the server has written the COMMIT's tag, so the premise — the
		// message is durable — is a fact rather than a hope.
		for !bytes.Contains(c.pending, []byte("COMMIT\x00")) {
			if err := c.fill(); err != nil {
				c.lost = true
				return 0, errQALostViewResult
			}
		}
		c.lost = true
		return 0, errQALostViewResult
	}
	c.pending = c.pending[len(msg):]
	c.cur = msg
	n := copy(p, c.cur)
	c.off = n
	return n, nil
}

// qaStoreThatLosesTheViewResult opens the same database as healthy, over
// connections that fail at the view statement's CommandComplete.
func qaStoreThatLosesTheViewResult(t *testing.T, healthy *ledger.Store) *ledger.Store {
	t.Helper()
	cfg := healthy.Pool().Config().Copy()
	cfg.MaxConns = 1
	cfg.MinConns = 0
	dial := cfg.ConnConfig.DialFunc
	if dial == nil {
		d := &net.Dialer{Timeout: 5 * time.Second}
		dial = d.DialContext
	}
	cfg.ConnConfig.DialFunc = func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := dial(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		return &qaLostViewConn{Conn: conn}, nil
	}
	pool, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatalf("opening the pool that loses the view's result: %v", err)
	}
	t.Cleanup(pool.Close)
	return ledger.New(pool, ledger.RequireActor(false))
}

func TestQAHandleWhoseViewResultIsLostReportsAnUnknownOutcome(t *testing.T) {
	t.Parallel()
	healthy := ledgertest.NewStore(t, ledger.RequireActor(false))
	agg := counterOn(qaStoreThatLosesTheViewResult(t, healthy))
	// The view's own statement, whose result the connection above fails on.
	agg.Views = []ledger.View[counter]{{
		Name: "qa_view",
		Write: func(b *ledger.Batch, _ ledger.Loaded[counter], _ ledger.Entry) error {
			b.Queue(`SET LOCAL qa.view = '1'`)
			return nil
		},
	}}

	_, err := agg.Handle(ctx, "a", add{1, 10})
	if err == nil {
		t.Fatal("Handle returned no error, so the connection did not fail at the view's result")
	}

	// The premise: the server committed, so the message is in the ledger even
	// though the caller was told the write failed.
	entries, readErr := healthy.ReadStream(ctx, ledger.Stream{Kind: "counter", ID: "a"}, 0)
	if readErr != nil {
		t.Fatalf("reading the stream back over a healthy connection: %v", readErr)
	}
	if len(entries) != 1 {
		t.Fatalf("premise: Handle recorded %d entries, not 1, so its outcome was a definite failure", len(entries))
	}

	// A caller told "unknown" or "recorded" keeps the data the entry names and
	// replays only with an idempotency key; a plain failure tells it the write
	// did not happen.
	if !errors.Is(err, ledger.ErrUnknownOutcome) && !errors.Is(err, ledger.ErrRecorded) {
		t.Fatalf("Handle returned %v for a message whose entry %s#%d is in the ledger: "+
			"the caller cannot tell the outcome from a rollback, so it may delete data the entry names "+
			"or record the message a second time",
			err, entries[0].Stream, entries[0].Seq)
	}
}
