package ledger_test

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/ledger"
	"github.com/anyweez/cairn/ledger/ledgertest"
)

type zzqaZeroNumberMsg interface{ isZZQAZeroNumberMsg() }

// zzqaZeroNumberLiteral is a payload passed through from a caller: a JSON
// number literal the codec keeps as text and json.Marshal writes unchanged.
type zzqaZeroNumberLiteral struct {
	N json.Number `json:"n"`
}

func (zzqaZeroNumberLiteral) isZZQAZeroNumberMsg() {}

// A number whose mantissa is all zeros is storable whatever its exponent says
// the magnitude would be, and the codec accepts one on that reasoning. But
// jsonb hands every number to Postgres numeric, which refuses an exponent at
// or past 2^30 with "value overflows numeric format" before it looks at the
// mantissa, so a zero mantissa does not make the literal storable.
//
// The message must be refused by the codec with a cairn error naming the value
// — the rule every other value jsonb cannot keep is held to — rather than
// reaching the insert, which fails with a raw Postgres SQLSTATE the caller was
// given nothing to act on.
func TestAZeroNumberWithAnExponentJSONBRejectsIsRefused(t *testing.T) {
	t.Parallel()
	for _, n := range []string{"0e1073741824", "0.0e1073741824", "-0e1073741824"} {
		t.Run(n, func(t *testing.T) {
			t.Parallel()
			msg := zzqaZeroNumberLiteral{N: json.Number(n)}
			// The premise: json.Marshal writes this value, so the only thing
			// that can refuse it is jsonb's own numeric parser. The codec must
			// refuse it first; accepting it is the defect, and the insert is
			// then the first thing to say so.
			if _, err := json.Marshal(msg); err != nil {
				t.Fatalf("json.Marshal refuses %s, so it is not the case under test: %v", n, err)
			}

			msgs := codec.New[zzqaZeroNumberMsg]()
			codec.Register[zzqaZeroNumberLiteral](msgs, "zzqa.zero.number.msg", 1)
			results := codec.New[int]()
			codec.Register[int](results, "zzqa.zero.number.result", 1)
			agg := &ledger.Aggregate[struct{}, zzqaZeroNumberMsg, int, struct{}, struct{}]{
				Store: ledgertest.NewStore(t),
				Kind:  "zzqa-zero-number",
				Decider: cairn.Decider[struct{}, zzqaZeroNumberMsg, int, struct{}, struct{}]{
					Initial: func() struct{} { return struct{}{} },
					Decide: func(struct{}, zzqaZeroNumberMsg) cairn.Decision[int, struct{}, struct{}] {
						return cairn.Accept[int, struct{}, struct{}](1, nil)
					},
					Evolve: func(s struct{}, _ struct{}) struct{} { return s },
				},
				Codecs: &codec.Set[zzqaZeroNumberMsg, int, struct{}, struct{}]{
					Messages: msgs,
					Results:  results,
					Events:   codec.New[struct{}](),
					Effects:  codec.New[struct{}](),
				},
			}

			_, err := agg.Handle(ctx, "a", msg)
			if err == nil {
				t.Fatalf("%s was recorded although jsonb cannot store it", n)
			}
			var notStorable *codec.NotStorableError
			var pgErr *pgconn.PgError
			if errors.As(err, &pgErr) {
				t.Fatalf("the caller gets a raw database error instead of a cairn error naming the value: %v", err)
			}
			if !errors.As(err, &notStorable) {
				t.Fatalf("Handle failed with %v, want a *codec.NotStorableError naming the number", err)
			}
			if !strings.Contains(notStorable.Why, n) {
				t.Fatalf("the refusal names %q, want the number %s", notStorable.Why, n)
			}

			// The codec's own answer, which is what gates a snapshot and a
			// message before either write.
			if err := codec.CheckStorable(msg); err == nil {
				t.Fatalf("the codec accepts %s, a number jsonb rejects with 'value overflows numeric format'", n)
			} else if !errors.As(err, &notStorable) {
				t.Fatalf("CheckStorable failed with %v, want a *codec.NotStorableError", err)
			}
		})
	}
}
