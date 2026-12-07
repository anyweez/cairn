package fsm_test

// A table distinguishes its states by value; two distinct states may share the
// text a reviewer sees for them (an application's "pending approval" and
// "pending review" both shown as "pending"). Mermaid has one node per id, so
// rendering both as the same id merges them: an edge between two real states
// is drawn as a self-loop, and the diagram no longer shows the lifecycle the
// table declares.

import (
	"strings"
	"testing"

	"github.com/anyweez/cairn/blocks/fsm"
)

type qaDisplayedState int

const (
	qaPendingApproval qaDisplayedState = 1
	qaPendingReview   qaDisplayedState = 2
	qaDone            qaDisplayedState = 3
)

// String is the state's display name, not a unique id: the two pending states
// share one.
func (s qaDisplayedState) String() string {
	switch s {
	case qaPendingApproval, qaPendingReview:
		return "pending"
	case qaDone:
		return "done"
	}
	return "unknown"
}

// Two distinct states that render to the same Mermaid id must not be drawn as
// one node: the edge between them would read as a self-loop.
func TestMermaidKeepsStatesThatRenderAlikeApart(t *testing.T) {
	table := fsm.New(
		fsm.Edge[qaDisplayedState, string]{From: qaPendingApproval, On: "review", To: qaPendingReview},
		fsm.Edge[qaDisplayedState, string]{From: qaPendingReview, On: "approve", To: qaDone},
	)
	out := table.Mermaid()
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if !strings.Contains(line, "-->") {
			continue
		}
		from, rest, _ := strings.Cut(line, "-->")
		to, _, _ := strings.Cut(rest, ":")
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)
		if from == to {
			t.Fatalf("the diagram draws %q as a self-loop, but it is an edge between two distinct states of the table:\n%s", line, out)
		}
	}
}
