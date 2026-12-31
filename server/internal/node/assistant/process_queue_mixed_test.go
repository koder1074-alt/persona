package assistant

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agentexec"
)

func mixedQueueOf(t *testing.T) (*Process, *queueCLI) {
	t.Helper()
	c := &queueCLI{}
	c.p = newProcess(agentexec.ProcessStart{Agent: "claude", Stdin: c})
	for _, in := range []struct {
		text, tag   string
		supervision bool
	}{
		{"supervision 0", "s0", true},
		{"A", "0", false},
		{"B", "1", false},
		{"supervision 1", "s1", true},
	} {
		err := c.p.writeInput(agentexec.ProcessInput{
			Text: in.text, Supervision: in.supervision,
			Content: agentexec.MessageContent(contentOf([]map[string]any{{"type": "text", "text": fmt.Sprint(in.tag)}})),
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return c.p, c
}

func TestMixedQueueEditDeletesOnlySelectedUser(t *testing.T) {
	p, cli := mixedQueueOf(t)
	real := p.Queued()
	visible, _ := VisibleQueueIndexes(real)
	if len(visible) != 2 {
		t.Fatalf("visible indexes=%v", visible)
	}
	answer, edited, err := p.EditQueue(t.Context(), []int{0}, []string{"A", "B"}, "")
	if err != nil || !edited || !slices.Equal(answer.Queue, []string{"A", "B"}) {
		t.Fatalf("edit=%+v edited=%v err=%v", answer, edited, err)
	}
	if len(cli.ids) != 3 || !slices.Equal(cli.tags, []string{"s0", "0", "s1"}) {
		t.Fatalf("real CLI queue=%q ids=%v; only user B may be cancelled", cli.tags, cli.ids)
	}
	if got := p.SupervisionInputs(); len(got) != 2 {
		t.Fatalf("supervision inputs=%d, want 2", len(got))
	}
}

func TestMixedQueueReorderPreservesSupervision(t *testing.T) {
	p, cli := mixedQueueOf(t)
	if _, _, err := p.EditQueue(t.Context(), []int{1, 0}, []string{"A", "B"}, ""); err != nil {
		t.Fatal(err)
	}
	if len(cli.tags) != 4 || !slices.Equal(cli.tags[2:], []string{"1", "0"}) {
		t.Fatalf("rewritten user order=%q, want B then A", cli.tags)
	}
	real := p.Queued()
	if len(real) != 4 || !slices.Equal(AllQueueTexts(real), []string{"supervision 0", "supervision 1", "B", "A"}) {
		t.Fatalf("real order=%q", AllQueueTexts(real))
	}
}

func TestMixedQueueSendNowFailsClosedBeforeControl(t *testing.T) {
	p, cli := mixedQueueOf(t)
	before := len(cli.ids)
	if _, err := p.SendVisibleNow(t.Context()); refusalCode(err) != "send_now_unsupported" {
		t.Fatalf("mixed send-now err=%v", err)
	}
	if len(cli.ids) != before || len(p.Queued()) != 4 {
		t.Fatal("refused send-now changed the queue")
	}
}

func TestPureSupervisionQueueStaysHiddenDeliverableAndCancellable(t *testing.T) {
	p, cli := mixedQueueOf(t)
	// Remove the two owner entries through their real IDs, leaving only supervision.
	for _, tag := range []string{"0", "1"} {
		at := slices.Index(cli.tags, tag)
		if at < 0 {
			t.Fatalf("owner tag %s missing from %v", tag, cli.tags)
		}
		id := cli.ids[at]
		if ok, err := p.CancelQueued(t.Context(), id); err != nil || !ok {
			t.Fatalf("cancel owner %s: ok=%v err=%v", id, ok, err)
		}
	}
	row := p.Row(true, 0)
	if len(row.Queued) != 0 || row.QueuedInternal != 2 || len(p.SupervisionInputs()) != 2 {
		t.Fatalf("row queued=%q internal=%d supervision=%d", row.Queued, row.QueuedInternal, len(p.SupervisionInputs()))
	}
	cancelled, err := p.CancelSupervision(t.Context())
	if err != nil || cancelled != 2 || len(p.SupervisionInputs()) != 0 || len(cli.ids) != 0 {
		t.Fatalf("cancel supervision=%d err=%v remaining=%d cli=%v", cancelled, err, len(p.SupervisionInputs()), cli.tags)
	}
}

func TestIdleProcessRowDropsStaleQueuedEntries(t *testing.T) {
	p, _ := mixedQueueOf(t)
	busy := p.Row(true, 0)
	if !busy.Busy || !slices.Equal(busy.Queued, []string{"A", "B"}) || busy.QueuedInternal != 2 {
		t.Fatalf("busy row=%+v, want visible A/B and internal 2", busy)
	}
	p.finishTurnLocked()
	row := p.Row(false, 0)
	if row.Busy || len(row.Queued) != 0 || row.QueuedInternal != 0 {
		t.Fatalf("idle row busy=%v queued=%q internal=%d; stale process-memory queue entries must not survive", row.Busy, row.Queued, row.QueuedInternal)
	}
	if got := len(p.SupervisionInputs()); got != 2 {
		t.Fatalf("supervision tracking after idle=%d, want 2 independently tracked inputs", got)
	}
}

func TestMixedQueueFailedUserRewriteKeepsInternalRecoveryState(t *testing.T) {
	items := []agentexec.ProcessInput{
		{Text: "s0", Supervision: true, DeliveryID: "s0", Content: tagged("s0")},
		{Text: "A", DeliveryID: "A", Content: tagged("A")},
		{Text: "s1", Supervision: true, DeliveryID: "s1", Content: tagged("s1")},
		{Text: "B", DeliveryID: "B", Content: tagged("B")},
	}
	q := failureQueueOf(items...)
	q.failAt, q.once = "B", true
	q.path = t.TempDir() + "/inputs.json"
	_, _, err := q.p.EditQueue(t.Context(), []int{1, 0}, []string{"A", "B"}, q.path)
	if err == nil || !strings.Contains(err.Error(), `["B"]`) {
		t.Fatalf("edit error=%v, want only the failed user rewrite B identified", err)
	}
	if !slices.Contains(q.tags, "s0") || !slices.Contains(q.tags, "s1") {
		t.Fatalf("internal entries disappeared after failed rewrite: %v", q.tags)
	}
	real := q.p.Queued()
	if got := len(q.p.SupervisionInputs()); got != 2 {
		t.Fatalf("supervision inputs=%d, want 2", got)
	}
	visible, internal := VisibleQueueIndexes(real)
	if len(internal) != 2 || len(visible) != 1 || !slices.Equal(VisibleQueueTexts(real), []string{"A"}) {
		t.Fatalf("post-failure real=%q visible=%v internal=%v", AllQueueTexts(real), visible, internal)
	}
}
