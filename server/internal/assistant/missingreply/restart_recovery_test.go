package missingreply

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/platform/platformtest"
	"github.com/nwverse/persona/server/internal/assistant/turnresume"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/db/dbtest"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// recoveryFixture wires both recoveries to one real ledger and one fake node, as the assistant root does.
type recoveryFixture struct {
	t       *testing.T
	d       *db.DB
	sql     *pgx.Conn
	h       *fakeHost
	proc    string // what assistant.execution answers
	sends   int    // automatic continuations
	asks    int    // ordinary "answer again"
	onRead  func() // runs right after the scan read ReplyAttempted
	status  string // the session status the node lists; "" lists none
	turns   *turnresume.Component
	replies *Component
	started time.Time
}

const (
	testMachine = "server"
	testChat    = "chat"
	testInput   = "owner-1"
	systemInput = "sys-turn:relay-1"
)

// newRecovery records one owner input admitted age before now, for a manager that started at started.
func newRecovery(t *testing.T, age time.Duration, started time.Time, items ...proto.Item) *recoveryFixture {
	t.Helper()
	base := os.Getenv(dbtest.Env)
	if base == "" {
		t.Skip(dbtest.Env + " not set")
	}
	ctx := t.Context()
	url, cleanup, err := dbtest.Own(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	d, err := db.Open(ctx, url, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	sql, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sql.Close(context.Background()) })
	f := &recoveryFixture{t: t, d: d, sql: sql, proc: proto.ExecutionStopped, h: &fakeHost{FakeBase: platformtest.NewBase(t)}}
	f.h.SetStore(d)
	f.h.SetHello(assistantwire.Hello{Locale: "en"})
	f.h.page = items
	if err := d.AdoptConversation(ctx, testMachine, testChat, "segment-1", "claude", "source-one"); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordOwnerTurnInput(ctx, testMachine, testChat, testInput, 1, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE conversation_turn_executions SET created_at=$1,updated_at=$1`, time.Now().Add(-age))
	f.h.HandleCalls(func(_ context.Context, _, method string, _ any) (any, error) {
		switch method {
		case assistantwire.DeviceSessionSendOnce:
			f.sends++
		case assistantwire.DeviceAssistantAnswerAgain:
			if f.proc != proto.ExecutionRunning { // node/turnresume/answeragain.go: no live process
				return nil, errors.New("the conversation process is unavailable for a follow-up")
			}
			f.asks++
		}
		return nil, nil
	})
	f.restart(started)
	return f
}

func (f *recoveryFixture) exec(q string, args ...any) {
	f.t.Helper()
	if _, err := f.sql.Exec(f.t.Context(), q, args...); err != nil {
		f.t.Fatal(err)
	}
}

// restart builds both components as the manager that started at started does.
func (f *recoveryFixture) restart(started time.Time) {
	f.started = started
	h, d := f.h, f.d
	attempted := ReplyAttempted(h)
	turnHost := turnresume.NewHost(h,
		turnresume.WithReadOnlyPhysical(func(_ context.Context, _, method string, _ any) (json.RawMessage, error) {
			if method == "assistant.execution" {
				return json.Marshal(proto.AssistantExecution{State: f.proc, Source: "native"})
			}
			return json.Marshal(map[string]any{"items": h.page, "has_more": false})
		}),
		turnresume.WithSameMachine(func(a, b string) bool { return a == b }),
		turnresume.WithHistorySession(func(context.Context, string, string) (proto.Session, bool) {
			return proto.Session{SessionID: testChat, Assistant: true, Status: f.status}, f.status != ""
		}),
		turnresume.WithQueuedFor(h.QueuedFor),
		turnresume.WithFinishRestart(RestartNotice(h, nil)),
		turnresume.WithReplyAttempted(func(ctx context.Context, t db.TurnExecution) (bool, error) {
			ok, err := attempted(ctx, t)
			if f.onRead != nil {
				f.onRead()
			}
			return ok, err
		}))
	f.turns = turnresume.New(turnHost)
	f.replies = NewWired(h, h, WithProcessLive(turnresume.ProcessRunning(turnHost)), WithManagerStart(started), WithHistorySource(h.HistorySource), WithQueuedFor(h.QueuedFor),
		WithHeldBy(h.HeldBy), WithSendParams(h.SendParams), WithClaimReply(h.ClaimReply),
		WithAppendFeedOnce(func(ctx context.Context, id, conv, kind, ref string, body any) (bool, error) {
			raw, err := json.Marshal(body)
			if err != nil {
				return false, err
			}
			return true, d.AppendFeed(ctx, db.FeedRow{ID: id, Conversation: conv, At: time.Now().UTC(), Kind: kind, Ref: ref, Body: raw})
		}))
}

// ended is what assistantTurnSettled does with an end event, in its order.
func (f *recoveryFixture) ended() {
	sess := proto.Session{SessionID: testChat, Assistant: true, Status: proto.StatusIdle}
	f.turns.SettleLedger(f.t.Context(), testMachine, sess)
	f.replies.RecoverSettled(f.t.Context(), testMachine, sess)
}

func (f *recoveryFixture) sweep() { f.turns.Sweep(f.t.Context(), f.started) }

func newSystemRecovery(t *testing.T, started time.Time, items ...proto.Item) *recoveryFixture {
	t.Helper()
	base := os.Getenv(dbtest.Env)
	if base == "" {
		t.Skip(dbtest.Env + " not set")
	}
	ctx := t.Context()
	url, cleanup, err := dbtest.Own(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cleanup)
	d, err := db.Open(ctx, url, db.ManagerSet)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.Close)
	sql, err := pgx.Connect(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sql.Close(context.Background()) })
	f := &recoveryFixture{t: t, d: d, sql: sql, proc: proto.ExecutionStopped, h: &fakeHost{FakeBase: platformtest.NewBase(t)}}
	f.h.SetStore(d)
	f.h.SetHello(assistantwire.Hello{Locale: "en"})
	f.h.page = items
	if err := d.AdoptConversation(ctx, testMachine, testChat, "segment-1", "claude", "source-one"); err != nil {
		t.Fatal(err)
	}
	if err := d.RecordSystemTurnInput(ctx, testMachine, testChat, systemInput, 1, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	f.status = proto.StatusIdle
	f.h.HandleCalls(func(_ context.Context, _, method string, _ any) (any, error) {
		if method == assistantwire.DeviceSessionSendOnce {
			f.sends++
		}
		return nil, nil
	})
	f.restart(started)
	return f
}

// The same-process runtime kill of a sourced conversation relay must be owned by
// the turn ledger's end-event settlement. Concurrent end events cannot spend the
// one-shot resume fence twice, and the ordinary owner-only missing-reply path must
// not nudge a message-source round.
func TestSameProcessSystemRelaySettleIsOneShotAndSkipsMissingReply(t *testing.T) {
	now := time.Now()
	relayText := prompts.RelayMessageText(
		"Continue the handover and report back.",
		&proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "conv-1", OwnerQuoted: true},
		"relay-1",
	)
	items := []proto.Item{
		{ID: "u-r#0", Seq: 20, Role: "user", Kind: proto.KindText, ClientMsgID: "relay-1", Text: relayText, TS: now.Add(-2 * time.Minute)},
		{ID: "a-r#0", Seq: 21, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "work-1", ToolName: "Read", TS: now.Add(-90 * time.Second)},
		{ID: "r-r#0", Seq: 22, Role: "user", Kind: proto.KindToolResult, ToolUseID: "work-1", Text: "done", TS: now.Add(-time.Minute)},
	}
	f := newSystemRecovery(t, now.Add(-time.Hour), items...)
	var sends atomic.Int32
	f.h.HandleCalls(func(_ context.Context, _, method string, _ any) (any, error) {
		if method == assistantwire.DeviceSessionSendOnce {
			sends.Add(1)
		}
		return nil, nil
	})

	sess := proto.Session{
		SessionID: testChat, Assistant: true, Status: proto.StatusInterrupted,
		Capabilities: &proto.SessionCapabilities{StopCause: proto.StopRestart},
	}
	const attempts = 8
	var wg sync.WaitGroup
	for range attempts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f.turns.SettleLedger(context.Background(), testMachine, sess)
		}()
	}
	wg.Wait()

	if got := sends.Load(); got != 1 {
		t.Errorf("concurrent settlements sent %d continuations, want 1", got)
	}
	var state, reason string
	if err := f.sql.QueryRow(context.Background(), `SELECT state,reason FROM conversation_turn_executions WHERE client_msg_id=$1`, systemInput).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	t.Logf("system relay state=%s reason=%q", state, reason)
	if state != db.TurnResuming {
		t.Fatalf("ledger state=%s reason=%q, want resuming", state, reason)
	}

	f.replies.RecoverSettled(context.Background(), testMachine, sess)
	if f.asks != 0 || len(f.h.feed) != 0 {
		t.Fatalf("missing-reply path acted on sourced relay: asks=%d notices=%d", f.asks, len(f.h.feed))
	}
}

func (f *recoveryFixture) state() (state, reason string, notices int) {
	f.t.Helper()
	if err := f.sql.QueryRow(f.t.Context(), `SELECT state,reason,(SELECT count(*) FROM assistant_feed WHERE kind='notice')
	 FROM conversation_turn_executions WHERE client_msg_id=$1`, testInput).Scan(&state, &reason, &notices); err != nil {
		f.t.Fatal(err)
	}
	return state, reason, notices
}

// visible fails when the user got neither an answer attempt nor a notice.
func (f *recoveryFixture) visible(what string) {
	f.t.Helper()
	state, reason, notices := f.state()
	f.t.Logf("%s: state=%s reason=%q continuations=%d follow-ups=%d notices=%d", what, state, reason, f.sends, f.asks, notices)
	if f.sends+f.asks+notices != 1 {
		f.t.Errorf("%s: want exactly one continuation, follow-up or notice", what)
	}
}

func ownerItem(at time.Time) proto.Item {
	return proto.Item{ID: "u1#0", Seq: 1, Role: "user", Kind: proto.KindText, ClientMsgID: testInput, Text: "check the logs", TS: at}
}
func useItem(id, name string, at time.Time) proto.Item {
	return proto.Item{ID: id + "#0", Seq: 2, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: id, ToolName: name, TS: at}
}
func resultItem(id, text string, at time.Time) proto.Item {
	return proto.Item{ID: id + "r#0", Seq: 3, Role: "user", Kind: proto.KindToolResult, ToolUseID: id, Text: text, TS: at}
}

// Only the hub restarted; the resident node's process went on and ended the turn without an answer.
func TestRestartOfHubAloneAsksWhenTurnEndsSilent(t *testing.T) {
	now := time.Now()
	items := []proto.Item{ownerItem(now.Add(-5 * time.Minute)), useItem("t1", "Read", now.Add(-4*time.Minute)), resultItem("t1", "ok", now.Add(-time.Minute)),
		{ID: "a4#0", Seq: 4, Role: "assistant", Kind: proto.KindThinking, Text: "No response requested.", TS: now}}
	run := func(t *testing.T, started time.Time) {
		f := newRecovery(t, 5*time.Minute, started, items...)
		f.status = proto.StatusIdle
		f.proc = proto.ExecutionRunning // node/assistant_execution.go: a live process reads running, idle or not
		f.replies.RememberInput(t.Context(), testMachine, testChat, testInput, now.Add(-5*time.Minute))
		f.ended()
		for range 4 {
			f.sweep()
		}
		f.visible("turn ended, process idle but alive")
		f.proc, f.status = proto.ExecutionStopped, proto.StatusOffline // node/assistant_reap.go: let go after 20 idle minutes
		f.sweep()
		t.Logf("after the idle process was let go: continuations=%d", f.sends)
	}
	t.Run("no restart", func(t *testing.T) { run(t, now.Add(-time.Hour)) })
	t.Run("hub restarted during the turn", func(t *testing.T) { run(t, now.Add(-2*time.Minute)) })
}

// The recheck after the first inventory runs between the scan's budget read and its claim.
func TestRestartRecheckDoesNotRaceScan(t *testing.T) {
	now := time.Now()
	f := newRecovery(t, 5*time.Minute, now.Add(-time.Minute), ownerItem(now.Add(-5*time.Minute)), useItem("t1", "Read", now.Add(-4*time.Minute)), resultItem("t1", "ok", now.Add(-3*time.Minute)))
	f.replies.RememberInput(t.Context(), testMachine, testChat, testInput, now.Add(-5*time.Minute))
	f.h.SetSessions(testMachine, proto.Session{SessionID: testChat, Assistant: true, Status: proto.StatusOffline})
	f.onRead = func() { f.replies.RecheckSession(t.Context(), testMachine, testChat) }
	f.sweep()
	state, _, notices := f.state()
	t.Logf("state=%s continuations=%d notices=%d", state, f.sends, notices)
	if f.sends > 0 && notices > 0 {
		t.Errorf("the owner was told to resend (%d notice) while %d continuation is answering", notices, f.sends)
	}
}

// A system message still queued for the conversation cancels the owner's recovery for good.
func TestRestartWaitsForQueuedRelay(t *testing.T) {
	now := time.Now()
	run := func(t *testing.T, relay bool) {
		f := newRecovery(t, 5*time.Minute, now.Add(-time.Minute), ownerItem(now.Add(-5*time.Minute)), useItem("t1", "Read", now.Add(-4*time.Minute)), resultItem("t1", "ok", now.Add(-3*time.Minute)))
		if relay {
			if err := f.d.EnqueueConversationInput(t.Context(), testMachine, testChat, proto.SegmentOnceIDPrefix+"relay-1", 1, json.RawMessage(`{"method":"session.send","params":{"text":"report"}}`)); err != nil {
				t.Fatal(err)
			}
		}
		f.sweep()
		f.exec(`UPDATE conversation_inputs SET state='accepted'`) // the relay is delivered later
		f.exec(`UPDATE conversation_turn_executions SET updated_at=updated_at-interval '1 minute'`)
		if relay { // its round is now the last exchange; the recheck 60 s after the first inventory sees that
			f.h.page = append(f.h.page, proto.Item{ID: "u9#0", Seq: 9, Role: "user", Kind: proto.KindText, From: "other-chat", Text: "report"},
				proto.Item{ID: "a10#0", Seq: 10, Role: "assistant", Kind: proto.KindText, Text: "Noted the report."})
		}
		f.replies.RememberInput(t.Context(), testMachine, testChat, testInput, now.Add(-5*time.Minute))
		f.h.SetSessions(testMachine, proto.Session{SessionID: testChat, Assistant: true, Status: proto.StatusIdle})
		if relay {
			f.replies.RecheckSession(t.Context(), testMachine, testChat)
		}
		f.sweep()
		f.visible("scan with a queued relay, then after its delivery")
	}
	t.Run("nothing queued", func(t *testing.T) { run(t, false) })
	t.Run("relay queued", func(t *testing.T) { run(t, true) })
}

// A turn that reached the owner through notify_user ended normally; a later deploy must not run it again.
func TestRestartLeavesTurnFinishedByNotify(t *testing.T) {
	now := time.Now()
	f := newRecovery(t, 5*time.Minute, now.Add(-time.Hour), ownerItem(now.Add(-5*time.Minute)), useItem("t1", "mcp__persona__notify_user", now.Add(-4*time.Minute)), resultItem("t1", `{"ok":true}`, now.Add(-4*time.Minute)))
	f.replies.RememberInput(t.Context(), testMachine, testChat, testInput, now.Add(-5*time.Minute))
	if !transcript.HasUserVisibleAction(f.h.page) {
		t.Fatal("the fixture is not a user-visible action")
	}
	f.ended()
	state, _, notices := f.state()
	t.Logf("after the normal end: state=%s follow-ups=%d notices=%d", state, f.asks, notices)
	f.restart(now) // an unrelated deploy four minutes later
	f.sweep()
	state, _, notices = f.state()
	t.Logf("after the deploy: state=%s continuations=%d notices=%d", state, f.sends, notices)
	if f.sends+notices > 0 {
		t.Errorf("a finished turn was recovered again: continuations=%d notices=%d", f.sends, notices)
	}
}

// The transcript is readable and does not hold the input, which was admitted over 30 minutes before the start.
func TestRestartReportsLostInput(t *testing.T) {
	now := time.Now()
	earlier := proto.Item{ID: "u0#0", Seq: 1, Role: "user", Kind: proto.KindText, ClientMsgID: "owner-0", Text: "start the long job", TS: now.Add(-time.Hour)}
	run := func(t *testing.T, age time.Duration) {
		f := newRecovery(t, age, now, earlier, useItem("t1", "Bash", now.Add(-50*time.Minute)))
		f.sweep()
		f.exec(`UPDATE conversation_turn_executions SET updated_at=updated_at-interval '4 minutes'`)
		for range 3 {
			f.sweep()
		}
		f.visible("scans before and after the wait")
	}
	t.Run("sent 10 minutes before", func(t *testing.T) { run(t, 10*time.Minute) })
	t.Run("sent 40 minutes before", func(t *testing.T) { run(t, 40*time.Minute) })
}

// A turn idle for over 30 minutes is not continued, but its owner still hears about it.
func TestRestartReportsTurnIdleBeforeIt(t *testing.T) {
	now := time.Now()
	t.Run("one tool ran 31 minutes until the restart", func(t *testing.T) {
		f := newRecovery(t, 32*time.Minute, now, ownerItem(now.Add(-32*time.Minute)), useItem("t1", "Bash", now.Add(-31*time.Minute)))
		f.sweep()
		f.visible("long tool")
	})
	t.Run("one tool ran 29 minutes until the restart", func(t *testing.T) {
		f := newRecovery(t, 30*time.Minute, now, ownerItem(now.Add(-30*time.Minute)), useItem("t1", "Bash", now.Add(-29*time.Minute)))
		f.sweep()
		f.visible("shorter tool")
	})
	t.Run("the machine was off for 31 minutes", func(t *testing.T) {
		f := newRecovery(t, 33*time.Minute, now, ownerItem(now.Add(-33*time.Minute)), useItem("t1", "Read", now.Add(-32*time.Minute)), resultItem("t1", "ok", now.Add(-31*time.Minute)))
		f.sweep()
		f.visible("downtime")
	})
	t.Run("node offline after the first restart, second restart 40 minutes later", func(t *testing.T) {
		f := newRecovery(t, 42*time.Minute, now.Add(-40*time.Minute), ownerItem(now.Add(-42*time.Minute)), useItem("t1", "Read", now.Add(-41*time.Minute)), resultItem("t1", "ok", now.Add(-41*time.Minute)))
		f.proc = proto.ExecutionUnknown
		f.sweep()
		f.proc = proto.ExecutionStopped
		f.restart(now)
		f.sweep()
		f.visible("second restart")
	})
}

// A supervisor's report delivered into the conversation after the kill carries Persona's own once-only id
// (logical_calls.go: "segment-once:" + once_id). It is not a newer message of the owner.
func TestRestartIgnoresDeliveredRelay(t *testing.T) {
	now := time.Now()
	run := func(t *testing.T, relayID string) {
		f := newRecovery(t, 5*time.Minute, now.Add(-2*time.Minute), ownerItem(now.Add(-5*time.Minute)), useItem("t1", "Read", now.Add(-4*time.Minute)), resultItem("t1", "ok", now.Add(-3*time.Minute)),
			proto.Item{ID: "u9#0", Seq: 9, Role: "user", Kind: proto.KindText, ClientMsgID: relayID, Text: "Task report: the build finished.", TS: now.Add(-time.Minute)},
			proto.Item{ID: "a10#0", Seq: 10, Role: "assistant", Kind: proto.KindText, Text: "Noted the report.", TS: now})
		f.replies.RememberInput(t.Context(), testMachine, testChat, testInput, now.Add(-5*time.Minute))
		f.h.SetSessions(testMachine, proto.Session{SessionID: testChat, Assistant: true, Status: proto.StatusIdle})
		f.ended()
		f.replies.RecheckSession(t.Context(), testMachine, testChat)
		f.sweep()
		f.visible("a report was delivered before the scan")
	}
	t.Run("report without an id", func(t *testing.T) { run(t, "") })
	t.Run("report with its once-only id", func(t *testing.T) { run(t, proto.SegmentOnceIDPrefix+"relay-1") })
}
