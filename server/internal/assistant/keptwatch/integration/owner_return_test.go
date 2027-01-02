package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/conversation/origins"
	"github.com/nwverse/persona/server/internal/assistant/keptwatch"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

const ownerReturnWords = "Please investigate the synthetic delivery failure"

type halfStartedStore struct {
	*instrumentedLaterStore
	reserveErr error
	bindErr    error
	bindGate   *startGate
	spaceGate  *startGate
}

func (s *halfStartedStore) ReserveSystemEventLaunch(context.Context, string, string, []byte) error {
	return s.reserveErr
}

func (s *halfStartedStore) BindSystemEventLaunch(context.Context, string, string, string) error {
	if gate := s.bindGate; gate != nil {
		gate.once.Do(func() { close(gate.entered) })
		<-gate.release
	}
	return s.bindErr
}

func (s *halfStartedStore) PutSystemEventPayload(context.Context, string, string, string, []byte) error {
	return nil
}

func (s *halfStartedStore) SystemEventPayloadPage(context.Context, string, string, string, int, int) ([]byte, error) {
	return nil, nil
}

func (s *halfStartedStore) NoteConversationSpaces(_ context.Context, rows []db.ConversationSpace) error {
	if gate := s.spaceGate; gate != nil && len(rows) > 0 {
		gate.once.Do(func() { close(gate.entered) })
		<-gate.release
	}
	return nil
}

func (s *halfStartedStore) ConversationSpaces(context.Context, []string) (map[string]string, error) {
	return map[string]string{}, nil
}

func newOwnerReturnService(t *testing.T, ids ...string) (*assistant.Service, *quietTestHub, *instrumentedLaterStore) {
	t.Helper()
	st := newInstrumentedLaterStore()
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true,
	}); err != nil {
		t.Fatal(err)
	}
	sessions := []proto.Session{deadlineIdleSession("main")}
	for _, id := range ids {
		sessions = append(sessions, deadlineIdleSession(id))
	}
	svc, hub := newTestService(st, sessions...)
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
	return svc, hub, st
}

func findOwnerHandover(st *instrumentedLaterStore, from, to string) (relayfold.Handover, bool) {
	var book map[string]relayfold.Handover
	if _, err := st.Setting(context.Background(), relayfold.HandoversKey, &book); err != nil {
		return relayfold.Handover{}, false
	}
	for _, h := range book {
		if h.From == from && h.To == to {
			return h, true
		}
	}
	return relayfold.Handover{}, false
}

func seedUncertainHandover(t *testing.T, st *instrumentedLaterStore, from, to string) string {
	t.Helper()
	book := &relayfold.HandoverBook{}
	book.Bind(func() relayfold.HandoverStore { return st }, nil)
	id, forget := book.For(from, to, "Child", from, "owner-1")
	defer forget()
	if !book.Set(id, relayfold.HandoverQueued, relayfold.HandoverStartUncertain, nil) {
		t.Fatal("seed uncertain handover")
	}
	return id
}

func openOwnerHandover(t *testing.T, st *instrumentedLaterStore, from, to string) relayfold.Handover {
	t.Helper()
	if h, ok := findOwnerHandover(st, from, to); ok {
		return h
	}
	t.Fatalf("no handover %s -> %s", from, to)
	return relayfold.Handover{}
}

func assertNoMainLater(t *testing.T, st *instrumentedLaterStore) {
	t.Helper()
	if rows := st.itemsForConv("main"); len(rows) != 0 {
		t.Errorf("answer was kept for main instead of waking it: %+v", rows)
	}
}

func TestQuotedOrdinaryChildAnswerWakesMain(t *testing.T) {
	oldWindow := keptwatch.Window
	keptwatch.Window = 10 * time.Minute
	t.Cleanup(func() { keptwatch.Window = oldWindow })

	for _, way := range []string{"conversation_new", "conversation_send"} {
		for _, capped := range []bool{false, true} {
			name := "main_background_hold"
			if capped {
				name = "fanout_cap"
			}
			t.Run(way+"/"+name, func(t *testing.T) {
				ids := []string{"child", "other-1", "other-2", "other-3", "other-4"}
				svc, hub, st := newOwnerReturnService(t, ids...)
				child := "child"
				if way == "conversation_new" {
					res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
						Name: "conversation_new", Arguments: json.RawMessage(`{"text":"take the quoted request","quote":"latest"}`)})
					if res.IsError || len(res.Content) == 0 {
						t.Fatalf("conversation_new: %+v", res)
					}
					child = startedConvID(t, res.Content[0].Text)
				} else {
					deadlineToolSend(t, svc, "main", `{"id":"child","text":"take the quoted request","quote":"latest"}`)
				}
				h, found := findOwnerHandover(st, "main", child)
				if !found {
					t.Errorf("no opening handover main -> %s", child)
				} else if h.State != relayfold.HandoverDelivered || h.Conversation != "main" || h.MessageID != "owner-1" {
					t.Fatalf("opening handover = %+v, want the verified owner request delivered", h)
				}

				if capped {
					for _, target := range []string{"other-1", "other-2", "other-3"} {
						deadlineToolSend(t, svc, child, `{"id":"`+target+`","text":"ordinary fanout","wake":true}`)
					}
					if len(deadlineFanoutWaits(t, st)) == 0 {
						t.Fatal("the child did not reach the ordinary fanout cap")
					}
				}
				waitsBefore := len(deadlineFanoutWaits(t, st))
				deadlineToolSend(t, svc, child, `{"id":"main","text":"the quoted answer is ready"}`)
				if got := len(deadlineFanoutWaits(t, st)); got != waitsBefore {
					t.Errorf("answer added a fanout deferral: waits %d -> %d", waitsBefore, got)
				}
				if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "the quoted answer is ready") {
					t.Errorf("answer did not wake main immediately: %q", hub.lastSent("main"))
				}
				assertNoMainLater(t, st)
				if got, ok := findOwnerHandover(st, "main", child); ok && got.State != relayfold.HandoverAnswered {
					t.Errorf("answer state = %q, want answered: %+v", got.State, got)
				}

				if capped {
					deadlineToolSend(t, svc, child, `{"id":"other-4","text":"ordinary after the answer","wake":true}`)
					if got := len(deadlineFanoutWaits(t, st)); got != waitsBefore+1 {
						t.Errorf("fanout exemption leaked after the answer: waits %d, want %d", got, waitsBefore+1)
					}
				}
			})
		}
	}
}

func TestOpenOwnerHandoverRejectsQuietAnswerFromOrdinaryChild(t *testing.T) {
	for _, way := range []string{"conversation_new", "conversation_send"} {
		t.Run(way, func(t *testing.T) {
			svc, hub, st := newOwnerReturnService(t, "child")
			child := "child"
			if way == "conversation_new" {
				res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
					Name: "conversation_new", Arguments: json.RawMessage(`{"text":"take the quoted request","quote":"latest"}`)})
				if res.IsError || len(res.Content) == 0 {
					t.Fatalf("conversation_new: %+v", res)
				}
				child = startedConvID(t, res.Content[0].Text)
			} else {
				deadlineToolSend(t, svc, "main", `{"id":"child","text":"take the quoted request","quote":"latest"}`)
			}
			h := openOwnerHandover(t, st, "main", child)
			for _, opts := range []string{`"wake":false`, `"wake_by":"1h"`} {
				res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: child,
					Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"quiet answer",` + opts + `}`)})
				if !res.IsError || len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, "owner's request") {
					t.Fatalf("%s accepted a quiet answer: %+v", opts, res)
				}
				if hubSendCount(hub, "main") != 0 {
					t.Fatalf("%s woke main after rejection", opts)
				}
				assertNoMainLater(t, st)
				if got := openOwnerHandover(t, st, "main", child); got.State != h.State || got.AnswerAt != h.AnswerAt {
					t.Fatalf("%s changed the handover: %+v", opts, got)
				}
			}
		})
	}
}

func TestUnquotedOrdinaryChildAnswerStillHoldsForMain(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t, "child")
	out := deadlineToolSend(t, svc, "child", `{"id":"main","text":"routine background result"}`)
	if !strings.Contains(out, "Kept for") {
		t.Fatalf("unquoted reply was not held as background: %q", out)
	}
	if hubSendCount(hub, "main") != 0 {
		t.Fatal("unquoted ordinary reply woke main")
	}
	rows := st.itemsForConv("main")
	if len(rows) != 1 || !strings.Contains(string(rows[0].Payload), "routine background result") {
		t.Fatalf("ordinary reply was not preserved in relay_later: %+v", rows)
	}
	var book map[string]relayfold.Handover
	if _, err := st.Setting(context.Background(), relayfold.HandoversKey, &book); err != nil {
		t.Fatal(err)
	}
	if len(book) != 0 {
		t.Fatalf("unquoted ordinary reply created a handover: %+v", book)
	}
}

func TestFailedQuotedConversationNewLeavesNoHandover(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t)
	hub.failStart = &rpc.Error{Code: devicewire.CodeMachineOffline, Message: "offline"}
	res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"take the quoted request","quote":"latest"}`)})
	if !res.IsError {
		t.Fatalf("failed start returned success: %+v", res)
	}
	var book map[string]relayfold.Handover
	if _, err := st.Setting(t.Context(), relayfold.HandoversKey, &book); err != nil {
		t.Fatal(err)
	}
	if len(book) != 0 {
		t.Fatalf("failed start left handover records: %+v", book)
	}
}

func TestHalfSuccessfulConversationNewKeepsHandover(t *testing.T) {
	base := newInstrumentedLaterStore()
	if err := base.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := base.PutSetting(t.Context(), "assistant.tool_visibility", map[string]any{
		"roles": map[string]any{"ordinary": map[string]any{}},
	}); err != nil {
		t.Fatal(err)
	}
	st := &halfStartedStore{instrumentedLaterStore: base, bindErr: errors.New("synthetic event bind failure")}
	svc, hub := newTestService(st, deadlineIdleSession("main"))
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
	args, err := json.Marshal(map[string]string{"text": strings.Repeat("quoted opening ", 1200), "quote": "latest"})
	if err != nil {
		t.Fatal(err)
	}
	res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: args})
	if !res.IsError || !strings.Contains(res.Content[0].Text, "system event is unavailable") {
		t.Fatalf("half-successful start did not report the event failure: %+v", res)
	}
	h := openOwnerHandover(t, base, "main", "child-1")
	if h.State != relayfold.HandoverDelivered {
		t.Fatalf("half-successful start handover = %+v, want delivered", h)
	}
	deadlineToolSend(t, svc, "child-1", `{"id":"main","text":"answer after half success"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer after half success") {
		t.Fatalf("answer after half success was held: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, base)
}

func TestEarlyAnswerBeforeConversationNewStartReturns(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t)
	gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
	hub.startGate = gate
	type startResult struct {
		id  string
		res proto.ToolResult
	}
	returned := make(chan startResult, 1)
	go func() {
		res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"take the quoted request","quote":"latest"}`)})
		id := ""
		if !res.IsError && len(res.Content) > 0 {
			id = startedConvID(t, res.Content[0].Text)
		}
		returned <- startResult{id: id, res: res}
	}()
	<-gate.entered
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("child-1"))
	hub.mu.Unlock()

	quiet := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"too early to be quiet","wake":false}`)})
	if !quiet.IsError || !strings.Contains(quiet.Content[0].Text, "owner's request") {
		t.Fatalf("early quiet answer was not rejected: %+v", quiet)
	}
	answer := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"early answer"}`)})
	if answer.IsError {
		t.Fatalf("early answer: %s", answer.Content[0].Text)
	}
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "early answer") {
		t.Fatalf("early answer was not delivered immediately: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)

	close(gate.release)
	start := <-returned
	if start.res.IsError || start.id != "child-1" {
		t.Fatalf("start result = %+v, id %q", start.res, start.id)
	}
	h := openOwnerHandover(t, st, "main", start.id)
	if h.State != relayfold.HandoverAnswered || h.MessageID != "owner-1" {
		t.Fatalf("early answer did not settle the opening handover: %+v", h)
	}

	deadlineToolSend(t, svc, start.id, `{"id":"main","text":"unrelated routine follow-up"}`)
	var saved struct {
		Queue map[string][]struct {
			Answers string `json:"answers"`
		} `json:"queue"`
	}
	if err := json.Unmarshal(st.relaySettingRaw(), &saved); err != nil {
		t.Fatal(err)
	}
	for _, msg := range saved.Queue["main"] {
		if msg.Answers != "" {
			t.Fatalf("late routine message claimed the old handover: %+v", msg)
		}
	}
}

func TestEarlyQuietBoundOpeningSurvivesUncertainStartFailure(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t)
	gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
	hub.startGate = gate
	returned := make(chan proto.ToolResult, 1)
	go func() {
		returned <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"take the quoted request","quote":"latest"}`)})
	}()
	<-gate.entered
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("child-early"))
	hub.mu.Unlock()

	quiet := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-early",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"early quiet attempt","wake":false}`)})
	if !quiet.IsError || !strings.Contains(quiet.Content[0].Text, "owner's request") {
		t.Fatalf("early quiet answer was not rejected: %+v", quiet)
	}
	hub.failStart = context.DeadlineExceeded
	close(gate.release)
	if res := <-returned; !res.IsError {
		t.Fatalf("uncertain start unexpectedly succeeded: %+v", res)
	}
	h := openOwnerHandover(t, st, "main", "child-early")
	if h.State != relayfold.HandoverQueued || h.Code != relayfold.HandoverStartUncertain {
		t.Fatalf("bound opening after uncertain failure = %+v", h)
	}

	deadlineToolSend(t, svc, "child-early", `{"id":"main","text":"answer after uncertain failure"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer after uncertain failure") {
		t.Fatalf("answer after uncertain failure was held: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
	if h = openOwnerHandover(t, st, "main", "child-early"); h.State != relayfold.HandoverAnswered {
		t.Fatalf("answer did not settle opening: %+v", h)
	}
}

func TestLaterUnquotedSpawnCannotClaimRetainedOpening(t *testing.T) {
	svc, hub, _ := newOwnerReturnService(t)
	hub.failStart = context.DeadlineExceeded
	first := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted request","quote":"latest"}`)})
	if !first.IsError {
		t.Fatalf("initial uncertain start unexpectedly succeeded: %+v", first)
	}
	hub.failStart = nil

	gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
	hub.startGate = gate
	returned := make(chan proto.ToolResult, 1)
	go func() {
		returned <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"unrelated later spawn"}`)})
	}()
	<-gate.entered
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("child-later"))
	hub.mu.Unlock()

	quiet := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-later",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"unrelated quiet note","wake":false}`)})
	if quiet.IsError || !strings.Contains(quiet.Content[0].Text, "Kept for") {
		t.Fatalf("later spawn claimed the old opening: %+v", quiet)
	}
	if hubSendCount(hub, "main") != 0 {
		t.Fatal("unrelated quiet note woke main")
	}

	hub.failStart = context.DeadlineExceeded
	close(gate.release)
	<-returned
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("child-late"))
	hub.mu.Unlock()
	late := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-late",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"late ambiguous answer","wake":false}`)})
	if late.IsError || !strings.Contains(late.Content[0].Text, "Kept for") {
		t.Fatalf("ambiguous old recovery survived the later uncertain start: %+v", late)
	}
	if hubSendCount(hub, "main") != 0 {
		t.Fatal("ambiguous late message woke main")
	}
}

func TestExistingChildDoesNotClaimANewOpeningDuringStart(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t, "old-child")
	gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
	hub.startGate = gate
	type startResult struct {
		id  string
		res proto.ToolResult
	}
	returned := make(chan startResult, 1)
	go func() {
		res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"take the quoted request","quote":"latest"}`)})
		id := ""
		if !res.IsError && len(res.Content) > 0 {
			id = startedConvID(t, res.Content[0].Text)
		}
		returned <- startResult{id: id, res: res}
	}()
	<-gate.entered

	quiet := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "old-child",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"old child quiet note","wake":false}`)})
	if quiet.IsError || !strings.Contains(quiet.Content[0].Text, "Kept for") {
		t.Fatalf("an existing child was mistaken for the new opening: %+v", quiet)
	}
	if hubSendCount(hub, "main") != 0 {
		t.Fatal("old child's quiet note woke main")
	}

	close(gate.release)
	start := <-returned
	if start.res.IsError || start.id != "child-1" {
		t.Fatalf("start result = %+v, id %q", start.res, start.id)
	}
	h := openOwnerHandover(t, st, "main", start.id)
	if h.State != relayfold.HandoverDelivered {
		t.Fatalf("old child's quiet note consumed the new handover: %+v", h)
	}
	if _, found := findOwnerHandover(st, "main", "old-child"); found {
		t.Fatal("the new opening was bound to the old child")
	}
}

func TestUncertainPreassignedStartAnswerWakesMain(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t, "child")
	child := "child"
	book := &relayfold.HandoverBook{}
	book.Bind(func() relayfold.HandoverStore { return st }, nil)
	id, forget := book.ForOpening("main", "child", "Child", "main", "owner-1")
	defer forget()
	book.SettleOpening(id, "child", "", "", true)
	h := openOwnerHandover(t, st, "main", "child")
	if h.ID != id || h.State != relayfold.HandoverQueued || h.Code != relayfold.HandoverStartUncertain {
		t.Fatalf("uncertain opening = %+v", h)
	}

	deadlineToolSend(t, svc, child, `{"id":"main","text":"answer after uncertain start"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer after uncertain start") {
		t.Fatalf("answer after uncertain start was held: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
	if h = openOwnerHandover(t, st, "main", child); h.State != relayfold.HandoverAnswered || h.AnswerAt.IsZero() {
		t.Fatalf("answer did not settle uncertain opening: %+v", h)
	}

	deadlineToolSend(t, svc, child, `{"id":"main","text":"unrelated routine follow-up"}`)
	var saved struct {
		Queue map[string][]struct {
			Answers string `json:"answers"`
		} `json:"queue"`
	}
	if err := json.Unmarshal(st.relaySettingRaw(), &saved); err != nil {
		t.Fatal(err)
	}
	for _, msg := range saved.Queue["main"] {
		if msg.Answers != "" {
			t.Fatalf("routine message claimed answered opening: %+v", msg)
		}
	}
}

func TestCompletedSiblingDoesNotClaimRetainedLegacyOpening(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t, "child-a", "child-b")
	id := seedUncertainHandover(t, st, "main", "child-a")
	st.seedRawSetting(origins.Key, []byte(`{"child-b":{"machine_id":"server","origin":"spawned","ref":"main","by":"start"}}`))

	out := deadlineToolSend(t, svc, "child-b", `{"id":"main","text":"completed sibling routine","wake":false}`)
	if !strings.Contains(out, "Kept for") {
		t.Fatalf("completed sibling was treated as the legacy child: %q", out)
	}
	if hubSendCount(hub, "main") != 0 {
		t.Fatal("quiet sibling message woke main")
	}

	deadlineToolSend(t, svc, "child-a", `{"id":"main","text":"answer from the actual legacy child"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer from the actual legacy child") {
		t.Fatalf("actual child answer was held: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
	if h := openOwnerHandover(t, st, "main", "child-a"); h.State != relayfold.HandoverAnswered {
		t.Fatalf("actual child did not settle %s: %+v", id, h)
	}
}

func TestPersistedLegacyUncertainOpeningAnswersOnLateChildMessage(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t, "child-late")
	id := seedUncertainHandover(t, st, "main", "child-late")

	deadlineToolSend(t, svc, "child-late", `{"id":"main","text":"late answer from an uncertain old-node start"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "late answer from an uncertain old-node start") {
		t.Fatalf("late answer was held: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
	if h := openOwnerHandover(t, st, "main", "child-late"); h.ID != id || h.State != relayfold.HandoverAnswered {
		t.Fatalf("late answer did not settle %s: %+v", id, h)
	}
}

type startSessionDevices struct {
	assistant.Devices
	hub              *quietTestHub
	noStartSessionID bool
}

func (d *startSessionDevices) Has(id string) bool         { return id == "server" }
func (d *startSessionDevices) Canonical(id string) string { return id }
func (d *startSessionDevices) CallNode(ctx context.Context, id, method string, params json.RawMessage) (json.RawMessage, error) {
	return d.hub.DeviceCall(ctx, assistant.DeviceCall{Device: id, Method: method, Params: params})
}
func (d *startSessionDevices) List() []devices.Summary {
	return []devices.Summary{{ID: "server", Name: "server", Home: "/home/test", Online: true, Reachable: true}}
}
func (d *startSessionDevices) ConnectedNodeIDs() []string { return []string{"server"} }
func (d *startSessionDevices) Summary(id string) (devices.Summary, bool) {
	if id != "server" {
		return devices.Summary{}, false
	}
	return devices.Summary{ID: "server", Name: "server", Home: "/home/test", Online: true, Reachable: true}, true
}
func (d *startSessionDevices) Shown(id string) (devices.Shown, bool) {
	if id != "server" {
		return devices.Shown{}, false
	}
	return devices.Shown{Listed: true}, true
}
func (d *startSessionDevices) snapshotLocked() []proto.Session {
	out := make([]proto.Session, len(d.hub.sessions))
	for i, s := range d.hub.sessions {
		if s.Assistant && s.Cwd == "" {
			s.Cwd = "/home/test/.persona/assistant"
		}
		out[i] = s
	}
	return out
}
func (d *startSessionDevices) Sessions(id string) ([]proto.Session, bool) {
	if id != "server" {
		return nil, false
	}
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	return d.snapshotLocked(), true
}
func (d *startSessionDevices) AppendSessions(dst []proto.Session, id string) ([]proto.Session, bool) {
	if id != "server" {
		return dst, false
	}
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	return append(dst, d.snapshotLocked()...), true
}
func (d *startSessionDevices) SessionsWhere(id string, keep func(*proto.Session) bool) ([]proto.Session, bool) {
	if id != "server" {
		return nil, false
	}
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	list := d.snapshotLocked()
	var out []proto.Session
	for i := range list {
		if keep(&list[i]) {
			out = append(out, list[i])
		}
	}
	return out, true
}
func (d *startSessionDevices) Session(machine, id string) (proto.Session, bool) {
	if machine != "server" {
		return proto.Session{}, false
	}
	d.hub.mu.Lock()
	defer d.hub.mu.Unlock()
	for _, s := range d.snapshotLocked() {
		if s.SessionID == id {
			return s, true
		}
	}
	return proto.Session{}, false
}
func (d *startSessionDevices) MachineResources(string) (*proto.Machine, *proto.MetricSample, *bool) {
	return nil, nil, nil
}
func (d *startSessionDevices) HeldMessages(string, i18n.Lang) map[string][]proto.UndeliveredMessage {
	return nil
}
func (d *startSessionDevices) Watched(string, string) bool  { return false }
func (d *startSessionDevices) ConnectedAt(string) time.Time { return time.Time{} }
func (d *startSessionDevices) SetKeep(map[string][]string)  {}
func (d *startSessionDevices) NodeAnnounced(machine, capability string) bool {
	return !d.noStartSessionID && machine == "server" && capability == nodeproto.StartSessionID
}

func TestReserveSystemEventFailureDoesNotRetainOpeningOrBlockNextStart(t *testing.T) {
	base := newInstrumentedLaterStore()
	if err := base.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := base.PutSetting(t.Context(), "assistant.tool_visibility", map[string]any{
		"roles": map[string]any{"ordinary": map[string]any{}},
	}); err != nil {
		t.Fatal(err)
	}
	st := &halfStartedStore{instrumentedLaterStore: base, reserveErr: errors.New("spill store unavailable")}
	svc, hub := newTestService(st, deadlineIdleSession("main"))
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})

	big, _ := json.Marshal(map[string]any{"text": strings.Repeat("quoted opening ", 1200), "quote": "latest"})
	first := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: big})
	if !first.IsError || !strings.Contains(first.Content[0].Text, "system event could not be retained") {
		t.Fatalf("reserve failure unexpectedly returned: %+v", first)
	}

	// Next quoted start must still correlate its early reply instead of being blocked by a ghost pending opening.
	st.reserveErr = nil
	gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
	hub.startGate = gate
	returned := make(chan proto.ToolResult, 1)
	go func() {
		returned <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"second quoted request","quote":"latest"}`)})
	}()
	<-gate.entered
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("child-1"))
	hub.mu.Unlock()

	answer := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"early answer after reserve failure"}`)})
	if answer.IsError {
		t.Fatalf("early answer: %s", answer.Content[0].Text)
	}
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "early answer after reserve failure") {
		t.Fatalf("ghost opening from reserve failure blocked early answer: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, base)
	close(gate.release)
	if res := <-returned; res.IsError {
		t.Fatalf("second start failed: %+v", res)
	}
}

func TestModernCodexNodeWithStartSessionIDDoesNotBindMintedID(t *testing.T) {
	st := newInstrumentedLaterStore()
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true, "launcher": "codex",
	}); err != nil {
		t.Fatal(err)
	}
	hub := &quietTestHub{sessions: []proto.Session{deadlineIdleSession("main")}, ignoreNewSessionID: true}
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
	devs := &startSessionDevices{hub: hub}
	svc := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Devices: devs,
		Modules: []modapi.Module{},
	})

	// Uncertain RPC failure on a Codex node announcing StartSessionID must recover the real runtime ID, not a minted UUID.
	hub.failStart = context.DeadlineExceeded
	res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted codex request","quote":"latest"}`)})
	if !res.IsError {
		t.Fatalf("uncertain codex start unexpectedly succeeded: %+v", res)
	}
	if hub.lastNewSessionID != "" {
		t.Fatalf("codex conversation_new sent preassigned new_session_id %q", hub.lastNewSessionID)
	}
	hub.failStart = nil
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("codex-thread-1"))
	hub.mu.Unlock()

	deadlineToolSend(t, svc, "codex-thread-1", `{"id":"main","text":"codex answer after uncertain start"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "codex answer after uncertain start") {
		t.Fatalf("real codex child answer was held: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
	if h := openOwnerHandover(t, st, "main", "codex-thread-1"); h.State != relayfold.HandoverAnswered {
		t.Fatalf("codex answer did not settle opening: %+v", h)
	}
}

func TestLaterUnquotedUncertainStartOnModernNodeClearsRetainedLegacyOpening(t *testing.T) {
	st := newInstrumentedLaterStore()
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true, "launcher": "codex",
	}); err != nil {
		t.Fatal(err)
	}
	hub := &quietTestHub{sessions: []proto.Session{deadlineIdleSession("main")}, ignoreNewSessionID: true}
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
	devs := &startSessionDevices{hub: hub}
	svc := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Devices: devs,
		Modules: []modapi.Module{},
	})

	// Step 1: retained unresolved uncertain opening from a Codex start on a StartSessionID-announcing node.
	hub.failStart = context.DeadlineExceeded
	first := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted request","quote":"latest"}`)})
	if !first.IsError {
		t.Fatalf("initial uncertain start unexpectedly succeeded: %+v", first)
	}
	// Step 2: later unquoted start on the same modern node also fails uncertainly -> must drop the old unresolved opening.
	second := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"later unquoted work"}`)})
	if !second.IsError {
		t.Fatalf("later uncertain unquoted start unexpectedly succeeded: %+v", second)
	}
	hub.failStart = nil
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("unrelated-child"))
	hub.mu.Unlock()

	out := deadlineToolSend(t, svc, "unrelated-child", `{"id":"main","text":"unrelated routine result"}`)
	if !strings.Contains(out, "Kept for") {
		t.Fatalf("unrelated child claimed old opening after modern-node unquoted uncertain start: %q", out)
	}
	if hubSendCount(hub, "main") != 0 {
		t.Fatal("unrelated child woke main")
	}
}

func TestSettlementReadFailureRetainsOpeningUntilReply(t *testing.T) {
	st := newInstrumentedLaterStore()
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true,
	}); err != nil {
		t.Fatal(err)
	}
	svc, hub := newTestService(st, deadlineIdleSession("main"))
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})

	// Simulate handover store read failure during conversation_new settlement; the opening must remain in Pending.
	st.mu.Lock()
	st.failSettingKey[relayfold.HandoversKey] = errors.New("handover store temporarily unreadable")
	st.mu.Unlock()
	res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted request","quote":"latest"}`)})
	if res.IsError {
		t.Fatalf("conversation_new failed: %+v", res)
	}
	childID := startedConvID(t, res.Content[0].Text)

	// Recover the store before the child answers: the retained opening must still wake main.
	st.mu.Lock()
	delete(st.failSettingKey, relayfold.HandoversKey)
	st.mu.Unlock()
	deadlineToolSend(t, svc, childID, `{"id":"main","text":"answer after transient handover read failure"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer after transient handover read failure") {
		t.Fatalf("answer was held after settlement read failure: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
	if h := openOwnerHandover(t, st, "main", childID); h.State != relayfold.HandoverAnswered {
		t.Fatalf("handover did not settle to answered: %+v", h)
	}
}

func TestPreDispatchPrepareFailureDoesNotRetainOpeningOrBlockNextStart(t *testing.T) {
	cases := []struct {
		name string
		err  error
	}{
		{name: "track_spaces_refusal", err: i18n.Err("assistant-health.node_no_track_spaces", i18n.Args{"machine": "server"})},
		{name: "ordinary_prepare_error", err: errors.New("prepare failed before assistant.send")},
		{name: "prepare_rpc_dropped", err: rpc.ErrDropped},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, hub, st := newOwnerReturnService(t)
			hub.failPrepare = tc.err
			first := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
				Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted request","quote":"latest"}`)})
			if !first.IsError {
				t.Fatalf("pre-dispatch failure unexpectedly succeeded: %+v", first)
			}
			hub.mu.Lock()
			startsAfterFailure := hub.starts
			hub.mu.Unlock()
			if startsAfterFailure != 0 {
				t.Fatalf("assistant.send ran %d times during prepare failure", startsAfterFailure)
			}

			// Next quoted start must still correlate its early reply instead of hitting openings != 1.
			hub.failPrepare = nil
			gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
			hub.startGate = gate
			returned := make(chan proto.ToolResult, 1)
			go func() {
				returned <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
					Name: "conversation_new", Arguments: json.RawMessage(`{"text":"second quoted request","quote":"latest"}`)})
			}()
			<-gate.entered
			hub.mu.Lock()
			hub.sessions = append(hub.sessions, deadlineIdleSession("child-1"))
			hub.mu.Unlock()

			answer := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
				Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"early answer after prepare failure"}`)})
			if answer.IsError {
				t.Fatalf("early answer: %s", answer.Content[0].Text)
			}
			if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "early answer after prepare failure") {
				t.Fatalf("ghost opening from pre-dispatch failure blocked early answer: %q", hub.lastSent("main"))
			}
			assertNoMainLater(t, st)
			close(gate.release)
			if res := <-returned; res.IsError {
				t.Fatalf("second start failed: %+v", res)
			}
		})
	}
}

func TestLaterUnquotedPreDispatchFailurePreservesPriorLegacyUncertainOpening(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t)
	// Step 1: an actual uncertain dispatch retains its legacy uncertain opening.
	hub.failStart = context.DeadlineExceeded
	first := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted request","quote":"latest"}`)})
	if !first.IsError {
		t.Fatalf("initial uncertain start unexpectedly succeeded: %+v", first)
	}
	// Step 2: a later unquoted start fails before assistant.send -> must NOT drop the prior uncertain opening.
	hub.failStart = nil
	hub.failPrepare = i18n.Err("assistant-health.node_no_track_spaces", i18n.Args{"machine": "server"})
	second := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"unquoted work that fails before dispatch"}`)})
	if !second.IsError {
		t.Fatalf("pre-dispatch unquoted start unexpectedly succeeded: %+v", second)
	}
	hub.failPrepare = nil
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("legacy-child"))
	hub.mu.Unlock()

	deadlineToolSend(t, svc, "legacy-child", `{"id":"main","text":"answer from first uncertain child"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer from first uncertain child") {
		t.Fatalf("pre-dispatch unquoted failure dropped prior uncertain opening: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
}

func TestPreassignedPreDispatchFailureDoesNotPersistUncertainHandover(t *testing.T) {
	st := newInstrumentedLaterStore()
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true, "launcher": "claude",
	}); err != nil {
		t.Fatal(err)
	}
	hub := &quietTestHub{
		sessions:    []proto.Session{deadlineIdleSession("main")},
		launchers:   []proto.Launcher{{Name: "claude", Agent: "claude", Source: "builtin"}},
		failPrepare: i18n.Err("assistant-health.node_no_track_spaces", i18n.Args{"machine": "server"}),
	}
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
	devs := &startSessionDevices{hub: hub}
	svc := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Devices: devs,
		Modules: []modapi.Module{},
	})

	res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted claude request","quote":"latest"}`)})
	if !res.IsError {
		t.Fatalf("preassigned pre-dispatch failure unexpectedly succeeded: %+v", res)
	}
	var book map[string]relayfold.Handover
	if ok, err := st.Setting(t.Context(), relayfold.HandoversKey, &book); err != nil {
		t.Fatal(err)
	} else if ok && len(book) > 0 {
		t.Fatalf("pre-dispatch failure persisted ghost preassigned handover: %+v", book)
	}
	// Confirm this node/launcher configuration genuinely uses preassigned new_session_id when prepare succeeds.
	hub.failPrepare = nil
	okRes := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted claude request","quote":"latest"}`)})
	if okRes.IsError {
		t.Fatalf("follow-up preassigned start failed: %+v", okRes)
	}
	if hub.lastNewSessionID == "" {
		t.Fatal("expected native claude start to use preassigned new_session_id")
	}
}

func TestPostOriginPreReleaseAnswerWakesMain(t *testing.T) {
	base := newInstrumentedLaterStore()
	if err := base.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true,
	}); err != nil {
		t.Fatal(err)
	}
	gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
	st := &halfStartedStore{instrumentedLaterStore: base, spaceGate: gate}
	svc, hub := newTestService(st, deadlineIdleSession("main"), deadlineIdleSession("other-child"))
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})

	returned := make(chan proto.ToolResult, 1)
	go func() {
		returned <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted request","quote":"latest"}`)})
	}()
	<-gate.entered
	// noteOrigin has already persisted by:"start" for child-1 and released origins.Book.mu, while
	// startConversationOn is paused in noteConversationSpaces (startingAssistants.Begin is still active and
	// toolConversationNew has not reached SettledForget).
	var raw map[string]struct {
		By string `json:"by"`
	}
	if ok, err := base.Setting(t.Context(), origins.Key, &raw); err != nil || !ok || raw["child-1"].By != "start" {
		close(gate.release)
		t.Fatalf("expected child-1 start-authored origin before release, got ok=%v err=%v raw=%+v", ok, err, raw)
	}

	sibling := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "other-child",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"unrelated sibling note","wake":false}`)})
	if sibling.IsError || len(sibling.Content) == 0 || !strings.Contains(sibling.Content[0].Text, "Kept for") {
		close(gate.release)
		t.Fatalf("unrelated sibling was blocked during post-origin window: %+v", sibling)
	}
	base.mu.Lock()
	base.items = map[int64]db.RelayLaterRow{}
	base.mu.Unlock()

	quiet := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"quiet answer after origin","wake":false}`)})
	if !quiet.IsError || len(quiet.Content) == 0 || !strings.Contains(quiet.Content[0].Text, "owner's request") {
		close(gate.release)
		t.Fatalf("post-origin quiet answer bypassed open handover: %+v", quiet)
	}

	answer := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"waking answer after origin"}`)})
	if answer.IsError {
		close(gate.release)
		t.Fatalf("post-origin waking answer failed: %+v", answer)
	}
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "waking answer after origin") {
		close(gate.release)
		t.Fatalf("post-origin answer was deferred instead of waking main: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, base)

	close(gate.release)
	res := <-returned
	if res.IsError {
		t.Fatalf("conversation_new failed: %+v", res)
	}
	if h := openOwnerHandover(t, base, "main", "child-1"); h.State != relayfold.HandoverAnswered {
		t.Fatalf("post-origin answer did not settle handover to answered: %+v", h)
	}
}

func TestPostReleasePreSettlementAnswerWakesMain(t *testing.T) {
	base := newInstrumentedLaterStore()
	if err := base.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true,
	}); err != nil {
		t.Fatal(err)
	}
	gate := &startGate{entered: make(chan struct{}), release: make(chan struct{})}
	st := &halfStartedStore{instrumentedLaterStore: base, bindGate: gate}
	svc, hub := newTestService(st, deadlineIdleSession("main"), deadlineIdleSession("other-child"))
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})

	// Spill payload enters BindSystemEventLaunch after startConversationOn returns (so startingAssistants.Begin has
	// already released) and before toolConversationNew reaches SettledForget.
	big, _ := json.Marshal(map[string]any{"text": strings.Repeat("quoted opening ", 1200), "quote": "latest"})
	returned := make(chan proto.ToolResult, 1)
	go func() {
		returned <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: big})
	}()
	<-gate.entered

	sibling := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "other-child",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"unrelated sibling note","wake":false}`)})
	if sibling.IsError || len(sibling.Content) == 0 || !strings.Contains(sibling.Content[0].Text, "Kept for") {
		close(gate.release)
		t.Fatalf("unrelated sibling was blocked during post-release window: %+v", sibling)
	}
	base.mu.Lock()
	base.items = map[int64]db.RelayLaterRow{}
	base.mu.Unlock()

	quiet := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"quiet answer after release","wake":false}`)})
	if !quiet.IsError || len(quiet.Content) == 0 || !strings.Contains(quiet.Content[0].Text, "owner's request") {
		close(gate.release)
		t.Fatalf("post-release quiet answer bypassed open handover: %+v", quiet)
	}

	answer := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "child-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"waking answer after release"}`)})
	if answer.IsError {
		close(gate.release)
		t.Fatalf("post-release waking answer failed: %+v", answer)
	}
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "waking answer after release") {
		close(gate.release)
		t.Fatalf("post-release answer was deferred instead of waking main: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, base)

	close(gate.release)
	res := <-returned
	if res.IsError {
		t.Fatalf("conversation_new failed: %+v", res)
	}
	if h := openOwnerHandover(t, base, "main", "child-1"); h.State != relayfold.HandoverAnswered {
		t.Fatalf("post-release answer did not settle handover to answered: %+v", h)
	}
}

func TestConcurrentInFlightSiblingIsNotMisboundDuringLegacyRecovery(t *testing.T) {
	svc, hub, st := newOwnerReturnService(t, "other")
	quotedEntered := make(chan struct{})
	quotedRelease := make(chan struct{})
	siblingEntered := make(chan struct{})
	siblingRelease := make(chan struct{})

	hub.startHook = func(text string) (string, error) {
		if strings.Contains(text, "quoted legacy request") {
			close(quotedEntered)
			<-quotedRelease
			return "", context.DeadlineExceeded
		}
		if strings.Contains(text, "concurrent sibling work") {
			hub.mu.Lock()
			hub.sessions = append(hub.sessions, deadlineIdleSession("sibling-1"))
			hub.mu.Unlock()
			close(siblingEntered)
			<-siblingRelease
			return "sibling-1", nil
		}
		return "", nil
	}

	// Step 1: main begins a quoted legacy start (takes clean baseline [main, other]) and blocks in assistant.send.
	quotedDone := make(chan proto.ToolResult, 1)
	go func() {
		quotedDone <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted legacy request","quote":"latest"}`)})
	}()
	<-quotedEntered

	// Step 2: while main's start is in flight, an unrelated sibling starts on the same machine and appears in the
	// session list before assistant.send returns (so it has no start-authored origin yet).
	siblingDone := make(chan proto.ToolResult, 1)
	go func() {
		siblingDone <- svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "other",
			Name: "conversation_new", Arguments: json.RawMessage(`{"text":"concurrent sibling work"}`)})
	}()
	<-siblingEntered

	// Step 3: main's quoted start fails uncertainly while sibling's start is still in flight.
	close(quotedRelease)
	if res := <-quotedDone; !res.IsError {
		close(siblingRelease)
		t.Fatalf("quoted legacy start unexpectedly succeeded: %+v", res)
	}
	// The sibling must NOT have been misbound to main's handover.
	if h, found := findOwnerHandover(st, "main", "sibling-1"); found {
		close(siblingRelease)
		t.Fatalf("recovery misbound main's handover to in-flight sibling: %+v", h)
	}

	// Step 4: sibling finishes its start (recording by:"start") and sends a routine quiet note to main; it must not
	// be rejected with ErrOpenHandover.
	close(siblingRelease)
	if res := <-siblingDone; res.IsError {
		t.Fatalf("sibling start failed: %+v", res)
	}
	quiet := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "sibling-1",
		Name: "conversation_send", Arguments: json.RawMessage(`{"id":"main","text":"sibling routine quiet note","wake":false}`)})
	if quiet.IsError || len(quiet.Content) == 0 || !strings.Contains(quiet.Content[0].Text, "Kept for") {
		t.Fatalf("sibling quiet send was rejected by misbound handover: %+v", quiet)
	}
	st.mu.Lock()
	st.items = map[int64]db.RelayLaterRow{}
	st.mu.Unlock()

	// Step 5: the actual older child later appears and answers main; the deferred legacy uncertain opening still
	// correlates it and wakes main immediately.
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession("actual-child"))
	hub.mu.Unlock()
	deadlineToolSend(t, svc, "actual-child", `{"id":"main","text":"answer from actual older child"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer from actual older child") {
		t.Fatalf("actual older child's answer was held: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)
	if h := openOwnerHandover(t, st, "main", "actual-child"); h.State != relayfold.HandoverAnswered {
		t.Fatalf("actual older child did not settle handover: %+v", h)
	}
}

func TestOlderUnresolvedOpeningDoesNotClaimNewerSettledUncertainChild(t *testing.T) {
	st := newInstrumentedLaterStore()
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true, "launcher": "claude",
	}); err != nil {
		t.Fatal(err)
	}
	hub := &quietTestHub{
		sessions:  []proto.Session{deadlineIdleSession("main")},
		launchers: []proto.Launcher{{Name: "claude", Agent: "claude", Source: "builtin"}},
	}
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
	devs := &startSessionDevices{hub: hub, noStartSessionID: true}
	svc := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Devices: devs,
		Modules: []modapi.Module{},
	})

	// Step 1: an older legacy uncertain quoted start fails uncertainly with no child yet visible,
	// leaving an unresolved legacy opening in Pending.
	hub.failStart = context.DeadlineExceeded
	olderRes := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"older quoted legacy request","quote":"latest"}`)})
	if !olderRes.IsError {
		t.Fatalf("older legacy start unexpectedly succeeded: %+v", olderRes)
	}

	// Step 2: a newer preassigned quoted start also fails uncertainly, settling into b.M
	// as HandoverQueued/HandoverStartUncertain with no start-authored origin (so CompletedStart remains false).
	devs.noStartSessionID = false
	newerRes := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"newer quoted preassigned request","quote":"latest"}`)})
	if !newerRes.IsError {
		t.Fatalf("newer preassigned start unexpectedly succeeded: %+v", newerRes)
	}

	var before map[string]relayfold.Handover
	if _, err := st.Setting(t.Context(), relayfold.HandoversKey, &before); err != nil {
		t.Fatal(err)
	}
	if len(before) != 1 {
		t.Fatalf("expected 1 persisted uncertain handover before reply, got %d: %+v", len(before), before)
	}
	var newerID, actualID string
	for id, h := range before {
		newerID, actualID = id, h.To
	}
	if actualID == "" {
		t.Fatalf("newer uncertain handover missing preassigned recipient: %+v", before[newerID])
	}

	// Step 3: actualID sends its first answer back to main. It must claim newerID, NOT bind and answer the older opening.
	hub.failStart = nil
	hub.mu.Lock()
	hub.sessions = append(hub.sessions, deadlineIdleSession(actualID))
	hub.mu.Unlock()
	deadlineToolSend(t, svc, actualID, `{"id":"main","text":"answer for newer preassigned request"}`)
	if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "answer for newer preassigned request") {
		t.Fatalf("newer child answer did not wake main: %q", hub.lastSent("main"))
	}
	assertNoMainLater(t, st)

	var after map[string]relayfold.Handover
	if _, err := st.Setting(t.Context(), relayfold.HandoversKey, &after); err != nil {
		t.Fatal(err)
	}
	if len(after) != 1 {
		t.Fatalf("older opening wrongly claimed and persisted for newer child: %+v", after)
	}
	if got := after[newerID]; got.State != relayfold.HandoverAnswered {
		t.Fatalf("newer handover %s state = %q, want answered (all=%+v)", newerID, got.State, after)
	}
}

type durableDeletionTestStore struct {
	*instrumentedLaterStore
}

func (s *durableDeletionTestStore) PutConversationDeletion(context.Context, string, string, json.RawMessage) error {
	return nil
}
func (s *durableDeletionTestStore) ConversationDeletion(context.Context, string, string) (json.RawMessage, bool, error) {
	return nil, false, nil
}
func (s *durableDeletionTestStore) ConversationDeletedID(context.Context, string) (bool, error) {
	return false, nil
}

func TestLegacyUncertainRecoveryIgnoresNonAssistantSubagentAndDeletedRows(t *testing.T) {
	deletedRow := proto.Session{
		SessionID: "deleted-asst",
		MachineID: "server",
		Assistant: true,
		Status:    proto.StatusIdle,
		Hierarchy: &proto.SessionHierarchy{Deleted: true},
	}
	agentIntroRow := proto.Session{
		SessionID: "agent-intro-asst",
		MachineID: "server",
		Assistant: true,
		Status:    proto.StatusIdle,
	}
	agentIntroRow.SetAgentIntroduced(true)

	for _, tc := range []struct {
		name               string
		row                proto.Session
		seedHubDeleted     bool
		failDeletionLedger bool
	}{
		{
			name: "coding_agent_row",
			row:  proto.Session{SessionID: "coding-agent-1", MachineID: "server", Assistant: false, Cwd: "/code/repo", Status: proto.StatusWorking},
		},
		{
			name: "terminal_pane_row",
			row:  proto.Session{SessionID: "terminal-1", MachineID: "server", Assistant: false, PaneID: "%3", Cwd: "/code/repo", Status: proto.StatusWorking},
		},
		{
			name: "subagent_row",
			row:  proto.Session{SessionID: "subagent-1", MachineID: "server", Assistant: true, IsSubagent: true, Status: proto.StatusWorking},
		},
		{
			name: "agent_introduced_row",
			row:  agentIntroRow,
		},
		{
			name: "deleted_row",
			row:  deletedRow,
		},
		{
			name:           "hub_deleted_raw_node_row",
			row:            proto.Session{SessionID: "hub-deleted-raw-asst", MachineID: "server", Assistant: false, Cwd: "/home/test/.persona/assistant", Status: proto.StatusIdle},
			seedHubDeleted: true,
		},
		{
			name:               "raw_node_row_deletion_ledger_unreadable",
			row:                proto.Session{SessionID: "raw-deleted-asst", MachineID: "server", Assistant: false, Cwd: "/home/test/.persona/assistant", Status: proto.StatusIdle},
			failDeletionLedger: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var (
				svc *assistant.Service
				hub *quietTestHub
				st  *instrumentedLaterStore
			)
			if tc.failDeletionLedger {
				st = newInstrumentedLaterStore()
				if err := st.PutSetting(t.Context(), "assistant", map[string]any{
					"machine_id": "server", "main": "main", "main_background_holds_turn": true,
				}); err != nil {
					t.Fatal(err)
				}
				svc, hub = newTestService(&durableDeletionTestStore{instrumentedLaterStore: st}, deadlineIdleSession("main"))
				hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
					Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
				st.mu.Lock()
				st.failSettingKey[db.ConversationDeletionsKey] = errors.New("deletion ledger unavailable")
				st.mu.Unlock()
			} else {
				svc, hub, st = newOwnerReturnService(t)
				if tc.seedHubDeleted {
					if err := st.PutSetting(t.Context(), db.ConversationDeletionsKey, map[string]any{
						`["server","` + tc.row.SessionID + `"]`: map[string]any{
							"machine_id": "server",
							"session_id": tc.row.SessionID,
						},
					}); err != nil {
						t.Fatal(err)
					}
				}
			}
			hookCalled := false
			hub.startHook = func(text string) (string, error) {
				if strings.Contains(text, "quoted legacy with noise") {
					hookCalled = true
					// A single unrelated non-assistant/subagent/deleted row is the only new row when the start fails uncertainly.
					hub.mu.Lock()
					hub.sessions = append(hub.sessions, tc.row)
					hub.mu.Unlock()
					return "", context.DeadlineExceeded
				}
				return "", nil
			}

			res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
				Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted legacy with noise","quote":"latest"}`)})
			if !res.IsError {
				t.Fatalf("legacy start unexpectedly succeeded: %+v", res)
			}
			if !hookCalled {
				t.Fatalf("startHook was not reached: res=%+v", res)
			}

			var book map[string]relayfold.Handover
			if _, err := st.Setting(t.Context(), relayfold.HandoversKey, &book); err != nil {
				t.Fatal(err)
			}
			if len(book) != 0 {
				t.Fatalf("recovery misbound %s (%q) into handovers: %+v", tc.name, tc.row.SessionID, book)
			}

			if tc.failDeletionLedger {
				st.mu.Lock()
				delete(st.failSettingKey, db.ConversationDeletionsKey)
				st.mu.Unlock()
			}

			// Once the real assistant child appears and answers, it must still correlate and wake main immediately.
			hub.mu.Lock()
			hub.sessions = append(hub.sessions, deadlineIdleSession("real-child"))
			hub.mu.Unlock()
			deadlineToolSend(t, svc, "real-child", `{"id":"main","text":"real child answer after noise"}`)
			if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "real child answer after noise") {
				t.Fatalf("real child answer was held: %q", hub.lastSent("main"))
			}
			assertNoMainLater(t, st)
			if h := openOwnerHandover(t, st, "main", "real-child"); h.State != relayfold.HandoverAnswered {
				t.Fatalf("real child did not settle handover to answered: %+v", h)
			}
		})
	}
}

func TestConversationNewSkipsLauncherDiscoveryWithoutOpeningHandover(t *testing.T) {
	st := newInstrumentedLaterStore()
	if err := st.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "main", "main_background_holds_turn": true, "launcher": "claude",
	}); err != nil {
		t.Fatal(err)
	}
	hub := &quietTestHub{
		sessions:  []proto.Session{deadlineIdleSession("main"), deadlineIdleSession("ordinary")},
		launchers: []proto.Launcher{{Name: "claude", Agent: "claude", Source: "builtin"}},
	}
	hub.setItems("main", proto.Item{ID: "owner-1", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-1", TS: time.Now().UTC()})
	hub.setItems("ordinary", proto.Item{ID: "owner-2", Seq: 1, Role: "user", Kind: proto.KindText,
		Text: ownerReturnWords, ClientMsgID: "owner-2", TS: time.Now().UTC()})
	devs := &startSessionDevices{hub: hub}
	svc := assistant.New(assistant.Options{
		Hub:     hub,
		Store:   func() assistant.Store { return st },
		Devices: devs,
		Modules: []modapi.Module{},
	})

	// 1. Unquoted conversation_new from main must not invoke launchers.list for preassignment discovery.
	res := svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"unquoted start"}`)})
	if res.IsError {
		t.Fatalf("unquoted conversation_new failed: %+v", res)
	}
	if hub.launchersCalls != 0 {
		t.Fatalf("unquoted conversation_new triggered launchers.list %d time(s), want 0", hub.launchersCalls)
	}

	// 2. Task conversation_new with quote must not invoke launchers.list for preassignment discovery.
	res = svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted task start","quote":"latest","task":true}`)})
	if res.IsError {
		t.Fatalf("quoted task conversation_new failed: %+v", res)
	}
	if hub.launchersCalls != 0 {
		t.Fatalf("quoted task conversation_new triggered launchers.list %d time(s), want 0", hub.launchersCalls)
	}

	// 3. Quoted non-task conversation_new from an ordinary (non-main, non-leader) conversation creates no handover
	// and must also skip launchers.list.
	res = svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "ordinary",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"ordinary quoted start","quote":"latest"}`)})
	if res.IsError {
		t.Fatalf("ordinary quoted conversation_new failed: %+v", res)
	}
	if hub.launchersCalls != 0 {
		t.Fatalf("ordinary quoted conversation_new triggered launchers.list %d time(s), want 0", hub.launchersCalls)
	}

	// 4. Positive control: quoted non-task conversation_new from main checks launcher support and preassigns an ID.
	res = svc.Tool(t.Context(), assistant.ToolCall{MachineID: "server", SessionID: "main",
		Name: "conversation_new", Arguments: json.RawMessage(`{"text":"quoted main start","quote":"latest"}`)})
	if res.IsError {
		t.Fatalf("quoted main conversation_new failed: %+v", res)
	}
	if hub.launchersCalls == 0 || hub.lastNewSessionID == "" {
		t.Fatalf("quoted main start did not preassign via launcher check: launchersCalls=%d newSessionID=%q",
			hub.launchersCalls, hub.lastNewSessionID)
	}
}

func startedConvID(t *testing.T, text string) string {
	t.Helper()
	const prefix = "Started conversation "
	rest, ok := strings.CutPrefix(text, prefix)
	if !ok {
		t.Fatalf("unexpected conversation_new result %q", text)
	}
	id, _, ok := strings.Cut(rest, ";")
	if !ok || id == "" {
		t.Fatalf("no conversation id in %q", text)
	}
	return id
}
