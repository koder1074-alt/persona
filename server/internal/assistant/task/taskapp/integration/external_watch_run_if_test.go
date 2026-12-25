package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/connectorwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
)

type watchRunIfIntegrationHub struct {
	inboxHub
	mu          sync.Mutex
	checkCalls  int
	checkResult proto.RoutineCheckResult
	checkErr    error
	wakeCalls   int
	notifyCalls int
	done        chan struct{}
}

func (h *watchRunIfIntegrationHub) Hello(context.Context) (w.Hello, error) {
	return w.Hello{Locale: "en", Assistant: w.Placement{MachineID: "server"}}, nil
}

func (h *watchRunIfIntegrationHub) AppCall(_ context.Context, p w.AppCall) (json.RawMessage, error) {
	if p.Method == "devices.list" {
		return json.RawMessage(`{"devices":[{"id":"server","name":"Server","online":true,"reachable":true}]}`), nil
	}
	return json.RawMessage(`{}`), nil
}

func (h *watchRunIfIntegrationHub) DeviceCall(_ context.Context, p w.DeviceCall) (json.RawMessage, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch p.Method {
	case proto.MethodRoutineCheck:
		h.checkCalls++
		res, err := h.checkResult, h.checkErr
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(res)
		return raw, nil
	case w.DeviceAssistantSend, w.DeviceSessionStart:
		h.wakeCalls++
		raw, _ := json.Marshal(proto.Session{MachineID: "server", SessionID: "wake-chat-1", Status: proto.StatusIdle})
		return raw, nil
	default:
		return json.RawMessage(`{}`), nil
	}
}

func (h *watchRunIfIntegrationHub) NotifyRequest(_ context.Context, _ w.NotifyRequest) (w.NotifyResult, error) {
	h.mu.Lock()
	h.notifyCalls++
	h.mu.Unlock()
	return w.NotifyResult{}, nil
}

type watchRunIfIntegrationStore struct {
	*memPersonalInboxStore
	mu      sync.Mutex
	watches map[w.ExternalWatchID]w.ExternalWatch
	hits    map[string]bool
	items   map[w.ExternalInboxItemID]json.RawMessage
	events  map[string]w.ExternalInboxWork
	done    map[string]bool
	readyAt map[string]time.Time
	settled chan string
}

func newWatchRunIfIntegrationStore(t *testing.T, watches ...w.ExternalWatch) *watchRunIfIntegrationStore {
	t.Helper()
	st := &watchRunIfIntegrationStore{
		memPersonalInboxStore: newMemPersonalInboxStore(t),
		watches:               map[w.ExternalWatchID]w.ExternalWatch{},
		hits:                  map[string]bool{},
		items:                 map[w.ExternalInboxItemID]json.RawMessage{},
		events:                map[string]w.ExternalInboxWork{},
		done:                  map[string]bool{},
		readyAt:               map[string]time.Time{},
		settled:               make(chan string, 16),
	}
	for _, watch := range watches {
		st.watches[watch.ID] = watch
	}
	return st
}

func (s *watchRunIfIntegrationStore) SaveExternalInboxItems(ctx context.Context, rows []db.InboxRow, events []w.ExternalInboxEvent, now time.Time) error {
	for _, row := range rows {
		if err := s.PutInboxItem(ctx, row.ID, row.Data, row.UpdatedAt, row.DoneAt); err != nil {
			return err
		}
		s.mu.Lock()
		s.items[w.ExternalInboxItemID(row.ID)] = row.Data
		s.mu.Unlock()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ev := range events {
		if _, exists := s.events[ev.Key]; exists {
			continue
		}
		s.events[ev.Key] = w.ExternalInboxWork{ExternalInboxEvent: ev, ReceivedAt: now}
		s.readyAt[ev.Key] = now
	}
	return nil
}

func (*watchRunIfIntegrationStore) ConfiguredExternalRefs(context.Context, []w.ExternalRef) ([]w.ExternalRef, error) {
	return nil, nil
}

func (s *watchRunIfIntegrationStore) ExternalInboxCaptureRefs(_ context.Context, refs []w.ExternalRef) ([]w.ExternalRef, []w.ExternalRef, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var watched []w.ExternalRef
	for _, ref := range refs {
		for _, watch := range s.watches {
			if watch.Status == w.ExternalWatchActive && watch.ExternalRef == ref {
				watched = append(watched, ref)
				break
			}
		}
	}
	return nil, watched, nil
}

func (s *watchRunIfIntegrationStore) ExternalRoutingConfiguration(_ context.Context, _ []w.ExternalRef) (w.ExternalRoutingConfiguration, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var watches []w.ExternalWatch
	for _, watch := range s.watches {
		if watch.Status == w.ExternalWatchActive {
			watches = append(watches, watch)
		}
	}
	return w.ExternalRoutingConfiguration{Watches: watches}, nil
}

func (s *watchRunIfIntegrationStore) ClaimExternalWatchHit(_ context.Context, id w.ExternalWatchID, eventKey string, now time.Time) (w.ExternalWatch, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.watches[id]
	if !ok || cur.Status != w.ExternalWatchActive {
		return w.ExternalWatch{}, false, nil
	}
	k := string(id) + "\x00" + eventKey
	if s.hits[k] {
		return cur, false, nil
	}
	s.hits[k] = true
	cur.TriggerCount++
	cur.LastTriggeredAt = now.UTC()
	if cur.OneShot {
		cur.Status = w.ExternalWatchCompleted
	}
	s.watches[id] = cur
	return cur, true, nil
}

func (s *watchRunIfIntegrationStore) ReleaseExternalWatchHit(_ context.Context, id w.ExternalWatchID, eventKey string, _ time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.hits, string(id)+"\x00"+eventKey)
	return nil
}

func (*watchRunIfIntegrationStore) ClaimLegacyExternalInbox(context.Context, []w.ExternalInboxEvent, string, time.Time) (bool, error) {
	return false, nil
}

func (*watchRunIfIntegrationStore) AcquireExternalInboxSweepLease(context.Context, string, time.Duration) (*db.ManagerBackgroundLease, error) {
	return &db.ManagerBackgroundLease{}, nil
}

func (*watchRunIfIntegrationStore) RenewExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease, time.Duration) error {
	return nil
}

func (*watchRunIfIntegrationStore) ReleaseExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease) error {
	return nil
}

func (s *watchRunIfIntegrationStore) ReadyExternalInboxEvents(_ context.Context, now time.Time, _ int) ([]w.ExternalInboxWork, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []w.ExternalInboxWork
	for key, work := range s.events {
		if s.done[key] || s.readyAt[key].After(now) {
			continue
		}
		out = append(out, work)
	}
	return out, nil
}

func (s *watchRunIfIntegrationStore) LoadExternalInboxItem(_ context.Context, id w.ExternalInboxItemID) (json.RawMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.items[id], nil
}

func (*watchRunIfIntegrationStore) RecentExternalInboxOwners(context.Context, w.ExternalRef, string) ([]w.ExternalInboxDelivery, error) {
	return nil, nil
}

func (s *watchRunIfIntegrationStore) SaveExternalInboxProgress(_ context.Context, key string, when time.Time, _ *w.ExternalInboxPlan, complete bool) error {
	s.mu.Lock()
	s.readyAt[key] = when
	s.done[key] = complete
	s.mu.Unlock()
	if complete {
		select {
		case s.settled <- key:
		default:
		}
	}
	return nil
}

func TestExternalWatchRunIfZeroTokenGateEndToEnd(t *testing.T) {
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_ops"}}
	watch := w.ExternalWatch{
		ID: "watch_e2e_gate",
		ExternalWatchInput: w.ExternalWatchInput{
			Title:       "Ops alert gate",
			ExternalRef: ref,
			PreFilter: w.ExternalPreFilter{
				Keywords:      []string{"disk"},
				ExcludeBots:   true,
				MatchBodyOnly: true,
			},
			OnMatch:         w.ExternalWatchActionWake,
			OneShot:         true,
			NewConversation: true,
			MachineID:       "server",
			SessionID:       "main",
			RunIf: &w.ExternalWatchRunIf{
				Command: "test -e /tmp/oncall_active",
				Timeout: 10,
				OnError: w.ExternalWatchRunIfErrorSkip,
			},
		},
		Status: w.ExternalWatchActive,
	}
	hub := &watchRunIfIntegrationHub{
		checkResult: proto.RoutineCheckResult{ExitCode: 1, Reason: "not oncall"},
	}
	st := newWatchRunIfIntegrationStore(t, watch)
	svc := newService(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Modules: []modapi.Module{},
		Logf:    t.Logf,
	})
	ctx, cancel := context.WithCancel(t.Context())
	ran := make(chan struct{})
	t.Cleanup(func() {
		cancel()
		select {
		case <-ran:
		case <-time.After(10 * time.Second):
		}
	})
	go func() {
		defer close(ran)
		svc.Run(ctx)
	}()

	waitSettled := func() {
		t.Helper()
		select {
		case <-st.settled:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for external inbox sweep to settle event")
		}
	}

	collectLark := func(cursor, title, preview, sender, senderID string) {
		t.Helper()
		if err := svc.InboxCollected(ctx, w.InboxRound{Sources: []w.InboxSource{{
			ID:       "lark",
			Migrated: true,
			Things: []connectorwire.InboxThing{{
				Thread:  "chat:oc_ops",
				Kind:    "group",
				Title:   title,
				Preview: preview,
				Sender:  sender,
				Last:    cursor,
				At:      time.Now().UTC(),
				Extra:   &connectorwire.ThingExtra{Lark: json.RawMessage(`{"account_id":1,"feed_id":"oc_ops","is_group":true,"sender_id":"` + senderID + `"}`)},
			}},
		}}}); err != nil {
			t.Fatalf("InboxCollected(%s): %v", cursor, err)
		}
		waitSettled()
	}

	// 1. Bot message and title-only keyword match are dropped before run_if even executes (0 RPC, 0 wakes).
	collectLark("ev_bot", "Ops disk alerts", "disk usage 95%", "Alert Bot", "cli_bot123")
	collectLark("ev_title_only", "Ops disk alerts", "good morning team", "Alice", "ou_alice")
	hub.mu.Lock()
	if hub.checkCalls != 0 || hub.wakeCalls != 0 {
		t.Fatalf("pre_filter failed to block bot/title-only before run_if: checkCalls=%d wakeCalls=%d", hub.checkCalls, hub.wakeCalls)
	}
	hub.mu.Unlock()

	// 2. Real body match runs run_if -> exit 1 skips silently (0 wakes, one-shot watch stays active).
	collectLark("ev_exit1", "Ops room", "disk usage 99%", "Alice", "ou_alice")
	hub.mu.Lock()
	if hub.checkCalls != 1 || hub.wakeCalls != 0 {
		t.Fatalf("exit 1 gate state: checkCalls=%d wakeCalls=%d, want 1 and 0", hub.checkCalls, hub.wakeCalls)
	}
	hub.mu.Unlock()
	st.mu.Lock()
	if cur := st.watches[watch.ID]; cur.Status != w.ExternalWatchActive || cur.TriggerCount != 0 {
		t.Fatalf("exit 1 consumed one-shot watch: %+v", cur)
	}
	st.mu.Unlock()

	// 3. RPC error under default on_error=skip also skips silently without consuming one-shot.
	hub.mu.Lock()
	hub.checkErr = errors.New("node offline")
	hub.mu.Unlock()
	collectLark("ev_err", "Ops room", "disk full now", "Bob", "ou_bob")
	hub.mu.Lock()
	if hub.checkCalls != 2 || hub.wakeCalls != 0 {
		t.Fatalf("rpc error gate state: checkCalls=%d wakeCalls=%d, want 2 and 0", hub.checkCalls, hub.wakeCalls)
	}
	hub.mu.Unlock()

	// 4. Exit 0 passes gate -> wakes conversation and completes the one-shot watch.
	hub.mu.Lock()
	hub.checkErr = nil
	hub.checkResult = proto.RoutineCheckResult{ExitCode: 0}
	hub.mu.Unlock()
	collectLark("ev_pass", "Ops room", "disk critical", "Alice", "ou_alice")
	hub.mu.Lock()
	if hub.checkCalls != 3 || hub.wakeCalls != 1 {
		t.Fatalf("exit 0 gate state: checkCalls=%d wakeCalls=%d, want 3 and 1", hub.checkCalls, hub.wakeCalls)
	}
	hub.mu.Unlock()
	st.mu.Lock()
	cur := st.watches[watch.ID]
	st.mu.Unlock()
	if cur.Status != w.ExternalWatchCompleted || cur.TriggerCount != 1 {
		t.Fatalf("exit 0 watch state = %+v, want completed with trigger_count=1", cur)
	}
}
