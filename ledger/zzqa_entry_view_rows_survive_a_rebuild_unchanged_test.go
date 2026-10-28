package ledger_test

import (
	"fmt"
	"testing"

	"github.com/anyweez/cairn/ledger"
)

// ledger/entryview.go documents the contract: "Position and TxID are zeroed on
// every path, rebuilding included, so a rebuilt row is the row a live write
// made." An entry view is handed the entry's stored JSON — the message, its
// result and its events — so a row holding any of those has to be the same
// bytes live and rebuilt, or RebuildEntries silently rewrites the row.
func TestAnEntryViewsEntryIsTheSameAfterARebuild(t *testing.T) {
	t.Parallel()
	agg := newCounter(t)
	if _, err := agg.Store.Pool().Exec(ctx, `CREATE TABLE counter_bodies (
    id text NOT NULL, seq bigint NOT NULL,
    message text NOT NULL, result text NOT NULL, event text NOT NULL,
    PRIMARY KEY (id, seq))`); err != nil {
		t.Fatal(err)
	}
	view := ledger.EntryView[counter, event]{Name: "counter_bodies",
		Write: func(b *ledger.Batch, _, after ledger.Loaded[counter], e ledger.Entry, events []event) error {
			message, result, event := string(e.Message.Data), string(e.Result.Data), ""
			if len(events) > 0 && len(e.Events) > 0 {
				event = string(e.Events[0].Data)
			}
			b.Queue(`INSERT INTO counter_bodies VALUES ($1, $2, $3, $4, $5) ON CONFLICT (id, seq) DO NOTHING`,
				after.Stream.ID, e.Seq, message, result, event)
			return nil
		}}
	agg.EntryViews = []ledger.EntryView[counter, event]{view}
	if _, err := agg.Handle(ctx, "a", add{1, 10}); err != nil {
		t.Fatal(err)
	}
	live := readBodies(t, agg)

	if _, err := agg.Store.Pool().Exec(ctx, `DELETE FROM counter_bodies`); err != nil {
		t.Fatal(err)
	}
	if _, err := agg.RebuildEntries(ctx, view); err != nil {
		t.Fatal(err)
	}
	rebuilt := readBodies(t, agg)

	if fmt.Sprint(rebuilt) != fmt.Sprint(live) {
		t.Fatalf("rebuilding the entry view changed the entry it was handed:\n live:    %v\n rebuilt: %v", live, rebuilt)
	}
}

func readBodies(t *testing.T, agg *ledger.Aggregate[counter, msg, int, event, effect]) []string {
	t.Helper()
	rows, err := agg.Store.Pool().Query(ctx, `SELECT message || ' / ' || result || ' / ' || event FROM counter_bodies ORDER BY id, seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}
