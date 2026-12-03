package spectest_test

// The ledger rewrites a refusal message that is not valid UTF-8 to U+FFFD
// before storing it, and returns that text to the caller (ledger/aggregate.go,
// storableRefusal). A law or a model inspecting the refusal must see the same
// text, not the bytes the decider passed to Refuse.

import (
	"encoding/json"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/spec"
	"github.com/anyweez/cairn/spectest"
)

// TestALawSeesTheRefusalMessageTheLedgerReturns requires the check not to pass
// a law that holds only for the decider's text.
func TestALawSeesTheRefusalMessageTheLedgerReturns(t *testing.T) {
	const decided = "bad \xff text"
	rule := spec.Rule{ID: "ZZR5", Kind: spec.Never, Status: spec.Established,
		Statement: "A refusal carries text the ledger does not return."}

	m := spectest.Machine[int, int, int, int, struct{}]{
		Decider: cairn.Decider[int, int, int, int, struct{}]{
			Initial: func() int { return 0 },
			Decide: func(int, int) cairn.Decision[int, int, struct{}] {
				return cairn.Refuse[int, int, struct{}]("invalid", "%s", decided)
			},
			Evolve: func(s int, e int) int { return s + e },
		},
		Messages: func(t *rapid.T, _ int) int { return rapid.IntRange(1, 1).Draw(t, "msg") },
		Laws: []spec.Law[int, int, int, int, struct{}]{{Rule: rule,
			Check: func(tr spec.Transition[int, int, int, int, struct{}]) spec.Verdict {
				if tr.Decision.Refusal == nil {
					return spec.Fail("the decision carries no refusal")
				}
				return spec.Check(tr.Decision.Refusal.Message == decided,
					"the refusal message is %q", tr.Decision.Refusal.Message)
			}}},
	}

	// Premise: the ledger stores and returns the rewritten text, not the text
	// Refuse was given.
	data, err := json.Marshal(&cairn.Refusal{Code: "invalid", Message: decided})
	if err != nil {
		t.Fatalf("marshalling the refusal: %v", err)
	}
	var stored cairn.Refusal
	if err := json.Unmarshal(data, &stored); err != nil {
		t.Fatalf("unmarshalling the refusal: %v", err)
	}
	if stored.Message == decided || !strings.ContainsRune(stored.Message, '\uFFFD') {
		t.Fatalf("the refusal round trip kept %q, so this is not the case under test", stored.Message)
	}

	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	}
	if !failed {
		t.Fatalf("the check passed a law about the decider's refusal text: the law sees %q, every caller receives %q: %s",
			decided, stored.Message, msg)
	}
	if !strings.Contains(msg, rule.ID) {
		t.Fatalf("the failure does not name the law it violated:\n%s", msg)
	}
}
