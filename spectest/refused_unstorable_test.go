package spectest_test

import (
	"encoding/json"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/anyweez/cairn"
	"github.com/anyweez/cairn/codec"
	"github.com/anyweez/cairn/spec"
	"github.com/anyweez/cairn/spectest"
)

// note is a message the ledger cannot always store: a Text field with bytes
// that are not valid UTF-8 makes codec.Encode fail with a NotStorableError.
type note struct{ Text string }

type noteMsg interface{ isNote() }

func (note) isNote() {}

func noteCodecs() *codec.Set[noteMsg, int, int, struct{}] {
	msgs := codec.New[noteMsg]()
	codec.Register[note](msgs, "note", 1)
	return &codec.Set[noteMsg, int, int, struct{}]{Messages: msgs}
}

// noteMachine refuses a message the ledger cannot store, exactly as
// examples/decisions does (`codec.CheckStorable(m)` in decide). The ledger
// supports this: queueEntry returns the decider's refusal and records no
// entry when Encode rejects the message.
func noteMachine() spectest.Machine[int, noteMsg, int, int, struct{}] {
	return spectest.Machine[int, noteMsg, int, int, struct{}]{
		Decider: cairn.Decider[int, noteMsg, int, int, struct{}]{
			Initial: func() int { return 0 },
			Decide: func(n int, m noteMsg) cairn.Decision[int, int, struct{}] {
				if !cairn.StorableText(m.(note).Text) {
					return cairn.Refuse[int, int, struct{}]("invalid", "text cannot be stored")
				}
				return cairn.Accept[int, int, struct{}](n+1, []int{1})
			},
			Evolve: func(n int, _ int) int { return n + 1 },
		},
		Messages: func(t *rapid.T, _ int) noteMsg {
			return rapid.SampledFrom([]noteMsg{note{Text: "ok"}, note{Text: "bad\xff"}}).Draw(t, "note")
		},
		Codecs: noteCodecs(),
	}
}

// A decider that refuses a message its codec cannot encode is correct, and
// the ledger answers that refusal without recording anything. The checker
// must not fail it: D6 only means something for a message that is recorded,
// and an unstorable message is not.
func TestRefusedUnstorableMessagePassesD6(t *testing.T) {
	if msg, failed, err := spectest.Fails(t, noteMachine().Check); err != nil || failed {
		if strings.Contains(msg, spectest.Encodable.ID) {
			t.Fatalf("a correct machine that refuses an unstorable message was failed by %s:\n%s",
				spectest.Encodable.ID, msg)
		}
		t.Fatalf("the machine failed for some other reason:\n%s", msg)
	}
}

// The ledger answers a refusal of a message it cannot store without recording
// anything, so it returns the decider's refusal as it was made: the text is
// never rewritten, because there is no entry to read it back from. A law about
// a refusal's text must be judged on that text, not on the rewrite a recorded
// refusal gets.
func TestRefusedUnstorableMessageKeepsTheDecidersRefusalText(t *testing.T) {
	const decided = "bad \xff text"
	m := noteMachine()
	m.Decider.Decide = func(_ int, msg noteMsg) cairn.Decision[int, int, struct{}] {
		if !cairn.StorableText(msg.(note).Text) {
			return cairn.Refuse[int, int, struct{}]("invalid", "%s", decided)
		}
		return cairn.Accept[int, int, struct{}](1, []int{1})
	}
	rule := spec.Rule{ID: "ZZR6", Kind: spec.Never, Status: spec.Established,
		Statement: "A refusal of a message no entry records carries text the caller does not receive."}
	m.Laws = []spec.Law[int, noteMsg, int, int, struct{}]{{Rule: rule,
		Check: func(tr spec.Transition[int, noteMsg, int, int, struct{}]) spec.Verdict {
			if tr.Decision.Refusal == nil {
				return spec.Pass
			}
			return spec.Check(tr.Decision.Refusal.Message == decided,
				"the refusal message is %q, the decider's is %q", tr.Decision.Refusal.Message, decided)
		}}}

	// Premise: the message codec rejects the message, and the refusal text is
	// one json.Marshal would rewrite, so the two paths differ here.
	if env, err := m.Codecs.Messages.Encode(note{Text: "bad\xff"}); err == nil {
		t.Fatalf("the codec stored the message as %v; this is not the case under test", env)
	}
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

	if msg, failed, err := spectest.Fails(t, m.Check); err != nil {
		t.Fatalf("the check did not finish cleanly: %v", err)
	} else if failed {
		t.Fatalf("the check judged a law on the rewritten refusal text, but the ledger returns the decider's %q: %s",
			decided, msg)
	}
}

// The other half of the rule: a message the decider accepts is recorded, so
// it must be storable. D6 still fails an accepted message the codec rejects.
func TestAcceptedUnstorableMessageFailsD6(t *testing.T) {
	m := noteMachine()
	m.Decider.Decide = func(n int, _ noteMsg) cairn.Decision[int, int, struct{}] {
		return cairn.Accept[int, int, struct{}](n+1, []int{1})
	}
	msg, failed, err := spectest.Fails(t, m.Check)
	if err != nil || !failed || !strings.Contains(msg, spectest.Encodable.ID) {
		t.Fatalf("an accepted unstorable message should fail %s, got err=%v failed=%v:\n%s",
			spectest.Encodable.ID, err, failed, msg)
	}
}
