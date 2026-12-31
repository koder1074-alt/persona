package assistant

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/wireids"
)

type queueEvents struct {
	withdrawn []wireids.ClientMsgID
}

func (*queueEvents) QueueChangesSoon()          {}
func (*queueEvents) QueueUncertain(string)      {}
func (*queueEvents) QueueJournal(string) string { return "" }
func (e *queueEvents) QueueChanged(_ string, ids []wireids.ClientMsgID) {
	e.withdrawn = append(e.withdrawn, ids...)
}

func TestClaudeQueueWithdrawsOnlyTheDeletedOccurrence(t *testing.T) {
	q := failureQueueOf(
		agentexec.ProcessInput{DeliveryID: "first", Text: "same", Content: tagged("same")},
		agentexec.ProcessInput{DeliveryID: "second", Text: "same", Content: tagged("same")},
	)
	var owner Owner
	owner.Register("chat", "", q.p)
	var events queueEvents
	for i, keep := range [][]int{{0}, {}} {
		if _, err := owner.EditQueue(t.Context(), "chat", keep, q.queued(), "", &events); err != nil {
			t.Fatal(err)
		}
		want := []wireids.ClientMsgID{"second", "first"}[:i+1]
		if !slices.Equal(events.withdrawn, want) {
			t.Fatalf("withdrawals after edit %d = %q, want %q", i, events.withdrawn, want)
		}
	}
}

func TestClaudeSendWaitingNowFailsClosedWithInternalQueueEntry(t *testing.T) {
	p, cli := mixedQueueOf(t)
	var owner Owner
	owner.Register("chat", "", p)
	var events queueEvents

	_, err := owner.SendWaitingNow(t.Context(), "chat", "", &events)
	if refusalCode(err) != "send_now_unsupported" {
		t.Fatalf("Owner.SendWaitingNow err=%v, want send_now_unsupported", err)
	}
	if len(cli.ids) != 4 || len(p.Queued()) != 4 {
		t.Fatalf("mixed queue changed after refused send-now: cli=%d queued=%d", len(cli.ids), len(p.Queued()))
	}
	if len(events.withdrawn) != 0 {
		t.Fatalf("queue news withdrawal=%v, want none", events.withdrawn)
	}
}

func TestClaudeQueueWithdrawalRequiresConfirmedRemoval(t *testing.T) {
	for _, test := range []struct {
		name           string
		keep           []int
		taken, timeout string
		want           []wireids.ClientMsgID
	}{
		{name: "reorder", keep: []int{2, 0, 1}},
		{name: "remove and reorder", keep: []int{2, 0}, want: []wireids.ClientMsgID{"B"}},
		{name: "taken", keep: []int{0, 2}, taken: "B"},
		{name: "timeout", keep: []int{0, 2}, timeout: "B"},
		{name: "partial", keep: []int{2}, timeout: "B", want: []wireids.ClientMsgID{"A"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			q := failureQueue("A", "B", "C")
			q.taken = test.taken
			if test.timeout != "" {
				q.cancel = cancelTimesOutAt(test.timeout)
			}
			var owner Owner
			owner.Register("chat", "", q.p)
			var events queueEvents
			_, err := owner.EditQueue(t.Context(), "chat", test.keep, q.queued(), "", &events)
			if (err != nil) != (test.taken != "" || test.timeout != "") {
				t.Fatalf("unexpected edit result: %v", err)
			}
			if !slices.Equal(events.withdrawn, test.want) {
				t.Fatalf("withdrawals = %q, want %q", events.withdrawn, test.want)
			}
		})
	}
}
