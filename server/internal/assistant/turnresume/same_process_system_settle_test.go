package turnresume

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

func TestSweepReconcilesCurrentProcessResumingSystemTurnAfterClaimExpiry(t *testing.T) {
	now := time.Now()
	relayText := prompts.RelayMessageText(
		"Continue the handover.",
		&proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "conv-1", OwnerQuoted: true},
		"relay-resume-2",
	)
	const key = transcript.SystemTurnClientIDPrefix + "relay-resume-2"
	h := newResumeHarness()
	delete(h.fs.rows, rapidOwnerID)
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
	comp.RecordSystem(context.Background(), "m1", "s1", "relay-resume-2", relayText, nil)

	// First end-event settlement claims the continuation.
	h.fh.historyOK = true
	h.fh.historyRow = proto.Session{
		SessionID: "s1", Assistant: true, Status: proto.StatusInterrupted,
		Capabilities: &proto.SessionCapabilities{StopCause: proto.StopRestart},
	}
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.items = []proto.Item{
		{ID: "u#0", Seq: 20, Role: "user", Kind: proto.KindText, Text: relayText, TS: now.Add(-2 * time.Minute)},
		{ID: "a#0", Seq: 21, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "work-1", ToolName: "Read", TS: now.Add(-90 * time.Second)},
		{ID: "r#0", Seq: 22, Role: "user", Kind: proto.KindToolResult, ToolUseID: "work-1", Text: "done", TS: now.Add(-time.Minute)},
	}
	comp.SettleLedger(context.Background(), "m1", h.fh.historyRow)
	if h.fs.rows[key].State != db.TurnResuming || h.sends() != 1 {
		t.Fatalf("initial claim: state=%s sends=%d", h.fs.rows[key].State, h.sends())
	}

	// The continuation prompt is delivered, then the runtime dies again before
	// any answer. The claim TTL expires while the Hub process never restarted.
	deliverSystemContinuation(h, key)
	row := h.fs.rows[key]
	expired := time.Now().Add(-time.Minute)
	row.ClaimExpiresAt = &expired
	row.UpdatedAt = time.Now().Add(-time.Minute)
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.items = append(h.fh.items,
		proto.Item{ID: "cut#0", Seq: 24, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice, TS: time.Now().Add(-time.Minute)},
	)

	// Sweep is given the current process start (after the row was created).
	New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 })).
		Sweep(context.Background(), time.Now().Add(-time.Hour))

	if got := h.fs.rows[key].State; got != db.TurnNeedsManual {
		t.Fatalf("resuming row state=%s, want needs_manual after expired claim/gone process", got)
	}
}

func deliverSystemContinuation(h *resumeHarness, key string) {
	send := h.fh.sentParams[h.sends()-1]
	id := send["client_msg_id"].(string)
	seq := h.fh.items[len(h.fh.items)-1].Seq + 1
	h.fh.items = append(h.fh.items, proto.Item{
		ID: id, Seq: seq, Role: "user", Kind: proto.KindText, ClientMsgID: id, Text: send["text"].(string),
	})
	h.fs.rows[key].UpdatedAt = time.Now().Add(-time.Minute)
}

type testHelper interface{ Helper() }

func systemRelayFixture(t testHelper, name string) (*resumeHarness, string, proto.Session, []proto.Item) {
	t.Helper()
	now := time.Now()
	text := prompts.RelayMessageText(
		"Continue the handover.",
		&proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "conv-1", OwnerQuoted: true},
		name,
	)
	key := transcript.SystemTurnClientIDPrefix + name
	h := newResumeHarness()
	delete(h.fs.rows, rapidOwnerID)
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
	comp.RecordSystem(context.Background(), "m1", "s1", name, text, nil)
	sess := proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusDone}
	items := []proto.Item{
		{ID: "u#0", Seq: 20, Role: "user", Kind: proto.KindText, Text: text, TS: now.Add(-2 * time.Minute)},
		{ID: "a#0", Seq: 21, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "work-1", ToolName: "Read", TS: now.Add(-90 * time.Second)},
		{ID: "r#0", Seq: 22, Role: "user", Kind: proto.KindToolResult, ToolUseID: "work-1", Text: "done", TS: now.Add(-time.Minute)},
	}
	return h, key, sess, items
}

func TestSettleLedgerDoesNotLetLiveExecutionBlockTerminalSettlement(t *testing.T) {
	for _, tc := range []struct {
		name      string
		execErr   error
		extra     []proto.Item
		sess      proto.Session
		wantState string
	}{
		{
			name:      "answer while native process stays running",
			extra:     []proto.Item{{ID: "answer", Seq: 23, Role: "assistant", Kind: proto.KindText, Text: "Done.", TS: time.Now()}},
			wantState: db.TurnDone,
		},
		{
			name: "failure while native process stays running",
			sess: proto.Session{
				SessionID: "s1", Assistant: true, Status: proto.StatusIdle,
				TurnError: "API Error: upstream unavailable", TurnErrorKind: proto.TurnErrorTransient,
			},
			extra: []proto.Item{{
				ID: "error", Seq: 23, Role: "assistant", Kind: proto.KindText, IsError: true,
				Text: "API Error: upstream unavailable", TS: time.Now(),
			}},
			wantState: db.TurnNeedsManual,
		},
		{
			name:      "execution probe failure still settles answer",
			execErr:   errors.New("execution unavailable"),
			extra:     []proto.Item{{ID: "answer", Seq: 23, Role: "assistant", Kind: proto.KindText, Text: "Done.", TS: time.Now()}},
			wantState: db.TurnDone,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, key, sess, items := systemRelayFixture(t, "relay-live-"+tc.name)
			h.fh.execution = proto.AssistantExecution{State: proto.ExecutionRunning, Source: "native"}
			h.fh.executionErr = tc.execErr
			if tc.sess.TurnError != "" {
				sess = tc.sess
			}
			h.fh.historyOK = true
			h.fh.historyRow = sess
			h.fh.items = append(items, tc.extra...)
			comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
			comp.SettleLedger(context.Background(), "m1", sess)
			if got := h.fs.rows[key].State; got != tc.wantState || len(h.fh.sentMethods) != 0 {
				t.Fatalf("state=%s sends=%d, want %s/0 reason=%q", got, len(h.fh.sentMethods), tc.wantState, h.fs.rows[key].Reason)
			}
		})
	}
}

func TestSettleLedgerResumingContinuationAnswerSettlesWhileProcessRunning(t *testing.T) {
	h, key, _, items := systemRelayFixture(t, "relay-resume-answer")
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.historyOK = true
	h.fh.historyRow = proto.Session{
		SessionID: "s1", Assistant: true, Status: proto.StatusInterrupted,
		Capabilities: &proto.SessionCapabilities{StopCause: proto.StopRestart},
	}
	h.fh.items = items
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
	comp.SettleLedger(context.Background(), "m1", h.fh.historyRow)
	if h.fs.rows[key].State != db.TurnResuming || h.sends() != 1 {
		t.Fatalf("initial claim state=%s sends=%d", h.fs.rows[key].State, h.sends())
	}
	deliverSystemContinuation(h, key)
	h.fh.items = append(h.fh.items, proto.Item{
		ID: "continuation-answer", Seq: 24, Role: "assistant", Kind: proto.KindText, Text: "Finished.", TS: time.Now(),
	})
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionRunning, Source: "native"}
	end := proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusDone}
	comp.SettleLedger(context.Background(), "m1", end)
	if got := h.fs.rows[key].State; got != db.TurnDone || h.sends() != 1 {
		t.Fatalf("state=%s sends=%d, want done/1", got, h.sends())
	}
}

func TestRestartNoticeEvidenceIsScopedToCurrentTurnSegment(t *testing.T) {
	restartNotice := func(id string, seq int) proto.Item {
		return proto.Item{
			ID: id, Seq: seq, Role: "system", Kind: proto.KindNotice,
			Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.",
		}
	}
	for _, tc := range []struct {
		name      string
		noticeSeq int
		after     bool
		wantSend  int
	}{
		{name: "notice before current input is ignored", noticeSeq: 19, wantSend: 0},
		{name: "notice after current input is evidence", noticeSeq: 23, after: true, wantSend: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, key, sess, items := systemRelayFixture(t, "relay-notice-"+tc.name)
			notice := restartNotice("restart-notice", tc.noticeSeq)
			if tc.after {
				items = append(items, notice)
			} else {
				items = append([]proto.Item{notice}, items...)
			}
			h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
			h.fh.historyOK = true
			h.fh.historyRow = sess
			h.fh.items = items
			comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
			comp.SettleLedger(context.Background(), "m1", sess)
			if len(h.fh.sentMethods) != tc.wantSend {
				t.Fatalf("sends=%d, want %d; state=%s reason=%q", len(h.fh.sentMethods), tc.wantSend, h.fs.rows[key].State, h.fs.rows[key].Reason)
			}
		})
	}
}

func TestSettleLedgerRestartNoticeAfterInterruptedNoticeRecovers(t *testing.T) {
	h, key, sess, items := systemRelayFixture(t, "relay-tail-restart")
	now := time.Now()
	items = append(items,
		proto.Item{ID: "interrupt", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice, TS: now},
		proto.Item{ID: "restart", Seq: 24, Role: "system", Kind: proto.KindNotice,
			Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.", TS: now},
	)
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.historyOK = true
	h.fh.historyRow = sess
	h.fh.items = items
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
	comp.SettleLedger(context.Background(), "m1", sess)
	if got := h.fs.rows[key].State; got != db.TurnResuming || len(h.fh.sentMethods) != 1 {
		t.Fatalf("state=%s sends=%d, want resuming/1 reason=%q", got, len(h.fh.sentMethods), h.fs.rows[key].Reason)
	}
}

func TestSettleLedgerRestartNoticeAfterNewUserInputIsNotEvidence(t *testing.T) {
	h, key, sess, items := systemRelayFixture(t, "relay-later-user-restart")
	now := time.Now()
	items = append(items,
		proto.Item{ID: "interrupt", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice, TS: now},
		proto.Item{ID: "new-user", Seq: 24, Role: "user", Kind: proto.KindText, Text: "A new request after the interruption", TS: now},
		proto.Item{ID: "restart", Seq: 25, Role: "system", Kind: proto.KindNotice,
			Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.", TS: now},
	)
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.historyOK = true
	h.fh.historyRow = sess
	h.fh.items = items
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
	comp.SettleLedger(context.Background(), "m1", sess)

	if row := h.fs.rows[key]; row.State != db.TurnCancelled || len(h.fh.sentMethods) != 0 {
		t.Fatalf("row=%+v sends=%d, want cancelled/0", row, len(h.fh.sentMethods))
	}
}

func TestSettleLedgerEarlyRestartNoticeDoesNotOverrideLaterStop(t *testing.T) {
	restartNotice := proto.Item{
		ID: "early-restart", Seq: 23, Role: "system", Kind: proto.KindNotice,
		Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.",
	}
	for _, tc := range []struct {
		name string
		tail []proto.Item
		sess proto.Session
	}{
		{
			name: "later independent interruption",
			tail: []proto.Item{
				{ID: "tool", Seq: 24, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "work-2", ToolName: "Read"},
				{ID: "result", Seq: 25, Role: "user", Kind: proto.KindToolResult, ToolUseID: "work-2", Text: "done"},
				{ID: "interrupt", Seq: 26, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice},
			},
			sess: proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusInterrupted},
		},
		{
			name: "later tool work without interruption",
			tail: []proto.Item{
				{ID: "tool", Seq: 24, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "work-2", ToolName: "Read"},
				{ID: "result", Seq: 25, Role: "user", Kind: proto.KindToolResult, ToolUseID: "work-2", Text: "done"},
			},
			sess: proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusDone},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, key, _, items := systemRelayFixture(t, "relay-early-notice-"+tc.name)
			items = append(items, restartNotice)
			items = append(items, tc.tail...)
			h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
			h.fh.historyOK = true
			h.fh.historyRow = tc.sess
			h.fh.items = items
			comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))

			comp.SettleLedger(context.Background(), "m1", tc.sess)
			wantState := db.TurnCancelled
			if tc.name == "later tool work without interruption" {
				wantState = db.TurnPending
			}
			if row := h.fs.rows[key]; row.State != wantState || len(h.fh.sentMethods) != 0 {
				t.Fatalf("row=%+v sends=%d, want %s/0", row, len(h.fh.sentMethods), wantState)
			}
		})
	}
}

func TestSettleLedgerMultipartOwnerOpeningKeepsTrailingRestartEvidence(t *testing.T) {
	h, key, _, items := systemRelayFixture(t, "relay-multipart-opening")
	imagePart := proto.Item{
		ID: "u#1", Seq: 20, Role: "user", Kind: proto.KindImage,
		Text: "image part", TS: time.Now().Add(-2 * time.Minute),
	}
	items = append([]proto.Item{items[0], imagePart}, items[1:]...)
	items = append(items, proto.Item{
		ID: "restart", Seq: 23, Role: "system", Kind: proto.KindNotice,
		Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.",
	})
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.historyOK = true
	h.fh.historyRow = proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusInterrupted}
	h.fh.items = items
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))

	comp.SettleLedger(context.Background(), "m1", h.fh.historyRow)
	if row := h.fs.rows[key]; row.State != db.TurnResuming || len(h.fh.sentMethods) != 1 {
		t.Fatalf("row=%+v sends=%d, want resuming/1", row, len(h.fh.sentMethods))
	}
}

func TestSettleLedgerSecondExecutionProbeSetsKnownForRestartEvidence(t *testing.T) {
	h, key, sess, items := systemRelayFixture(t, "relay-second-execution-probe")
	now := time.Now()
	items = append(items,
		proto.Item{ID: "interrupt", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice, TS: now},
		proto.Item{ID: "restart", Seq: 24, Role: "system", Kind: proto.KindNotice,
			Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.", TS: now},
	)
	h.fh.executionErrOnce = errors.New("first execution probe failed")
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.historyOK = true
	h.fh.historyRow = sess
	h.fh.items = items
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))

	comp.SettleLedger(context.Background(), "m1", sess)
	if row := h.fs.rows[key]; row.State != db.TurnResuming || len(h.fh.sentMethods) != 1 {
		t.Fatalf("row=%+v sends=%d, want resuming/1", row, len(h.fh.sentMethods))
	}
}

func TestSettleLedgerOwnerStopRestartProbeLeavesRowForStartupSweep(t *testing.T) {
	h := newResumeHarness()
	h.fh.items = append(rapidEligibleItems(rapidOwnerID), proto.Item{
		ID: "interrupt", Seq: 13, Role: "system", Kind: proto.KindNotice,
		Text: transcript.InterruptedNotice,
	})
	h.fh.execution = proto.AssistantExecution{
		State: proto.ExecutionStopped, Source: "runtime", Harness: "agy",
		StopCause: proto.StopRestart,
	}
	end := proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusInterrupted}

	h.comp.SettleLedger(context.Background(), "m1", end)

	if row := h.row(); row.State == db.TurnCancelled || len(h.fh.sentMethods) != 0 {
		t.Fatalf("owner row=%+v sends=%d, want uncancelled pending/0", row, len(h.fh.sentMethods))
	}
}

func TestSettleLedgerCachedRestartCauseDoesNotResumeLiveExecution(t *testing.T) {
	h, key, sess, items := systemRelayFixture(t, "relay-live-cached-stop")
	h.fh.historyOK = true
	h.fh.historyRow = proto.Session{
		SessionID: "s1", Assistant: true, Status: proto.StatusIdle,
		Capabilities: &proto.SessionCapabilities{StopCause: proto.StopRestart},
	}
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionRunning, Source: "native"}
	h.fh.items = items
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
	comp.SettleLedger(context.Background(), "m1", sess)

	if row := h.fs.rows[key]; row.State != db.TurnPending || len(h.fh.sentMethods) != 0 {
		t.Fatalf("row=%+v sends=%d, want pending/0", row, len(h.fh.sentMethods))
	}
}

func TestCurrentTurnEvidenceItemsDoesNotInheritOldNoticeBeforeContinuationPrompt(t *testing.T) {
	oldRestart := proto.Item{
		ID: "old-restart", Seq: 23, Role: "system", Kind: proto.KindNotice,
		Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.",
	}
	row := db.TurnExecution{State: db.TurnResuming, ClaimToken: "token-1"}
	continuationID := transcript.AutoResumeClientIDPrefix + "token-1"
	items := []proto.Item{
		oldRestart,
		{ID: continuationID, Seq: 24, Role: "user", Kind: proto.KindText, ClientMsgID: continuationID, Text: "continue"},
		{ID: "new-restart", Seq: 25, Role: "system", Kind: proto.KindNotice,
			Text: "[Notice] All your subagents and background tasks have been stopped due to server restart."},
	}

	got := currentTurnEvidenceItems(items, transcript.TurnResumeBoundary{}, row)
	if len(got) != 1 || got[0].ID != "new-restart" {
		t.Fatalf("evidence items=%+v, want only notice after continuation prompt", got)
	}

	row.ClaimToken = "missing-token"
	if got := currentTurnEvidenceItems(items, transcript.TurnResumeBoundary{}, row); got != nil {
		t.Fatalf("evidence items=%+v, want nil when continuation prompt is absent", got)
	}

	if got := currentTurnEvidenceItems(items, transcript.TurnResumeBoundary{}, db.TurnExecution{}); got != nil {
		t.Fatalf("evidence items=%+v, want nil for non-resuming turn without owner sequence", got)
	}
}

func TestSweepRetriesCurrentProcessRefusedSystemTurnAfterRestartNotice(t *testing.T) {
	h, key, _, items := systemRelayFixture(t, "relay-refused-restart")
	now := time.Now()
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.items = items
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))
	h.fh.sendErr = refusedSend(assistantwire.CodeConversationBusy, `{"delivered":"none","reason":"turn"}`)
	comp.RecoverOne(context.Background(), *h.fs.rows[key])
	if row := h.fs.rows[key]; row.State != db.TurnRecoverable || row.Reason != db.TurnResumeRefused || len(h.fh.sentMethods) != 1 {
		t.Fatalf("refused row=%+v sends=%d", row, len(h.fh.sentMethods))
	}

	h.fh.sendErr = nil
	h.fs.rows[key].UpdatedAt = time.Now().Add(-time.Minute)
	h.fh.items = append(h.fh.items,
		proto.Item{ID: "interrupt", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice, TS: now},
		proto.Item{ID: "restart", Seq: 24, Role: "system", Kind: proto.KindNotice,
			Text: "[Notice] All your subagents and background tasks have been stopped due to server restart.", TS: now},
	)
	New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 })).
		Sweep(context.Background(), time.Now().Add(-time.Hour))
	if row := h.fs.rows[key]; row.State != db.TurnResuming || len(h.fh.sentMethods) != 2 {
		t.Fatalf("retry row=%+v sends=%d, want resuming/2", row, len(h.fh.sentMethods))
	}
}

func TestSweepRetriesCheckpointedRecoverableSystemTurnAfterDeferredClaim(t *testing.T) {
	for _, tc := range []struct {
		name      string
		claimErr  error
		claimWait string
	}{
		{name: "approval pending", claimWait: db.TurnClaimApproval},
		{name: "transient claim error", claimErr: errors.New("database unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, key, _, items := systemRelayFixture(t, "relay-checkpoint-"+tc.name)
			h.fh.execution = proto.AssistantExecution{
				State: proto.ExecutionStopped, Source: "runtime", Harness: "agy", StopCause: proto.StopRestart,
			}
			h.fh.items = items
			h.led.claimErr = tc.claimErr
			h.led.claimReason = tc.claimWait
			comp := New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 }))

			comp.RecoverOne(context.Background(), *h.fs.rows[key])
			row := h.fs.rows[key]
			if row.State != db.TurnRecoverable || row.Reason != "" || row.ClaimToken != "" || len(h.fh.sentMethods) != 0 {
				t.Fatalf("deferred claim row=%+v sends=%d, want recoverable/empty/0", row, len(h.fh.sentMethods))
			}

			New(h.host, WithFinishRestart(h.fh.FinishRestart), WithQueuedFor(func(string) int { return 0 })).
				Sweep(context.Background(), time.Now().Add(-time.Hour))
			row = h.fs.rows[key]
			if row.State != db.TurnResuming || len(h.fh.sentMethods) != 1 {
				t.Fatalf("sweep retry row=%+v sends=%d, want resuming/1", row, len(h.fh.sentMethods))
			}
		})
	}
}

// A manager-initiated cross-conversation relay can be killed by a node/runtime
// restart while the Hub keeps running. Its ledger row was created after the
// Hub started, so the startup sweep does not own it; the end-event settlement
// must still recover it once, without replaying an answered or silent round.
func TestSettleLedgerRecoversSameProcessInterruptedSystemRelay(t *testing.T) {
	h := newResumeHarness()
	now := time.Now()
	relayText := prompts.RelayMessageText(
		"Please continue the handover and report the result.",
		&proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "conv-1", OwnerQuoted: true},
		"relay-handover-1",
	)
	const key = transcript.SystemTurnClientIDPrefix + "relay-handover-1"
	// The shared harness records an owner turn; a system send must not supersede it.
	delete(h.fs.rows, rapidOwnerID)
	comp := New(h.host, WithFinishRestart(h.fh.FinishRestart))
	comp.RecordSystem(context.Background(), "m1", "s1", "relay-handover-1", relayText, nil)

	h.fh.historyOK = true
	h.fh.historyRow = proto.Session{
		SessionID: "s1", Assistant: true, Status: proto.StatusIdle,
		Capabilities: &proto.SessionCapabilities{StopCause: proto.StopRestart},
	}
	h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
	h.fh.items = []proto.Item{
		{ID: "u-r#0", Seq: 20, Role: "user", Kind: proto.KindText, Text: relayText, TS: now.Add(-2 * time.Minute)},
		{ID: "a-r#0", Seq: 21, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "work-1", ToolName: "Read", TS: now.Add(-90 * time.Second)},
		{ID: "r-r#0", Seq: 22, Role: "user", Kind: proto.KindToolResult, ToolUseID: "work-1", Text: "done", TS: now.Add(-time.Minute)},
	}

	comp.SettleLedger(context.Background(), "m1", h.fh.historyRow)

	row := h.fs.rows[key]
	if row == nil {
		t.Fatalf("system relay row %q missing", key)
	}
	t.Logf("state=%s reason=%q checkpoint=%d last=%s", row.State, row.Reason, row.CheckpointSeq, row.CheckpointRef)
	if len(h.fh.sentMethods) != 1 || h.fh.sentMethods[0] != assistantwire.DeviceSessionSendOnce {
		t.Fatalf("sent methods=%v, want one session.send_once", h.fh.sentMethods)
	}
	if row.State != db.TurnResuming || row.AutoResumeCount != 1 {
		t.Fatalf("state=%q budget=%d, want resuming/1", row.State, row.AutoResumeCount)
	}
}

func TestSettleLedgerSameProcessSystemRelayBoundaries(t *testing.T) {
	now := time.Now()
	relayText := prompts.RelayMessageText(
		"Please continue the handover and report the result.",
		&proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "conv-1", OwnerQuoted: true},
		"relay-boundary-1",
	)
	const key = transcript.SystemTurnClientIDPrefix + "relay-boundary-1"

	toolDone := []proto.Item{
		{ID: "a-r#0", Seq: 21, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "work-1", ToolName: "Read", TS: now.Add(-90 * time.Second)},
		{ID: "r-r#0", Seq: 22, Role: "user", Kind: proto.KindToolResult, ToolUseID: "work-1", Text: "done", TS: now.Add(-time.Minute)},
	}

	for _, tc := range []struct {
		name      string
		sess      proto.Session
		extra     []proto.Item
		wantState string
		wantSends int
	}{
		{
			name:      "idle without final text",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name:      "idle without restart evidence",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle, Capabilities: &proto.SessionCapabilities{}},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name: "successful write without restart evidence",
			sess: proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusDone},
			extra: []proto.Item{
				{ID: "w#0", Seq: 23, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "write-1", ToolName: "Write", TS: now},
				{ID: "w-r#0", Seq: 24, Role: "user", Kind: proto.KindToolResult, ToolUseID: "write-1", Text: `{"ok":true}`, TS: now},
			},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name: "successful conversation send without restart evidence",
			sess: proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusDone},
			extra: []proto.Item{
				{ID: "c#0", Seq: 23, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "send-1", ToolName: "mcp__persona__conversation_send", TS: now},
				{ID: "c-r#0", Seq: 24, Role: "user", Kind: proto.KindToolResult, ToolUseID: "send-1", Text: `{"ok":true}`, TS: now},
			},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name: "successful external write without restart evidence",
			sess: proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusDone},
			extra: []proto.Item{
				{ID: "x#0", Seq: 23, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "ext-1", ToolName: "mcp__github__create_issue", TS: now},
				{ID: "x-r#0", Seq: 24, Role: "user", Kind: proto.KindToolResult, ToolUseID: "ext-1", Text: `{"id":1}`, TS: now},
			},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name:      "done without final text",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusDone},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name: "already answered",
			sess: proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle},
			extra: []proto.Item{
				{ID: "a-answer#0", Seq: 23, Role: "assistant", Kind: proto.KindText, Text: "The handover is complete.", TS: now},
			},
			wantState: db.TurnDone, wantSends: 0,
		},
		{
			name:      "restart evidence resumes",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusInterrupted, Capabilities: &proto.SessionCapabilities{StopCause: proto.StopRestart}},
			wantState: db.TurnResuming, wantSends: 1,
		},
		{
			name: "agy companion kill evidence resumes",
			sess: proto.Session{
				SessionID: "s1", Assistant: true, Status: proto.StatusIdle,
				TurnError: "agy acp exited (SIGTERM)", TurnErrorKind: proto.TurnErrorStopped,
			},
			wantState: db.TurnResuming, wantSends: 1,
		},
		{
			name: "unrelated turn error does not resume",
			sess: proto.Session{
				SessionID: "s1", Assistant: true, Status: proto.StatusIdle,
				TurnError: "API Error: 503 upstream unavailable", TurnErrorKind: proto.TurnErrorTransient,
			},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name: "silent supervision finish",
			sess: proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle},
			extra: []proto.Item{
				{ID: "fin#0", Seq: 23, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "fin-1", ToolName: "mcp__persona__supervision_finish", TS: now},
				{ID: "fin-r#0", Seq: 24, Role: "user", Kind: proto.KindToolResult, ToolUseID: "fin-1", Text: `{"visibility":"silent"}`, TS: now},
			},
			wantState: db.TurnDone, wantSends: 0,
		},
		{
			name:      "user stop",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle, Capabilities: &proto.SessionCapabilities{StopCause: proto.StopUser}},
			wantState: db.TurnCancelled, wantSends: 0,
		},
		{
			name:      "turn error",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle, TurnError: "upstream failed", TurnErrorKind: proto.TurnErrorTransient},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name:      "queued input",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle, Queued: []string{"next"}},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name:      "manager relay queue",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle},
			wantState: db.TurnPending, wantSends: 0,
		},
		{
			name:      "background work",
			sess:      proto.Session{SessionID: "s1", Assistant: true, Status: proto.StatusIdle, Background: []proto.BackgroundTask{{}}},
			wantState: db.TurnPending, wantSends: 0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newResumeHarness()
			if tc.name == "manager relay queue" {
				h.fh.queuedFor = 1
			}
			delete(h.fs.rows, rapidOwnerID)
			comp := New(h.host,
				WithFinishRestart(h.fh.FinishRestart),
				WithQueuedFor(func(string) int { return h.fh.queuedFor }),
			)
			comp.RecordSystem(context.Background(), "m1", "s1", "relay-boundary-1", relayText, nil)

			h.fh.historyOK = true
			h.fh.historyRow = tc.sess
			h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
			h.fh.items = append([]proto.Item{
				{ID: "u-r#0", Seq: 20, Role: "user", Kind: proto.KindText, Text: relayText, TS: now.Add(-2 * time.Minute)},
			}, append(toolDone, tc.extra...)...)

			comp.SettleLedger(context.Background(), "m1", tc.sess)
			row := h.fs.rows[key]
			if row == nil {
				t.Fatalf("ledger row missing")
			}
			if row.State != tc.wantState || len(h.fh.sentMethods) != tc.wantSends {
				t.Fatalf("state=%s sends=%d, want %s/%d reason=%q", row.State, len(h.fh.sentMethods), tc.wantState, tc.wantSends, row.Reason)
			}

			// A repeated end event must not send a second continuation.
			comp.SettleLedger(context.Background(), "m1", tc.sess)
			if len(h.fh.sentMethods) != tc.wantSends {
				t.Fatalf("repeated settlement sent %d continuations, want %d", len(h.fh.sentMethods), tc.wantSends)
			}
		})
	}
}
