package sessionops_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestQueueInternalCapabilityAndLegacyManagerProjection(t *testing.T) {
	eachMode(t, func(t *testing.T, n *testNode) {
		rt := n.connect(plugin{id: "queueproj", caps: map[string]bool{"queue_edit": true, "queue_send_now": true}})
		const id = "queue-internal-session"
		const secret = "SUPERVISION_NATIVE_PROMPT_MUST_NOT_REACH_CAPABLE_MANAGERS"
		hiddenText := prompts.RelayMessageText(secret, &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-queue-internal")
		row := proto.Session{SessionID: id, Agent: rt.id, Status: proto.StatusWorking, Cwd: "/w", Queued: []string{"A", hiddenText}}
		rt.tell("runtime.sessions", map[string]any{"sessions": []proto.Session{row}})
		n.untilRow("runtime queue snapshot", id, func(session proto.Session) bool {
			return session.QueuedInternal() == 2 || len(session.Queued) >= 2
		})

		list := func() (proto.Session, string) {
			t.Helper()
			got := n.call("sessions.list", map[string]any{})
			if got.result == "" {
				t.Fatalf("sessions.list: %+v", got)
			}
			var reply struct {
				Sessions []proto.Session `json:"sessions"`
			}
			if err := json.Unmarshal([]byte(got.result), &reply); err != nil {
				t.Fatal(err)
			}
			for _, session := range reply.Sessions {
				if session.SessionID == id {
					return session, got.result
				}
			}
			t.Fatalf("session %s missing from %s", id, got.result)
			return proto.Session{}, ""
		}

		// The configure sent by eachMode does not name queued_internal_v1: this is the old-Manager path.
		legacy, _ := list()
		if len(legacy.Queued) != 2 || legacy.Queued[0] != "A" || legacy.Queued[1] == secret ||
			legacy.QueuedInternal() != 0 || !proto.HasQueuedInput(legacy) {
			t.Fatalf("legacy row queued=%q internal=%d", legacy.Queued, legacy.QueuedInternal())
		}

		// Production handshake order: info names the capability, then the full machine configure has no features,
		// followed by the owner-lines-only configure. Neither configure may clear queued_internal_v1.
		n.must("node.info", map[string]any{"manager_features": []string{nodeproto.QueuedInternal}})
		n.must("node.configure", map[string]any{"machine_id": "box"})
		n.must("node.configure", map[string]any{"manager_features": []string{assistantwire.ManagerFeatureOwnerLines}})
		capable, raw := list()
		if len(capable.Queued) != 1 || capable.Queued[0] != "A" || capable.QueuedInternal() != 1 ||
			!proto.HasQueuedInput(capable) || strings.Contains(raw, secret) {
			t.Fatalf("production-order row queued=%q internal=%d raw contains secret=%v", capable.Queued, capable.QueuedInternal(), strings.Contains(raw, secret))
		}

		edit := n.ask("session.queue.edit", id, map[string]any{"keep": []int{0}, "expected_queue": []string{"A"}})
		if edit.code != "" {
			t.Fatalf("mixed queue edit rejected after production handshake: %+v", edit)
		}
		sendNow := n.ask("session.queue.send_now", id, nil)
		if sendNow.code != "" {
			t.Fatalf("mixed queue send-now rejected after production handshake: %+v", sendNow)
		}
		if len(rt.asked("session.queue.edit")) != 1 || len(rt.asked("session.queue.send_now")) != 1 {
			t.Fatalf("runtime calls edit=%v send-now=%v", rt.asked("session.queue.edit"), rt.asked("session.queue.send_now"))
		}

		// Only a later node.info from an older Manager downgrades the projection; configure calls leave this alone.
		n.must("node.info", map[string]any{})
		n.must("node.configure", map[string]any{"machine_id": "box"})
		rolledBack, _ := list()
		if len(rolledBack.Queued) != 2 || rolledBack.QueuedInternal() != 0 || !proto.HasQueuedInput(rolledBack) {
			t.Fatalf("rolled-back manager row queued=%q internal=%d", rolledBack.Queued, rolledBack.QueuedInternal())
		}
	})
}
