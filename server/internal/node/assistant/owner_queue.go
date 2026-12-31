package assistant

import (
	"context"

	"github.com/nwverse/persona/server/internal/node/assistant/tuisubmit"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// QueueNews hears what became of a conversation's queue, for whoever lists it and keeps what a move may lose.
type QueueNews interface {
	// QueueChanged: the queue is another one now. QueueChangesSoon: a read that is under way will say.
	QueueChanged(id string, withdrawn []wireids.ClientMsgID)
	QueueChangesSoon()
	// QueueUncertain: whether a message is still waiting is not known, only its journal has it.
	QueueUncertain(id string)
	QueueJournal(id string) string
}

// queued is conversation id's process when messages can wait for it, or a refusal saying why its queue can't be changed.
// The caller holds the conversation's write lock, so what it found stays the one to act on: nothing here looks again.
func (o *Owner) queued(id string) (*Process, error) {
	p := o.Session(id)
	if p == nil || !p.Alive() {
		return nil, queueRefusal("nothing_queued", "nothing is queued for the conversation any more", nil)
	}
	if p.start.Agent != "claude" && !(p.start.Agent == "codex" && p.cx != nil) {
		return nil, queueRefusal("queue_unsupported", "this conversation's agent takes messages as they come: nothing waits", nil)
	}
	return p, nil
}

// EditQueue leaves the messages listed in keep queued, in that order, and takes the others out (#4342). keep indexes the
// queue as listed (Session.Queued); expected is that list, and revision the one it was shown at, when the app names them.
// A message taken in meanwhile is not written again, and when it was one to take out the answer is a refusal.
func (o *Owner) EditQueue(ctx context.Context, id string, keep []int, expected []string, revision string, news QueueNews) (proto.QueueEdit, error) {
	p, err := o.queued(id)
	if err != nil {
		return proto.QueueEdit{}, err
	}
	if p.start.Agent == "codex" {
		return p.cx.EditQueued(ctx, keep, expected, revision, func() { news.QueueChanged(id, nil) }, news.QueueChangesSoon)
	}
	answer, edited, err := p.EditQueue(ctx, keep, expected, news.QueueJournal(id))
	if err != nil {
		news.QueueUncertain(id) // Even the first cancellation can leave an uncertain outcome.
	}
	if edited {
		// An error on a later command does not undo an earlier confirmed removal.
		news.QueueChanged(id, answer.withdrawn)
	}
	return answer.QueueEdit, err
}

// SendWaitingNow has conversation id's process take what waits for it now (#4342). sent is false when only an earlier
// delivery was checked. Claude Code reports a change of its queue itself, Codex does not.
func (o *Owner) SendWaitingNow(ctx context.Context, id, revision string, news QueueNews) (sent bool, err error) {
	p, err := o.queued(id)
	if err != nil {
		return false, err
	}
	if p.start.Agent != "codex" {
		return p.SendVisibleNow(ctx)
	}
	if sent, err = p.cx.SendQueuedNow(ctx, revision); err != nil {
		news.QueueChangesSoon()
	} else {
		news.QueueChanged(id, nil)
	}
	return sent, err
}

// Withdraw takes back one message of the owner's by its client_msg_id from an interactive Claude Code.
func (o *Owner) Withdraw(ctx context.Context, id, clientMsgID string) (proto.QueueEdit, error) {
	refuse := func(code, message string) error {
		return queueRefusal(code, message, map[string]any{"reason": code}) // the hub words it by its reason
	}
	p := o.Session(id)
	if p == nil {
		return tuisubmit.TakeBack(ctx, nil, clientMsgID, nil, refuse)
	}
	return tuisubmit.TakeBack(ctx, p.OwnerInputs(), clientMsgID, p.ControlAnswer, refuse)
}
