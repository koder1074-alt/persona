package assistant

import (
	"cmp"
	"context"
	"errors"
	"github.com/nwverse/persona/server/internal/assistant/a2ahop"
	"github.com/nwverse/persona/server/internal/assistant/approvaldurable"
	"github.com/nwverse/persona/server/internal/assistant/conversation/relay"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	todoruntime "github.com/nwverse/persona/server/internal/assistant/todo/runtime"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"slices"
	"strings"
	"time"
)

// relayRetryGap is how long a conversation that did not take a message waits for the next try.
var relayRetryGap = 30 * time.Second

// relayKind is what a queued message counts as in the availability metrics (availability/availability.go): its message
func relayKind(msg relay.Message) string {
	if src := msg.Source(); src != nil {
		return src.Kind
	}
	return roundNotice
}

func mainBackgroundHoldApplies(cfg Settings, to string, msg relay.Message) bool {
	return cfg.MainBackground.HoldsTurn() && to != "" && to == cfg.Main && msg.TodoDeliveryID == "" && (msg.Tool != relay.SuperviseTool || !supervisequeue.HasDeliveryTrackedSignal(msg.Signals)) && supervisequeue.HoldsMainTurn(msg.Tool, msg.State, msg.Card, msg.Urgent || relaypriority.IsUrgent(msg.Priority, false), msg.Quote != nil || msg.Handover != "", msg.Answers != "", msg.Interject, msg.Owner)
}

// Once the hold applies, a failed keep must never fall through to waking main.
func (s *Service) holdMainBackground(ctx context.Context, to string, msg relay.Message) (bool, error) {
	if !mainBackgroundHoldApplies(s.settings(ctx), to, msg) {
		return false, nil
	}
	msg.OnceID = relay.MessageID(to, msg)
	_, _, _, err := s.relays.KeepQuiet(to, msg, s.relays.Now(), s.lang(ctx))
	return true, err
}

func runHold(limits relay.Timing, present map[string]time.Time, t schedule.Task, due, now time.Time) time.Duration {
	id := t.RunSessionID
	if t.ContinuesSource() {
		id = t.SessionID
	}
	if id == "" {
		return 0
	}
	spoke, ok := present[id]
	return supervisequeue.RunHold(spoke, ok, due, now, limits.Present, limits.Decision)
}

// drainRelays delivers the next queued message to every conversation of the machine that is not running (called
func (s *Service) drainRelays(machine string, list []proto.Session) {
	if s.stopping.Load() {
		return
	}
	s.releaseHolds(list)
	if !s.autoSupervisionOn(context.Background()) {
		// A node that reconnects may still hold supervision input in its conversations' queues from before the switch was
		go s.cancelNodeSupervision(context.Background(), machine, slices.Clone(list))
	}
	// Avoid checking the logical owner of every listed session when there is nothing to deliver.
	// Recheck under the lock after the lookups, since the queue can change while it is unlocked.
	waits, quiet := s.relays.BeginRound(list)
	for _, c := range quiet {
		go s.reportRelaySetupHeld(context.Background(), machine, machine, c.SessionID, supervisequeue.InputUnconfirmed, nil)
	}
	if !waits {
		return
	}
	ctx := context.Background()
	rows := s.relayRows(ctx, machine, list)
	turns := s.relays.Round(ctx, list, rows, roundHost{s})
	for i, turn := range turns {
		if turn.InTurn() {
			s.a2aHop.SignalInTurn(ctx, machine, rows[i].Session.SessionID)
		}
	}
	for i, turn := range turns {
		if turn.Closed() {
			s.tellRefusal(machine, rows[i].Session.SessionID)
		} else if turn.Wait() > 0 {
			s.relays.ArmDrain(machine, rows[i].Session.SessionID, turn.Wait())
		}
	}
	for i, turn := range turns {
		if turn.Due() {
			go s.sendPicked(&relaySend{ListedSession: rows[i], to: rows[i].Session.SessionID, machine: machine})
		}
	}
}

// relayRows leaves out where something else has to go in first, or that is not the assistant's to write to.
func (s *Service) relayRows(ctx context.Context, machine string, list []proto.Session) (rows []relay.ListedSession) {
	cfg, leads, pendingIx := s.settings(ctx), s.queueLeads(ctx), s.pendingInteractions()
	for _, c := range list {
		id := c.SessionID
		row := relay.ListedSession{Session: c, Lead: leads[id], Urgent: cfg.UrgentRelay, Placeholder: c.LogicalPlaceholder,
			Background: todoruntime.BackgroundRunning(c), ParkedQueue: supervisequeue.IdleParkedRuntimeQueue(c)}
		if !row.Placeholder && c.Assistant && c.Cwd == "" && c.Space == "" {
			row.Placeholder = s.logicalHistory().IsLogicalOfflineRow(c)
		}
		if s.keptMessages().HasWaiting(id) || s.logicalHistory().DirectionClearInProgress(ctx, machine, id) || s.isShadowedAssistant(cfg, machine, id) {
			continue
		}
		ev := s.logicalHistory().ConversationExecutionViewWith(ctx, machine, id, c, false, pendingIx, false)
		row.Shut, row.YieldSwitch = ev.SuppressDirectSend(), !ev.SwitchBlocked()
		row.Closed = s.refusalClosesRow(machine, c)
		rows = append(rows, row)
	}
	return rows
}

// relaySend is one message on its way into a conversation. What came of it goes back to the delivery (relay.Outcome), and
// what the settlement has for others comes back (relay.News).
type relaySend struct {
	relay.ListedSession
	to, machine string

	installed          supervisionHold
	msg, original      relay.Message // as it is sent, and as the queue has it
	over               bool          // it told of a hold that has ended
	receiptOnly        bool          // a pending refusal owns only a receipt: nothing retires or resends it before that write
	err                error
	stale              bool // it is not worth sending any more
	keep               bool // it was not sent, and stays
	landed             bool // an earlier try arrived
	retry              time.Duration
	suppressed         bool // it was not sent because automatic supervision messages are off (supervise_switch.go)
	confirmExhausted   bool // an unconfirmed supervision head hit supervisionConfirmRetryLimit and is retired
	validationDeferred bool // the queue considers its siblings meanwhile
	compactDeferred    bool
	compactTracked     bool

	failure          int
	refused          bool // for good
	stays            bool // though it was refused
	ended            bool // it waited as long as it may
	deferGone        bool
	leaves           bool
	backoff          time.Duration
	on               string // the computer it was for
	then             func(context.Context)
	unreadableAnswer bool                    // this try's owner answer was noted as unreadable; the notice is sent after the note is adopted
	log              string                  // the line that says that the computer is away, when that is due
	away             bool                    // that is said, or need not be
	replay           []supervisequeue.Signal // what is to be said again
}

// sendPicked sends the message that is marked as being sent and settles it.
func (s *Service) sendPicked(d *relaySend) {
	defer s.relays.EndPicked()
	var settled relay.Settled
	var settledOK bool
	// After the head really left the queue and nothing waits behind it, recheck the owner answer whose turn ended
	// while it was blocked. Registered before the routing lock so the deferred order releases that lock (and the
	// settlement's relay lock) before the outside-lock recheck, and endInflight runs last.
	defer func() {
		if settledOK && settled.Left() && !settled.More() {
			s.recoverCardWakes(s.runCtx(), d.machine, d.Session, true)
		}
	}()
	// A transfer must finish before a supervision drain selects its routing state.
	s.supervise.routingMu.RLock()
	defer s.supervise.routingMu.RUnlock()
	head, over, ok := s.relays.PickedHead(d.to)
	if !ok {
		return
	}
	d.over, d.msg, d.original, d.receiptOnly = over, head, head, head.ReviewRefusal != assistantwire.TaskResultPending
	if !s.prepareSupervisionHead(d) {
		s.relays.GiveUpPicked(d.machine, d.to)
		return
	}
	fenced, unbind := s.writerLease.Bind(context.Background())
	defer unbind()
	if lost := s.deliverPicked(fenced, d); lost && (d.err != nil || d.stale || d.keep) { // the fence ended before it was sent: the queue stays as it was
		s.relays.GiveUpPicked(d.machine, d.to) // nothing while stopping: the next manager sends it
		return
	}
	s.judgePicked(fenced, d)
	if s.relays.Stuck(d.to, d.msg) {
		d.then = nil // an earlier try told it or delivered it, and only its removal was not saved
	}
	var news relay.News
	settled, news, settledOK = s.relays.SettlePicked(relay.Sent{Row: d.ListedSession, Machine: d.machine, On: d.on, Msg: d.msg, Outcome: d.outcome(),
		Failure: d.failure, Err: d.err, Landed: d.landed, Accepted: d.landed || !d.stale && !d.refused && d.err == nil && !d.keep,
		Leaves: d.leaves, Ended: d.ended, Stale: d.stale, Again: !d.landed && !d.refused && !d.suppressed && !d.confirmExhausted})
	if settledOK {
		if len(news.Resumed) > 0 {
			d.then = supervisequeue.ChainCtxFunc(d.then, func(ctx context.Context) { s.tellRelayResumed(ctx, d.to, news.Resumed) })
		}
		if news.Failure.Any() {
			d.then = supervisequeue.ChainCtxFunc(d.then, func(ctx context.Context) { s.tellNotTaken(ctx, d.machine, d.to, d.err, news.Failure) })
		}
		d.log, d.away, d.replay = news.Log, news.Away, news.Replay
		if settled.Left() && news.Stopped {
			s.reconcileStops(fenced)
		}
		s.tellPicked(d, settled)
	}
}

// outcome is what came of the try, for the queue and for what is remembered of its tries.
func (d *relaySend) outcome() relay.Outcome[relay.Message] {
	o := relay.Tried(d.original, d.msg).After(d.retry)
	if d.landed {
		o = o.Arrived()
	} else if d.err == nil && !d.stale && !d.keep {
		o = o.Accepted()
	}
	if d.leaves {
		if o = o.Leaves(); d.then != nil || d.landed || d.err == nil && !d.stale {
			o = o.Told()
		}
	} else if d.err != nil && !d.keep && d.failure != supervisequeue.FailureInDoubt {
		o = o.Failed(d.backoff)
		if d.refused {
			o = o.Refused()
		}
		if d.failure == supervisequeue.FailureOriginUnavailable {
			o = o.OriginRefused()
		}
		if d.Placeholder {
			o = o.Projected(d.deferGone)
		}
		if supervisequeue.IsConversationBusy(d.err) {
			o = o.UntilWorkEnds(d.Background) // work this try's own list showed already ends with the next all-idle list
		}
	}
	if d.compactDeferred {
		o = o.Untried()
	}
	if d.validationDeferred {
		o = o.LetOthers()
	}
	if d.msg.ReadFailures > 0 || d.msg.ScanFrom > 0 || d.msg.CancellationCount > 0 {
		o = o.MakesWay()
	}
	return o
}

// A drain can beat recovery. Load leases first, then check the head before repair and after a CAS reload.
func (s *Service) prepareSupervisionHead(d *relaySend) bool {
	if !d.msg.HoldsSupervisionTurn() {
		return true
	}
	ctx := context.Background()
	b, id := &s.supervise, relay.MessageID(d.to, d.msg)
	b.mu.Lock()
	if s.loadSupervisionHoldsLocked(ctx) != nil {
		b.mu.Unlock()
		return false
	}
	d.installed = b.leases().Lookup(d.to, id)
	d.landed = b.retirements.Delivered(d.to, id)
	b.mu.Unlock()
	if d.landed || !supervisequeue.RestoreAcceptance(d.installed.receipt, d.installed.At, (*relay.Stored)(&d.msg), s.relays.Now(), relay.QueuedMaxWait) {
		return true
	}
	current := s.relays.RestoreHead(ctx, d.to, d.original, d.msg)
	d.original = d.msg
	return current
}

// deliverPicked decides whether the message is still to be sent and sends it, without the lock. lost: the writer lease
// ended meanwhile.
func (s *Service) deliverPicked(fenced context.Context, d *relaySend) (lost bool) {
	ctx, cancel := context.WithTimeout(fenced, 90*time.Second)
	defer cancel()
	defer func() { lost = errors.Is(context.Cause(ctx), db.ErrWriterLeaseLost) }()
	machine, id := d.machine, d.to
	if d.landed {
		return lost
	}
	// A needs notice may have been answered on the phone after it queued while the agent's node still
	d.keep = d.receiptOnly
	d.stale = !d.keep && (d.over || d.msg.RetryStopped || d.msg.Withdrawn || s.chatReplyStale(ctx, d.msg))
	if !d.stale && d.msg.Tool == relay.NoticeTool && d.msg.Signals != "" {
		// A resolved association retires its notice even when a previous send is in doubt.
		if signals, valid := supervisequeue.DecodeSignals[supervisequeue.Signal](d.msg.Signals); valid && len(signals) == 1 && signals[0].DeliveryAssociationPR != "" {
			if task, found, err := s.todo(ctx, signals[0].Todo); err == nil && found {
				d.stale = s.deliveryAssociationResolved(ctx, task, signals[0].DeliveryAssociationPR)
			}
		}
	}
	if !d.stale && d.msg.StandalonePermission() {
		// A restored card gets a fresh route. An old wake must leave before its
		_, pending := s.fleet.cards.Woken(cardWakeOf(d.msg, id), time.Now())
		d.stale = !pending
	}
	if !d.stale && d.msg.Tool == relay.NoticeTool && d.msg.State == "needs" {
		// The loading read covers a hub restart whose first drain runs before the todos were read in:
		if t, ok, _ := s.todo(ctx, d.msg.From); ok && t.Quiet {
			if waits, known := s.taskNeedsRecheck(ctx, t); !known {
				d.keep = true
			} else if !waits {
				d.stale = true
			}
		}
	}
	previousLooks, wasDeliveryQueued := d.msg.Looks, d.msg.DeliveryQueued
	if !d.stale && !d.keep && (!d.msg.TriedAt.IsZero() || !d.msg.DoubtedAt.IsZero()) {
		if d.msg.TriedAt.IsZero() {
			d.msg.TriedAt = d.msg.DoubtedAt
		}
		var lookWait time.Duration
		d.landed, lookWait = s.lookForRelay(ctx, machine, id, &d.msg)
		if d.landed {
			return lost
		}
		if now := s.relays.Now(); d.msg.From != id && supervisequeue.CancellationExpired((*relay.Stored)(&d.msg), now) {
			if d.stale = stopUnconfirmedRelay(ctx, s, id, d.original); d.stale {
				d.msg = d.original
				d.msg.RetryStopped = true
			}
			d.keep, d.retry = !d.stale, relay.ResaveAfter
		} else if exhausted, scanning := supervisequeue.FinishRetry((*relay.Stored)(&d.msg), supervisionConfirmRetryLimit, d.installed.receipt); exhausted {
			d.confirmExhausted, d.stale = true, true
		} else if d.msg.DeliveryQueued || d.msg.Looks < relay.LookLimit || scanning {
			d.keep, d.retry = true, lookWait
			if !d.Placeholder && !d.ParkedQueue && supervisequeue.NoteUnreadable((*relay.Stored)(&d.msg), relay.ApprovalResultFrom, relay.AskAnswerTool, d.Session, relay.LookLimit, now, relay.QueuedMaxWait) {
				if strings.HasPrefix(d.msg.From, relay.ApprovalResultFrom) {
					d.then = func(ctx context.Context) { approvaldurable.NotifyUnconfirmed(ctx, s, s, machine, id, d.msg, true) }
				} else {
					d.unreadableAnswer = true
				}
			}
		}
	}
	// Once a queued delivery ages past relay.QueuedMaxWait, recheck supervision staleness immediately
	if !d.stale && d.keep && wasDeliveryQueued && !d.msg.DeliveryQueued && d.msg.Tool == relay.SuperviseTool {
		checked, digestStale, digestKeep, _ := s.recheckQueuedDigestDetailed(ctx, id, d.original)
		if digestStale {
			d.stale, d.keep, d.retry = true, false, 0
		} else if !digestKeep {
			updated := checked
			updated.TriedAt, updated.Looks, updated.LookAfter, updated.DeliveryQueued = d.msg.TriedAt, d.msg.Looks, d.msg.LookAfter, d.msg.DeliveryQueued
			d.original, d.msg = checked, updated
		}
	}
	if !d.stale && !d.keep && d.msg.Tool == relay.SuperviseTool {
		var checked relay.Message
		var triedMismatch bool
		checked, d.stale, d.keep, triedMismatch = s.recheckQueuedDigestDetailed(ctx, id, d.original)
		d.validationDeferred = d.keep && !triedMismatch
		if !d.stale && !d.keep {
			d.original, d.msg = checked, checked
		} else if triedMismatch {
			if supervisequeue.ChangedDigestExhausted((*relay.Stored)(&d.msg), previousLooks, relay.LookLimit, supervisionConfirmRetryLimit) {
				d.confirmExhausted, d.stale, d.keep = true, true, false
			} else {
				d.retry = relay.LookGap
			}
		}
	}
	if !d.stale && !d.keep && d.msg.Tool == relay.PrFollowupTool {
		// Pre-upgrade queued follow-ups also become quiet. A delivery
		quiet := d.msg
		quiet.OnceID = relay.MessageID(id, d.original)
		_, d.stale = s.keepRelayLater(id, quiet)
		if d.keep = !d.stale; d.keep {
			d.retry = relayRetryGap
		}
	}
	if !d.stale && !d.keep && !mainBackgroundHoldApplies(s.settings(ctx), id, d.msg) {
		if wait, hold, tracked := s.maybeCompactMainBeforeRelay(ctx, machine, id, d.msg, true); hold {
			d.keep, d.retry, d.compactDeferred, d.compactTracked = true, wait, true, tracked
		}
	}
	if !d.stale && !d.keep && (d.ParkedQueue || s.targetIdleParkedRuntimeQueue(machine, id)) {
		// Target still has a parked non-relayed runtime queue while idle: keep the head queued
		// without re-sending into the parked queue until the session's queue moves or clears.
		d.keep = true
	}
	if !d.stale && !d.keep {
		d.msg, d.retry, d.err = journalPort(s).TryQueued(ctx, machine, id, &d.original)
		d.keep = d.retry > 0
		if relaySuppressed(d.err) { // restored after a restart or a reconnect, or left by a withdrawal that did not reach it
			d.stale, d.suppressed, d.keep, d.retry, d.err = true, true, false, 0, nil // leaves unsent: nothing replayed, nobody pushed
		} else if errors.Is(d.err, errSupervisionConfirmExhausted) || errors.Is(d.err, approvaldurable.ErrResultUnconfirmed) {
			d.confirmExhausted = true
			d.stale, d.keep, d.retry, d.err = true, false, 0, nil
		} else if errors.Is(d.err, errStandalonePermissionStale) {
			d.stale, d.err = true, nil
		} else if errors.Is(d.err, safetyrefusal.ErrWaits) {
			d.keep, d.compactDeferred, d.err = true, true, nil // another message took the one turn: it waits as before
		}
	}
	return lost
}

// judgePicked is what the outcome says, still without the lock: whether the message leaves its queue, how long it waits
// otherwise, and who is told once that is settled.
func (s *Service) judgePicked(ctx context.Context, d *relaySend) {
	machine, id := d.machine, d.to
	// Withdrawing the text does not erase an earlier send's outcome. If its in-doubt line has since landed, the
	if !d.landed && !d.receiptOnly && d.msg.Withdrawn {
		d.landed, d.retry = s.checkWithdrawn(ctx, machine, id, &d.msg)
		if d.retry > 0 {
			d.stale, d.keep = false, true
		}
	}
	// What the failure says (relayFailureOf): refused for good, it leaves the queue once unless its kind keeps it
	if d.stale && d.msg.RetryStopped {
		d.then = func(ctx context.Context) {
			s.drainIfIdle(ctx, s.directionMachine(ctx, s.settings(ctx), d.msg.From), d.msg.From)
		}
	} else if d.receiptOnly {
		if s.saveReviewRefusal(context.Background(), id, d.msg, d.msg.ReviewRefusal) {
			d.stale, d.keep, d.refused = true, false, true
			if !d.msg.Withdrawn {
				d.then = func(ctx context.Context) {
					s.reportRelayRefused(ctx, machine, id, relay.SuperviseTool, proto.CodeOrchestratorOverrideUnsupported)
				}
			}
		} else {
			d.retry = relay.ResaveAfter
		}
	} else if d.confirmExhausted && strings.HasPrefix(d.msg.From, relay.ApprovalResultFrom) {
		s.logf("relay to %s: message %s: %v; it leaves the queue and the owner is told", short(id), relay.MessageID(id, d.msg), approvaldurable.ErrResultUnconfirmed)
		d.then = func(ctx context.Context) { approvaldurable.NotifyUnconfirmed(ctx, s, s, machine, id, d.msg, false) }
	} else if d.confirmExhausted {
		s.logf("relay to %s: supervision send unconfirmed after %d confirmation cycle(s); retiring stuck queue head", short(id), d.msg.ConfirmFails)
		d.then = func(ctx context.Context) {
			s.markRelayTaskResultOutcome(ctx, d.msg, assistantwire.TaskResultUnconfirmed)
			s.reportSupervisionUnconfirmed(ctx, machine, id)
		}
	}
	d.on = machine
	if d.err != nil && !d.keep {
		d.failure = relayFailureOf(d.err)
		d.msg.InterruptAttempted = d.msg.InterruptAttempted || supervisequeue.IsSteerTimeout(d.err) // persist for dequeue retry (#33624 R2-Q6)
		if d.failure == supervisequeue.FailureRefused {
			d.refused = true
			d.stays, d.then = s.relayRefused(machine, id, &d.msg, d.err)
		} else if d.failure != supervisequeue.FailureInDoubt && d.failure != supervisequeue.FailureGone {
			d.on = s.logicalExecutionMachine(context.Background(), machine, id)
			_, final := supervisequeue.PermanentRPCError(d.err)
			end, delay := s.relays.PaceRefusal(id, d.msg, d.err, d.failure, final)
			if d.ended = end == supervisequeue.CodeExpired; end != "" {
				s.logf("relay to %s: not taken for good (%s): %v", short(id), end, d.err)
				d.stays, d.then = s.relayRefused(machine, id, &d.msg, supervisequeue.EndRefusal(end, d.err))
				d.refused = !d.ended || !d.stays // what can't leave goes on at the same pace
			}
			if !d.refused {
				d.backoff, d.retry = delay, max(d.retry, delay)
			}
		}
		if d.stays && d.msg.ReviewRefusal != assistantwire.TaskResultPending {
			d.retry = relay.ResaveAfter
		}
		d.deferGone = d.failure == supervisequeue.FailureGone && d.Placeholder && s.relays.DeferGone(id, d.msg)
	}
	d.leaves = d.stale || d.refused && !d.stays || !d.keep && (d.err == nil || (d.failure == supervisequeue.FailureGone && !d.deferGone))
	// A deterministic session_not_found is classified Refused (not Gone), so the
	cardSessionMissing := d.leaves && d.err != nil && d.msg.Card != "" && supervisequeue.CardSessionMissing(d.err)
	if d.leaves && d.err != nil && (d.failure == supervisequeue.FailureGone || cardSessionMissing) {
		s.dropGone(d)
	}
}

// dropGone hands on what a message carried whose receiver is gone.
func (s *Service) dropGone(d *relaySend) {
	machine, id, msg := d.machine, d.to, d.msg
	drainAt := func(ctx context.Context, machine, to string) {
		s.publish(ctx)
		if c, ok := s.session(ctx, machine, to); ok && c.Status != proto.StatusWorking && !c.Starting {
			s.drainRelays(machine, []proto.Session{c})
		}
	}
	// Dropped: a hand-over it carried will not be tried again, marked before the queue without it is saved.
	s.handovers.Ended(msg.Handover, relayfold.HandoverGone)
	switch {
	case msg.Tool == "conversation_send" || msg.Tool == "conversation_new":
		d.then = func(ctx context.Context) {
			s.tellRelayRefused(ctx, machine, id, msg, prompts.RelayRefused{Code: relayfold.HandoverGone})
		}
	case msg.Tool == relay.SuperviseTool:
		d.then = func(ctx context.Context) { s.markRelayTaskResultOutcome(ctx, msg, assistantwire.TaskResultUnconfirmed) }
	case msg.Tool == relay.AskAnswerTool && !supervisequeue.IsApprovalAnswer((*relay.Stored)(&msg), relay.ApprovalResultFrom):
		// Preserve an owner's card answer when a side conversation is gone by moving it to the main conversation,
		here := s.settings(context.Background())
		if here.Main != "" && here.Main != id && s.moveRelay(here.Main, msg) {
			mainMachine := here.mainRouteMachine()
			d.then = func(ctx context.Context) { drainAt(ctx, mainMachine, here.Main) }
		}
	case msg.Card != "":
		// A routed internal card whose reviewer vanished: atomically re-resolve CURRENT ownership (lead1 if
		if fb := s.fallbackGoneCardReviewerCurrentOutcome(context.Background(), machine, id, msg); fb.committed {
			dst, dstMachine := fb.dst, fb.machine
			d.then = func(ctx context.Context) { drainAt(ctx, dstMachine, dst) }
		} else if fb.retryable {
			// The replacement's durable commit failed: keep the old head (leaves=false) so it is retried and
			// the old queue is not emptied. The fallback already rolled route/queue back.
			d.leaves = false
		}
	}
}

// tellPicked tells everybody who is to hear of a settled send, without the lock, and drains what waited behind it.
func (s *Service) tellPicked(d *relaySend, settled relay.Settled) {
	taken, headGone := settled.Left(), settled.Left() || d.stale && settled.Absent()
	machine, id, msg := d.machine, d.to, d.msg
	if taken {
		s.logf("relay to %s: queue head retired and saved", short(id))
	} else if settled.Moved() {
		s.logf("relay to %s: head changed before retirement was saved; reselecting after %s", short(id), relay.ResaveAfter)
	}
	if d.compactTracked && !s.mainAutoCompactInFlight(machine, id) {
		s.relays.ArmDrain(machine, id, 0)
	}
	if taken && len(d.replay) > 0 { // a head that did not leave still holds these signals
		s.restoreDigest(d.replay, time.Time{}, time.Time{})
	}
	if taken && !d.stale && d.err == nil {
		s.availability().AvailQueueDelivered(machine, id, relayKind(msg), msg.QueuedAt, msg.Depth, time.Now())
	}
	if headGone && !d.landed && (d.stale || d.confirmExhausted || d.refused || (d.err != nil && d.failure == supervisequeue.FailureGone)) && msg.HoldsSupervisionTurn() {
		s.dropPendingSupervisionHold(context.Background(), id, supervisionHoldLease{d.installed.At, relay.MessageID(id, msg)})
	}
	if headGone && msg.Tool == relay.SuperviseTool {
		s.forgetSupervisionHead(id, relay.MessageID(id, msg))
	}
	if headGone {
		s.publish(context.Background()) // it no longer shows waiting
	}
	if (d.confirmExhausted || d.stale && msg.Tool == relay.SuperviseTool) && headGone {
		s.schedulePendingSupervision() // unblock supervision signals that waited behind the retired head
	}
	if d.suppressed {
		s.logf("relay to %s: supervision message suppressed, automatic supervision messages are off", short(id))
	}
	if d.then != nil && (!d.keep || !settled.Absent()) { // what was kept may have been taken out meanwhile: then it is no longer waiting
		d.then(context.Background())
	}
	// One that could not leave is looked at again when Settle has it, not at once (#44214).
	if (taken || settled.Absent()) && (d.stale || d.refused && !d.stays) || (taken && d.err == nil && settled.More() && settled.TurnEnded()) {
		if list, err := s.sessions(context.Background(), machine); err == nil {
			s.drainRelays(machine, list) // a message queued behind the stale, refused, or already-finished turn is due as well
		}
	} else if !d.keep && d.err != nil && !d.refused { // relayRefused logged a refusal
		if settled.LookAgain() {
			s.origins().ReconcileInbox(s.runCtx(), machine, id)
		}
		if line := supervisequeue.RelayFailureLog(short(id), d.err, d.away, d.log, d.backoff, relayRetryGap); line != "" {
			s.logf("%s", line)
		}
	}
	if d.unreadableAnswer && d.keep && !settled.Absent() && settled.Noted() {
		// The owner's answer is still queued and the read-failure note was adopted: tell once, using this adopted
		// message's identity. A replaced head or a removed one yields no notice.
		s.answerUnreadable(context.Background(), machine, id, msg)
	}
}

// drainIfIdle rechecks conversation id on machine after queueing a relay when the caller saw it working or starting:
func (s *Service) drainIfIdle(ctx context.Context, machine, id string) {
	if machine == "" || id == "" {
		return
	}
	if c, ok := s.session(ctx, machine, id); ok && c.Status != proto.StatusWorking && !c.Starting {
		s.relays.ObserveOwners([]proto.Session{c}) // an observed idle boundary also releases a missed owner-turn end
		s.drainRelays(machine, []proto.Session{c})
	}
}

// tellNotTaken tells whom failure names that conversation id did not take a message, except those that were answered.
func (s *Service) tellNotTaken(ctx context.Context, machine, id string, err error, failure relay.Failure, answered ...string) {
	failure.Tell(answered, func(code, on string) { s.reportRelaySetupHeld(ctx, machine, on, id, code, err) },
		func(msg relay.Message, about prompts.RelayRefused) { s.tellRelayRefused(ctx, machine, id, msg, about) })
}

func (s *Service) scheduleQueuedRetry(machine, id string, err error, answered ...string) {
	if machine == "" || id == "" || err == nil || errors.Is(err, safetyrefusal.ErrWaits) {
		return
	}
	if supervisequeue.Paced(relayFailureOf(err)) {
		failure := s.relays.PaceFailure(machine, s.logicalExecutionMachine(context.Background(), machine, id), id, err)
		s.tellNotTaken(context.Background(), machine, id, err, failure, answered...)
		return
	}
	if relayRetryGap > 0 {
		s.relays.ArmDrain(machine, id, relayRetryGap)
	}
}
func (s *Service) resumeSetupRelays(ctx context.Context, machine, sid string) {
	for id, on := range s.relays.ResumeSetup(ctx, machine, sid, s.sameMachine) {
		if m := cmp.Or(on, s.conversationMachine(ctx, id, ""), s.settings(ctx).MachineID); m != "" {
			s.relays.ArmDrain(m, id, 0)
		}
	}
}

// drainConversations drains the queues of machine's conversations ids as its list has them now. A list that can't
func (s *Service) drainConversations(machine string, ids []string) bool {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	list, err := s.sessions(ctx, machine)
	if err != nil {
		s.logf("relay: held messages of %d conversation(s) wait on: %v", len(ids), err)
		return false
	}
	s.relays.ObserveOwners(list)
	if !s.retractConfirmedStartUnknowns(ctx, list) {
		return false
	}
	list = slices.DeleteFunc(slices.Clone(list), func(c proto.Session) bool { return !slices.Contains(ids, c.SessionID) })
	s.drainRelays(machine, list)
	return true
}

// drainHeldRelays recovers queues whose timers were lost on restart, missed a session-list edge, or could not read
func (s *Service) drainHeldRelays(ctx context.Context, now time.Time) {
	s.escalateStaleSupervisorRelays(ctx, now)
	s.recheckSetupBlockedSupervision(ctx)
	here := s.settings(ctx)
	leads := s.queueLeads(ctx)
	due, pruned, ok := s.relays.SweepHolds(ctx, now, here.UrgentRelay, leads, relayCards{s})
	if !ok {
		return
	}
	if pruned {
		s.publish(ctx)
	}
	if len(due) > 0 {
		byMachine := map[string][]string{}
		for _, id := range due {
			machine := s.conversationMachine(ctx, id, "")
			if machine == "" {
				machine = here.MachineID
			}
			if machine == "" {
				continue
			}
			byMachine[machine] = append(byMachine[machine], id)
		}
		var drained []string
		for machine, ids := range byMachine {
			if s.drainConversations(machine, ids) {
				drained = append(drained, ids...)
			}
		}
		if len(drained) > 0 {
			s.relays.Drained(drained, now)
		}
	}
	s.sweepRelayQueueAlerts(ctx, now)
}
func (s *Service) sweepRelayQueueAlerts(ctx context.Context, now time.Time) {
	here := s.settings(ctx)
	mins := relaypriority.AlertMinutesOf(here.RelayQueueAlertMinutes)
	if mins <= 0 {
		return
	}
	now = now.Round(0)
	threshold := time.Duration(mins) * time.Minute
	alerts := s.relays.TakeAlerts(ctx, now, threshold, here.UrgentRelay)
	if len(alerts) == 0 {
		return
	}
	lang, loc, promptLang := s.lang(ctx), s.location(ctx), answerLanguage(s.hello(ctx).Locale)
	for _, a := range alerts {
		machine := s.conversationMachine(ctx, a.To, "")
		if machine == "" {
			machine = here.MachineID
		}
		name, running, starting, offline := short(a.To), false, false, false
		if c, ok := s.session(ctx, machine, a.To); ok {
			name = s.conversationDisplayName(ctx, c, here)
			running, starting, offline = c.Status == proto.StatusWorking, c.Starting, c.Status == proto.StatusOffline
		} else if machine != "" && s.a2aHop.A2ATargetMachineOffline(ctx, a2ahop.Ref{Machine: machine, Session: a.To}) {
			offline = true
		}
		text := supervisequeue.RenderRelayQueueTimeout(lang, promptLang, loc, a.To, name, clip(oneLine(a.Text), 120), a.QueuedAt, a.Waited, running, starting, a.OwnerTurn, a.RateLimit, offline, a.Pos, a.Total, a.AttemptWait)
		s.relayOrQueue(ctx, a.From, relay.Message{From: a.To, FromTitle: name, Tool: relaypriority.RelayAlertTool, Text: text, At: now.UTC()})
	}
}

// queueLeads are the conversations that are a direction's lead (isLeader), for a drain to rank a hand-over in a lead's
// queue ahead of the rest (relay.Message.rankIn). They are read before the relay lock is taken, and only while a queue holds a
// hand-over, the one message whose rank they change: nil otherwise. One queued meanwhile ranks with the rest until the
// next drain.
func (s *Service) queueLeads(ctx context.Context) map[string]bool {
	if !s.relays.HandoverQueued(ctx) {
		return nil
	}
	out := map[string]bool{}
	for _, id := range s.supervisors(ctx).ActiveIDs(ctx) {
		if s.supervisionRoleOf(ctx, id).IsLeader() {
			out[id] = true
		}
	}
	return out
}
