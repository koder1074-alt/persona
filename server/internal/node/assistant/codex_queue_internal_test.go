package assistant

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

func codexInternalEntry(id string) CodexQueueEntry {
	text := prompts.RelayMessageText("supervision digest", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-"+id)
	return wireEntry(id, text)
}

func TestCodexInternalEntriesHaveNoVisibleIndexAndSurviveEdit(t *testing.T) {
	entries := []CodexQueueEntry{codexInternalEntry("s0"), wireEntry("a", "A"), codexInternalEntry("s1"), wireEntry("b", "B")}
	if got := ListedCodexQueueTexts(entries); !slices.Equal(got, []string{"A", "B"}) {
		t.Fatalf("visible=%q", got)
	}
	queue, _, drop, again, ok := PlanCodexQueueEdit(entries, []int{0})
	if !ok || !slices.Equal(queue, []string{"A", "B"}) {
		t.Fatalf("plan queue=%q ok=%v", queue, ok)
	}
	if !slices.Equal(drop, []int{3}) || len(again) != 0 {
		t.Fatalf("drop=%v again=%v, want only B", drop, again)
	}
	for _, i := range drop {
		if InternalQueueInput(entries[i].Text(), false) {
			t.Fatalf("internal entry %d selected for deletion", i)
		}
	}
	_, _, _, _, ok = PlanCodexQueueEdit(entries, []int{2})
	if ok {
		t.Fatal("internal entry accepted a composer index")
	}
}

func TestCodexSendNowSkipsLeadingInternalEntry(t *testing.T) {
	w := &pendingQueue{}
	w.entries = []CodexQueueEntry{codexInternalEntry("s0"), wireEntry("a", "A"), wireEntry("b", "B")}
	if err := CodexSendNow(t.Context(), w.rpc, w); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(w.steers, []string{"A"}) {
		t.Fatalf("steers=%v, want A only", w.steers)
	}
	for _, entry := range w.entries {
		if entry.ID() == "id-s0" {
			return
		}
	}
	t.Fatal("leading internal submission was removed")
}

func TestCodexSendNowRemembersSurvivingInternalCount(t *testing.T) {
	w := &pendingQueue{}
	w.entries = []CodexQueueEntry{codexInternalEntry("s0"), wireEntry("a", "A"), codexInternalEntry("s1"), wireEntry("b", "B")}
	if err := CodexSendNow(t.Context(), w.rpc, w); err != nil {
		t.Fatal(err)
	}
	if w.rememberedInternal != 2 || !slices.Equal(w.rememberedTexts, []string{"B"}) {
		t.Fatalf("remembered texts=%v internal=%d", w.rememberedTexts, w.rememberedInternal)
	}
}

type editQueueObserver struct {
	*codexWire
	internal int
	texts    []string
}

func (d *editQueueObserver) DisplayedQueue() (string, *QueueRecovery) {
	return CodexQueueRevision("thread", d.entries), &d.recovery
}
func (d *editQueueObserver) RememberTexts(_ string, texts []string, _ string, internal int) {
	d.texts, d.internal = slices.Clone(texts), internal
}
func (d *editQueueObserver) FinishEdit(ctx context.Context, thread string, failed bool, _ *QueueMove) {
	if failed {
		return
	}
	texts, _, revision, internal, err := d.recovery.snapshot(ctx, d.call, thread)
	if err == nil {
		d.RememberTexts(thread, texts, revision, internal)
	}
}

func TestCodexEditRemembersSurvivingInternalCount(t *testing.T) {
	wire := &codexWire{entries: []CodexQueueEntry{
		codexInternalEntry("s0"), wireEntry("a", "A"), codexInternalEntry("s1"), wireEntry("b", "B"),
	}}
	d := &editQueueObserver{codexWire: wire}
	_, err := CodexEditQueue(t.Context(), wire.call, d, "thread", []int{1}, []string{"A", "B"}, CodexQueueRevision("thread", wire.entries))
	if err != nil {
		t.Fatal(err)
	}
	// FinishEdit performs an authoritative snapshot; the synchronous delete projection is also covered by send-now.
	if d.internal != 2 || !slices.Equal(d.texts, []string{"B"}) {
		t.Fatalf("remembered texts=%v internal=%d", d.texts, d.internal)
	}
}

func TestCodexMixedReorderNeverRecreatesInternalSubmissions(t *testing.T) {
	w := &codexWire{entries: []CodexQueueEntry{codexInternalEntry("s0"), wireEntry("a", "A"), codexInternalEntry("s1"), wireEntry("b", "B")}}
	var adds, deletes int
	call := func(ctx context.Context, method string, raw json.RawMessage, out any) error {
		switch method {
		case "thread/queue/add":
			adds++
		case "thread/queue/delete":
			deletes++
		}
		return w.call(ctx, method, raw, out)
	}
	_, err := CodexEditQueue(t.Context(), call, w, "thread", []int{1, 0}, ListedCodexQueueTexts(w.entries), CodexQueueRevision("thread", w.entries))
	if refusalCode(err) != "queue_changed" || adds != 0 || deletes != 0 {
		t.Fatalf("err=%v adds=%d deletes=%d; unsafe reorder must fail before writes", err, adds, deletes)
	}
	if len(w.entries) != 4 || w.entries[0].ID() != "id-s0" || w.entries[2].ID() != "id-s1" {
		t.Fatalf("internal identities/order changed: %v", w.entries)
	}
}

func TestCodexMixedDeleteUsesExactUserSubmission(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep []int
		want string
	}{
		{name: "delete leading user A", keep: []int{1}, want: "id-a"},
		{name: "delete trailing user B", keep: []int{0}, want: "id-b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &codexWire{entries: []CodexQueueEntry{codexInternalEntry("s0"), wireEntry("a", "A"), codexInternalEntry("s1"), wireEntry("b", "B")}}
			var deleted, added []string
			call := func(ctx context.Context, method string, raw json.RawMessage, out any) error {
				switch method {
				case "thread/queue/add":
					added = append(added, method)
				case "thread/queue/delete":
					var params struct {
						QueuedSubmissionID string `json:"queuedSubmissionId"`
					}
					_ = json.Unmarshal(raw, &params)
					deleted = append(deleted, params.QueuedSubmissionID)
				}
				return w.call(ctx, method, raw, out)
			}
			_, err := CodexEditQueue(t.Context(), call, w, "thread", tc.keep, []string{"A", "B"}, CodexQueueRevision("thread", w.entries))
			if err != nil || !slices.Equal(deleted, []string{tc.want}) || len(added) != 0 {
				t.Fatalf("err=%v deleted=%v added=%v, want only %s", err, deleted, added, tc.want)
			}
			for _, id := range []string{"id-s0", "id-s1"} {
				if !slices.ContainsFunc(w.entries, func(e CodexQueueEntry) bool { return e.ID() == id }) {
					t.Fatalf("internal %s disappeared", id)
				}
			}
		})
	}
}

// TestRapidMixedQueueVisibleIndexModel checks the mapping and Codex's no-recreate-internal rule over bounded
// interleavings. It deliberately models writes before execution; execution-level tests cover the real RPC calls.
func TestRapidMixedQueueVisibleIndexModel(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		pattern := rapid.SampledFrom([][]bool{{true, false}, {false, true, false}, {true, false, true, false}}).Draw(rt, "pattern")
		q := make([]agentexec.ProcessInput, len(pattern))
		internalIDs := map[string]bool{}
		userIDs := map[string]bool{}
		for i, internal := range pattern {
			id := fmt.Sprintf("%s%d", map[bool]string{true: "s", false: "u"}[internal], i)
			q[i] = agentexec.ProcessInput{ID: agentexec.MessageID(id), Text: id, Supervision: internal}
			if internal {
				internalIDs[id] = true
			} else {
				userIDs[id] = true
			}
		}
		visible, internal := VisibleQueueIndexes(q)
		if len(internal) != len(internalIDs) || len(visible) != len(userIDs) {
			rt.Fatalf("mapping lengths visible=%d internal=%d", len(visible), len(internal))
		}
		for shown, real := range visible {
			if InternalQueueInput(q[real].Text, q[real].Supervision) {
				rt.Fatalf("internal at visible position %d", shown)
			}
		}
		keep := rapid.Permutation(visible).Draw(rt, "keep")
		if len(keep) > 0 && rapid.Bool().Draw(rt, "delete one") {
			keep = append([]int(nil), keep[:len(keep)-1]...)
		}
		keepShown := make([]int, len(keep))
		for i, real := range keep {
			keepShown[i] = slices.Index(visible, real)
		}
		entries := make([]CodexQueueEntry, len(q))
		for i, in := range q {
			if in.Supervision {
				entries[i] = codexInternalEntry(string(in.ID))
			} else {
				entries[i] = wireEntry(string(in.ID), in.Text)
			}
		}
		_, _, drop, again, ok := PlanCodexQueueEdit(entries, keepShown)
		for _, i := range append(append([]int(nil), drop...), again...) {
			if InternalQueueInput(entries[i].Text(), false) {
				rt.Fatalf("internal %s selected for drop/move", entries[i].ID())
			}
		}
		if !ok && len(again) != 0 {
			rt.Fatal("a refused unsafe reorder returned executable moves")
		}
		unconfirmed := rapid.IntRange(0, len(internal)).Draw(rt, "hidden unconfirmed")
		row := proto.Session{Queued: []string{"A", "relay"}, QueuedRelayed: 1}
		row.SetQueuedInternal(len(internal))
		row.SetQueuedInternalUnconfirmed(unconfirmed)
		if proto.WaitingQueuedCount(row) != 1+len(internal)-unconfirmed {
			rt.Fatalf("waiting visible+hidden mismatch: internal=%d unconfirmed=%d", len(internal), unconfirmed)
		}
		// The task-existence veto deliberately includes even unknown receipts; only automatic waiting excludes them.
		if !proto.HasQueuedInput(row) {
			rt.Fatal("an unknown hidden receipt removed the existence/settlement protection")
		}
		head := slices.IndexFunc(q, func(in agentexec.ProcessInput) bool { return !InternalQueueInput(in.Text, in.Supervision) })
		if head < 0 {
			rt.Fatal("model pattern has no owner entry")
		}
		_, wholeQueueSafe := wholeQueueSendNowModel(q)
		if wholeQueueSafe != (len(internal) == 0) {
			rt.Fatalf("whole-queue send-now safe=%v internal=%d", wholeQueueSafe, len(internal))
		}
		if head != visible[0] || InternalQueueInput(q[head].Text, q[head].Supervision) {
			rt.Fatalf("entry-addressable head=%d visible=%v selected an internal entry", head, visible)
		}
		_, agySafe := antigravitySendNowModel(q)
		if agySafe != (head == 0) {
			rt.Fatalf("AGY send-now safe=%v head=%d", agySafe, head)
		}
		raw, err := row.MarshalJSON()
		if err != nil {
			rt.Fatal(err)
		}
		var restored proto.Session
		if err := restored.UnmarshalJSON(raw); err != nil || restored.QueuedInternal() != len(internal) || restored.QueuedInternalUnconfirmed() != unconfirmed {
			rt.Fatalf("restored internal=%d unconfirmed=%d err=%v", restored.QueuedInternal(), restored.QueuedInternalUnconfirmed(), err)
		}
		// A failed write or restart must rebuild the same visible-to-real mapping and pending user identities.
		visibleAfterRestart, internalAfterRestart := VisibleQueueIndexes(q)
		if !slices.Equal(visibleAfterRestart, visible) || !slices.Equal(internalAfterRestart, internal) {
			rt.Fatalf("restart mapping changed: visible %v→%v internal %v→%v", visible, visibleAfterRestart, internal, internalAfterRestart)
		}
		pendingShown := rapid.SliceOf(rapid.IntRange(0, len(visible)-1)).Draw(rt, "failed user writes")
		for _, shown := range pendingShown {
			real := visible[shown]
			if InternalQueueInput(q[real].Text, q[real].Supervision) {
				rt.Fatalf("failed user write mapped to internal real index %d", real)
			}
			if got := slices.Index(visible, real); got != shown {
				rt.Fatalf("pending visible index %d remapped to %d", shown, got)
			}
		}
	})
}

// wholeQueueSendNowModel captures Claude's native interrupt, which advances the whole queue rather than one ID.
func wholeQueueSendNowModel(q []agentexec.ProcessInput) (head int, safe bool) {
	for i, in := range q {
		if InternalQueueInput(in.Text, in.Supervision) {
			return i, false
		}
	}
	return 0, true
}

// antigravitySendNowModel requires the selected owner entry to already be the real FIFO head. Codex's ID-addressed
// path may instead select the first visible entry behind leading internal submissions.
func antigravitySendNowModel(q []agentexec.ProcessInput) (head int, safe bool) {
	for i, in := range q {
		if InternalQueueInput(in.Text, in.Supervision) {
			return i, false
		}
		return i, true
	}
	return -1, false
}

func TestCodexMixedReorderCounterexampleFailsClosedBeforeWrites(t *testing.T) {
	entries := []CodexQueueEntry{codexInternalEntry("s0"), wireEntry("a", "A"), codexInternalEntry("s1"), wireEntry("b", "B")}
	_, _, drop, again, ok := PlanCodexQueueEdit(entries, []int{1, 0})
	if ok || len(drop) != 0 || len(again) != 0 {
		t.Fatalf("unsafe reorder ok=%v drop=%v again=%v", ok, drop, again)
	}
}
