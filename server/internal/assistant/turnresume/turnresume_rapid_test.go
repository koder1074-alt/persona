package turnresume

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
	"pgregory.net/rapid"
)

// Property and state-machine tests for the foreground interrupted-turn resume
// fence. The durable ledger's once-only budget is modeled by a controllable
// fake; the tests drive the real Component.RecoverOne/Sweep/CheckAllowed
// decision chain and assert that one interrupted turn can ever produce at
// most one continuation dispatch, and only through the full fence.

var rapidResumeBase = time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)

// ---------- pure fence predicates ----------

// TestRapidProcessLivenessStallBoundary checks the exact 30s strict boundary
// and the live/unknown classification over randomized states and ages.
func TestRapidProcessLivenessStallBoundary(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		state := rapid.SampledFrom([]string{
			"", proto.ExecutionRunning, proto.ExecutionStarting, proto.ExecutionUnknown,
			proto.ExecutionStopped, proto.ExecutionOffline, "bogus",
		}).Draw(t, "state")
		age := time.Duration(rapid.Int64Range(0, int64(turnResumeStallAfterGone)+int64(time.Minute)).Draw(t, "ageNs"))
		live := continuationProcessLive(state)
		if state == "" || state == proto.ExecutionRunning || state == proto.ExecutionStarting || state == proto.ExecutionUnknown {
			if !live {
				t.Fatalf("state %q must be treated as live", state)
			}
		} else if live {
			t.Fatalf("state %q must be treated as gone", state)
		}
		manual := resumeStallManual(state, age)
		want := !live && age > turnResumeStallAfterGone
		if manual != want {
			t.Fatalf("resumeStallManual(%q,%v)=%v want %v", state, age, manual, want)
		}
	})
}

// TestRapidNonResumableCommandClassifies pins the four terminal slash commands.
func TestRapidNonResumableCommandClassifies(t *testing.T) {
	commands := []string{"/compact", "/clear", "/exit", "/quit"}
	rapid.Check(t, func(t *rapid.T) {
		cmd := rapid.SampledFrom(commands).Draw(t, "cmd")
		prefix := rapid.SampledFrom([]string{"", "  ", "\t\n"}).Draw(t, "prefix")
		suffix := rapid.SampledFrom([]string{"", " now", " all", " keep history"}).Draw(t, "suffix")
		text := prefix + strings.ToUpper(cmd) + suffix
		if !isNonResumableCommand(text) {
			t.Fatalf("terminal command %q must be non-resumable", text)
		}
		other := rapid.SampledFrom([]string{"/resume", "/help", "/model", "/compactx", "compact", "hello /compact"}).Draw(t, "other")
		if isNonResumableCommand(other) {
			t.Fatalf("non-terminal text %q must be resumable", other)
		}
	})
}

// TestRapidSkippedTurnParams checks every skip channel.
func TestRapidSkippedTurnParams(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		params := map[string]any{}
		wantSkip := false
		switch rapid.IntRange(0, 4).Draw(t, "skipKind") {
		case 0:
			params["cache_keepalive"] = true
			wantSkip = true
		case 1:
			params["guest"] = map[string]any{}
			wantSkip = true
		case 2:
			params["origin"] = "meeting"
			wantSkip = true
		case 3:
			params["message_source"] = &proto.MessageSource{Kind: proto.SourceMeeting}
			wantSkip = true
		}
		if got := isSkippedTurnParams(params); got != wantSkip {
			t.Fatalf("isSkippedTurnParams(%v)=%v want %v", params, got, wantSkip)
		}
		if isSkippedTurnParams(nil) {
			t.Fatal("nil params must not be skipped")
		}
	})
}

// TestRapidSystemTurnIDAndCloneParams pins id prefixing and the narrow param copy.
func TestRapidSystemTurnIDAndCloneParams(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		params := map[string]any{}
		if rapid.Bool().Draw(t, "once") {
			params["once_id"] = rapid.StringMatching(`[a-z0-9-]{1,12}`).Draw(t, "once")
		}
		if rapid.Bool().Draw(t, "client") {
			params["client_msg_id"] = rapid.StringMatching(`[a-z0-9:_-]{1,16}`).Draw(t, "client")
		}
		text := rapid.StringMatching(`[a-z ]{0,20}`).Draw(t, "text")
		id := systemTurnID(params, text)
		if !strings.HasPrefix(id, transcript.SystemTurnClientIDPrefix) {
			t.Fatalf("system id %q must carry sys-turn prefix", id)
		}
		config := turnConfigFromParams(map[string]any{
			"launcher": "agy", "model": "m", "effort": "high", "permission_mode": "plan",
			"session_id": "must-not-copy", "cache_keepalive": true, "text": "must-not-copy",
		})
		if config.Launcher != "agy" || config.Model == nil || *config.Model != "m" ||
			config.Effort == nil || *config.Effort != "high" || config.PermissionMode != "plan" {
			t.Fatalf("config extraction dropped whitelisted fields: %+v", config)
		}
		if config.ModelFingerprint != "" || config.Exec != nil || config.Orchestrator != nil {
			t.Fatalf("unexpected snapshot content: %+v", config)
		}
	})
}

// ---------- controllable recovery harness ----------

const rapidOwnerID = "owner-msg-1"

func rapidEligibleItems(ownerID string) []proto.Item {
	return []proto.Item{
		{ID: "u1#0", Seq: 10, Role: "user", Kind: proto.KindText, Text: "check logs", ClientMsgID: ownerID},
		{ID: "a1#0", Seq: 11, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "t1", ToolName: "Read"},
		{ID: "r1#0", Seq: 12, Role: "user", Kind: proto.KindToolResult, ToolUseID: "t1", Text: "ok"},
	}
}

// rapidFenceLedger wraps the package's in-test fake with the extra fence
// injections the property suite needs while keeping the real DB-shaped state
// transitions for claim/dispatch.
type rapidFenceLedger struct {
	*fakeTurnStore
	forceDispatch bool
	dispatchOK    bool
	dispatchErr   error
	dispatchCalls int

	checkOverride *bool
	checkErr      error
	claimErr      error
	claimReason   string

	channelRaw json.RawMessage
	settingErr error
}

func (l *rapidFenceLedger) TurnResumeDispatchCurrent(ctx context.Context, f db.TurnResumeFence, token string) (bool, error) {
	l.dispatchCalls++
	if l.dispatchErr != nil {
		return false, l.dispatchErr
	}
	if l.forceDispatch {
		return l.dispatchOK, nil
	}
	return l.fakeTurnStore.TurnResumeDispatchCurrent(ctx, f, token)
}

func (l *rapidFenceLedger) TurnResumeCheckByToken(ctx context.Context, machine, session, id, token string) (bool, error) {
	if l.checkErr != nil {
		return false, l.checkErr
	}
	if l.checkOverride != nil {
		return *l.checkOverride, nil
	}
	return l.fakeTurnStore.TurnResumeCheckByToken(ctx, machine, session, id, token)
}

func (l *rapidFenceLedger) ClaimTurnResume(ctx context.Context, f db.TurnResumeFence, token string, ttl time.Duration) (*db.TurnResumeClaim, error) {
	l.claimCalls++
	r := l.rows[f.ClientMsgID]
	if r == nil {
		return &db.TurnResumeClaim{Reason: db.TurnClaimNotReady}, nil
	}
	if l.claimErr != nil {
		err := l.claimErr
		l.claimErr = nil
		return nil, err
	}
	if l.claimReason != "" {
		reason := l.claimReason
		l.claimReason = ""
		return &db.TurnResumeClaim{Turn: r, Reason: reason}, nil
	}
	replace := f.PreviousClaimToken != "" && r.State == db.TurnResuming && r.ClaimToken == f.PreviousClaimToken && r.ResumeClaims() < db.MaxResumeClaims
	if !replace && (r.State == db.TurnResuming || r.ResumeSpent()) {
		return &db.TurnResumeClaim{Turn: r, Reason: db.TurnClaimBudget}, nil
	}
	if r.State == db.TurnCancelled || r.State == db.TurnDone || r.State == db.TurnNeedsManual {
		return &db.TurnResumeClaim{Turn: r, Reason: r.Reason, Permanent: true}, nil
	}
	if l.ownerGen != f.OwnerGeneration || l.latest != f.ClientMsgID {
		return &db.TurnResumeClaim{Turn: r, Reason: db.TurnClaimNewInput, Permanent: true}, nil
	}
	if l.stopGen != f.StopGeneration {
		return &db.TurnResumeClaim{Turn: r, Reason: db.TurnClaimStop, Permanent: true}, nil
	}
	if !replace && r.State != db.TurnRecoverable {
		return &db.TurnResumeClaim{Turn: r, Reason: db.TurnClaimNotReady}, nil
	}
	claimRow(r, token)
	return &db.TurnResumeClaim{Turn: r}, nil
}

func (l *rapidFenceLedger) Setting(ctx context.Context, key string, out any) (bool, error) {
	if key == "channels.state" && len(l.channelRaw) > 0 {
		if l.settingErr != nil {
			return false, l.settingErr
		}
		if err := json.Unmarshal(l.channelRaw, out); err != nil {
			return false, err
		}
		return true, nil
	}
	return l.fakeTurnStore.Setting(ctx, key, out)
}

type rapidFenceHost struct {
	*fakeTurnHost
	led *rapidFenceLedger
}

func (h *rapidFenceHost) Store() platform.Store { return h.led }

type resumeHarness struct {
	conv *db.LogicalConversation
	fs   *fakeTurnStore
	fh   *fakeTurnHost
	led  *rapidFenceLedger
	host *rapidFenceHost
	comp *Component
}

func newResumeHarness() *resumeHarness {
	conv := &db.LogicalConversation{
		MachineID: "m1", SessionID: "s1", Epoch: 1,
		Segments: []logwire.Segment{{
			ID: "seg-1", MachineID: "m1", SessionID: "s1", State: "active",
			Engine: "claude", Launcher: "claude",
		}},
	}
	fs := newFakeTurnStore(conv)
	fh := &fakeTurnHost{
		store:     fs,
		execution: proto.AssistantExecution{State: proto.ExecutionStopped, Source: "native"},
		items:     rapidEligibleItems(rapidOwnerID),
	}
	led := &rapidFenceLedger{fakeTurnStore: fs}
	host := &rapidFenceHost{fakeTurnHost: fh, led: led}
	h := &resumeHarness{conv: conv, fs: fs, fh: fh, led: led, host: host, comp: New(host, WithFinishRestart(fh.FinishRestart))}
	h.comp.RecordOwner(context.Background(), "m1", "s1", rapidOwnerID, "check logs", nil)
	h.fs.rows[rapidOwnerID].CreatedAt = time.Now().Add(-time.Minute)
	return h
}

func (h *resumeHarness) row() db.TurnExecution { return *h.fs.rows[rapidOwnerID] }
func (h *resumeHarness) sends() int            { return len(h.fh.sentMethods) }
func (h *resumeHarness) resetDispatchGate() {
	h.led.forceDispatch = false
	h.led.dispatchErr = nil
}

// ---------- gate matrix: every ineligible combination never dispatches ----------

type rapidBlocker int

const (
	rapidBlockerNone rapidBlocker = iota
	rapidBlockerConvDeleted
	rapidBlockerConvMissing
	rapidBlockerEpoch
	rapidBlockerOwnerGen
	rapidBlockerLatest
	rapidBlockerStopGen
	rapidBlockerSegmentID
	rapidBlockerSegmentMachine
	rapidBlockerSegmentSession
	rapidBlockerConfigFingerprint
	rapidBlockerEmptyEngine
	rapidBlockerLiveProcess
	rapidBlockerStartingProcess
	rapidBlockerUnknownProcess
	rapidBlockerOfflineRuntime
	rapidBlockerEmptyTranscript
	rapidBlockerNoOwner
	rapidBlockerNewInput
	rapidBlockerStoppedNotice
	rapidBlockerBadBoundary
	rapidBlockerBudget
	rapidBlockerDispatchLost
	rapidBlockerDispatchError
)

func (h *resumeHarness) applyBlocker(b rapidBlocker) {
	switch b {
	case rapidBlockerNone:
	case rapidBlockerConvDeleted:
		h.conv.Deleted = true
	case rapidBlockerConvMissing:
		h.fs.conv = nil
	case rapidBlockerEpoch:
		h.conv.Epoch = 2
	case rapidBlockerOwnerGen:
		h.fs.ownerGen++
	case rapidBlockerLatest:
		h.fs.latest = "newer-owner-id"
	case rapidBlockerStopGen:
		h.fs.stopGen++
	case rapidBlockerSegmentID:
		h.conv.Segments[0].ID = "seg-2"
	case rapidBlockerSegmentMachine:
		h.conv.Segments[0].MachineID = "worker"
	case rapidBlockerSegmentSession:
		h.conv.Segments[0].SessionID = "phys-2"
	case rapidBlockerConfigFingerprint:
		h.fs.rows[rapidOwnerID].ConfigFingerprint = []byte("0123456789abcdef0123456789abcdef")
	case rapidBlockerEmptyEngine:
		h.conv.Segments[0].Engine = ""
		h.conv.Segments[0].Launcher = ""
	case rapidBlockerLiveProcess:
		h.fh.execution = proto.AssistantExecution{State: proto.ExecutionRunning}
	case rapidBlockerStartingProcess:
		h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStarting}
	case rapidBlockerUnknownProcess:
		h.fh.execution = proto.AssistantExecution{State: proto.ExecutionUnknown}
	case rapidBlockerOfflineRuntime:
		h.fh.execution = proto.AssistantExecution{State: proto.ExecutionOffline, Source: "runtime"}
	case rapidBlockerEmptyTranscript:
		h.fh.items = nil
	case rapidBlockerNoOwner:
		h.fh.items = []proto.Item{{ID: "x#0", Seq: 1, Role: "user", Kind: proto.KindText, Text: "unrelated"}}
	case rapidBlockerNewInput:
		h.fh.items = append(rapidEligibleItems(rapidOwnerID),
			proto.Item{ID: "u2#0", Seq: 13, Role: "user", Kind: proto.KindText, Text: "another message", ClientMsgID: "owner-msg-2"})
	case rapidBlockerStoppedNotice:
		h.fh.items = append(rapidEligibleItems(rapidOwnerID),
			proto.Item{ID: "n1#0", Seq: 13, Role: "user", Kind: proto.KindNotice, Text: transcript.InterruptedNotice})
	case rapidBlockerBadBoundary:
		h.fh.items = []proto.Item{
			{ID: "u1#0", Seq: 10, Role: "user", Kind: proto.KindText, Text: "check logs", ClientMsgID: rapidOwnerID},
			{ID: "a1#0", Seq: 11, Role: "assistant", Kind: proto.KindToolUse, ToolName: "Read"},
		}
	case rapidBlockerBudget:
		h.fs.rows[rapidOwnerID].AutoResumeCount = 1
	case rapidBlockerDispatchLost:
		h.led.forceDispatch = true
		h.led.dispatchOK = false
	case rapidBlockerDispatchError:
		h.led.forceDispatch = true
		h.led.dispatchErr = context.DeadlineExceeded
	}
}

// TestRapidRecoverOneGateMatrix exercises every fence family under random
// timestamps and confirms only the fully eligible combination dispatches.
func TestRapidRecoverOneGateMatrix(t *testing.T) {
	blockers := []rapidBlocker{
		rapidBlockerNone, rapidBlockerConvDeleted, rapidBlockerConvMissing, rapidBlockerEpoch,
		rapidBlockerOwnerGen, rapidBlockerLatest, rapidBlockerStopGen, rapidBlockerSegmentID,
		rapidBlockerSegmentMachine, rapidBlockerSegmentSession, rapidBlockerConfigFingerprint,
		rapidBlockerEmptyEngine, rapidBlockerLiveProcess, rapidBlockerStartingProcess,
		rapidBlockerUnknownProcess, rapidBlockerOfflineRuntime, rapidBlockerEmptyTranscript,
		rapidBlockerNoOwner, rapidBlockerNewInput, rapidBlockerStoppedNotice,
		rapidBlockerBadBoundary, rapidBlockerBudget, rapidBlockerDispatchLost, rapidBlockerDispatchError,
	}
	rapid.Check(t, func(t *rapid.T) {
		b := rapid.SampledFrom(blockers).Draw(t, "blocker")
		h := newResumeHarness()
		h.fs.rows[rapidOwnerID].UpdatedAt = rapidResumeBase.Add(-time.Duration(rapid.Int64Range(0, 100000).Draw(t, "ageSec")) * time.Second)
		h.applyBlocker(b)
		h.comp.RecoverOne(context.Background(), h.row())
		if b == rapidBlockerNone {
			if h.sends() != 1 {
				t.Fatalf("eligible turn must dispatch exactly once, got %d", h.sends())
			}
			if h.fh.sentMethods[0] != assistantwire.DeviceSessionSendOnce {
				t.Fatalf("method=%q want send_once", h.fh.sentMethods[0])
			}
		} else if h.sends() != 0 {
			t.Fatalf("blocker %d allowed a continuation dispatch (%d sends)", b, h.sends())
		}
		if h.sends() > 1 {
			t.Fatal("more than one dispatch in a single recovery pass")
		}
	})
}

// TestRapidDispatchFenceLossBlocksSend is the focused minimal counterexample
// for the pre-send durable fence: a claim that loses its fence before send
// must never reach the node RPC.
func TestRapidDispatchFenceLossBlocksSend(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		h := newResumeHarness()
		h.led.forceDispatch = true
		h.led.dispatchOK = false
		h.comp.RecoverOne(context.Background(), h.row())
		if h.sends() != 0 {
			t.Fatalf("dispatch fence lost but %d continuation(s) were sent", h.sends())
		}
		if h.led.dispatchCalls == 0 {
			t.Fatal("the pre-send dispatch fence was not consulted")
		}
	})
}

// ---------- once-only state machine across repeated/out-of-order signals ----------

type resumeSM struct {
	h *resumeHarness
}

func newResumeSM() *resumeSM { return &resumeSM{h: newResumeHarness()} }

func (m *resumeSM) Recover(t *rapid.T) {
	m.h.comp.RecoverOne(context.Background(), m.h.row())
}

func (m *resumeSM) RepeatedRecover(t *rapid.T) {
	for i := 0; i < rapid.IntRange(2, 6).Draw(t, "repeat"); i++ {
		m.h.comp.RecoverOne(context.Background(), m.h.row())
	}
}

func (m *resumeSM) NewerOwner(t *rapid.T) {
	m.h.fs.ownerGen++
	m.h.fs.latest = "owner-msg-new"
}

func (m *resumeSM) Stop(t *rapid.T) { m.h.fs.stopGen++ }

func (m *resumeSM) EpochChange(t *rapid.T) { m.h.conv.Epoch++ }

func (m *resumeSM) SegmentChange(t *rapid.T) { m.h.conv.Segments[0].ID = "seg-next" }

func (m *resumeSM) DeleteConversation(t *rapid.T) { m.h.conv.Deleted = true }

func (m *resumeSM) LiveProcess(t *rapid.T) {
	m.h.fh.execution = proto.AssistantExecution{State: proto.ExecutionRunning}
}

func (m *resumeSM) DeadProcess(t *rapid.T) {
	m.h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "native"}
}

func (m *resumeSM) ToggleTranscript(t *rapid.T) {
	switch rapid.IntRange(0, 3).Draw(t, "transcript") {
	case 0:
		m.h.fh.items = rapidEligibleItems(rapidOwnerID)
	case 1:
		m.h.fh.items = append(rapidEligibleItems(rapidOwnerID),
			proto.Item{ID: "a2#0", Seq: 13, Role: "assistant", Kind: proto.KindText, Text: "final answer"})
	case 2:
		m.h.fh.items = nil
	case 3:
		m.h.fh.items = append(rapidEligibleItems(rapidOwnerID),
			proto.Item{ID: "u2#0", Seq: 13, Role: "user", Kind: proto.KindText, Text: "new", ClientMsgID: "owner-msg-2"})
	}
}

func (m *resumeSM) LoseDispatchFence(t *rapid.T) {
	m.h.led.forceDispatch = true
	m.h.led.dispatchOK = false
}

func (m *resumeSM) RestoreDispatchFence(t *rapid.T) { m.h.resetDispatchGate() }

func (m *resumeSM) Check(t *rapid.T) {
	t.Helper()
	if m.h.sends() > 1 {
		t.Fatalf("the interrupted turn was dispatched %d times; once-only fence violated", m.h.sends())
	}
	if n := m.h.fs.rows[rapidOwnerID].AutoResumeCount; n > 1 {
		t.Fatalf("automatic resume budget consumed %d times", n)
	}
	for _, method := range m.h.fh.sentMethods {
		if method != assistantwire.DeviceSessionSendOnce {
			t.Fatalf("unexpected dispatch method %q", method)
		}
	}
}

func TestRapidRecoverOneOnceOnlyStateMachine(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		sm := newResumeSM()
		t.Repeat(rapid.StateMachineActions(sm))
	})
}

// TestRapidSweepTimeFences verifies the startup sweep's CreatedAt/UpdatedAt
// fences independently of the recovery chain.
func TestRapidSweepTimeFences(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		h := newResumeHarness()
		// Anchor to the real clock: the age fence uses time.Since.
		started := time.Now()
		createdBeforeStart := rapid.Bool().Draw(t, "createdBeforeStart")
		updatedOld := rapid.Bool().Draw(t, "updatedOld")
		row := h.fs.rows[rapidOwnerID]
		if createdBeforeStart {
			row.CreatedAt = started.Add(-time.Minute)
		} else {
			row.CreatedAt = started.Add(time.Minute)
		}
		if updatedOld {
			row.UpdatedAt = started.Add(-turnResumeMinAge - 2*time.Second)
		} else {
			row.UpdatedAt = started.Add(-time.Second)
		}
		h.comp.Sweep(context.Background(), started)
		wantSend := createdBeforeStart && updatedOld
		if wantSend && h.sends() != 1 {
			t.Fatalf("old row must be recovered: sends=%d", h.sends())
		}
		if !wantSend && h.sends() != 0 {
			t.Fatalf("fresh/young row must be skipped: sends=%d", h.sends())
		}
	})
}

// TestRapidSameProcessEligibilityFences generates every durable row shape that
// the periodic sweep can observe after the current manager started. Ordinary
// pending/running rows stay unclaimed; recoverable rows and a resuming row with
// a claim token are observed through the same transcript/claim fence.
func TestRapidSameProcessEligibilityFences(t *testing.T) {
	restartText := "[Notice] All your subagents and background tasks have been stopped due to server restart."
	rapid.Check(t, func(t *rapid.T) {
		name := rapid.StringMatching(`[a-z0-9]{1,10}`).Draw(t, "name")
		h, key, _, items := systemRelayFixture(t, "rapid-"+name)
		h.fh.execution = proto.AssistantExecution{
			State: proto.ExecutionStopped, Source: "runtime", Harness: "agy", StopCause: proto.StopRestart,
		}
		items = append(items, proto.Item{
			ID: "restart", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: restartText,
		})
		h.fh.items = items

		state := rapid.SampledFrom([]string{
			"pending", "running", "recoverable-empty", "recoverable-refused",
			"resuming-claimed", "resuming-unclaimed", "resuming-by-claim",
		}).Draw(t, "state")
		row := h.fs.rows[key]
		row.CreatedAt = time.Now().Add(time.Minute)
		row.UpdatedAt = time.Now().Add(-time.Minute)
		wantSends := 0
		switch state {
		case "pending":
			row.State = db.TurnPending
		case "running":
			row.State = db.TurnRunning
		case "recoverable-empty":
			row.State = db.TurnRecoverable
			row.Reason = ""
			wantSends = 1
		case "recoverable-refused":
			row.State = db.TurnRecoverable
			row.Reason = db.TurnResumeRefused
			wantSends = 1
		case "resuming-claimed":
			// A claimed continuation is selected by the sweep predicate but
			// must not be claimed again before the exact continuation settles.
			row.State = db.TurnResuming
			row.ClaimToken = "rapid-token"
			continuationID := transcript.AutoResumeClientIDPrefix + row.ClaimToken
			h.fh.items = append(h.fh.items, proto.Item{
				ID: continuationID, Seq: 24, Role: "user", Kind: proto.KindText,
				ClientMsgID: continuationID, Text: "continue",
			})
		case "resuming-unclaimed":
			row.State = db.TurnResuming
			row.ClaimToken = ""
		case "resuming-by-claim":
			row.State = db.TurnRecoverable
			row.Reason = ""
			h.comp.RecoverOne(context.Background(), *row)
			if row.State != db.TurnResuming || row.ClaimToken == "" || h.sends() != 1 {
				t.Fatalf("claim setup row=%+v sends=%d", row, h.sends())
			}
			continuationID := transcript.AutoResumeClientIDPrefix + row.ClaimToken
			h.fh.items = append(h.fh.items, proto.Item{
				ID: continuationID, Seq: 24, Role: "user", Kind: proto.KindText,
				ClientMsgID: continuationID, Text: "continue",
			})
			wantSends = 1
		}

		rows, err := h.led.InterruptedTurns(context.Background(), time.Now(), db.TurnExecution{}, 10)
		if err != nil {
			t.Fatal(err)
		}
		selected := false
		for _, selectedRow := range rows {
			if selectedRow.ClientMsgID == key {
				selected = true
			}
		}
		wantSelected := state != "pending" && state != "running" && state != "resuming-unclaimed"
		if selected != wantSelected {
			t.Fatalf("state=%s selected=%v want %v rows=%+v", state, selected, wantSelected, rows)
		}

		h.comp.Sweep(context.Background(), time.Now())
		if h.sends() > 1 {
			t.Fatalf("state=%s sent %d continuations, want at most one", state, h.sends())
		}
		if h.sends() != wantSends {
			t.Fatalf("state=%s sends=%d, want %d; row=%+v", state, h.sends(), wantSends, row)
		}
	})
}

// TestRapidSameProcessEndEventEvidenceFences randomizes the transcript tail and
// execution liveness. Only a trailing restart notice with a known dead process
// can turn an unknown-stop end event into restart recovery; an early notice
// followed by later work or interruption remains historical evidence.
func TestRapidSameProcessEndEventEvidenceFences(t *testing.T) {
	restartText := "[Notice] All your subagents and background tasks have been stopped due to server restart."
	rapid.Check(t, func(t *rapid.T) {
		name := rapid.StringMatching(`[a-z0-9]{1,10}`).Draw(t, "name")
		now := time.Now()
		h, key, sess, items := systemRelayFixture(t, "rapid-evidence-"+name)
		pattern := rapid.SampledFrom([]string{
			"early-notice-later-interrupt", "early-notice-later-work", "trailing-notice",
			"interrupt-then-notice", "no-notice", "prior-turn-notice",
		}).Draw(t, "pattern")
		live := rapid.Bool().Draw(t, "liveExecution")
		executionErr := rapid.Bool().Draw(t, "executionErr")
		if executionErr {
			h.fh.executionErr = errors.New("execution unavailable")
		}
		switch pattern {
		case "early-notice-later-interrupt":
			items = append(items, proto.Item{ID: "early", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: restartText, TS: now})
			items = append(items,
				proto.Item{ID: "tool2", Seq: 24, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "w2"},
				proto.Item{ID: "result2", Seq: 25, Role: "user", Kind: proto.KindToolResult, ToolUseID: "w2"},
				proto.Item{ID: "interrupt", Seq: 26, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice},
			)
			sess.Status = proto.StatusInterrupted
		case "early-notice-later-work":
			items = append(items, proto.Item{ID: "early", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: restartText, TS: now})
			items = append(items,
				proto.Item{ID: "tool2", Seq: 24, Role: "assistant", Kind: proto.KindToolUse, ToolUseID: "w2"},
				proto.Item{ID: "result2", Seq: 25, Role: "user", Kind: proto.KindToolResult, ToolUseID: "w2"},
			)
			sess.Status = proto.StatusDone
		case "prior-turn-notice":
			items = append([]proto.Item{{ID: "prior", Seq: 19, Role: "system", Kind: proto.KindNotice, Text: restartText, TS: now}}, items...)
			sess.Status = proto.StatusDone
		case "trailing-notice":
			items = append(items, proto.Item{ID: "restart", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: restartText, TS: now})
			sess.Status = proto.StatusInterrupted
		case "interrupt-then-notice":
			items = append(items,
				proto.Item{ID: "interrupt", Seq: 23, Role: "system", Kind: proto.KindNotice, Text: transcript.InterruptedNotice, TS: now},
				proto.Item{ID: "restart", Seq: 24, Role: "system", Kind: proto.KindNotice, Text: restartText, TS: now},
			)
			sess.Status = proto.StatusInterrupted
		}
		if live && !executionErr {
			h.fh.execution = proto.AssistantExecution{State: proto.ExecutionRunning, Source: "native"}
		} else if !executionErr {
			h.fh.execution = proto.AssistantExecution{State: proto.ExecutionStopped, Source: "runtime", Harness: "agy"}
		}
		h.fh.historyOK = true
		h.fh.historyRow = sess
		h.fh.items = items
		h.comp.SettleLedger(context.Background(), "m1", sess)

		wantSend := !live && !executionErr && (pattern == "trailing-notice" || pattern == "interrupt-then-notice")
		wantSends := 0
		if wantSend {
			wantSends = 1
		}
		if h.sends() != wantSends {
			t.Fatalf("pattern=%s live=%v sends=%d want %d; row=%+v", pattern, live, h.sends(), wantSends, h.fs.rows[key])
		}
	})
}

// ---------- CheckAllowed fence ----------

// TestRapidCheckAllowedContract checks the node pre-write fence over malformed
// and partial requests, missing/deleted conversations and ledger verdicts.
func TestRapidCheckAllowedContract(t *testing.T) {
	valid := json.RawMessage(`{"session_id":"s1","owner_client_msg_id":"owner-msg-1","claim_token":"tok"}`)
	cases := []struct {
		name string
		raw  json.RawMessage
		req  bool
	}{
		{"valid", valid, true},
		{"malformed", json.RawMessage(`{not json`), false},
		{"missing-session", json.RawMessage(`{"owner_client_msg_id":"m","claim_token":"t"}`), false},
		{"missing-owner", json.RawMessage(`{"session_id":"s","claim_token":"t"}`), false},
		{"missing-token", json.RawMessage(`{"session_id":"s","owner_client_msg_id":"m"}`), false},
		{"empty-fields", json.RawMessage(`{"session_id":"","owner_client_msg_id":"","claim_token":""}`), false},
		{"empty-object", json.RawMessage(`{}`), false},
	}
	rapid.Check(t, func(t *rapid.T) {
		h := newResumeHarness()
		c := rapid.SampledFrom(cases).Draw(t, "case")
		convOK := rapid.Bool().Draw(t, "convOK")
		if !convOK {
			if rapid.Bool().Draw(t, "deleted") {
				h.conv.Deleted = true
			} else {
				h.fs.conv = nil
			}
		}
		checkOK := rapid.Bool().Draw(t, "checkOK")
		h.led.checkOverride = &checkOK
		checkErr := rapid.Bool().Draw(t, "checkErr")
		if checkErr {
			h.led.checkErr = errors.New("ledger unavailable")
		}

		got := CheckAllowed(context.Background(), h.host, "m1", c.raw)
		want := c.req && convOK && checkOK && !checkErr
		if got != want {
			t.Fatalf("CheckAllowed(%s,convOK=%v,checkOK=%v,checkErr=%v)=%v want %v",
				c.name, convOK, checkOK, checkErr, got, want)
		}
	})
}

// ---------- channel notice decision ----------

func TestRapidInterruptedNoticeDecision(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		h := newResumeHarness()
		contribution := rapid.SampledFrom([]string{"larkx", "feishu", "chat"}).Draw(t, "contribution")
		replyTo := rapid.SampledFrom([]string{"r1", "r2", "r3"}).Draw(t, "replyTo")
		usePrevious := rapid.Bool().Draw(t, "previous")
		runLive := rapid.Bool().Draw(t, "liveRun")
		runRecalled := rapid.Bool().Draw(t, "recalled")
		runOtherMachine := rapid.Bool().Draw(t, "otherMachine")
		runOtherMessage := rapid.Bool().Draw(t, "otherMessage")
		turnKind := rapid.IntRange(0, 3).Draw(t, "turnKind")
		hasAnchor := rapid.Bool().Draw(t, "anchor")
		anchorComplete := rapid.Bool().Draw(t, "anchorComplete")
		state := channelState{ChannelAnchor: map[string]channelAnchor{}}
		if hasAnchor {
			a := channelAnchor{Contribution: contribution, ReplyTo: replyTo}
			if !anchorComplete {
				a.ReplyTo = ""
			}
			if usePrevious {
				state.ChannelAnchor[anchorKey("m1", "s1")] = channelAnchor{Contribution: "other", ReplyTo: "other-reply", Sequence: 2, Previous: []channelAnchor{a}}
			} else {
				state.ChannelAnchor[anchorKey("m1", "s1")] = a
			}
		}
		if runLive {
			r := channelRun{MachineID: "m1", SessionID: "s1", Channel: contribution, ReplyTo: replyTo, Recalled: runRecalled}
			if runOtherMachine {
				r.MachineID = "m2"
			}
			if runOtherMessage {
				r.ReplyTo, r.MsgIDs = "other-message", []string{channel.ClientMsgID(contribution, "other-message")}
			}
			state.Runs = []channelRun{r}
		}
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		h.led.channelRaw = raw
		te := db.TurnExecution{Machine: "m1", Session: "s1"}
		switch turnKind {
		case 0:
			te.ClientMsgID = channel.ClientMsgID(contribution, replyTo)
		case 1:
			te.ClientMsgID = "3f2a9c1e-1111-4222-8333-444455556666"
		case 2:
			te.ClientMsgID = ""
		case 3:
			te.ClientMsgID = transcript.SystemTurnClientIDPrefix + channel.ClientMsgID(contribution, replyTo)
		}
		h.comp.notifyInterruptedChannel(context.Background(), te)

		liveRunBlocks := runLive && !runRecalled && !runOtherMachine && !runOtherMessage
		wantCall := turnKind == 0 && !liveRunBlocks && hasAnchor && anchorComplete
		if wantCall && h.fh.appCalls != 1 {
			t.Fatalf("valid channel anchor with no owning live run must post one notice, appCalls=%d", h.fh.appCalls)
		}
		if !wantCall && h.fh.appCalls != 0 {
			t.Fatalf("notice must be suppressed (turnKind=%d live=%v recalled=%v otherMachine=%v otherMessage=%v anchor=%v complete=%v), appCalls=%d",
				turnKind, runLive, runRecalled, runOtherMachine, runOtherMessage, hasAnchor, anchorComplete, h.fh.appCalls)
		}
	})
}
