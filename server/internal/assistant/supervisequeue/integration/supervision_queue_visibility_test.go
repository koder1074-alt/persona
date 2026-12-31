package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/fleetinventory"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

type queueVisibilityHub struct {
	*backlogHub
	snapMu      sync.Mutex
	snaps       []assistant.Snapshot
	cancels     []string
	doneDelayMS int64
}

func (h *queueVisibilityHub) DeviceCall(ctx context.Context, call assistant.DeviceCall) (json.RawMessage, error) {
	if call.Method == "assistant.cancel_supervision" {
		var in struct {
			SessionID string `json:"session_id"`
		}
		_ = json.Unmarshal(call.Params, &in)
		h.snapMu.Lock()
		h.cancels = append(h.cancels, call.Device+"/"+in.SessionID)
		h.snapMu.Unlock()
		return json.Marshal(map[string]any{"cancelled": 1})
	}
	return h.backlogHub.DeviceCall(ctx, call)
}

func (h *queueVisibilityHub) cancelCalls() []string {
	h.snapMu.Lock()
	defer h.snapMu.Unlock()
	return slices.Clone(h.cancels)
}

func (h *queueVisibilityHub) Hello(ctx context.Context) (assistant.Hello, error) {
	hello, err := h.backlogHub.Hello(ctx)
	if h.doneDelayMS > 0 {
		hello.DoneDelayMS = h.doneDelayMS
	}
	return hello, err
}

func (h *queueVisibilityHub) Snapshot(_ context.Context, snap assistant.Snapshot) (assistant.SnapshotResult, error) {
	h.snapMu.Lock()
	h.snaps = append(h.snaps, snap)
	h.snapMu.Unlock()
	return assistant.SnapshotResult{}, nil
}

func (h *queueVisibilityHub) lastSessionView(id string) (assistant.SessionView, bool) {
	h.snapMu.Lock()
	defer h.snapMu.Unlock()
	if len(h.snaps) == 0 {
		return assistant.SessionView{}, false
	}
	for _, sv := range h.snaps[len(h.snaps)-1].Sessions {
		if sv.SessionID == id {
			return sv, true
		}
	}
	return assistant.SessionView{}, false
}

// TestSupervisionQueueOmittedFromSnapshotAndDeliveredWhenIdle verifies end-to-end that queued
// supervise relays (in both Queue and Later) stay out of SessionView.Queued (and thus
// Session.Queued / Session.QueuedRelayed) while keeping conversation deletion protection and
// delivering normally once the conversation turns idle.
func TestSupervisionQueueOmittedFromSnapshotAndDeliveredWhenIdle(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	t.Run("supervision alone hidden from snapshot, blocks delete, delivers when idle", func(t *testing.T) {
		st := newBacklogStore(false)
		st.seedSetting("assistant.settings", assistant.Settings{MachineID: "server", Main: "main-conv"})
		st.seedSetting(relaySettingKey, map[string]any{
			"later": map[string][]map[string]any{
				"side-conv": {{
					"from": "supervise", "from_title": "督办", "tool": "supervise",
					"text": "later supervision note", "at": now,
				}},
			},
			"queue": map[string][]map[string]any{
				"side-conv": {{
					"from": "supervise", "from_title": "督办", "tool": "supervise",
					"text": "queued supervision digest", "at": now,
				}},
			},
		})
		baseHub := &backlogHub{
			sessions: []proto.Session{
				{SessionID: "main-conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
				{SessionID: "side-conv", MachineID: "server", Assistant: true, Status: proto.StatusWorking},
			},
		}
		hub := &queueVisibilityHub{backlogHub: baseHub}
		svc := assistant.New(assistant.Options{
			Hub:     hub,
			Store:   func() assistant.Store { return st },
			Modules: []modapi.Module{},
			Logf:    t.Logf,
		})

		svc.Publish(ctx)
		if sv, ok := hub.lastSessionView("side-conv"); ok && len(sv.Queued) != 0 {
			t.Fatalf("supervision relay leaked into SessionView.Queued: %v", sv.Queued)
		}

		// Conversation deletion must still see the waiting supervision relay via relayWaitingFor().
		baseHub.sessions[1].Status = proto.StatusIdle
		req := httptest.NewRequest(http.MethodDelete, "/api/v1/assistant/conversations/side-conv", strings.NewReader(`{"machine_id":"server"}`))
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusConflict {
			t.Fatalf("DELETE busy-with-supervision status = %d body=%s, want 409 conflict", rec.Code, rec.Body.String())
		}

		// Once idle, the queued supervision digest still drains and reaches the conversation.
		waitQueueDrained(t, svc, st, baseHub, "side-conv", 6)
		sends := baseHub.snapshotSends()
		if !slices.ContainsFunc(sends, func(s recordedSend) bool {
			return s.SessionID == "side-conv" && strings.Contains(s.Text, "queued supervision digest")
		}) {
			t.Fatalf("queued supervision digest was not delivered when idle: sends=%+v", sends)
		}
	})

	t.Run("mixed supervision and visible relays expose only visible relays", func(t *testing.T) {
		st := newBacklogStore(false)
		st.seedSetting("assistant.settings", assistant.Settings{MachineID: "server", Main: "main-conv"})
		st.seedSetting(relaySettingKey, map[string]any{
			"later": map[string][]map[string]any{
				"side-conv": {
					{"from": "supervise", "from_title": "督办", "tool": "supervise", "text": "later supervision", "at": now},
					{"from": "lead-conv", "from_title": "Lead", "tool": "conversation_send", "text": "visible later note", "no_wake": true, "at": now},
				},
			},
			"queue": map[string][]map[string]any{
				"side-conv": {
					{"from": "supervise", "from_title": "督办", "tool": "supervise", "text": "queued supervision", "at": now},
					{"from": "lead-conv", "from_title": "Lead", "tool": "conversation_send", "text": "visible queue note", "at": now},
				},
			},
		})
		baseHub := &backlogHub{
			sessions: []proto.Session{
				{SessionID: "main-conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
				{SessionID: "side-conv", MachineID: "server", Assistant: true, Status: proto.StatusWorking},
			},
		}
		hub := &queueVisibilityHub{backlogHub: baseHub}
		svc := assistant.New(assistant.Options{
			Hub:     hub,
			Store:   func() assistant.Store { return st },
			Modules: []modapi.Module{},
			Logf:    t.Logf,
		})

		svc.Publish(ctx)
		sv, ok := hub.lastSessionView("side-conv")
		if !ok {
			t.Fatal("missing SessionView for side-conv")
		}
		if len(sv.Queued) != 2 {
			t.Fatalf("SessionView.Queued = %v, want exactly 2 visible relays", sv.Queued)
		}
		joined := strings.Join(sv.Queued, "\n")
		if strings.Contains(joined, "督办") || strings.Contains(joined, "supervision") {
			t.Fatalf("supervision relay leaked into mixed SessionView.Queued: %v", sv.Queued)
		}
		if !strings.Contains(joined, "visible later note") || !strings.Contains(joined, "visible queue note") {
			t.Fatalf("visible relays missing from SessionView.Queued: %v", sv.Queued)
		}
		if got := queueLenFor(st, "side-conv"); got != 2 {
			t.Fatalf("persisted queue length = %d, want 2 (supervision + visible)", got)
		}
	})

	t.Run("card-wake recovery waits for queued supervision digest even when Session.Queued is empty", func(t *testing.T) {
		recent := time.Now().UTC()
		wakeID := "relay-card-wake-1"
		wakeText := prompts.RelayMessageText("owner answered card", &proto.MessageSource{Kind: proto.SourceNotice, Title: "Persona"}, wakeID)
		st := newBacklogStore(false)
		st.seedSetting("assistant.settings", assistant.Settings{MachineID: "server", Main: "main-conv"})
		st.seedSetting(relaySettingKey, map[string]any{
			"card_wakes": map[string]any{
				wakeID: map[string]any{
					"to":       "side-conv",
					"delivery": wakeID,
					"msg": map[string]any{
						"from": "ix_card_1", "from_title": "Persona", "tool": "ask_answer",
						"text": "owner answered card", "at": recent, "owner": true, "card": "ix_card_1",
					},
				},
			},
			"queue": map[string][]map[string]any{
				"side-conv": {{
					"from": "supervise", "from_title": "督办", "tool": "supervise",
					"text": "queued supervision digest", "at": recent,
				}},
			},
		})
		baseHub := &backlogHub{
			sessions: []proto.Session{
				{SessionID: "main-conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
				{SessionID: "side-conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
			},
			transcript: map[string][]proto.Item{
				"side-conv": {
					{Role: "user", Kind: proto.KindText, Text: wakeText, TS: recent},
					{Role: "assistant", Kind: proto.KindText, Text: "No response requested.", TS: recent},
				},
			},
		}
		hub := &queueVisibilityHub{backlogHub: baseHub, doneDelayMS: 5}
		svc := assistant.New(assistant.Options{
			Hub:     hub,
			Store:   func() assistant.Store { return st },
			Modules: []modapi.Module{},
			Logf:    t.Logf,
		})

		// Publish confirms SessionView.Queued is empty (supervision omitted from composer queue).
		svc.Publish(ctx)
		if sv, ok := hub.lastSessionView("side-conv"); ok && len(sv.Queued) != 0 {
			t.Fatalf("supervision relay leaked into SessionView.Queued: %v", sv.Queued)
		}

		// TurnEnded triggers assistantTurnSettled -> recoverCardWakes -> drainIfIdle.
		// recoverCardWakes must see the authoritative b.st.Queue[to] supervision entry and stand down
		// instead of retrying/escalating the card wake ahead of the queued supervision digest.
		svc.TurnEnded(ctx, assistant.SessionRef{MachineID: "server", SessionID: "side-conv"})
		tick := time.NewTicker(15 * time.Millisecond)
		defer tick.Stop()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if len(baseHub.snapshotSends()) > 0 {
				break
			}
			<-tick.C
		}
		sends := baseHub.snapshotSends()
		if len(sends) != 1 || !strings.Contains(sends[0].Text, "queued supervision digest") {
			t.Fatalf("first delivered message after TurnEnded = %+v, want only queued supervision digest (no premature card-wake retry)", sends)
		}
		var doc struct {
			CardWakes map[string]struct {
				Done bool `json:"done"`
			} `json:"card_wakes"`
		}
		if err := json.Unmarshal(st.rawSetting(relaySettingKey), &doc); err != nil {
			t.Fatalf("decode relay state: %v", err)
		}
		if doc.CardWakes[wakeID].Done {
			t.Fatalf("card wake %s was retired/retried while supervision was queued", wakeID)
		}
	})

	t.Run("auto supervision off cancels node-held supervision even when hub label is hidden", func(t *testing.T) {
		recent := time.Now().UTC()
		st := newBacklogStore(false)
		st.seedSetting("assistant.settings", assistant.Settings{MachineID: "server", Main: "main-conv"})
		// In-doubt/queued-receipt supervision head in assistant.relay while the node has not yet reported
		// Session.Queued (empty Session.Queued on the wire because queuedRelays() hides superviseTool).
		st.seedSetting(relaySettingKey, map[string]any{
			"queue": map[string][]map[string]any{
				"side-conv": {{
					"from": "supervise", "from_title": "督办", "tool": "supervise",
					"text": "in-flight supervision digest", "at": recent,
					"tried_at": recent, "doubted_at": recent, "delivery_queued": true,
				}},
			},
		})
		baseHub := &backlogHub{
			sessions: []proto.Session{
				{SessionID: "main-conv", MachineID: "server", Assistant: true, Status: proto.StatusIdle},
				{SessionID: "side-conv", MachineID: "server", Assistant: true, Status: proto.StatusWorking},
				{SessionID: "other-conv", MachineID: "server", Assistant: true, Status: proto.StatusWorking},
			},
		}
		hub := &queueVisibilityHub{backlogHub: baseHub}
		svc := assistant.New(assistant.Options{
			Hub:     hub,
			Store:   func() assistant.Store { return st },
			Modules: []modapi.Module{},
			Logf:    t.Logf,
		})

		svc.Publish(ctx)
		if sv, ok := hub.lastSessionView("side-conv"); ok && len(sv.Queued) != 0 {
			t.Fatalf("supervision relay leaked into SessionView.Queued: %v", sv.Queued)
		}

		// Turn automatic supervision off: withdrawSupervision preserves the doubted head as withdrawn,
		// and cancelNodeSupervisionOn must still ask the node to cancel side-conv despite empty Session.Queued.
		req := httptest.NewRequest(http.MethodPut, "/api/v1/assistant", strings.NewReader(`{"auto_supervision_mode":"off"}`))
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("PUT settings status = %d body=%s, want 200", rec.Code, rec.Body.String())
		}
		tick := time.NewTicker(15 * time.Millisecond)
		defer tick.Stop()
		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if len(hub.cancelCalls()) > 0 {
				break
			}
			<-tick.C
		}
		got := hub.cancelCalls()
		if !slices.Equal(got, []string{"server/side-conv"}) {
			t.Fatalf("cancel_supervision calls = %v, want [server/side-conv]", got)
		}
	})
}

func TestMixedNodeInternalAndManagerRelayQueueProjection(t *testing.T) {
	row := proto.Session{SessionID: "side-conv", Queued: []string{"user A"}}
	row.SetQueuedInternal(1)
	// The manager appends only visible relay labels and sets the tail count. The hidden Node count
	// is independent of that tail and must survive decoration.
	fleetinventory.ApplyQueuedAndUndelivered(&row, []string{"来自「Lead」：visible relay"}, nil)
	if got := row.Queued; !slices.Equal(got, []string{"user A", "来自「Lead」：visible relay"}) {
		t.Fatalf("queued=%q", got)
	}
	if row.QueuedRelayed != 1 || row.QueuedInternal() != 1 || proto.OwnQueuedLen(row) != 1 {
		t.Fatalf("relayed=%d internal=%d own=%d", row.QueuedRelayed, row.QueuedInternal(), proto.OwnQueuedLen(row))
	}
	if !proto.HasQueuedInput(row) || proto.WaitingQueuedCount(row) != 2 {
		t.Fatalf("hidden node work lost: %+v", row.Hierarchy)
	}
}
