package integration_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

// The list stays unchanged while the exact session lookup returns a different thread after adoption.
type switchingDesktopHub struct {
	*relaySpyHub
	adopted func(context.Context) bool
}

func (h *switchingDesktopHub) DeviceCall(ctx context.Context, call assistantwire.DeviceCall) (json.RawMessage, error) {
	if call.Method == assistantwire.DeviceSessionGet && call.Device == "box" && h.adopted(ctx) {
		h.mu.Lock()
		row := h.sessions["box"][0]
		h.mu.Unlock()
		row.SourceThreadID = "replacement"
		return json.Marshal(map[string]any{"ok": true, "session": row})
	}
	return h.relaySpyHub.DeviceCall(ctx, call)
}

func TestAgentSendDesktopAssignment(t *testing.T) {
	for _, tc := range []struct {
		name                                          string
		lead, approve, expire, managed, afterAdoption bool
		change                                        func(*proto.Session)
	}{
		{name: "main approves", approve: true},
		{name: "lead declines", lead: true},
		{name: "unanswered", expire: true},
		{name: "changed thread", approve: true, change: func(row *proto.Session) { row.SourceThreadID = "another-thread" }},
		{name: "changed after adoption", approve: true, afterAdoption: true},
		{name: "changed instance", approve: true, change: func(row *proto.Session) { row.SourceInstanceID = "another-instance" }},
		{name: "changed manager", approve: true, change: func(row *proto.Session) { row.Manager = "another-manager" }},
		{name: "archived", approve: true, change: func(row *proto.Session) { row.Archived = true }},
		{name: "offline", approve: true, change: func(row *proto.Session) { row.Status = proto.StatusOffline }},
		{name: "managed while waiting", approve: true, change: func(row *proto.Session) { row.StartedByPersona = true }},
		{name: "no longer writable", approve: true, change: func(row *proto.Session) { row.Capabilities = nil }},
		{name: "managed desktop", managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, h, st := newRelayIntegrationService(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			caller := "main-0001"
			if tc.lead {
				caller = "other-0001"
				if err := st.PutSetting(ctx, "assistant", assistant.Settings{MachineID: "mac", Main: "main-0001", Leaders: []string{caller}}); err != nil {
					t.Fatal(err)
				}
			}
			row := proto.Session{SessionID: "sample-session", MachineID: "box", Title: "Personal notes", Agent: "codex",
				SourceKind: "codex_history", AgentSurface: "desktop", SourceThreadID: "sample-thread", StartedByPersona: tc.managed,
				Status: proto.StatusIdle, Capabilities: &proto.SessionCapabilities{Send: true, Read: true}}
			h.sessions["box"] = []proto.Session{row}
			var s *assistant.Service
			hub := &switchingDesktopHub{h, func(ctx context.Context) bool {
				return tc.afterAdoption && len(s.ActiveTasks(ctx)) > 0
			}}
			s = assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return st }})
			const title, text, criterion = "Sample review", "Read the checklist.", "List the gaps."
			raw, _ := json.Marshal(map[string]any{"machine": "Box", "session_id": "sample-se", "text": text,
				"task": map[string]any{"title": title, "done_when": []string{criterion}}})
			send := func() proto.ToolResult {
				return s.Tool(ctx, assistant.ToolCall{MachineID: "mac", SessionID: caller, Name: "agent_send", Arguments: raw})
			}
			done := make(chan proto.ToolResult, 1)
			go func() { done <- send() }()
			if !tc.managed {
				var card proto.Interaction
				select {
				case card = <-h.cards:
				case got := <-done:
					t.Fatalf("before approval: tasks=%d sends=%d result=%+v", len(s.ActiveTasks(ctx)), len(h.sent), got)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
				var address struct {
					Machine string `json:"machine"`
					Session string `json:"session_id"`
				}
				if err := json.Unmarshal(card.ToolInput, &address); err != nil || address.Machine != "box" || address.Session != row.SessionID {
					t.Fatalf("approval was not bound to the full address: %s", card.ToolInput)
				}
				if !card.OwnerProposal || card.ToolName != "agent_send" || len(s.ActiveTasks(ctx)) != 0 || len(h.sent) != 0 {
					t.Fatalf("unexpected state before approval: %+v", card)
				}
				for _, detail := range []string{"Box", row.Title, title, text, criterion} {
					if !strings.Contains(card.Summary, detail) {
						t.Fatalf("missing %q in %q", detail, card.Summary)
					}
				}
				if tc.change != nil {
					tc.change(&row)
					h.mu.Lock()
					h.sessions["box"] = []proto.Session{row}
					h.mu.Unlock()
				}
				if tc.expire {
					cancel()
				} else {
					answer, _ := json.Marshal(proto.Resolution{Allow: &tc.approve})
					if _, err := s.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: answer}); err != nil {
						t.Fatal(err)
					}
				}
			}
			result := <-done
			tasks := s.ActiveTasks(t.Context())
			if tc.afterAdoption && (!result.IsError || !strings.Contains(result.Content[0].Text, "no task was made")) {
				t.Fatalf("missing rollback: %+v", result)
			}
			if !tc.managed && (!tc.approve || tc.change != nil || tc.afterAdoption) {
				if len(tasks) != 0 || len(h.sent) != 0 || tc.change != nil && !result.IsError || h.cardCount() != 1 {
					t.Fatalf("unexpected assignment: tasks=%v sends=%d cards=%d result=%+v", tasks, len(h.sent), h.cardCount(), result)
				}
				return
			}
			_, sent := h.lastSend()
			body, _ := sent["text"].(string)
			source, _ := sent["message_source"].(map[string]any)
			if result.IsError || len(tasks) != 1 || len(h.sent) != 1 || source["conversation_id"] != caller || sent["relay_from_session"] != caller || !strings.HasSuffix(body, text) || tc.managed && h.cardCount() != 0 {
				t.Fatalf("assignment: tasks=%v sent=%v result=%+v", tasks, sent, result)
			}
			id := tasks[0].ID
			raw = json.RawMessage(`{"machine":"box","session_id":"sample-session","text":"Check the last section.","task":{"title":"Sample review"}}`)
			follow := send()
			if next := s.ActiveTasks(ctx); follow.IsError || len(next) != 1 || next[0].ID != id || len(h.sent) != 2 {
				t.Fatalf("same-task follow-up: %+v, tasks=%v", follow, next)
			}
		})
	}
}

// An owner priority request cannot authorize a new desktop task. Older nodes may omit the surface.
func TestA2ADesktopAssignment(t *testing.T) {
	for _, tc := range []struct {
		name, source, surface    string
		managed, expire, replace bool
	}{
		{name: "priority is not consent", source: "codex_history", surface: "desktop"},
		{name: "app server", source: "codex_app_server", surface: "desktop"},
		{name: "older history row", source: "codex_history"},
		{name: "unanswered", source: "codex_history", surface: "desktop", expire: true},
		{name: "changed thread", source: "codex_history", surface: "desktop", replace: true},
		{name: "managed desktop", source: "codex_history", surface: "desktop", managed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h, st := newRelayIntegrationService(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			row := proto.Session{SessionID: "desktop-chat", MachineID: "box", Title: "Independent notes", Agent: "codex",
				SourceKind: tc.source, AgentSurface: tc.surface, StartedByPersona: tc.managed, SourceThreadID: "sample-thread", Status: proto.StatusIdle, Capabilities: &proto.SessionCapabilities{Send: true, Read: true}}
			emitSessionsChanged(t, s, h, "box", row)
			const request = "Review the sample checklist."
			args := map[string]any{"machine_id": "box", "session_id": row.SessionID, "message_id": "request-1", "text": request, "owner_authorized": true}
			done := make(chan proto.ToolResult, 1)
			raw, _ := json.Marshal(args)
			go func() { done <- callNodeTool(t, ctx, s, "mac", "main-0001", true, "a2a_send", raw) }()
			if !tc.managed {
				select {
				case card := <-h.cards:
					if !card.OwnerProposal || card.ToolName != "a2a_send" || !strings.Contains(card.Summary, row.Title) || !strings.Contains(card.Summary, request) || st.taskCount() != 0 {
						t.Fatalf("unexpected owner card or early assignment: %+v tasks=%d", card, st.taskCount())
					}
					if tc.replace {
						row.SourceThreadID = "another-thread"
						emitSessionsChanged(t, s, h, "box", row)
					}
					if tc.expire {
						cancel()
					} else {
						answer, _ := json.Marshal(proto.Resolution{Allow: &tc.replace})
						if _, err := s.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: answer}); err != nil {
							t.Fatal(err)
						}
					}
				case got := <-done:
					t.Fatalf("missing approval: %+v", got)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			got := <-done
			if tc.managed {
				if got.IsError || h.cardCount() != 0 || st.taskCount() != 1 {
					t.Fatalf("managed assignment: %+v", got)
				}
				return
			}
			want := "declined"
			if tc.replace {
				want = "unavailable"
			}
			if !got.IsError || !tc.expire && !strings.Contains(got.Content[0].Text, want) || st.taskCount() != 0 || len(h.sent) != 0 {
				t.Fatalf("unexpected result: %+v tasks=%d sends=%d", got, st.taskCount(), len(h.sent))
			}
		})
	}
}

// A space whose information is sensitive by default still asks the owner before anything leaves it.
func TestA2ASensitiveSpaceLaunchWaitsForTheOwner(t *testing.T) {
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"launch", map[string]any{"machine_id": "box", "cwd": "/code/app", "message_id": "money-launch-1", "text": "Summarize a synthetic monthly budget."}},
		{"send_main", map[string]any{"machine_id": "mac", "session_id": "main-0001", "message_id": "money-main-1", "text": "Share synthetic budget with main."}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, h, st := newA2AConfirmService(t)
			ctx := expiringContext{context.WithoutCancel(t.Context()), make(chan struct{})}
			raw, _ := json.Marshal(tc.args)
			done := make(chan proto.ToolResult, 1)
			go func() { done <- callNodeTool(t, ctx, s, "mac", "finance-0001", true, "a2a_send", raw) }()
			select {
			case card := <-h.cards:
				if !card.OwnerProposal {
					t.Errorf("expected owner proposal: %+v", card)
				}
			case got := <-done:
				t.Fatalf("missing finance approval: %+v", got)
			case <-time.After(5 * time.Second):
				close(ctx.done)
				t.Fatal("no owner card")
			}
			close(ctx.done)
			got := <-done
			if !got.IsError || st.taskCount() != 0 || h.startCount() != 0 || !strings.Contains(got.Content[0].Text, "nothing was sent") && !strings.Contains(got.Content[0].Text, context.DeadlineExceeded.Error()) {
				t.Fatalf("unconfirmed %s = %+v", tc.name, got)
			}
		})
	}
}

// expiringContext carries a context's values and runs out (context.DeadlineExceeded) when done closes, so a test ends a
// call's deadline once the call is known to wait. Made WithoutCancel, contexts derived from it follow this Done.
type expiringContext struct {
	context.Context
	done chan struct{}
}

func (c expiringContext) Done() <-chan struct{} { return c.done }

func (c expiringContext) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func TestAgentSendDesktopAssignmentChanges(t *testing.T) {
	t.Run("assigned while waiting", func(t *testing.T) { desktopAssignmentChanges(t, false) })
	t.Run("closed during sensitive follow-up", func(t *testing.T) { desktopAssignmentChanges(t, true) })
}

func desktopAssignmentChanges(t *testing.T, sensitive bool) {
	_, h, st := newRelayIntegrationService(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	h.sessions["box"] = []proto.Session{{SessionID: "desktop-chat", MachineID: "box", Agent: "codex", Title: "Notes",
		SourceKind: "codex_history", SourceThreadID: "sample-thread", Status: proto.StatusIdle, Capabilities: &proto.SessionCapabilities{Send: true}}}
	caller := "main-0001"
	if sensitive {
		caller = "finance-0001"
		h.hello.Locale = "en"
		h.sessions["box"][0].Space = "qa-money"
		h.sessions["box"][0].Cwd = "/home/me/.persona/tracks/qa-money/work"
		if err := st.PutSetting(ctx, "assistant", assistant.Settings{MachineID: "mac", Main: caller}); err != nil {
			t.Fatal(err)
		}
	}
	s := assistant.New(assistant.Options{Hub: h, Store: func() assistant.Store { return st }})
	start := func(text string) (proto.Interaction, chan proto.ToolResult) {
		t.Helper()
		args, _ := json.Marshal(map[string]any{"machine": "box", "session_id": "desktop-chat", "text": text, "task": map[string]string{"title": "Review"}})
		done := make(chan proto.ToolResult, 1)
		go func() {
			done <- s.Tool(ctx, assistant.ToolCall{MachineID: "mac", SessionID: caller, Name: "agent_send", Arguments: args})
		}()
		select {
		case card := <-h.cards:
			if !card.OwnerProposal || !strings.Contains(card.Summary, text) {
				t.Fatalf("wrong card: %+v", card)
			}
			return card, done
		case got := <-done:
			t.Fatalf("sent before approval: %+v", got)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return proto.Interaction{}, nil
	}
	approve := func(card proto.Interaction) {
		t.Helper()
		if _, err := s.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: json.RawMessage(`{"allow":true}`)}); err != nil {
			t.Fatal(err)
		}
	}
	first, a := start("Review the draft.")
	if sensitive && (!strings.Contains(first.Summary, "existing desktop chat") || !strings.Contains(first.Summary, "may be personal")) {
		t.Fatalf("missing combined warning: %q", first.Summary)
	}
	var second proto.Interaction
	var b chan proto.ToolResult
	if !sensitive {
		second, b = start("Review the checklist.")
	}
	approve(first)
	if result := <-a; result.IsError {
		t.Fatalf("first task: %+v", result)
	}
	if sensitive {
		second, b = start("Continue the review.")
		if strings.Contains(second.Summary, "existing desktop chat") || !strings.Contains(second.Summary, "may be personal") {
			t.Fatalf("unexpected follow-up card: %q", second.Summary)
		}
		args, _ := json.Marshal(map[string]string{"todo_id": s.ActiveTasks(ctx)[0].ID, "verdict": "cancelled", "note": "No longer needed"})
		if result := s.Tool(ctx, assistant.ToolCall{MachineID: "mac", SessionID: caller, Name: "task_review", Arguments: args}); result.IsError {
			t.Fatalf("close: %+v", result)
		}
	}
	approve(second)
	result := <-b
	tasks := s.ActiveTasks(ctx)
	if !result.IsError || len(h.sent) != 1 || h.cardCount() != 2 || sensitive && len(tasks) != 0 || !sensitive && (len(tasks) != 1 || tasks[0].Notes != "Review the draft.") {
		t.Fatalf("stale approval: result=%+v sends=%d tasks=%v", result, len(h.sent), tasks)
	}
}

func TestAgentSendDesktopReassignAfterCloseRequiresFreshApproval(t *testing.T) {
	_, h, st := newRelayIntegrationService(t)
	ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
	defer cancel()
	h.sessions["box"] = []proto.Session{{
		SessionID: "desktop-chat", MachineID: "box", Agent: "codex", Title: "Personal notes",
		SourceKind: "codex_history", AgentSurface: "desktop", SourceThreadID: "sample-thread",
		Status: proto.StatusIdle, Capabilities: &proto.SessionCapabilities{Send: true, Read: true},
	}}
	s := assistant.New(assistant.Options{Hub: h, Store: func() assistant.Store { return st }})
	args := json.RawMessage(`{"machine":"box","session_id":"desktop-chat","text":"Review the checklist.","task":{"title":"Sample review","done_when":["List the gaps."]}}`)

	askAndAnswer := func(allow bool) proto.ToolResult {
		t.Helper()
		done := make(chan proto.ToolResult, 1)
		go func() {
			done <- s.Tool(ctx, assistant.ToolCall{MachineID: "mac", SessionID: "main-0001", Name: "agent_send", Arguments: args})
		}()
		select {
		case card := <-h.cards:
			if !card.OwnerProposal || card.ToolName != "agent_send" {
				t.Fatalf("unexpected card: %+v", card)
			}
			answer, _ := json.Marshal(proto.Resolution{Allow: &allow})
			if _, err := s.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: answer}); err != nil {
				t.Fatal(err)
			}
		case got := <-done:
			t.Fatalf("skipped owner confirmation: %+v", got)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		return <-done
	}

	if res := askAndAnswer(true); res.IsError {
		t.Fatalf("first assignment failed: %+v", res)
	}
	firstTasks := s.ActiveTasks(ctx)
	if len(firstTasks) != 1 || len(h.sent) != 1 || h.cardCount() != 1 {
		t.Fatalf("after first assignment: tasks=%v sends=%d cards=%d", firstTasks, len(h.sent), h.cardCount())
	}
	closeArgs, _ := json.Marshal(map[string]string{"todo_id": firstTasks[0].ID, "verdict": "cancelled", "note": "Done for now"})
	if res := s.Tool(ctx, assistant.ToolCall{MachineID: "mac", SessionID: "main-0001", Name: "task_review", Arguments: closeArgs}); res.IsError {
		t.Fatalf("close first task: %+v", res)
	}
	if len(s.ActiveTasks(ctx)) != 0 {
		t.Fatalf("first task still active: %+v", s.ActiveTasks(ctx))
	}

	// Repeating byte-identical agent_send arguments after close must require a fresh owner decision.
	if res := askAndAnswer(false); res.IsError || !strings.Contains(res.Content[0].Text, "declined") {
		t.Fatalf("declined repeat after close: %+v", res)
	}
	if len(s.ActiveTasks(ctx)) != 0 || len(h.sent) != 1 || h.cardCount() != 2 {
		t.Fatalf("declined repeat mutated state: tasks=%v sends=%d cards=%d", s.ActiveTasks(ctx), len(h.sent), h.cardCount())
	}

	// Approving the next fresh card creates a distinct second task and sends again.
	if res := askAndAnswer(true); res.IsError {
		t.Fatalf("second approved assignment failed: %+v", res)
	}
	secondTasks := s.ActiveTasks(ctx)
	if len(secondTasks) != 1 || secondTasks[0].ID == firstTasks[0].ID || len(h.sent) != 2 || h.cardCount() != 3 {
		t.Fatalf("after second assignment: tasks=%v sends=%d cards=%d", secondTasks, len(h.sent), h.cardCount())
	}
}

// archiveOnlyResumeHub models an archive-only session: listed by sessions.list, absent from session.get.
type archiveOnlyResumeHub struct {
	*relaySpyHub
	starts []map[string]any
}

func (h *archiveOnlyResumeHub) DeviceCall(ctx context.Context, call assistantwire.DeviceCall) (json.RawMessage, error) {
	switch call.Method {
	case assistantwire.DeviceSessionGet:
		if call.Device == "box" {
			return json.RawMessage(`{"ok":false}`), nil
		}
	case "session.info":
		return json.RawMessage(`{"stop_cause":"task_completed"}`), nil
	case assistantwire.DeviceSessionStart:
		var p map[string]any
		_ = json.Unmarshal(call.Params, &p)
		h.sendMu.Lock()
		h.starts = append(h.starts, p)
		h.sendMu.Unlock()
		id, _ := p["resume_session_id"].(string)
		return json.Marshal(map[string]any{"session": proto.Session{SessionID: id, Agent: "codex", Status: proto.StatusIdle}})
	}
	return h.relaySpyHub.DeviceCall(ctx, call)
}

func TestAgentSendArchivedStoppedResumeWithExplicitTask(t *testing.T) {
	for _, tc := range []struct {
		name     string
		surface  string
		wantCard bool
	}{
		{name: "archive-only codex history resumes without desktop card", surface: "", wantCard: false},
		{name: "archive-only explicit desktop asks owner then resumes", surface: "desktop", wantCard: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, h, st := newRelayIntegrationService(t)
			ctx, cancel := context.WithTimeout(t.Context(), 6*time.Second)
			defer cancel()
			h.sessions["box"] = []proto.Session{{
				SessionID: "stop0002", MachineID: "box", Agent: "codex", Title: "Archived work",
				SourceKind: "codex_history", AgentSurface: tc.surface, Archived: true,
				Status: proto.StatusOffline, Capabilities: &proto.SessionCapabilities{Read: true, Terminal: true},
			}}
			hub := &archiveOnlyResumeHub{relaySpyHub: h}
			s := assistant.New(assistant.Options{Hub: hub, Store: func() assistant.Store { return st }})
			args, _ := json.Marshal(map[string]any{
				"machine": "box", "session_id": "stop0002", "text": "Finish the archived task.",
				"resume": true, "resume_why": "reuse the completed investigation",
				"task": map[string]any{"title": "Finish archived task", "done_when": []string{"tests pass"}},
			})
			done := make(chan proto.ToolResult, 1)
			go func() {
				done <- s.Tool(ctx, assistant.ToolCall{MachineID: "mac", SessionID: "main-0001", Name: "agent_send", Arguments: args})
			}()
			if tc.wantCard {
				select {
				case card := <-h.cards:
					if !card.OwnerProposal || !strings.Contains(card.Summary, "Archived work") {
						t.Fatalf("unexpected desktop resume card: %+v", card)
					}
					if _, err := s.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: json.RawMessage(`{"allow":true}`)}); err != nil {
						t.Fatal(err)
					}
				case got := <-done:
					t.Fatalf("missing desktop approval card: %+v", got)
				case <-ctx.Done():
					t.Fatal(ctx.Err())
				}
			}
			res := <-done
			if res.IsError {
				t.Fatalf("archived resume failed: %+v", res)
			}
			tasks := s.ActiveTasks(ctx)
			hub.sendMu.Lock()
			starts := len(hub.starts)
			hub.sendMu.Unlock()
			wantCards := 0
			if tc.wantCard {
				wantCards = 1
			}
			if len(tasks) != 1 || starts != 1 || len(h.sent) != 0 || h.cardCount() != wantCards {
				t.Fatalf("archived resume state: tasks=%v starts=%d sends=%d cards=%d (want %d)", tasks, starts, len(h.sent), h.cardCount(), wantCards)
			}
		})
	}
}
