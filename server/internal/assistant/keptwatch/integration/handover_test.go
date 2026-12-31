package integration_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/conversation/origins"
	"github.com/nwverse/persona/server/internal/assistant/keptwatch"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestHandoverAnswerBypassesExhaustedFanoutCap(t *testing.T) {
	oldWindow := keptwatch.Window
	keptwatch.Window = 10 * time.Minute
	t.Cleanup(func() { keptwatch.Window = oldWindow })

	for _, tc := range []struct {
		name  string
		state string
		tried bool
	}{
		{name: "delivered", state: relayfold.HandoverDelivered},
		{name: "in doubt", state: relayfold.HandoverQueued, tried: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now().UTC()
			st := newInstrumentedLaterStore()
			sessions := []string{"main", "lead", "lead-2", "lead-3", "lead-4", "new-a", "new-b"}
			specs := make([]proto.Session, 0, len(sessions))
			for _, id := range sessions {
				specs = append(specs, deadlineIdleSession(id))
			}
			svc, hub := newTestService(st, specs...)

			h := relayfold.Handover{ID: "request", From: "main", To: "lead", State: tc.state, At: now}
			if err := st.PutSetting(t.Context(), relayfold.HandoversKey, map[string]relayfold.Handover{h.ID: h}); err != nil {
				t.Fatal(err)
			}
			type message = db.RelayMessage[struct{}, struct{}]
			queue := map[string][]message{}
			if tc.tried {
				queue["lead"] = []message{{From: "main", At: now, Handover: h.ID, TriedAt: now}}
			}
			if err := st.PutSetting(t.Context(), testRelaySettingKey, map[string]any{"Queue": queue}); err != nil {
				t.Fatal(err)
			}

			for _, target := range []string{"lead-2", "lead-3", "lead-4"} {
				deadlineToolSend(t, svc, "lead", `{"id":"`+target+`","text":"wake","wake":true}`)
			}
			before := len(deadlineFanoutWaits(t, st))
			deadlineToolSend(t, svc, "lead", `{"id":"new-a","text":"cap check","wake":true}`)
			if len(deadlineFanoutWaits(t, st)) != before+1 {
				t.Fatalf("ordinary target did not hit the fanout cap")
			}
			capRows := st.itemsForConv("new-a")
			if len(capRows) != 1 || !capRows[0].DeferredWake {
				t.Fatalf("cap target was not persisted as DeferredWake: %+v", capRows)
			}

			answerWaits := len(deadlineFanoutWaits(t, st))
			deadlineToolSend(t, svc, "lead", `{"id":"main","text":"the answer"}`)
			if len(deadlineFanoutWaits(t, st)) != answerWaits {
				t.Fatalf("hand-over answer added a fanout wait")
			}
			rows := st.itemsForConv("main")
			if len(rows) != 0 || hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "the answer") {
				t.Fatalf("answer was not delivered immediately: rows=%+v sent=%q", rows, hub.lastSent("main"))
			}
			var book map[string]relayfold.Handover
			if _, err := st.Setting(t.Context(), relayfold.HandoversKey, &book); err != nil {
				t.Fatal(err)
			}
			if got := book[h.ID]; tc.tried && (got.State != relayfold.HandoverQueued || got.AnswerAt.IsZero()) ||
				!tc.tried && got.State != relayfold.HandoverAnswered {
				t.Fatalf("handover not answered: %+v", got)
			}

			before = len(deadlineFanoutWaits(t, st))
			deadlineToolSend(t, svc, "lead", `{"id":"new-b","text":"still capped","wake":true}`)
			if len(deadlineFanoutWaits(t, st)) != before+1 {
				t.Fatalf("fanout exemption leaked after handover closed")
			}
		})
	}
}

func TestHandoverQuietReply(t *testing.T) {
	now := time.Now().UTC()
	for _, tc := range []struct {
		name, state                               string
		expired, tried, queuedAnswer, aside, open bool
	}{
		{name: "delivered", state: relayfold.HandoverDelivered, open: true},
		{name: "side chat to source", state: relayfold.HandoverDelivered, aside: true, open: true},
		{name: "in doubt", state: relayfold.HandoverQueued, tried: true, open: true},
		{name: "no hand-over"},
		{name: "expired", state: relayfold.HandoverDelivered, expired: true},
		{name: "not delivered", state: relayfold.HandoverNotDelivered},
		{name: "untried", state: relayfold.HandoverQueued},
		{name: "answer queued", state: relayfold.HandoverDelivered, queuedAnswer: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := newInstrumentedLaterStore()
			h := relayfold.Handover{ID: "request", From: "main", To: "lead", State: tc.state, At: now}
			if tc.aside {
				st.seedRawSetting(origins.Key, []byte(`{"lead":{"machine_id":"server","origin":"aside","ref":"main","by":"start"}}`))
			}
			if tc.expired {
				h.At = now.Add(-relayfold.HandoverMemory - time.Second)
			}
			if tc.state != "" {
				if err := st.PutSetting(t.Context(), relayfold.HandoversKey, map[string]relayfold.Handover{h.ID: h}); err != nil {
					t.Fatal(err)
				}
			}
			type message = db.RelayMessage[struct{}, struct{}]
			queue := map[string][]message{}
			if tc.state == relayfold.HandoverQueued {
				m := message{From: h.From, At: now, Handover: h.ID}
				if tc.tried {
					m.TriedAt = now
				}
				queue[h.To] = []message{m}
			}
			if tc.queuedAnswer {
				queue[h.From] = []message{{From: h.To, At: now, Answers: h.ID}}
			}
			// A refused send must not mark this child as having reported to its parent.
			if err := st.PutSetting(t.Context(), testRelaySettingKey, map[string]any{
				"queue": queue, "spawned": map[string]any{"lead": map[string]any{"parent": "main", "at": now}},
			}); err != nil {
				t.Fatal(err)
			}
			svc, hub := newTestService(st, deadlineIdleSession("main"), deadlineIdleSession("lead"))
			read := func() relayfold.Handover {
				var book map[string]relayfold.Handover
				if _, err := st.Setting(t.Context(), relayfold.HandoversKey, &book); err != nil {
					t.Fatal(err)
				}
				return book[h.ID]
			}
			if tc.open {
				for _, opts := range []string{`"wake":false`, `"wake_by":"1h"`, `"wake":false,"wake_by":"1h"`} {
					res := svc.Tool(t.Context(), assistant.ToolCall{
						MachineID: "server", SessionID: "lead", Name: "conversation_send",
						Arguments: json.RawMessage(`{"id":"main","text":"the answer",` + opts + `}`),
					})
					if !res.IsError || len(res.Content) == 0 {
						t.Fatalf("%s accepted: %+v", opts, res)
					}
					for _, hint := range []string{"owner's request", "wake: false", "wake_by", "FYI"} {
						if !strings.Contains(res.Content[0].Text, hint) {
							t.Fatalf("%s missing %q in %q", opts, hint, res.Content[0].Text)
						}
					}
					st.mu.Lock()
					appends, writes, revisions := st.appendCalls, st.relaySettingWrites, st.revs[relayfold.HandoversKey]
					st.mu.Unlock()
					if appends != 0 || writes != 1 || revisions != 1 || len(deadlineFanoutWaits(t, st)) != 0 || hubSendCount(hub, "main") != 0 || read() != h {
						t.Fatalf("%s changed state: appends=%d relay writes=%d hand-over revision=%d record=%+v", opts, appends, writes, revisions, read())
					}
				}
				deadlineToolSend(t, svc, "lead", `{"id":"main","text":"the answer"}`)
				if hubSendCount(hub, "main") != 1 || !hubSentContains(hub, "main", "the answer") {
					t.Fatalf("expected one immediate answer, got %q", hub.lastSent("main"))
				}
				got := read()
				if tc.tried {
					if got.State != relayfold.HandoverQueued || got.AnswerAt.IsZero() {
						t.Fatalf("missing provisional answer: %+v", got)
					}
				} else if got.State != relayfold.HandoverAnswered {
					t.Fatalf("retry did not answer: %+v", got)
				}
			}
			before := hubSendCount(hub, "main")
			deadlineToolSend(t, svc, "lead", `{"id":"main","text":"FYI","wake":false}`)
			rows := st.itemsForConv("main")
			if len(rows) != 1 || !strings.Contains(string(rows[0].Payload), `"no_wake":true`) || hubSendCount(hub, "main") != before {
				t.Fatalf("expected one quiet FYI: %+v", rows)
			}
		})
	}
}

func TestHandoverDoesNotRevealInaccessibleRequest(t *testing.T) {
	target := deadlineIdleSession("main")
	target.Space = assistant.SpaceHealth // The test service has no Health module.
	send := func(open bool) string {
		st := newInstrumentedLaterStore()
		if open {
			h := relayfold.Handover{ID: "request", From: "main", To: "lead", State: relayfold.HandoverDelivered, At: time.Now().UTC()}
			if err := st.PutSetting(t.Context(), relayfold.HandoversKey, map[string]relayfold.Handover{h.ID: h}); err != nil {
				t.Fatal(err)
			}
		}
		svc, _ := newTestService(st, target, deadlineIdleSession("lead"))
		res := svc.Tool(t.Context(), assistant.ToolCall{
			MachineID: "server", SessionID: "lead", Name: "conversation_send",
			Arguments: json.RawMessage(`{"id":"main","text":"FYI","wake":false}`),
		})
		if !res.IsError || len(res.Content) == 0 {
			t.Fatalf("expected access refusal, got %+v", res)
		}
		return res.Content[0].Text
	}
	if without, with := send(false), send(true); without != with {
		t.Fatalf("refusal disclosed the hand-over: %q vs %q", without, with)
	}
}
