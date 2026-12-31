//go:build !node_shard || node_codex

package node

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/node/codexqueue"
	"github.com/nwverse/persona/server/internal/node/sessionexec/panes"
	"github.com/nwverse/persona/server/internal/node/transcriptindex"
	"github.com/nwverse/persona/server/internal/proto"
)

// queuedEntryFixture is one app-server queue entry as the fake Codex wire sends it.
func queuedEntryFixture(id, text string) map[string]any {
	return map[string]any{"id": id, "input": []map[string]any{{"type": "text", "text": text}}}
}

// How one entry of the queue is found, steered and removed is codexqueue's (act_test.go). Here: which turn it may join.

func TestCodexSendNowRefusesWhenTurnJustEndedWithoutStartingOne(t *testing.T) {
	n := remoteTestNode(t)
	home := t.TempDir()
	f, c := connectRemoteFixture(t, n, home, "one", remoteRaw)
	id := n.registerCodex(home, remoteRaw, "")
	changeThread(c, func(t *remoteThread) { t.status, t.turn, t.ended = proto.StatusDone, "", "ended-turn" })
	f.mu.Lock()
	f.response = func(method string, _ map[string]any) (any, bool) {
		return map[string]any{"data": []any{queuedEntryFixture("q1", "queued while it worked")}}, method == "thread/queue/list"
	}
	f.mu.Unlock()
	if err := n.sendCodexQueuedNow(t.Context(), id); rpcCode(err) != "send_now_unsupported" {
		t.Fatalf("a queue Send now with no active turn = %v, want send_now_unsupported", err)
	}
	if got := f.count("turn/steer") + f.count("turn/start") + f.count("thread/queue/start") + f.count("thread/queue/delete"); got != 0 {
		t.Fatalf("ended turn must not steer/start/delete, calls=%d", got)
	}
}

// The same words typed in the user's own terminal ran, not the queued message: its first Send now still sends it.
func TestCodexSendNowSendsWhatOnlyLooksDelivered(t *testing.T) {
	entry := queuedEntryFixture("q1", "a b")
	entry["clientUserMessageId"] = "sent-a-b"
	n, f := workingCodexQueue(t, entry)
	n.echoes.Expect(transcriptindex.EchoRecord{SessionID: f.id, ClientMsgID: "sent-a-b", Text: "a b", SentAt: time.Now(), In: transcriptindex.EchoInTranscript})
	n.echoes.Match(f.id, transcriptindex.EchoInTranscript, []proto.Item{{ID: "typed#0", Seq: 1, TS: time.Now(), Role: "user", Kind: proto.KindText, Text: "ab"}})
	if rec, _ := n.echoes.Record(f.id, "sent-a-b"); rec.Line != "typed" || !rec.Consumed.IsZero() {
		t.Fatalf("the typed words were not taken for the message's line: %+v", rec)
	}
	if err := n.sendCodexQueuedNow(context.WithValue(t.Context(), queueRevisionKey{}, terminalRevision("q1")), f.id); err != nil {
		t.Fatal(err)
	}
	if _, deleted, _, steers, _ := f.Snapshot(); len(steers) != 1 || inputText(steers[0]) != "a b" || !slices.Equal(deleted, []string{"q1"}) {
		t.Fatalf("steers %v, deleted %v, want the message sent once and then taken off", steers, deleted)
	}
}

// An entry whose removal was not confirmed is only removed by the next Send now, with or without a message id of
// Persona's, also after its queue was listed again; a restarted node goes by the mark on the message's echo.
func TestCodexSendNowRetryOnlyRemoves(t *testing.T) {
	for _, kind := range []string{"typed in Codex", "sent by Persona", "after a restart"} {
		t.Run(kind, func(t *testing.T) {
			entry := queuedEntryFixture("q1", "once")
			if kind != "typed in Codex" {
				entry["clientUserMessageId"] = "sent-once"
			}
			n, f := workingCodexQueue(t, entry)
			n.echoes.Expect(transcriptindex.EchoRecord{SessionID: f.id, ClientMsgID: "sent-once", Text: "once", SentAt: time.Now()})
			click := func() error {
				return n.sendCodexQueuedNow(context.WithValue(t.Context(), queueRevisionKey{}, terminalRevision("q1")), f.id)
			}
			f.DeleteFail = "busy"
			if err := click(); rpcCode(err) != "send_now_in_doubt" {
				t.Fatalf("an unconfirmed removal = %v, want send_now_in_doubt", err)
			}
			c := n.codices.remotes["one"]
			c.mu.Lock()
			thread := c.threads[remoteRaw]
			c.mu.Unlock()
			if _, _, _, _, err := n.codexWithdrawals.Snapshot(t.Context(), thread.publicID, codexqueue.NewThread(c.wire.Call, thread.id)); err != nil {
				t.Fatal(err)
			}
			if kind == "after a restart" {
				n.codexWithdrawals = codexqueue.Withdrawals{}
			}
			f.DeleteFail = ""
			if err := click(); err != nil {
				t.Fatal(err)
			}
			if entries, deleted, _, steers, _ := f.Snapshot(); len(steers) != 1 || len(entries) != 0 || !slices.Equal(deleted, []string{"q1"}) {
				t.Fatalf("steers %v, deleted %v, left %v, want one delivery and one removal", steers, deleted, entries)
			}
		})
	}
}

func TestCodexSendNowWithoutAppServerOwnerIsUnsupported(t *testing.T) {
	// A pane Codex with no registered codex registry/owner must be refused honestly by the
	// sendQueuedNow codex branch rather than falling into the Claude key path.
	n := &Node{
		hosts: host.NewRegistry(&bareHost{kind: host.Orca}),
		panes: panes.SeededForTest(nil, map[string]host.Agent{"cx1": {Agent: "codex", PaneID: "orca:t9:l1"}}, nil),
	}
	err := n.sendQueuedNow(context.Background(), "cx1")
	if err == nil || rpcCode(err) != "send_now_unsupported" {
		t.Fatalf("expected send_now_unsupported, got %v", err)
	}
	// It must be the Codex reconcile refusal (no app-server route), not the legacy
	// "only Claude Code and Antigravity" pane-key refusal: proves the codex dispatch exists.
	if !strings.Contains(err.Error(), "app-server route") {
		t.Fatalf("expected the Codex app-server refusal, got %v", err)
	}

	// Unknown agents stay on the original hard refusal.
	n2 := &Node{panes: panes.SeededForTest(nil, map[string]host.Agent{"x1": {Agent: "some-other-cli"}}, nil)}
	if err := n2.sendQueuedNow(context.Background(), "x1"); err == nil || rpcCode(err) != "send_now_unsupported" {
		t.Fatalf("unknown agent must stay unsupported, got %v", err)
	}
}
