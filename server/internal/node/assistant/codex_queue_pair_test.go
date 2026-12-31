package assistant

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/apierr"
	"github.com/nwverse/persona/server/internal/node/nodekit"
)

func pairWire() *codexWire {
	return &codexWire{entries: []CodexQueueEntry{wireEntry("a", "A"), wireEntry("b", "B")}}
}

func (w *codexWire) editPair(t *testing.T, call CodexQueueCallFunc, keep ...int) error {
	t.Helper()
	_, err := CodexEditQueue(t.Context(), call, w, "thread", keep, ListedCodexQueueTexts(w.entries), CodexQueueRevision("thread", w.entries))
	return err
}

func (w *codexWire) refreshPair(t *testing.T, call CodexQueueCallFunc) {
	t.Helper()
	if _, _, _, _, err := w.recovery.snapshot(t.Context(), call, "thread"); err != nil {
		t.Fatal(err)
	}
}

func (w *codexWire) denyDeletes(ctx context.Context, m string, p json.RawMessage, out any) error {
	if m == "thread/queue/delete" {
		return &nodekit.CodexError{Message: "denied"}
	}
	return w.call(ctx, m, p, out)
}

func TestCodexMoveManualCleanupRetiresPair(t *testing.T) {
	for _, keep := range [][]int{{0, 1}, {0, 2}, {0}} {
		w := pairWire()
		lost := func(ctx context.Context, m string, p json.RawMessage, out any) error {
			err := w.denyDeletes(ctx, m, p, out)
			if m == "thread/queue/add" {
				return context.DeadlineExceeded
			}
			return err
		}
		if err := w.editPair(t, lost, 1, 0); refusalCode(err) != "queue_edit_in_doubt" {
			t.Fatal(err)
		}
		w.refreshPair(t, w.denyDeletes)
		if len(w.entries) != 3 {
			t.Fatal(w.entries)
		}
		if err := w.editPair(t, w.call, keep...); err != nil {
			t.Fatal(err)
		}
		if len(w.recovery.moves) != 0 {
			t.Fatal("pair still armed after edit")
		}
		w.refreshPair(t, w.call)
		if len(w.entries) != len(keep) || w.entries[0].ID() != "id-a" || len(keep) == 2 && w.entries[1].ID() != "again-1" {
			t.Fatalf("keep=%v left=%v", keep, w.entries)
		}
		if len(keep) == 2 {
			if err := w.editPair(t, w.call, 0); err != nil || len(w.entries) != 1 {
				t.Fatalf("remove survivor: %v %v", err, w.entries)
			}
		}
	}
}

func TestCodexMoveLateOriginalDeleteKeepsReplacement(t *testing.T) {
	w := pairWire()
	var late json.RawMessage
	call := func(ctx context.Context, m string, p json.RawMessage, out any) error {
		if m == "thread/queue/delete" {
			late = slices.Clone(p)
			return context.DeadlineExceeded
		}
		return w.call(ctx, m, p, out)
	}
	if err := w.editPair(t, call, 1, 0); refusalCode(err) != "queue_edit_in_doubt" {
		t.Fatal(err)
	}
	w.refreshPair(t, w.denyDeletes)
	if err := w.editPair(t, w.call, 0, 1); err != nil {
		t.Fatal(err)
	}
	w.refreshPair(t, w.call)
	if err := w.call(t.Context(), "thread/queue/delete", late, new(json.RawMessage)); err != nil {
		t.Fatal(err)
	}
	w.refreshPair(t, w.call)
	if len(w.entries) != 2 || w.entries[1].ID() != "again-1" || len(w.recovery.moves) != 0 {
		t.Fatalf("after late delete: %v", w.entries)
	}
}

func TestCodexMoveRejectedAfterConsumption(t *testing.T) {
	for _, id := range []string{"id-b", "id-a"} {
		w := pairWire()
		call := func(ctx context.Context, m string, p json.RawMessage, out any) error {
			if m == "thread/queue/delete" && strings.Contains(string(p), id) {
				// Consume through the original. The first move targets B, the second A.
				for i, e := range w.entries {
					if e.ID() == id {
						w.entries = w.entries[i+1:]
						break
					}
				}
				return &nodekit.CodexError{Message: "rejected"}
			}
			return w.call(ctx, m, p, out)
		}
		if err := w.editPair(t, call, 1, 0); refusalCode(err) != "queue_edit_in_doubt" {
			t.Fatal(err)
		}
		w.refreshPair(t, w.call)
		w.refreshPair(t, w.call)
		want := ""
		if id == "id-a" {
			want = "b"
		}
		if strings.Join(wireTags(w.entries), "") != want || len(w.recovery.moves) != 0 {
			t.Fatalf("consumed through %s, left=%v", id, w.entries)
		}
	}
}

func TestCodexPendingGuidanceMatchesQueue(t *testing.T) {
	w := &pendingQueue{pending: "id-a", unknown: true}
	w.entries = []CodexQueueEntry{wireEntry("a", "A"), wireEntry("b", "B")}
	_, err := CodexEditQueue(t.Context(), w.rpc, w, "thread", []int{1}, []string{"A", "B"}, "")
	wantPendingDelivery(t, err)
	rec := httptest.NewRecorder()
	apierr.Call(zhWriter{rec}, err)
	if !strings.Contains(rec.Body.String(), "网页版") {
		t.Fatal(rec.Body.String())
	} // i18n-ignore
	w.entries = w.entries[1:]
	err = CodexSendNow(t.Context(), w.rpc, w)
	wantPendingDelivery(t, err)
	rec = httptest.NewRecorder()
	apierr.Call(zhWriter{rec}, err)
	if strings.Contains(rec.Body.String(), "删除") || len(w.writes)+len(w.steers) != 0 {
		t.Fatal(rec.Body.String())
	} // i18n-ignore
}

func TestCodexMoveLatePictureDeleteKeepsReplacement(t *testing.T) {
	w := &codexWire{entries: []CodexQueueEntry{wireEntry("a", "A"), wireEntry("p", ""), wireEntry("b", "B")}}
	var delayed json.RawMessage
	call := func(ctx context.Context, m string, p json.RawMessage, out any) error {
		if m == "thread/queue/delete" && strings.Contains(string(p), "id-p") {
			delayed = slices.Clone(p)
			return context.DeadlineExceeded
		}
		return w.call(ctx, m, p, out)
	}
	_, err := CodexEditQueue(t.Context(), call, w, "thread", []int{1, 0}, []string{"A", "B"}, CodexQueueRevision("thread", w.entries))
	shown := ListedCodexQueueTexts(w.entries)
	if refusalCode(err) != "queue_edit_in_doubt" || !slices.Equal(shown, []string{"A", "B", "📎"}) {
		t.Fatalf("error=%v shown=%q", err, shown)
	}
	_, err = CodexEditQueue(t.Context(), w.call, w, "thread", []int{0, 1}, shown, CodexQueueRevision("thread", w.entries))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.call(t.Context(), "thread/queue/delete", delayed, new(json.RawMessage)); err != nil {
		t.Fatal(err)
	}
	w.refreshPair(t, w.call)
	if strings.Join(wireTags(w.entries), "") != "abp" || w.entries[2].ID() != "again-2" || len(w.recovery.moves) != 0 {
		t.Fatalf("error=%v entries=%v", err, w.entries)
	}
}

const (
	moveOK      = "ok"
	moveDenied  = "denied"
	moveTimeout = "timeout"
	moveLate    = "late"
	moveLost    = "lost"
	moveTaken   = "taken"
)

// Enumerate reachable write outcomes, then permute the three independent
// events: a refresh, the user's choice of either row, and late completion.
// A receipt lost after a commit differs from a request that commits later.
func TestCodexMoveCleanupInterleavings(t *testing.T) {
	orders := []string{"RUL", "RLU", "URL", "ULR", "LRU", "LUR"}
	cases := 0
	for _, add := range []string{moveOK, moveDenied, moveTimeout, moveLate, moveLost} {
		originals := []string{""}
		if add == moveOK {
			originals = []string{moveOK, moveDenied, moveTimeout, moveLate, moveLost, moveTaken}
		}
		for _, old := range originals {
			undos := []string{""}
			if add == moveLost || add == moveLate || old == moveDenied || old == moveTaken {
				undos = []string{moveOK, moveDenied, moveTimeout, moveLate, moveLost}
			}
			for _, undo := range undos {
				for _, order := range orders {
					for _, remove := range []int{1, 2} {
						for _, manual := range []string{moveOK, moveDenied, moveTimeout, moveLate, moveLost} {
							checkMoveSchedule(t, add, old, undo, order, remove, manual)
							cases++
						}
					}
				}
			}
		}
	}
	t.Logf("checked %d schedules", cases)
}

func checkMoveSchedule(t *testing.T, add, old, undo, order string, remove int, manual string) {
	t.Helper()
	w := pairWire()
	var delayed []func()
	var added bool
	apply := func(m string, p json.RawMessage) {
		t.Helper()
		if err := w.call(t.Context(), m, p, new(json.RawMessage)); err != nil {
			t.Fatal(err)
		}
	}
	respond := func(ctx context.Context, m string, p json.RawMessage, out any, outcome string) error {
		switch outcome {
		case moveDenied:
			return &nodekit.CodexError{Message: "denied"}
		case moveTimeout:
			return context.DeadlineExceeded
		case moveLate:
			delayed = append(delayed, func() { apply(m, p) })
			return context.DeadlineExceeded
		case moveLost:
			apply(m, p)
			return context.DeadlineExceeded
		case moveTaken:
			w.entries = w.entries[2:]
			return &nodekit.CodexError{Message: "taken"}
		}
		return w.call(ctx, m, p, out)
	}
	fault := func(ctx context.Context, m string, p json.RawMessage, out any) error {
		outcome := moveOK
		switch {
		case m == "thread/queue/add" && !added:
			added = true
			outcome = add
		case m == "thread/queue/delete" && strings.Contains(string(p), "id-b"):
			outcome = old
		case m == "thread/queue/delete" && strings.Contains(string(p), "again-1"):
			outcome = undo
		}
		return respond(ctx, m, p, out, outcome)
	}
	flush := func() {
		for _, f := range delayed {
			f()
		}
		delayed = nil
	}
	err := w.editPair(t, fault, 1, 0)
	if (err == nil) != (add == moveOK && old == moveOK) {
		t.Fatalf("add=%s old=%s error=%v", add, old, err)
	}
	for _, event := range order {
		switch event {
		case 'L':
			flush()
		case 'R':
			w.refreshPair(t, fault)
		case 'U':
			if len(w.entries) == 3 {
				userCall := func(ctx context.Context, m string, p json.RawMessage, out any) error {
					if m == "thread/queue/delete" {
						return respond(ctx, m, p, out, manual)
					}
					return w.call(ctx, m, p, out)
				}
				if err := w.editPair(t, userCall, 0, 3-remove); (err == nil) != (manual == moveOK) {
					t.Fatalf("add=%s old=%s undo=%s order=%s manual=%s edit=%v", add, old, undo, order, manual, err)
				}
			}
		}
	}
	flush()
	w.refreshPair(t, w.call)
	w.refreshPair(t, w.call)
	tags := wireTags(w.entries)
	slices.Sort(tags)
	want := "ab"
	if old == moveTaken {
		want = ""
	}
	if strings.Join(tags, "") != want {
		t.Fatalf("add=%s old=%s undo=%s order=%s remove=%d left=%v want=%s", add, old, undo, order, remove, tags, want)
	}
}

func TestCodexMoveConsumedDuringCleanup(t *testing.T) {
	for _, stage := range []string{"before late append", "before refresh", "during manual delete"} {
		w := pairWire()
		var appendParams json.RawMessage
		call := func(ctx context.Context, m string, p json.RawMessage, out any) error {
			if m == "thread/queue/add" {
				appendParams = slices.Clone(p)
				if stage != "before late append" {
					if err := w.call(ctx, m, p, out); err != nil {
						t.Fatal(err)
					}
				}
				return context.DeadlineExceeded
			}
			return w.denyDeletes(ctx, m, p, out)
		}
		if err := w.editPair(t, call, 1, 0); refusalCode(err) != "queue_edit_in_doubt" {
			t.Fatal(err)
		}
		if stage == "during manual delete" {
			take := func(ctx context.Context, m string, p json.RawMessage, out any) error {
				if m == "thread/queue/delete" {
					w.entries = w.entries[2:]
				}
				return w.denyDeletes(ctx, m, p, out)
			}
			if err := w.editPair(t, take, 0, 1); refusalCode(err) != "queue_edit_in_doubt" {
				t.Fatal(err)
			}
		} else {
			w.entries = w.entries[2:]
			if stage == "before late append" {
				if err := w.call(t.Context(), "thread/queue/add", appendParams, new(json.RawMessage)); err != nil {
					t.Fatal(err)
				}
			}
		}
		w.refreshPair(t, w.call)
		if len(w.entries) != 0 || len(w.recovery.moves) != 0 {
			t.Fatalf("%s: left=%v", stage, w.entries)
		}
	}
}

func TestCodexQueueMoveAppendFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"rejected", &nodekit.CodexError{Message: "denied"}, 0},
		{"timeout", context.DeadlineExceeded, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := pairWire()
			adds := 0
			call := func(ctx context.Context, method string, p json.RawMessage, out any) error {
				if method == "thread/queue/add" {
					adds++
					return tc.err
				}
				return w.call(ctx, method, p, out)
			}
			if err := w.editPair(t, call, 1, 0); refusalCode(err) != "queue_edit_in_doubt" {
				t.Fatalf("reorder error = %v", err)
			}
			w.refreshPair(t, call)
			if adds != 1 || len(w.recovery.moves) != tc.want || !slices.Equal(wireTags(w.entries), []string{"a", "b"}) {
				t.Fatalf("adds=%d moves=%d want=%d queue=%v", adds, len(w.recovery.moves), tc.want, wireTags(w.entries))
			}
		})
	}
}
