package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/nwverse/persona/server/internal/node/codexqueue"
	"github.com/nwverse/persona/server/internal/node/nodekit"
	"github.com/nwverse/persona/server/internal/proto"
)

// CodexEditQueueDeps are the node-side operations the edit execution needs.
type CodexEditQueueDeps interface {
	EditState(thread string) (pending string, recovery *QueueRecovery)
	SetSendNowDoubt(thread, submissionID, clientMsgID string, unknown bool)
	FinishEdit(ctx context.Context, thread string, failed bool, move *QueueMove)
}

// CodexEditQueue lists the queue, validates keep and applies the edit,
// returning the projected answer and a coded refusal or wire error.
func CodexEditQueue(ctx context.Context, call CodexQueueCallFunc, d CodexEditQueueDeps, thread string, keep []int, expected []string, revision string) (proto.QueueEdit, error) {
	entries, err := ListCodexQueue(ctx, call, thread)
	if err != nil {
		return proto.QueueEdit{}, queueRefusal("codex_read_only", "Persona could not read Codex's queue: "+err.Error(), nil)
	}
	if legacy, ok := d.(interface{ LegacyQueueProjection() bool }); ok && legacy.LegacyQueueProjection() {
		for _, entry := range entries {
			if InternalQueueInput(entry.Text(), false) {
				return proto.QueueEdit{}, QueueChangedRefusal()
			}
		}
	}
	texts, images, drop, again, planOK := PlanCodexQueueEdit(entries, keep)
	if len(texts) == 0 {
		return proto.QueueEdit{}, queueRefusal("nothing_queued", "nothing is queued for the conversation any more", nil)
	}
	answer := proto.QueueEdit{Queue: texts, Images: images}
	if !planOK || QueueChanged(expected, texts) {
		return answer, QueueChangedRefusal()
	}
	current := CodexQueueRevision(thread, entries)
	if current == "" || (revision != "" && revision != current) {
		d.FinishEdit(ctx, thread, true, nil)
		return answer, QueueChangedRefusal()
	}
	pending, recovery := d.EditState(thread)
	for _, i := range again {
		if entries[i].ID() == pending {
			if revision == "" {
				return answer, pendingQueueRefusal("Check this delivery in the web queue.", "codex_queue_web")
			}
			return answer, inDoubtRefusal("Check this delivery before moving it.")
		}
	}
	for _, i := range drop {
		if revision != "" {
			continue
		}
		if entries[i].ID() == pending {
			return answer, pendingQueueRefusal("Check this delivery in the web queue.", "codex_queue_web")
		}
		if !entries[i].TextOnly() {
			return answer, queueRefusal("queue_attachment_identity_required", "Check the attachment in the web queue before removing it.", nil)
		}
		label := codexqueue.DisplayText(entries[i].Text())
		matches := 0
		for _, text := range texts {
			if text == label {
				matches++
			}
		}
		if matches != 1 {
			return answer, queueRefusal("queue_text_ambiguous", "Check these identical messages in the web queue.", nil)
		}
	}
	if len(drop)+len(again) == 0 {
		return answer, nil
	}
	failed := func(i int, move *QueueMove) (proto.QueueEdit, error) {
		d.FinishEdit(ctx, thread, true, move)
		position := len(ListedCodexQueueTexts(entries[:i])) + 1
		data := map[string]any{"delivered": "unknown", "position": strconv.Itoa(position)}
		if move == nil {
			data["queue"] = answer.Queue
			data["images"] = answer.Images
		}
		return answer, queueRefusal("queue_edit_in_doubt", "Check the conversation and queue before retrying the edit.", data)
	}
	pairs, conflict := recovery.editPairs(thread, entries, drop, again)
	if conflict >= 0 {
		return answer, queueRefusal("queue_edit_in_doubt", "Resolve the duplicate before reordering it.", map[string]any{"position": strconv.Itoa(len(ListedCodexQueueTexts(entries[:conflict])) + 1)})
	}
	ids := make(map[string]bool, len(entries))
	for _, e := range entries {
		ids[e.ID()] = true
	}
	for _, i := range again {
		if move, moved := moveQueueEntry(ctx, call, thread, entries[i], ids); !moved {
			return failed(i, move)
		}
	}
	for _, i := range drop {
		id := entries[i].ID()
		pair := pairs[i]
		if pair != nil {
			id = pair.manualTarget()
		}
		deleted, err := deleteQueueEntry(ctx, call, thread, id)
		if deleted {
			recovery.retire(thread, id)
		} else if pair != nil && pair.target == rollbackMove {
			// Only an ambiguous result can leave a late original delete.
			// A definite refusal still permits withdrawing the extra copy.
			var denied *nodekit.CodexError
			if err != nil && !errors.As(err, &denied) {
				pair.target = removeOriginal
			}
		}
		if err != nil || !deleted {
			if entries[i].ID() == pending {
				verify, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
				after, readErr := ListCodexQueue(verify, call, thread)
				cancel()
				if readErr == nil && !codexQueueHasID(after, pending) {
					d.SetSendNowDoubt(thread, "", "", false)
				}
			}
			return failed(i, nil)
		}
		if entries[i].ID() == pending {
			d.SetSendNowDoubt(thread, "", "", false)
		}
	}
	d.FinishEdit(ctx, thread, false, nil)
	return answer, nil
}

func deleteQueueEntry(ctx context.Context, call CodexQueueCallFunc, thread, id string) (bool, error) {
	params, _ := json.Marshal(map[string]string{"threadId": thread, "queuedSubmissionId": id})
	var result struct{ Deleted *bool }
	err := call(ctx, "thread/queue/delete", params, &result)
	if err != nil {
		return false, err
	}
	if result.Deleted == nil {
		return false, io.ErrUnexpectedEOF
	}
	return *result.Deleted, nil
}

// A failed append may appear after the first cleanup read. Keep just the
// identities needed to recognize it on later queue refreshes.
type QueueMove struct {
	thread, original, client, copyID string
	target                           uint8
}

func moveQueueEntry(ctx context.Context, call CodexQueueCallFunc, thread string, e CodexQueueEntry, ids map[string]bool) (*QueueMove, bool) {
	m := &QueueMove{thread: thread, original: e.ID(), client: uuid.NewString()}
	params, err := json.Marshal(map[string]any{"threadId": thread, "clientUserMessageId": m.client, "input": e.Inputs()})
	if err != nil {
		return m, false
	}
	var result struct{ QueuedSubmission struct{ ID string } }
	err = call(ctx, "thread/queue/add", params, &result)
	var rejected *nodekit.CodexError
	if errors.As(err, &rejected) {
		// A rejected append failed the move but cannot leave a late copy.
		return nil, false
	}
	id := result.QueuedSubmission.ID
	if err == nil && id != "" && !ids[id] {
		ids[id] = true
		m.copyID = id
		deleted, deleteErr := deleteQueueEntry(ctx, call, thread, e.ID())
		if deleted {
			return nil, true
		}
		var denied *nodekit.CodexError
		if deleteErr != nil && !errors.As(deleteErr, &denied) {
			// The delete might still commit. Never undo the replacement in this state.
			m.target = removeOriginal
			return m, false
		}
		if deleteErr == nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			m.target = removeCopy
			// Explicitly taken. Never leave a second copy behind if we can withdraw it.
			_, _ = deleteQueueEntry(cleanup, call, thread, id)
			return m, false
		}
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if items, err := ListCodexQueue(cleanup, call, thread); err == nil {
		m.reconcile(cleanup, call, items)
	}
	return m, false
}
