package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"

	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// InternalQueueInput identifies an input whose structured source says Persona wrote it for
// supervision. The boolean is recorded at send time; verified provenance covers restored queues.
// Ordinary cross-conversation relays and owner-authored text are not hidden by this predicate.
func InternalQueueInput(text string, supervision bool) bool {
	if supervision {
		return true
	}
	source := prompts.StructuredItemSource(proto.Item{Role: "user", Kind: proto.KindText, Text: text})
	return source != nil && source.Kind == proto.SourceSupervision
}

// VisibleQueueIndexes maps composer positions to positions in the complete runtime queue. Internal
// entries have no composer position and can never be selected by keep, edit, delete or send-now.
func VisibleQueueIndexes(q []agentexec.ProcessInput) (visible, internal []int) {
	for i, w := range q {
		if InternalQueueInput(w.Text, w.Supervision) {
			internal = append(internal, i)
		} else {
			visible = append(visible, i)
		}
	}
	return visible, internal
}

// HasInternalQueued reports whether any real queue entry is hidden from composer indexes.
func (p *Process) HasInternalQueued() bool {
	_, internal := VisibleQueueIndexes(p.Queued())
	return len(internal) > 0
}

// QueueTexts is what a queue shows of its messages, in order.
func QueueTexts(q []agentexec.ProcessInput) []string {
	return VisibleQueueTexts(q)
}

// AllQueueTexts retains the complete order for internal audits and tests. Never put it on a session row.
func AllQueueTexts(q []agentexec.ProcessInput) []string {
	out := make([]string, len(q))
	for i, w := range q {
		out[i] = w.Text
	}
	return out
}

// VisibleQueueTexts omits structured internal inputs without changing real queue positions.
func VisibleQueueTexts(q []agentexec.ProcessInput) []string {
	visible, _ := VisibleQueueIndexes(q)
	out := make([]string, 0, len(visible))
	for _, i := range visible {
		out = append(out, q[i].Text)
	}
	return out
}

func queueImages(q []agentexec.ProcessInput) [][]proto.Image {
	visible, _ := VisibleQueueIndexes(q)
	shown := make([]agentexec.ProcessInput, len(visible))
	for i, at := range visible {
		shown[i] = q[at]
	}
	if !slices.ContainsFunc(shown, func(w agentexec.ProcessInput) bool { return len(w.Images) > 0 }) {
		return nil
	}
	out := make([][]proto.Image, len(shown))
	for i, w := range shown {
		out[i] = w.Images
	}
	return out
}

// QueueChanged says that keep was chosen on another queue than now. An app that names none (nil) is not checked.
func QueueChanged(expected, now []string) bool {
	return expected != nil && !slices.Equal(expected, now)
}

// QueueChangedRefusal answers an edit chosen on another queue. The hub words it by its reason.
func QueueChangedRefusal() error {
	return queueRefusal("queue_changed", "the queue changed meanwhile: look again", map[string]any{"reason": "queue_changed"})
}

type queueEditResult struct {
	proto.QueueEdit
	withdrawn []wireids.ClientMsgID
}

// HasExpectedUnconfirmed reports whether a Claude edit names review positions. That runtime has
// no separate unconfirmed projection to compare safely, so any nonempty guard fails closed.
func HasExpectedUnconfirmed(params json.RawMessage) bool {
	var guard struct {
		Positions []int `json:"expected_unconfirmed"`
	}
	_ = json.Unmarshal(params, &guard)
	return len(guard.Positions) != 0
}

// EditQueue leaves the messages keep names waiting for Claude Code, in that order, and takes the others out. keep indexes
// the queue as listed, which has to be expected when the app names one. edited: the queue may be another now. Its caller
// lets no message in meanwhile, and nothing take p or let it go: between the last cancel and the first write again
// nothing is queued, and p may look settled. journal keeps what a move may lose until its outcome is known.
func (p *Process) EditQueue(ctx context.Context, keep []int, expected []string, journal string) (answer queueEditResult, edited bool, err error) {
	queue := p.Queued()
	visible, _ := VisibleQueueIndexes(queue)
	if len(visible) == 0 {
		return answer, false, queueRefusal("nothing_queued", "nothing is queued for the conversation any more", nil)
	}
	answer.QueueEdit = proto.QueueEdit{Queue: QueueTexts(queue), Images: queueImages(queue)}
	if QueueChanged(expected, answer.Queue) {
		return answer, false, QueueChangedRefusal()
	}
	seen := map[int]bool{}
	for _, k := range keep {
		if k < 0 || k >= len(visible) || seen[k] {
			return answer, false, queueRefusal("queue_changed", "the queue changed meanwhile: look again", nil)
		}
		seen[k] = true
	}
	keepAt := make([]int, len(keep))
	for i, k := range keep {
		keepAt[i] = visible[k]
	}
	same := 0 // kept where they are
	for same < len(keepAt) && same < len(keep) && keep[same] == same {
		same++
	}
	moved := !slices.IsSorted(keepAt[same:]) // else only the ones left out go
	var change *queueChange
	if moved {
		items := make([]agentexec.ProcessInput, 0, len(visible)-same)
		for _, i := range visible[same:] {
			items = append(items, queue[i])
		}
		if change, err = stageChange(ctx, journal, items); err != nil {
			return answer, false, err
		}
	}
	cancelled := map[int]bool{}
	taken := false
	for n := same; n < len(visible); n++ {
		i := visible[n]
		if !moved && seen[n] {
			continue
		}
		ok, cancelErr := p.CancelQueued(ctx, string(queue[i].ID))
		if change != nil && (cancelErr != nil || ok && seen[n]) {
			change.pending[queue[i].ID] = true
		}
		if cancelErr != nil {
			err = cancelErr
			break
		}
		cancelled[i] = ok
		edited = edited || ok
		// Moves cancel a CLI command too, but retain its original delivery.
		if ok && !seen[n] {
			answer.withdrawn = append(answer.withdrawn, queue[i].DeliveryID)
		}
		taken = taken || !ok && !seen[n]
	}
	if change != nil {
		var writeErr error
		for _, i := range keepAt[same:] {
			if !cancelled[i] {
				continue // it went in already: never twice
			}
			if e := p.writeQueuedAgain(queue[i]); e != nil {
				writeErr = cmp.Or(writeErr, e)
				continue
			}
			delete(change.pending, queue[i].ID)
			edited = true
		}
		err = change.settle(false, err, writeErr)
	}
	if err != nil {
		return answer, edited, err
	}
	if taken {
		err = queueRefusal("queue_taken", "Persona has taken that message in already", nil)
	}
	return answer, true, err
}

// CancelSupervision takes back the supervision messages Claude Code has not started, and tells how many. nil has none.
func (p *Process) CancelSupervision(ctx context.Context) (cancelled int, err error) {
	if p == nil || !p.Alive() || p.start.Agent != "claude" {
		return 0, nil
	}
	for _, w := range p.SupervisionInputs() {
		ok, err := p.CancelQueued(ctx, string(w.ID))
		if err != nil {
			return cancelled, err
		}
		if ok {
			cancelled++
		}
	}
	return cancelled, nil
}

// writeUrgent writes in ahead of the messages that wait, but behind the urgent ones, and those it passed again behind it.
// requeued: other messages had to move for it. journal keeps those until their outcome is known.
func (p *Process) writeUrgent(ctx context.Context, in agentexec.ProcessInput, journal string) (requeued bool, err error) {
	in.Urgent = true
	queue := p.Queued()
	first := slices.IndexFunc(queue, func(w agentexec.ProcessInput) bool { return !w.Urgent && !InternalQueueInput(w.Text, w.Supervision) })
	if first < 0 {
		return false, p.writeInput(in)
	}
	for _, w := range queue[first:] {
		if InternalQueueInput(w.Text, w.Supervision) {
			return false, queueRefusal("queue_changed", "the queue changed meanwhile: look again", nil)
		}
	}
	return p.insertUrgent(ctx, in, queue[first:], journal)
}

// SendVisibleNow keeps Claude's whole-queue send-now away from internal entries. The native control
// has no message id and would advance supervision together with the owner's messages, so a mixed
// queue fails before any cancellation or interrupt. A queue with only owner entries behaves exactly
// as before. Codex and runtime queues with per-entry operations can select a visible head directly.
func (p *Process) SendVisibleNow(ctx context.Context) (sent bool, err error) {
	queue := p.Queued()
	visible, internal := VisibleQueueIndexes(queue)
	if len(visible) == 0 {
		return false, queueRefusal("nothing_queued", "nothing is queued for the conversation any more", nil)
	}
	if len(internal) == 0 {
		return p.SendWaitingNow(ctx)
	}
	return false, queueRefusal("send_now_unsupported",
		"Persona supervision is waiting with this queue; cancel it or wait for delivery before sending the whole queue now.", nil)
}
