package turnresume

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/callerror"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	todoruntime "github.com/nwverse/persona/server/internal/assistant/todo/runtime"
	"github.com/nwverse/persona/server/internal/assistant/turnrecovery"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/modelretry/httpstatus"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/textfmt"
	"github.com/nwverse/persona/server/internal/transcript"
	"github.com/nwverse/persona/server/internal/turnerr"
)

const (
	turnResumeScanEvery = 15 * time.Second
	turnResumeMinAge    = 8 * time.Second
	// turnResumeMaxIdle bounds how long before the manager started the turn may have
	// last been active and still count as interrupted by the restart.
	turnResumeMaxIdle = 30 * time.Minute
	// turnResumeNoticeAge is how long after its last activity a turn may still get a notice
	// or a continuation. Without it, the first scan after an upgrade would leave a notice in
	// every old conversation with an unfinished turn.
	turnResumeNoticeAge = 24 * time.Hour
	// turnResumeInputGrace is how long an accepted input may be missing from the
	// transcript after a restart. It can still be queued for another delivery.
	turnResumeInputGrace = 3 * time.Minute
	turnResumeClaimTTL   = 2 * time.Minute
	turnResumeBatch      = 50
	// turnResumeStallAfterGone is how long a process-gone continuation with no
	// final answer is observed before it is handed to manual recovery. The clock
	// only starts once assistant.execution says the runtime is no longer live;
	// a running long-context request is never bounded by this timeout.
	turnResumeStallAfterGone = 30 * time.Second
)

// continuationProcessLive reports whether the node still owns the continuation
// process. Unknown is treated as live: a probe we cannot classify must not be
// used to declare the continuation dead while it may still be running.
func continuationProcessLive(state string) bool {
	switch state {
	case "", proto.ExecutionRunning, proto.ExecutionStarting, proto.ExecutionUnknown:
		return true
	default:
		return false
	}
}

// ProcessRunning tells whether the node knows a process to be running for the conversation,
// at work or not. Anything it cannot say for sure is no.
func ProcessRunning(h Host) func(ctx context.Context, machine, session string) bool {
	return func(ctx context.Context, machine, session string) bool {
		raw, err := h.ReadOnlyPhysical(ctx, machine, "assistant.execution", map[string]any{"session_id": session})
		var execution proto.AssistantExecution
		return err == nil && json.Unmarshal(raw, &execution) == nil && execution.State == proto.ExecutionRunning
	}
}

// resumeStallManual decides whether a resuming row whose transcript still has
// no final answer may be handed to manual recovery. A live or unclassifiable
// process is never stalled by the clock; only a gone process after the grace
// window is.
func resumeStallManual(executionState string, sinceUpdate time.Duration) bool {
	if continuationProcessLive(executionState) {
		return false
	}
	return sinceUpdate > turnResumeStallAfterGone
}

// sameProcessRestartEvidence proves that a settled end event was caused by a
// node/runtime restart or worker kill, rather than an ordinary silent system
// round. A StopCause from the row/end event is authoritative. For external
// runtimes, a dead execution plus the runtime's server-restart notice is
// evidence; an agy worker killed by SIGTERM/SIGKILL during a companion upgrade
// is the direct crash evidence. Unknown or merely idle evidence fails closed.
func sameProcessRestartEvidence(end *proto.Session, row proto.Session, listed bool, execution proto.AssistantExecution, executionKnown bool, items []proto.Item) bool {
	// A cached stop cause is not proof while the physical process is live or
	// the execution state cannot be read. Fail closed before trusting either
	// the end event or the session row.
	if !executionKnown || continuationProcessLive(execution.State) {
		return false
	}
	if end != nil && end.Capabilities != nil && end.Capabilities.StopCause == proto.StopRestart {
		return true
	}
	if listed && row.Capabilities != nil && row.Capabilities.StopCause == proto.StopRestart {
		return true
	}
	if executionKnown && execution.StopCause == proto.StopRestart && !continuationProcessLive(execution.State) {
		return true
	}
	if hasTrailingServerRestartNotice(items) {
		return true
	}
	if end != nil && turnrecovery.CleanWorkerProcessExit(*end) {
		return true
	}
	return false
}

// hasTrailingServerRestartNotice accepts only a restart notice at the end of
// the current segment. Compaction metadata may follow it; any later turn
// activity or interruption proves the earlier notice belongs to an older
// segment and must not justify rewriting a later stop as a restart.
func hasTrailingServerRestartNotice(items []proto.Item) bool {
	for i := len(items) - 1; i >= 0; i-- {
		it := items[i]
		if meta, _ := transcript.IsCompactionMetaItem(it); meta {
			continue
		}
		return transcript.IsServerRestartNotice(it)
	}
	return false
}

// currentTurnEvidenceItems limits transcript evidence to the turn being settled.
// The first assessment can stop at an InterruptedNotice before a trailing
// ServerRestartNotice is seen, while earlier rounds on the same page must not
// become evidence for the current input.
func currentTurnEvidenceItems(items []proto.Item, boundary transcript.TurnResumeBoundary, t db.TurnExecution) []proto.Item {
	if t.State == db.TurnResuming && t.ClaimToken != "" {
		continuationID := transcript.AutoResumeClientIDPrefix + t.ClaimToken
		for i, it := range items {
			if it.Role == "user" && it.ClientMsgID == continuationID {
				return subsequentTurnSegment(items, i+1, it)
			}
		}
		return nil
	}

	ownerSeq := boundary.OwnerSeq()
	if ownerSeq <= 0 {
		return nil
	}
	var start int
	for i, it := range items {
		if it.Seq == ownerSeq {
			start = i + 1
			break
		}
	}
	if start == 0 {
		return boundary.OwnerItems(items)
	}
	return subsequentTurnSegment(items, start, items[start-1])
}

func subsequentTurnSegment(items []proto.Item, start int, owner proto.Item) []proto.Item {
	var out []proto.Item
	inOwnerOpening := true
	for _, it := range items[start:] {
		if it.Role == "user" && it.ToolUseID == "" &&
			(it.Kind == proto.KindText || it.Kind == proto.KindImage) {
			if inOwnerOpening && isSameOwnerPromptPart(owner, it) {
				continue
			}
			inOwnerOpening = false
			break
		}
		inOwnerOpening = false
		out = append(out, it)
	}
	return out
}

// isSameOwnerPromptPart is the local equivalent of transcript's unexported
// multipart-opening predicate. The transcript package stays frozen; only the
// narrow delivery/ID/sequence check needed to scope restart evidence lives here.
func isSameOwnerPromptPart(owner, it proto.Item) bool {
	if it.Queued != owner.Queued || it.Withdrawn || it.Wake || it.From != "" || it.Injected != nil ||
		prompts.ItemSource(it) != nil || prompts.ParseInjected(it.Text) != nil {
		return false
	}
	if owner.ClientMsgID != "" && it.ClientMsgID != owner.ClientMsgID &&
		!(it.Kind == proto.KindImage && it.ClientMsgID == "") {
		return false
	}
	ownerPrefix := settledInputPrefix(owner.ID)
	itemPrefix := settledInputPrefix(it.ID)
	if ownerPrefix != "" && itemPrefix != "" && ownerPrefix != itemPrefix {
		return false
	}
	if owner.Seq > 0 || it.Seq > 0 {
		return it.Seq > 0 && it.Seq == owner.Seq
	}
	return ownerPrefix != "" && ownerPrefix == itemPrefix && it.ID != owner.ID
}

func settledInputPrefix(id string) string {
	if i := strings.LastIndexByte(id, '#'); i > 0 {
		return id[:i]
	}
	return ""
}

// turnResumeLoop is active-only and deliberately slow: a live model request is
// reported running by assistant.execution and is never claimed. The durable
// ledger prevents overlapping managers from sending the same continuation.
func (c *Component) Loop(ctx context.Context, started time.Time) {
	if c.ledger() == nil {
		return
	}
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		if !c.host.Hello(ctx).Assistant.Standby {
			c.Sweep(ctx, started)
		}
		timer.Reset(turnResumeScanEvery)
	}
}

func (c *Component) Sweep(ctx context.Context, started time.Time) {
	ledger := c.ledger()
	if ledger == nil || ctx.Err() != nil {
		return
	}
	// This startup worker only recovers inputs admitted by an earlier manager
	// incarnation. A normal empty answer from the current process belongs to
	// the existing missing-reply path, not a restart recovery.
	rows, err := ledger.InterruptedTurns(ctx, started, c.scanned, turnResumeBatch)
	if err != nil {
		c.host.Logf("turn resume: scan: %v", err)
		return
	}
	// Rows that cannot be judged yet stay open. The next sweep starts behind them, and
	// wraps around after the last page, so they never keep later rows out of the batch.
	c.scanned = db.TurnExecution{}
	if len(rows) == turnResumeBatch {
		c.scanned = rows[len(rows)-1]
	}
	now := time.Now()
	for _, t := range rows {
		if ctx.Err() != nil {
			return
		}
		if now.Sub(t.UpdatedAt) < turnResumeMinAge {
			continue
		}
		c.reconcile(ctx, t, nil, started, false)
	}
}

type turnResumePage struct {
	History    string       `json:"history"`
	NextBefore int          `json:"next_before_seq"`
	Items      []proto.Item `json:"items"`
	HasMore    bool         `json:"has_more"`
}

// turnResumeScopePages bounds how many exchange pages the recovery reads to find the owner's
// interrupted input after Persona-generated rounds (supervisor reports, context snapshots) that
// were inserted after the kill.
const turnResumeScopePages = 6

func (c *Component) readResumePage(ctx context.Context, machineID, session string, before int) (turnResumePage, bool) {
	params := map[string]any{
		"session_id": session, "turns": 3, "lazy_images": true, "fold_work": false,
	}
	if before > 0 {
		params["before_seq"] = before
	}
	raw, err := c.host.ReadOnlyPhysical(ctx, machineID, assistantwire.DeviceSessionItems, params)
	var page turnResumePage
	if err != nil || json.Unmarshal(raw, &page) != nil || page.Items == nil {
		return turnResumePage{}, false
	}
	return page, true
}

// fetchScope keeps a contiguous suffix. The second result marks a window
// that ran out of pages before finding an exact delivery ID.
func (c *Component) fetchScope(ctx context.Context, machineID, physicalSession string, t db.TurnExecution) ([]proto.Item, bool, bool) {
	inputID := strings.TrimPrefix(t.ClientMsgID, transcript.SystemTurnClientIDPrefix)
	var merged []proto.Item
	seenID := map[string]bool{}
	beforeSeq := 0
	var tail turnResumePage
	gap := false
	for remaining := turnResumeScopePages; remaining > 0; remaining-- {
		page, ok := c.readResumePage(ctx, machineID, physicalSession, beforeSeq)
		if !ok {
			return nil, false, false
		}
		if beforeSeq == 0 {
			tail = page
		} else if page.History != tail.History {
			// A rewrite can replace the answer at the same sequence. Restart
			// from the tail within the original read budget.
			merged = nil
			clear(seenID)
			beforeSeq = 0
			gap = false
			continue
		}
		foundInput := false
		for _, it := range page.Items {
			key := it.ID
			if key == "" {
				key = fmt.Sprintf("%d:%s:%s", it.Seq, it.Kind, it.ToolUseID)
			}
			if seenID[key] {
				continue
			}
			seenID[key] = true
			merged = append(merged, it)
			foundInput = foundInput || inputID != "" && it.ClientMsgID == inputID && it.Role == "user" &&
				(it.Kind == proto.KindText || it.Kind == proto.KindImage)
		}
		next := page.NextBefore
		if len(page.Items) > 0 {
			next = page.Items[0].Seq
		} else if page.HasMore {
			// An empty bounded page can skip an oversized line, even an answer.
			gap = true
		}
		more := !foundInput && page.HasMore
		if more && (next <= 0 || beforeSeq > 0 && next >= beforeSeq) {
			break
		}
		// Reserve the final request for a tail check on unversioned nodes.
		legacy := tail.History == "" && !gap
		if more && remaining > 1 && !(legacy && remaining == 2) {
			beforeSeq = next
			continue
		}
		if gap {
			break
		}
		sort.SliceStable(merged, func(i, j int) bool { return merged[i].Seq < merged[j].Seq })
		// A clipped prompt cannot prove ownership of a bounded suffix.
		// Resolve it before ResumeWindow, then verify that the tail (including
		// its generation) did not change during the separate item reads.
		hydrated := more && len(t.OwnerTextHash) == sha256.Size && !transcript.IsSystemTurnID(t.ClientMsgID) &&
			c.hydrateTruncatedUserItems(ctx, machineID, physicalSession, merged, true)
		if legacy && beforeSeq > 0 && remaining == 1 {
			break
		}
		if hydrated || legacy && beforeSeq > 0 {
			current, ok := c.readResumePage(ctx, machineID, physicalSession, 0)
			if !ok || !reflect.DeepEqual(current, tail) {
				break
			}
		}
		return merged, more, true
	}
	return nil, false, false
}

func (c *Component) RecoverOne(ctx context.Context, t db.TurnExecution) {
	c.reconcile(ctx, t, nil, time.Now(), false)
}

// reconcile settles or continues one unfinished turn. end is the session whose end event
// asked for it, nil for a scan by the manager that started at started.
func (c *Component) reconcile(ctx context.Context, t db.TurnExecution, end *proto.Session, started time.Time, answerOnly bool) {
	endEvent := end != nil
	if c.conversationDisabled != nil && c.conversationDisabled(ctx, t.Machine, t.Session) {
		return
	}
	ledger, st := c.ledger(), c.logicalStore()
	if ledger == nil || st == nil {
		return
	}
	conv, err := st.LogicalConversation(ctx, t.Machine, t.Session)
	if err != nil || conv == nil || conv.Deleted {
		return
	}
	active, ok := conv.Active()
	if !ok || conv.Epoch != t.Epoch || active.ID != t.SegmentID || active.MachineID != t.SegmentMachine || active.SessionID != t.SegmentSession {
		c.finish(ctx, t, db.TurnCancelled, db.TurnClaimEpoch)
		return
	}
	ownerGen, stopGen, latest, err := ledger.ConversationTurnControls(ctx, t.Machine, t.Session)
	if err != nil {
		return
	}
	if latest != t.ClientMsgID || ownerGen != t.OwnerGeneration {
		c.finish(ctx, t, db.TurnCancelled, db.TurnClaimNewInput)
		return
	}
	if stopGen != t.StopGeneration {
		c.finish(ctx, t, db.TurnCancelled, db.TurnClaimStop)
		return
	}
	failure, failureKind := "", "" // the error the conversation rests with, unless the restart itself stopped it
	row, listed := c.host.HistorySession(ctx, active.MachineID, active.SessionID)
	cause := proto.StopUnknown
	if listed {
		if row.IsDeleted() {
			return
		}
		if row.Capabilities != nil {
			cause = row.Capabilities.StopCause
		}
	}
	// An end event can precede the history update. Neither source may
	// override an explicit stop in the other.
	if endEvent && end.Capabilities != nil && !cause.UserStopped() && end.Capabilities.StopCause != proto.StopUnknown {
		cause = end.Capabilities.StopCause
	}
	if cause.UserStopped() {
		c.finish(ctx, t, db.TurnCancelled, db.TurnClaimStop)
		return
	}
	var execution proto.AssistantExecution
	executionKnown := false
	if !endEvent {
		raw, err := c.host.ReadOnlyPhysical(ctx, active.MachineID, "assistant.execution", map[string]any{"session_id": active.SessionID})
		if err == nil && json.Unmarshal(raw, &execution) == nil {
			executionKnown = true
		}
		if err != nil || !executionKnown || continuationProcessLive(execution.State) {
			return
		}
		if execution.State != proto.ExecutionStopped && (execution.State != proto.ExecutionOffline ||
			execution.Source == "runtime" && !execution.RuntimeConnected) {
			return
		}
		// The startup sweep can run before the first refreshed history list.
		if execution.StopCause.UserStopped() {
			c.finish(ctx, t, db.TurnCancelled, db.TurnClaimStop)
			return
		}
		if execution.StopCause != proto.StopUnknown {
			cause = execution.StopCause
		}
	}
	if endEvent && (transcript.IsSystemTurnID(t.ClientMsgID) || t.State == db.TurnResuming) {
		raw, err := c.host.ReadOnlyPhysical(ctx, active.MachineID, "assistant.execution", map[string]any{"session_id": active.SessionID})
		if err == nil && json.Unmarshal(raw, &execution) == nil {
			executionKnown = true
		}
	}
	restartEvidence := false
	if endEvent {
		restartEvidence = sameProcessRestartEvidence(end, row, listed, execution, executionKnown, nil)
	}
	if restartEvidence && cause == proto.StopUnknown {
		cause = proto.StopRestart
	}
	if !endEvent && t.State == db.TurnResuming {
		// A cached stop may refer to the original turn. Native execution reads
		// the current stop record, cleared on input. An external runtime must
		// identify the interrupted input, even if its row says "restart".
		cause = execution.StopCause
		if execution.Source != "native" {
			cause = proto.StopUnknown
			if execution.Source == "runtime" && execution.RuntimeConnected && execution.State == proto.ExecutionStopped &&
				listed && row.Capabilities != nil && (row.Capabilities.StopCause == proto.StopUnknown || row.Capabilities.StopCause == proto.StopRestart) &&
				(execution.StopCause == proto.StopUnknown || execution.StopCause == proto.StopRestart) &&
				row.Capabilities.RestartInputHash == fmt.Sprintf("%x", sha256.Sum256([]byte(transcript.AutoResumeClientIDPrefix+t.ClaimToken))) {
				cause = proto.StopRestart
			}
		}
	}
	if listed && cause != proto.StopRestart {
		failure, failureKind = turnerr.LatestTurnError(row)
	}
	pageItems, limited, pageOK := c.fetchScope(ctx, active.MachineID, active.SessionID, t)
	if limited {
		pageItems, pageOK = transcript.ResumeWindow(pageItems, t.ClientMsgID, t.OwnerTextHash, t.CreatedAt)
	}
	if !pageOK {
		if !endEvent && !answerOnly && execution.State == proto.ExecutionStopped {
			c.awaitHistory(ctx, t, nil)
		}
		return
	}
	// Only a new session can have received the owner input before registration.
	var admission []time.Time
	if !t.FirstOwnerInput {
		admission = []time.Time{t.CreatedAt}
	}
	assess := func(items []proto.Item) (transcript.TurnResumeBoundary, transcript.TurnResumeReason) {
		if t.State == db.TurnResuming {
			previous := t.ResumeClaims() - 1
			if t.Reason == db.TurnResumeLastTry {
				previous-- // the refused first dispatch left no prompt
			}
			return transcript.AssessClaimedContinuation(items, t.ClientMsgID, int(t.CheckpointSeq), t.OwnerTextHash, transcript.AutoResumeClientIDPrefix+t.ClaimToken, cause, previous, admission...)
		}
		// An ordinary missing-reply prompt before restart belongs to the
		// same owner input. System turns require a fresh opening.
		settled := !transcript.IsSystemTurnID(t.ClientMsgID)
		return transcript.AssessTurnResumeWithCause(items, t.ClientMsgID, t.OwnerTextHash, cause, settled, admission...)
	}
	boundary, reason := assess(pageItems)
	if len(pageItems) == 0 && t.State != db.TurnResuming {
		// A successful empty history has no input yet, not a truncated turn.
		reason = transcript.TurnResumeNoOwner
	}
	if !limited && reason == transcript.TurnResumeNoOwner && len(t.OwnerTextHash) == 32 && c.hydrateTruncatedUserItems(ctx, active.MachineID, active.SessionID, pageItems, !transcript.IsSystemTurnID(t.ClientMsgID)) {
		boundary, reason = assess(pageItems)
	}
	if answerOnly && reason != transcript.TurnResumeAlreadyAnswered {
		return
	}
	if endEvent && reason == transcript.TurnResumeStopped && cause == proto.StopUnknown {
		// A done or idle row lists no stop cause, so the first list after a restart cannot tell the restart from a
		// stop. The node's own record can. A restart, or no answer yet, is left to the startup sweep.
		raw, err := c.host.ReadOnlyPhysical(ctx, active.MachineID, "assistant.execution", map[string]any{"session_id": active.SessionID})
		if err == nil && json.Unmarshal(raw, &execution) == nil {
			executionKnown = true
		}
		if err != nil || !executionKnown || execution.State == proto.ExecutionUnknown ||
			(execution.StopCause == proto.StopRestart &&
				!transcript.IsSystemTurnID(t.ClientMsgID) && t.State != db.TurnResuming) {
			return
		}
	}
	// Recompute evidence after fetching the transcript: a trailing runtime
	// restart notice can sit after the InterruptedNotice that ended the first
	// assessment. Current-process recoverable rows, including checkpoints whose
	// claim was deferred, use the same transcript proof.
	evidenceScope := (endEvent && (transcript.IsSystemTurnID(t.ClientMsgID) || t.State == db.TurnResuming)) ||
		(!endEvent && t.State == db.TurnRecoverable)
	if evidenceScope {
		evidenceItems := currentTurnEvidenceItems(pageItems, boundary, t)
		restartEvidence = sameProcessRestartEvidence(end, row, listed, execution, executionKnown, evidenceItems)
		if restartEvidence && cause != proto.StopRestart {
			cause = proto.StopRestart
			boundary, reason = assess(pageItems)
		}
	}
	switch reason {
	case transcript.TurnResumeAlreadyAnswered:
		c.finish(ctx, t, db.TurnDone, "final answer observed")
		return
	case transcript.TurnResumeNewInput, transcript.TurnResumeStopped:
		c.finish(ctx, t, db.TurnCancelled, reason)
		return
	}
	if t.State == db.TurnResuming {
		// An end event for the original turn can race with a claim that is
		// about to send. Only the exact continuation's own end can settle early.
		if boundary.ContinuationEnded() && transcript.TurnReachedUser(boundary.LaterItems(pageItems)) {
			c.finish(ctx, t, db.TurnDone, "the continuation reached the owner")
			return
		}
		if boundary.ContinuationEnded() && !boundary.ContinuationInterrupted() {
			c.manual(ctx, t, "continuation ended without a final answer", boundary.OwnerItemID())
			return
		}
		if endEvent && !restartEvidence {
			return
		}
		restart := reason == transcript.TurnResumeEligible && boundary.ContinuationInterrupted() && t.ClaimToken != "" && t.UpdatedAt.Before(started) &&
			!row.TurnErrorAfterWork && row.PendingInteractions == 0 && row.State != proto.StateNeedsYou
		if !restart {
			claimExpired := t.ClaimExpiresAt != nil && time.Now().After(*t.ClaimExpiresAt)
			if (claimExpired || boundary.ContinuationSeen()) && resumeStallManual(execution.State, time.Since(t.UpdatedAt)) &&
				!c.abandoned(ctx, t, lastActivity(t, boundary)) {
				c.manual(ctx, t, "continuation ended without a final answer", boundary.OwnerItemID())
			}
			return
		}
		if t.ResumeClaims() >= db.MaxResumeClaims {
			c.manual(ctx, t, db.TurnClaimBudget, boundary.OwnerItemID())
			return
		}
	}
	if endEvent {
		// A stop during teardown leaves the row for startup, as does a synthetic no-output
		// or stopped error. Only the startup sweep can dispatch.
		systemSettle := transcript.IsSystemTurnID(t.ClientMsgID) &&
			reason == transcript.TurnResumeEligible && ctx.Err() == nil &&
			restartEvidence &&
			(end.TurnError == "" || turnrecovery.CleanWorkerProcessExit(*end)) &&
			(end.Status == proto.StatusIdle || end.Status == proto.StatusDone || end.Status == proto.StatusInterrupted) &&
			!proto.HasQueuedInput(*end) && !todoruntime.BackgroundRunning(*end) &&
			(c.queuedFor == nil || c.queuedFor(t.Session) == 0)
		if reason != transcript.TurnResumeEligible || ctx.Err() != nil ||
			(cause == proto.StopRestart && !systemSettle) {
			return
		}
		switch {
		case end.TurnError == "" && end.Status != proto.StatusInterrupted && end.Status != proto.StatusOffline &&
			transcript.TurnReachedUser(boundary.OwnerItems(pageItems)):
			c.finish(ctx, t, db.TurnDone, "the turn reached the owner")
			return
		case restsWithFailure(boundary, end.TurnError, end.TurnErrorKind):
			// The session's error must belong to this owner turn.
			c.finish(ctx, t, db.TurnNeedsManual, failedTurn)
			return
		case systemSettle:
			// A manager-initiated relay can be killed by a node/runtime restart while the Hub
			// itself stays up. Its row was created after this manager's start, so the startup
			// sweep does not own it; settle it here through the same one-shot fence. A real
			// error, Stop, queued input or visible handoff has already settled above.
		default:
			return
		}
	}
	if reason == transcript.TurnResumeNoOwner {
		if execution.State == proto.ExecutionOffline {
			return
		}
		if t.Reason == db.TurnResumeRefused || t.HistoryWaitAt != nil {
			c.awaitHistory(ctx, t, pageItems)
			return
		}
		c.awaitInput(ctx, t, pageItems)
		return
	}
	if t.State != db.TurnResuming && reason == transcript.TurnResumeEligible && transcript.LastCallReachedUser(boundary.OwnerItems(pageItems)) {
		c.finish(ctx, t, db.TurnDone, "the turn reached the owner")
		return
	}
	if reason == transcript.TurnResumeEligible && boundary.FailedBefore() {
		if !listed { // its row tells whether the conversation still rests with that error
			c.abandoned(ctx, t, lastActivity(t, boundary))
			return
		}
		if restsWithFailure(boundary, failure, failureKind) {
			// The conversation still rests with the error of the turn that the message had joined. It is taken care of
			// like any failed turn: a passing one is continued, the rest waits for the owner. A message that the
			// runtime had gone on to when the restart killed it is continued below.
			c.finish(ctx, t, db.TurnNeedsManual, failedTurn)
			return
		}
	}
	if reason == transcript.TurnResumeEligible && boundary.FailedAfterAnswer() {
		// The answer and the error are both in the chat. A continuation has every tool and would
		// answer again, so this settles as an end event settles a failed turn.
		c.finish(ctx, t, db.TurnNeedsManual, failedTurn)
		return
	}
	// Judge the interruption by the turn's own last activity: a long turn can have been
	// admitted hours before the restart that killed it.
	lastActive := lastActivity(t, boundary)
	if c.abandoned(ctx, t, lastActive) {
		return
	}
	if started.Sub(lastActive) > turnResumeMaxIdle {
		c.manual(ctx, t, idleTurn, boundary.OwnerItemID())
		return
	}
	if reason == transcript.TurnResumeEligible {
		reason = c.resumeBlocker(ctx, t, conv, pageItems, boundary)
	}
	if reason != transcript.TurnResumeEligible {
		c.manual(ctx, t, reason, boundary.OwnerItemID())
		return
	}
	if c.replyAttempted != nil {
		attempted, err := c.replyAttempted(ctx, t)
		if err != nil {
			return
		}
		if attempted {
			c.manual(ctx, t, db.TurnClaimBudget, boundary.OwnerItemID())
			return
		}
	}
	if t.State != db.TurnResuming {
		publicLastItemID := active.ItemID(boundary.LastItemID())
		ref := fmt.Sprintf("%s#%d", publicLastItemID, boundary.LastSeq())
		kept := "" // only a refused first attempt matters to the claim below
		if t.Reason == db.TurnResumeRefused {
			kept = t.Reason
		}
		changed, err := ledger.MarkTurnCheckpoint(ctx, t, int64(boundary.LastSeq()), ref, db.TurnRecoverable, kept)
		if err != nil || !changed {
			return
		}
		t.CheckpointSeq, t.CheckpointRef, t.State = int64(boundary.LastSeq()), ref, db.TurnRecoverable
	}
	fence := db.TurnResumeFence{
		Machine: t.Machine, Session: t.Session, ClientMsgID: t.ClientMsgID,
		Epoch: t.Epoch, SegmentID: t.SegmentID, SegmentMachine: t.SegmentMachine, SegmentSession: t.SegmentSession, OwnerGeneration: t.OwnerGeneration,
		StopGeneration: t.StopGeneration, CheckpointSeq: t.CheckpointSeq, CheckpointRef: t.CheckpointRef,
		PreviousClaimToken: t.ClaimToken,
	}
	token := randomTurnToken()
	claim, err := ledger.ClaimTurnResume(ctx, fence, token, turnResumeClaimTTL)
	if err != nil || claim == nil || claim.Reason != db.TurnClaimOK {
		return
	}
	ctx = context.WithValue(ctx, dispatchKey{}, &Dispatch{fence: fence, token: token})
	dangling := make([]prompts.AssistantAnswerAgainDangling, 0, len(boundary.DanglingCalls()))
	for _, call := range boundary.DanglingCalls() {
		dangling = append(dangling, prompts.AssistantAnswerAgainDangling{Name: call.Name(), Summary: call.Summary()})
	}
	resumeText := prompts.RenderAssistantAnswerAgain(prompts.AssistantAnswerAgain{
		Language:    c.host.Lang(ctx).Name(),
		Interrupted: true,
		Dangling:    dangling,
	})
	// The continuation is one ordinary, fully-tooled manager message sent through
	// the normal once-only send path. The node resumes the existing transcript
	// with every tool; calls that already have a recorded result stay in history
	// and are not re-executed. The unique turn-resume: id is recognized by the
	// channel read layer as the same turn's continuation, so the waiting Feishu/
	// Lark run keeps spanning it and posts the final answer to the original topic.
	continuationID := transcript.AutoResumeClientIDPrefix + token
	params := map[string]any{
		"session_id":    t.Session,
		"text":          resumeText,
		"client_msg_id": continuationID,
	}
	// New rows carry the turn's resolved execution snapshot. Legacy rows have
	// none and keep the segment-based completion behavior at read time.
	config := t.ExecutionConfig
	if config == nil {
		legacy := completeTurnConfig(db.TurnExecutionConfig{}, active)
		config = &legacy
	}
	putTurnConfig(params, *config)
	// Re-check the durable fence immediately before the one send: a newer owner
	// message or Stop after the claim cancels the continuation.
	if ok, err := ledger.TurnResumeDispatchCurrent(ctx, fence, token); err != nil || !ok {
		c.host.Logf("turn resume %s: dispatch fence lost before send (ok=%v err=%v)", shortID(t.Session), ok, err)
		return
	}
	callErr := c.host.Call(ctx, t.Machine, assistantwire.DeviceSessionSendOnce, params, nil)
	if callErr != nil {
		c.host.Logf("turn resume %s: continuation send failed: %v", shortID(t.Session), callErr)
		t.State, t.ClaimToken = db.TurnResuming, token
		c.sendRefused(ctx, t, boundary.OwnerItemID(), callErr)
		return
	}
	c.host.Logf("turn resume %s: sent one tooled continuation after %d verified tool calls", shortID(t.Session), boundary.ToolCalls()-len(boundary.DanglingCalls()))
}

// sendRefused decides what follows a failed send of the claimed continuation. Only an answer
// that says nothing was delivered is acted on. A passing cause puts the turn back for one more
// attempt, which a later sweep makes after judging the turn afresh; any other gets its notice.
// Every other error may still have reached the node: the claim stays, and reconciliation
// decides whether the continuation produced an answer.
func (c *Component) sendRefused(ctx context.Context, t db.TurnExecution, ownerItemID string, sendErr error) {
	var re *rpc.Error
	if callerror.Delivered(sendErr) != "none" || !errors.As(sendErr, &re) {
		return
	}
	var data struct {
		Retryable bool                     `json:"retryable"`
		Reason    assistantwire.BusyReason `json:"reason"`
	}
	_ = json.Unmarshal(re.Data, &data)
	busy := re.Code == assistantwire.CodeConversationBusy
	if busy && data.Reason == assistantwire.BusyReasonBackgroundTasks {
		return // the hub may keep this message and send it when the tasks end
	}
	// The node says when a refusal can pass by itself, and a busy conversation frees up. A
	// sign-in, usage limit or model problem does neither.
	if busy || data.Retryable {
		reopened, err := c.ledger().ReopenRefusedTurn(ctx, t)
		if err != nil {
			c.host.Logf("turn resume %s: could not keep the refused continuation for another attempt: %v", shortID(t.Session), err)
			return
		}
		if reopened {
			c.host.Logf("turn resume %s: %s; one more attempt follows", shortID(t.Session), db.TurnResumeRefused)
			return
		}
	}
	c.manual(ctx, t, db.TurnResumeRefused, ownerItemID)
}

// lastActivity is when the turn last did anything. The admission of its input is itself an
// owner action, so it is the least this can be when the transcript has no later time.
func lastActivity(t db.TurnExecution, b transcript.TurnResumeBoundary) time.Time {
	if t.CreatedAt.After(b.LastActivity()) {
		return t.CreatedAt
	}
	return b.LastActivity()
}

// restsWithFailure reports whether the session's error, words of a kind, is the one that the owner's message failed with.
// A stopped turn or one without output is none. Without words only a lasting error counts, for a message that had joined
// the turn: the automatic continue needs the words, so after a passing one nothing else would continue the message.
func restsWithFailure(b transcript.TurnResumeBoundary, words, kind string) bool {
	if proto.SilentTurnKind(kind) {
		return false
	}
	return b.MatchesOwnerFailure(words) || b.FailedBefore() && words == "" && kind != "" && kind != proto.TurnErrorTransient
}

// abandoned settles a turn that has been silent for turnResumeNoticeAge, for good and
// without a notice: one after so long would only bring an old conversation back up.
func (c *Component) abandoned(ctx context.Context, t db.TurnExecution, lastActive time.Time) bool {
	if time.Since(lastActive) <= turnResumeNoticeAge {
		return false
	}
	c.finish(ctx, t, db.TurnNeedsManual, "the turn has been inactive for over a day")
	return true
}

// inputMissing marks a turn whose accepted input the transcript does not show yet.
const inputMissing = "waiting for the input to reach the transcript"

// failedTurn settles a turn that ended in an error of its own. The chat already shows the error.
const failedTurn = "runtime turn failed before restart"

// idleTurn settles a turn that did nothing for turnResumeMaxIdle before the restart. The
// owner may have moved on, so it is never continued, only reported.
const idleTurn = "the turn was idle too long before the restart to continue it"

// awaitHistory bounds unreadable scans without consuming a refused retry or
// changing the claim clock. Always try the read before checking this deadline.
func (c *Component) awaitHistory(ctx context.Context, t db.TurnExecution, items []proto.Item) {
	if ctx.Err() != nil {
		return
	}
	if t.Reason == inputMissing {
		c.awaitInput(ctx, t, items)
		return
	}
	if t.HistoryWaitAt == nil {
		if err := c.ledger().StartTurnHistoryWait(ctx, t); err != nil {
			c.host.Logf("turn resume %s: cannot record history wait: %v", shortID(t.Session), err)
		}
		return
	}
	if time.Since(*t.HistoryWaitAt) < turnResumeInputGrace ||
		t.State == db.TurnResuming && (t.ClaimExpiresAt == nil || time.Now().Before(*t.ClaimExpiresAt)) {
		return
	}
	c.awaitInput(ctx, t, items)
}

// awaitInput gives an input that the transcript lacks time to be delivered: the runtime
// may have accepted it without reading it, and it can be sent again after a restart. The
// wait starts when the ledger first records it, so later restarts do not extend it.
func (c *Component) awaitInput(ctx context.Context, t db.TurnExecution, items []proto.Item) {
	if c.abandoned(ctx, t, t.CreatedAt) {
		return
	}
	if t.Reason == inputMissing || t.HistoryWaitAt != nil {
		// Concurrent scans can persist both waits. Neither write restarts
		// the grace period that the first one opened.
		since := t.UpdatedAt
		if t.HistoryWaitAt != nil && (t.Reason != inputMissing || t.HistoryWaitAt.Before(since)) {
			since = *t.HistoryWaitAt
		}
		if time.Since(since) < turnResumeInputGrace {
			return
		}
		if transcript.AnsweredRewordedInput(items, t.CreatedAt, t.OwnerTextHash) {
			// The input could not be identified, but the conversation went on to an answer.
			c.finish(ctx, t, db.TurnNeedsManual, "an answer followed an input the transcript does not identify")
		} else {
			c.manual(ctx, t, transcript.TurnResumeNoOwner, "")
		}
		return
	}
	if _, err := c.ledger().HoldTurn(ctx, t, inputMissing); err != nil {
		c.host.Logf("turn resume %s: could not record the wait for its input: %v", shortID(t.Session), err)
	}
}

// SettleLedger reconciles an end event under the manager's run context.
func (c *Component) SettleLedger(ctx context.Context, machine string, sess proto.Session) {
	c.settleLedger(ctx, machine, sess, false)
}

// CheckAnswer handles a late revision without replaying turn-end side effects.
// A tool-only revision cannot claim a continuation or trigger a missing-reply notice.
func (c *Component) CheckAnswer(ctx context.Context, machine string, sess proto.Session) {
	c.settleLedger(ctx, machine, sess, true)
}

func (c *Component) settleLedger(ctx context.Context, machine string, sess proto.Session, answerOnly bool) {
	if ctx.Err() != nil {
		return
	}
	ledger := c.ledger()
	st := c.logicalStore()
	if ledger == nil || st == nil {
		return
	}
	settle := func(conv *db.LogicalConversation) {
		rows, err := ledger.RecoverableTurns(ctx, conv.MachineID, conv.SessionID, 10)
		if err != nil {
			return
		}
		for _, t := range rows {
			c.reconcile(ctx, t, &sess, time.Time{}, answerOnly)
		}
	}
	// Fleet rows name the logical root even after the active segment moves.
	root, err := st.LogicalConversation(ctx, machine, sess.SessionID)
	if err != nil {
		return
	}
	if root != nil && !root.Deleted {
		if _, ok := root.Active(); ok {
			settle(root)
			return
		}
	}
	// Physical callbacks must still identify the current segment. A stale
	// mapping or an absorbed machine alias can require the legacy index.
	matches := func(conv *db.LogicalConversation) bool {
		if conv == nil || conv.Deleted {
			return false
		}
		active, ok := conv.Active()
		return ok && c.host.SameMachine(active.MachineID, machine) && active.SessionID == sess.SessionID
	}
	if physical, ok := st.(interface {
		LogicalConversationForPhysicalSession(context.Context, string, string) (*db.LogicalConversation, error)
	}); ok {
		conv, err := physical.LogicalConversationForPhysicalSession(ctx, machine, sess.SessionID)
		if err != nil {
			return
		}
		if matches(conv) {
			settle(conv)
			return
		}
	}
	roots, err := st.LogicalConversations(ctx)
	if err != nil {
		return
	}
	for i := range roots {
		if matches(&roots[i]) {
			settle(&roots[i])
			return
		}
	}
}

func (c *Component) resumeBlocker(ctx context.Context, t db.TurnExecution, conv *db.LogicalConversation, items []proto.Item, b transcript.TurnResumeBoundary) string {
	switch {
	case t.State != db.TurnResuming && (t.ResumeSpent() || b.ContinuationSeen()):
		return db.TurnClaimBudget
	case len(t.ConfigFingerprint) == 32 && string(t.ConfigFingerprint) != string(turnConfigFingerprint(conv, t.ExecutionConfig)):
		return "execution configuration changed since the interrupted turn"
	case b.LastItemID() == "" || b.LastSeq() <= 0:
		return "missing checkpoint identity"
	case turnEndedInSafetyRefusal(items, b.OwnerSeq(), b.LastSeq()):
		return "turn ended with model safety refusal"
	}
	active, _ := conv.Active()
	if proto.AssistantEngineKind(active.Engine) == "" && proto.AssistantEngineKind(active.Launcher) == "" {
		return "unsupported assistant engine"
	}
	for _, call := range b.DanglingCalls() {
		if call.EndedAtRestart() {
			continue // the continuation names it and has the model check its effect first
		}
		switch call.Name() {
		case "Read", "Glob", "Grep":
			// The built-in file reads and searches can be repeated safely.
		default:
			return transcript.TurnResumeUnsafeTool
		}
	}
	return transcript.TurnResumeEligible
}

func (c *Component) finish(ctx context.Context, t db.TurnExecution, state, reason string) {
	changed, err := c.ledger().FinishTurnExecution(ctx, t.Machine, t.Session, t.ClientMsgID, t.ClaimToken, state, reason)
	if err != nil {
		c.host.Logf("turn resume %s: could not settle the turn: %v", shortID(t.Session), err)
	} else if changed {
		c.host.Logf("turn resume %s: %s", shortID(t.Session), reason)
		if state == db.TurnDone && c.systemTurnDone != nil && transcript.IsSystemTurnID(t.ClientMsgID) {
			c.systemTurnDone(ctx, t.Machine, t.Session, strings.TrimPrefix(t.ClientMsgID, transcript.SystemTurnClientIDPrefix))
		}
	}
}

func (c *Component) manual(ctx context.Context, t db.TurnExecution, reason, ownerItemID string) {
	if transcript.IsSystemTurnID(t.ClientMsgID) {
		c.finish(ctx, t, db.TurnNeedsManual, reason)
		return
	}
	if c.finishRestart == nil {
		return
	}
	changed, err := c.finishRestart(ctx, t, reason, ownerItemID)
	if err != nil {
		c.host.Logf("turn resume %s: could not record the interruption notice: %v", shortID(t.Session), err)
		return
	}
	if changed {
		c.host.Logf("turn resume %s: needs manual continuation: %s", shortID(t.Session), reason)
		if t.State != db.TurnResuming && reason != idleTurn && reason != "turn ended with model safety refusal" {
			c.notifyInterruptedChannel(ctx, t)
		}
	}
}

// turnEndedInSafetyRefusal reads how the owner's own segment ended: only its last model-facing item counts. A
// model_refusal_fallback row is not an ending once the runtime's fallback model worked on the request (thinking, text,
// tools) or failed for a reason of its own; it is one while nothing came after it, or when that fallback is not served.
func turnEndedInSafetyRefusal(items []proto.Item, ownerSeq, lastSeq int) bool {
	cutOff, sawCutOffReply, sawThinking := "", false, false
	for i := len(items) - 1; i >= 0 && items[i].Seq > ownerSeq; i-- {
		it := items[i]
		switch {
		case it.Seq > lastSeq:
			continue
		case it.ModelRefusal != nil:
			if it.ModelRefusal.Subtype != "model_refusal_fallback" {
				return true
			}
			if sawCutOffReply {
				return refusalFallbackUnserved(cutOff, it.ModelRefusal.FallbackModel)
			}
			return !sawThinking
		case it.Kind == proto.KindToolUse || it.Kind == proto.KindToolResult:
			return false
		case it.Role == "assistant" && it.Kind == proto.KindThinking:
			sawThinking = true
		case it.Kind == proto.KindNotice && it.IsError, it.Role == "assistant" && it.Kind == proto.KindText:
			if sawCutOffReply {
				return false
			}
			if (it.IsError || assistantwire.CutOff(it.Text)) && safetyrefusal.Text(it.Text) {
				return true
			}
			if it.Role == "assistant" && it.Kind == proto.KindText && (it.IsError || assistantwire.CutOff(it.Text)) {
				cutOff, sawCutOffReply = it.Text, true
				continue
			}
			return false
		}
	}
	return false
}

// refusalFallbackUnserved reports whether cutOff says the refusal fallback model is not served, matching
// proto.TurnErrorModelFallbackUnavailable (never a transient 503/429 that happens to name the fallback model).
func refusalFallbackUnserved(text, model string) bool {
	if turnerr.TransientError(text) || turnerr.RateLimitTurnText(text) {
		return false
	}
	if turnerr.TurnErrorCode(text) == proto.TurnErrorModelRoute {
		return true
	}
	low := strings.ToLower(text)
	return strings.Contains(low, "model_not_found") ||
		model != "" && strings.Contains(low, strings.ToLower(model)) && httpstatus.Has(low, "404")
}

func randomTurnToken() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

type dispatchKey struct{}

// Dispatch is the claimed fence carried on the dispatch context.
type Dispatch struct {
	fence db.TurnResumeFence
	token string
}

// Fence returns the claimed fence.
func (d *Dispatch) Fence() db.TurnResumeFence { return d.fence }

// Token returns the claim token.
func (d *Dispatch) Token() string { return d.token }

// WithDispatch stores the claimed dispatch fence on ctx.
func WithDispatch(ctx context.Context, d *Dispatch) context.Context {
	return context.WithValue(ctx, dispatchKey{}, d)
}

// DispatchFrom returns the claimed fence, or nil.
func DispatchFrom(ctx context.Context) *Dispatch {
	d, _ := ctx.Value(dispatchKey{}).(*Dispatch)
	return d
}

func turnConfigFingerprint(c *db.LogicalConversation, config *db.TurnExecutionConfig) []byte {
	a, ok := c.Active()
	if !ok {
		return nil
	}
	route := c.Route(a.ID)
	raw := a.Engine + "\x00" + a.Launcher + "\x00" + a.Model + "\x00" + a.Effort + "\x00" + a.PermissionMode + "\x00" + route.Runtime + "\x00" + route.Channel
	if config != nil {
		raw = "turn-execution-v1\x00" + raw
	}
	digest := sha256.Sum256([]byte(raw))
	return digest[:]
}

func shortID(id string) string { return textfmt.Short(id) }

const maxHydrateUserItems = 4

// hydrateTruncatedUserItems loads full text for at most maxHydrateUserItems
// clipped user items (such as long scheduled or inbox prompts without a
// client_msg_id) so hash matching can verify them accurately. For an owner's turn it
// skips the rounds Persona opened itself, which can outnumber the limit.
func (c *Component) hydrateTruncatedUserItems(ctx context.Context, machineID, physicalSession string, items []proto.Item, owner bool) bool {
	hydrated := false
	checked := 0
	for i := len(items) - 1; i >= 0 && checked < maxHydrateUserItems; i-- {
		it := items[i]
		if it.Role != "user" || it.Kind != proto.KindText || it.ClientMsgID != "" || it.FullSize <= 0 || it.ID == "" ||
			owner && (it.From != "" || it.Injected != nil || prompts.ItemSource(it) != nil || prompts.ParseInjected(it.Text) != nil) {
			continue
		}
		checked++
		raw, err := c.host.ReadOnlyPhysical(ctx, machineID, "session.item", map[string]any{
			"session_id": physicalSession,
			"item_id":    it.ID,
		})
		if err != nil {
			continue
		}
		var full proto.Item
		if json.Unmarshal(raw, &full) != nil || full.Text == "" || full.FullSize != 0 ||
			full.ID != it.ID || full.Seq != it.Seq || full.SourceFingerprint != it.SourceFingerprint ||
			full.Role != it.Role || full.Kind != it.Kind || full.ClientMsgID != it.ClientMsgID || full.Withdrawn != it.Withdrawn ||
			!full.TS.Equal(it.TS) || full.From != it.From || full.ToolUseID != it.ToolUseID || full.Wake != it.Wake ||
			!reflect.DeepEqual(full.Source, it.Source) || !reflect.DeepEqual(full.Injected, it.Injected) {
			continue
		}
		items[i].Text = full.Text
		items[i].FullSize = 0
		hydrated = true
	}
	return hydrated
}

// DispatchValid reports whether the carried dispatch matches the active segment
// and epoch and still holds its durable claim fence.
func DispatchValid(ctx context.Context, st any, d *Dispatch, segmentID string, epoch int64) bool {
	if d == nil || d.Fence().SegmentID != segmentID || d.Fence().Epoch != epoch {
		return false
	}
	l, ok := st.(Ledger)
	if !ok {
		return false
	}
	valid, err := l.TurnResumeDispatchCurrent(ctx, d.Fence(), d.Token())
	return err == nil && valid
}

// RecordStop records a user Stop for a logical conversation when a ledger exists.
func RecordStop(ctx context.Context, h Host, machine, session string) error {
	if l := h.Store(); l != nil {
		if led, ok := l.(Ledger); ok {
			return led.RecordTurnStop(ctx, machine, session)
		}
	}
	return nil
}
