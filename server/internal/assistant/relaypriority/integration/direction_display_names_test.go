package integration_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	directionowner "github.com/nwverse/persona/server/internal/assistant/conversation/direction"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestConversationToolsUseActiveDirectionNames(t *testing.T) {
	svc, hub, store := newRelayIntegrationService(t)
	ctx := t.Context()
	old := proto.Session{SessionID: "direction-1", MachineID: "mac", Cwd: "/home/me/.persona/assistant", Assistant: true, Status: proto.StatusIdle, Title: "Old child topic"}
	endedSession := old
	endedSession.SessionID, endedSession.Title = "ended", "Ended child topic"
	hub.mu.Lock()
	hub.sessions["mac"] = append(hub.sessions["mac"], old, endedSession)
	hub.mu.Unlock()
	cfg := assistant.Settings{MachineID: "mac", Main: "main-0001"}
	now := time.Now()
	ended := &directionowner.Direction{Name: "Ended canonical", EndedAt: &now}
	if err := store.PutSetting(ctx, "assistant", cfg); err != nil {
		t.Fatal(err)
	}
	if err := store.PutSetting(ctx, "assistant.directions", map[string]*directionowner.Direction{old.SessionID: {Name: "Searchable direction"}, "ended": ended}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{old.SessionID} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/assistant/directions/"+id+"/make", nil)
		rec := httptest.NewRecorder()
		svc.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("make %s: %d %s", id, rec.Code, rec.Body.String())
		}
	}
	res := callNodeTool(t, ctx, svc, "mac", cfg.Main, true, "conversations_list", json.RawMessage(`{"query":"Searchable direction"}`))
	if res.IsError || !strings.Contains(res.Content[0].Text, old.SessionID) || !strings.Contains(res.Content[0].Text, "Searchable direction") {
		t.Fatalf("list: %+v", res)
	}
	res = callNodeTool(t, ctx, svc, "mac", cfg.Main, true, "conversation_read", json.RawMessage(`{"id":"`+old.SessionID+`"}`))
	if res.IsError || !strings.Contains(res.Content[0].Text, "「Searchable direction」") {
		t.Fatalf("read: %+v", res)
	}
	res = callNodeTool(t, ctx, svc, "mac", cfg.Main, true, "conversations_list", json.RawMessage(`{"query":"Ended canonical"}`))
	if res.IsError || !strings.Contains(res.Content[0].Text, "No conversation matches") {
		t.Fatalf("ended canonical search: %+v", res)
	}
	res = callNodeTool(t, ctx, svc, "mac", cfg.Main, true, "conversations_list", json.RawMessage(`{"query":"Ended child topic"}`))
	if res.IsError || !strings.Contains(res.Content[0].Text, "ended") {
		t.Fatalf("ended ordinary-title search: %+v", res)
	}
	relayStore := newPriorityRelayStore()
	const mainID = "main-0001"
	relayStore.seedSetting("assistant", map[string]any{"machine_id": "server", "main": mainID, "leaders": []string{old.SessionID}})
	relayStore.seedSetting("assistant.directions", map[string]any{old.SessionID: map[string]any{"name": "Searchable direction"}})
	relaySvc, relayHub := newPriorityRelayService(relayStore,
		proto.Session{SessionID: mainID, MachineID: "server", Assistant: true, Status: proto.StatusIdle},
		proto.Session{SessionID: old.SessionID, MachineID: "server", Assistant: true, Status: proto.StatusIdle, Title: "Old child topic"})
	res = callConversationSend(t, relaySvc, old.SessionID, map[string]any{"id": mainID, "text": "status"})
	if res.IsError || !strings.Contains(res.Content[0].Text, "主对话") {
		t.Fatalf("send response: %+v", res)
	}
	sends := relayHub.snapshotSends()
	if len(sends) != 1 || !strings.Contains(sends[0].Text, "Searchable direction") {
		t.Fatalf("relayFrom missing canonical name: %+v", sends)
	}
	res = callConversationSend(t, relaySvc, mainID, map[string]any{"id": old.SessionID, "text": "follow up"})
	if res.IsError || !strings.Contains(res.Content[0].Text, "Searchable direction") {
		t.Fatalf("send to direction response: %+v", res)
	}
}
