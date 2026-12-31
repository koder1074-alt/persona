package assistant

import (
	"cmp"
	"context"
	"github.com/nwverse/persona/server/internal/assistant/limitwait"
	"github.com/nwverse/persona/server/internal/assistant/sessionauth"
	todoruntime "github.com/nwverse/persona/server/internal/assistant/todo/runtime"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/archiveread"
	"github.com/nwverse/persona/server/internal/assistant/askround"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/convattention"
	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	"github.com/nwverse/persona/server/internal/assistant/fleetcount/fleetcountadapt"
	"github.com/nwverse/persona/server/internal/assistant/fleetinventory"
	"github.com/nwverse/persona/server/internal/assistant/fleetstate"
	"github.com/nwverse/persona/server/internal/assistant/fleetview"
	"github.com/nwverse/persona/server/internal/assistant/idleclose"
	"github.com/nwverse/persona/server/internal/assistant/kernel/assembly"
	"github.com/nwverse/persona/server/internal/assistant/logicalhistory"
	"github.com/nwverse/persona/server/internal/assistant/logicalrow"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/spaceorder/spaceorderadapt"
	"github.com/nwverse/persona/server/internal/assistant/startfailure"
	"github.com/nwverse/persona/server/internal/assistant/suggestnext"
	taskprojection "github.com/nwverse/persona/server/internal/assistant/task/projection"
	quietbook "github.com/nwverse/persona/server/internal/assistant/task/quiet"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp/roundbind"
	"github.com/nwverse/persona/server/internal/assistant/task/turns"
	"github.com/nwverse/persona/server/internal/assistant/views"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/transcript"
	"github.com/nwverse/persona/server/internal/wireids"
)

// ---- the session lists ----

// convattention.ScanPages bounds the pages of the main conversation's tail read by the silent-round scan; the
// owner-result history check reads the same bound.

// conversationAttention gets the main conversation's unread cache on first use, including for a zero-value Service
// built by a test.
func (s *Service) conversationAttention() *convattention.Component {
	if c := s.convAttention.Load(); c != nil {
		return c
	}
	s.convAttention.CompareAndSwap(nil, assembly.NewConvAttention(s, s, assembly.ConvAttentionPorts{
		NodeLayer:       s.nodeLayer,
		PublishSessions: s.publishSessions,
	}))
	return s.convAttention.Load()
}

func (s *Service) setSessionsFromNode(machine string, list []proto.Session, p logicalhistory.Projection) {
	now, after := p.Begin(s.logicalHistory().InOrder)
	endCtx := s.observeEnd(context.Background(), machine, now)
	delta := p.Delta(&s.fleet.dirty, s.devs, machine)
	list = s.deletionRows(context.Background(), machine, list, false)
	list = slices.DeleteFunc(list, func(row proto.Session) bool { return row.IsDeleted() })
	before := s.fleet.list.Previous(machine)
	connected := s.models().DeviceConnectedAt(machine)
	if !p.Current() {
		return
	}
	// The first list of a new connection after one with a list: a node that started again (an ssh node whose link dropped) can list a turn still running as stopped. Its transcript says whether such a stop ended the turn.
	reconnected := before.Len() > 0 && !connected.Equal(before.Connection())
	var unsure []proto.Session
	var inlineUpdates []SessionRef
	var workingInlineUpdates []views.WorkingInlineUpdate
	var a2aIdleRefs []a2aRef
	fm, hasMachine := s.fleetMachineByID(machine, false)
	_, hasInlineStore := s.store().(views.InlineViewStore)
	turnCtx := models.WithFleetTurnInventory(withRequestDeviceMemo(context.Background()))
	triage := s.triageCfg(context.Background())
	for i := range list {
		list[i].MachineID = machine
		// A node from before titles were stripped first sends a clipped injected tag as the title.
		list[i].Title = transcript.Title(list[i].Title)
	}
	for _, sess := range list {
		s.compactionCycles.ObserveSession(machine, sess.SessionID, sess.Compaction.Running(), now)
		if roundbind.IsStandaloneCompactionRow(sess.Compaction, sess.Status, sess.UpdatedAt) {
			continue // standalone maintenance has no work edge
		}
		// Any agent (herdr or headless, started by Persona or not) finishing a turn may notify the phone.
		was, _ := before.Lookup(sess.SessionID)
		wasStatus, wasRev, wasLastText, wasUpdatedAt := was.LastObservation()
		wasNativeLoop, wasGoalTurn, wasWokeByTask, wasA2AIdle := was.TurnContext()
		wasWorkingBeforeUnknown, wasReconnectedBeforeUnknown, wasLateRecovery := was.Recovery()
		key := machine + "/" + sess.SessionID
		s.fleet.list.NoteUpstream(machine, sess, now) // consecutive upstream 5xx / pool-exhaustion turns (fleet_upstream.go)
		s.models().ObserveFleetSessionTurn(turnCtx, machine, sess, was.CapacityTurn(), triage, now)
		s.availability().AvailSeen(machine, &sess, wasStatus, wasLastText, now) // the owner's wait for a reply (availability/availability.go)
		prev := wasStatus
		s.projectReviewSession(s.runCtx(), sess, prev)
		wasWorking := prev == proto.StatusWorking || wasWorkingBeforeUnknown
		if sess.Assistant && sess.Status == proto.StatusWorking && (reconnected || !wasWorking) && (s.a2aInTurn.HasMatching(sess.SessionID, nil) || s.queuedFor(sess.SessionID) > 0) {
			s.signalInTurn(s.runCtx(), machine, sess.SessionID)
		}
		if !wasWorking && fleetstate.LateAnswer(sess, prev, wasRev) {
			go s.turnResumeComponent().CheckAnswer(s.runCtx(), machine, sess)
		}
		reconnectStop := reconnected || wasReconnectedBeforeUnknown
		lateRecovery := models.TurnErrorTransient(sess) || models.UpstreamInvalidArgument(sess) || sess.TurnErrorKind == proto.TurnErrorUsageLimit
		if a2aIdle(sess) && (!wasA2AIdle || reconnected) {
			a2aIdleRefs = append(a2aIdleRefs, a2aRef{machine, sess.SessionID})
		}
		// The turn stopped on background work and its report woke it again within one of the node's list ticks: the stop never showed, only the woken flag turning on. It is held work all the same (#4187, #4419). By the background seen during the turn, not only in the last list: the list's background and its woken flag are not always read together.
		if wasWorking && sess.WokeByTask && !wasWokeByTask {
			s.fleet.done.HoldIfBackground(key)
		}
		switch {
		case sess.Status == proto.StatusWorking && prev != proto.StatusWorking:
			// A first list or an offline-to-working transition can be a reconnect to the same turn. Only a known stopped turn proves a new one and resets its persisted loop state.
			newTurn := prev == proto.StatusDone || prev == proto.StatusIdle || prev == proto.StatusInterrupted
			s.deliveryFollowupTurnStarted(sess.SessionID, newTurn)
			s.meetingHooks().JustMeStarted(machine, sess.SessionID, newTurn, sess.WokeByTask) // meeting_justme.go
			if prev != proto.StatusBlocked && !wasWorking {
				s.autonomyEngine().NoteExternalDataTurnListed(s.canonical(machine), sess.SessionID, newTurn) // a meeting's batch's too (autonomy/taint)
			}
			if s.meetingHooks().TurnStarted(machine, sess.SessionID, newTurn) {
				break // a meeting's batch: a side exchange, neither the turn tracker's nor a task's or the Agents' (meeting_turns.go)
			}
			s.takeTaskAnswerRetry(machine, sess.SessionID)
			s.suggestNext().Drop(machine, sess.SessionID) // a new turn: the last one's suggestion goes, a call on its way is cancelled
			s.fleet.done.Working(key, now)
			s.replyWorked(machine, sess.SessionID) // answered: a question it asks next is a new one (agents_reply.go)
			if !sess.Assistant || sess.IsListedInAgents() {
				_, _ = s.agentPrefs().ClearSnooze(context.Background(), machine, sess.SessionID, sess.Aliases(), false)
			}
			ref, row := SessionRef{MachineID: machine, SessionID: sess.SessionID}, turns.StartRow{Rev: sess.Rev, At: sess.UpdatedAt, NativeLoop: sess.Loop != nil || wasNativeLoop, GoalTurn: sess.GoalTurn() || wasGoalTurn, FromList: true}
			// Every non-working -> working edge except unblocking an interactive blocked turn (StatusBlocked) or recovering from a transient Unknown blip during the same turn (wasWorking) starts a new clarification answer turn, including reaped/stopped/reopened StatusOffline sessions.
			approvalStart := prev != proto.StatusBlocked && !wasWorking
			if approvalStart {
				s.autopull.OnTurnWorking(s.autopullCanonMachine(machine), sess.SessionID, sess.WokeByTask)
			}
			after(func() {
				if approvalStart {
					s.fleet.cards.TurnStarted(ref.MachineID, ref.SessionID)
				}
				s.turnStartedObserved(context.Background(), ref, newTurn, row)
			}) // after the items that came before it
		case wasWorking && (sess.Status == proto.StatusDone || sess.Status == proto.StatusIdle || taskapp.ProvenStoppedRow(sess)) && (reconnectStop || taskapp.ProvenStoppedRow(sess)):
			unsure = append(unsure, sess) // reconnectedTurnEnd, once the list is kept
		case wasWorking && fleetstate.TurnEnded(&sess):
			// After its finished push is decided against the mark; held while its background work runs.
			defer s.meetingHooks().JustMeEnded(machine, sess.SessionID, todoruntime.BackgroundRunning(sess))
			s.clearDeliveryFollowupTurn(sess.SessionID)
			s.turnEndSeen(endCtx, machine, sess, now, after)
			s.applyReplyWakes(nil, s.tasks.replyWaits.Observe(machine, sess, now, s.logf))
		case sess.Status == proto.StatusDone || sess.Status == proto.StatusIdle:
			s.suggestNext().ObserveSession(machine, sess)
			if (sess.Status != prev || sess.Rev != wasRev || sess.LastText != wasLastText || !sess.UpdatedAt.Equal(wasUpdatedAt)) && s.takeTaskAnswerRetry(machine, sess.SessionID) {
				after(func() { s.scheduleTaskTurnSettle(context.Background(), machine, sess.SessionID) })
			}
		}
		s.autonomyEngine().NoteExternalDataQueue(s.canonical(machine), sess.SessionID, sess.Status, proto.OwnQueuedLen(sess)+sess.QueuedInternal()) // autonomy/taint
		if !wasWorking && prev != "" && fleetstate.TurnEnded(&sess) && !wasLateRecovery && lateRecovery {
			ref := SessionRef{MachineID: machine, SessionID: sess.SessionID}
			after(func() { go s.workTurnEnded(context.Background(), ref.MachineID, ref.SessionID) })
		}
		// Register inline persona-view blocks when an assistant session advances without a normal turn-end settle:   - stopped -> stopped (for example an unexported runtime turn flushing final persisted item ids), or   - working -> working / stopped -> working (continuous queued turns or wakes keeping StatusWorking).
		isAsst := sess.Assistant || (hasMachine && fleetIsAssistant(fm, sess))
		if hasInlineStore && isAsst {
			if (prev == proto.StatusDone || prev == proto.StatusIdle) &&
				(sess.Status == proto.StatusDone || sess.Status == proto.StatusIdle) &&
				(sess.Rev != wasRev || sess.LastText != wasLastText) {
				inlineUpdates = append(inlineUpdates, SessionRef{MachineID: machine, SessionID: sess.SessionID})
			} else if sess.Status == proto.StatusWorking &&
				(wasWorking || prev == proto.StatusDone || prev == proto.StatusIdle) &&
				(sess.Rev != wasRev || sess.LastText != wasLastText || (sess.Rev == 0 && !sess.UpdatedAt.Equal(wasUpdatedAt)) || (sess.WokeByTask && !wasWokeByTask)) {
				workingInlineUpdates = append(workingInlineUpdates, views.WorkingInlineUpdate{
					Ref:          SessionRef{MachineID: machine, SessionID: sess.SessionID},
					Agy:          views.IsAntigravityInlineSession(sess.SessionID, sess),
					TurnBoundary: prev == proto.StatusDone || prev == proto.StatusIdle || (sess.WokeByTask && !wasWokeByTask),
				})
			}
		}
		if sess.Status != prev && sess.Status != proto.StatusWorking && !(wasWorking && fleetstate.TurnEnded(&sess)) {
			// An interruption can stop the node without a done edge.
			if wasWorking && sess.Status == proto.StatusInterrupted {
				s.endSupervisionTurn(endCtx, sess.SessionID, now, false)
				s.autonomyEngine().ClearExternalDataTurnOnTurnEnded(s.canonical(machine), sess.SessionID) // its turn is over (autonomy/taint)
			}
			// Stopped with no end seen (a restart, an interrupt, a card): a meeting turn there is over (meeting_turns.go).
			s.clearDeliveryFollowupTurn(sess.SessionID)
			s.meetingHooks().TurnStopped(machine, sess.SessionID, sess, prev == "")
			if sess.Status == proto.StatusInterrupted || sess.Status == proto.StatusOffline {
				s.clearAutopullQuietTurn(machine, sess.SessionID)
				s.clearAutopullReplenishTurn(machine, sess.SessionID)
			}
			if id := sess.SessionID; prev == proto.StatusWorking { // by id: a closure over sess would put every row on the heap
				after(func() { s.availability().AvailStopped(machine, id, now) }) // its round is over (availability/availability.go)
			}
		}
		if sess.Status == proto.StatusWorking && todoruntime.BackgroundRunning(sess) && !s.meetingHooks().TurnNow(machine, sess.SessionID) {
			s.fleet.done.SawBackground(key, now)
		}
	}
	s.availability().AvailSweep(machine, list, now) // the waits of conversations no longer listed (availability/availability.go)
	s.pruneGoneQuiet(machine)                       // the verdicts and Stops of task Agents no longer listed (task/quiet)
	s.fleet.list.PruneUpstream(machine, list)
	s.autopull.PruneGoneTurns(s.autopullCanonMachine(machine), list)
	s.observeIdleSessions(machine, list, connected)
	if !connected.IsZero() {
		s.reconcileAgentSendReplyWaits(machine, list, now)
	}
	o := fleetinventory.Observe(machine, list, connected, unsure, before, reconnected)
	s.fleet.cards.RecheckIdle(o, &s.fleet.list)
	cfg := s.settings(context.Background())
	mainSession, mainMachine := cfg.Main, cfg.mainRouteMachine()
	for _, sess := range list {
		s.conversationAttention().Refresh(sess, mainSession, mainMachine)
	}
	if len(list) > 0 && (before.Len() == 0 || reconnected) {
		go missingReplyOf(s).Recheck(context.Background(), machine, list, s.relays.timings().maxTurn)
	}
	if len(list) > 0 && reconnected {
		s.tasks.turns.Invalidate(machine)
		go s.recheckReconnectedTaskTurns(machine, unsure)
	}
	for _, ref := range inlineUpdates {
		after(func() { go s.viewsComp().RegisterInlineTurn(context.Background(), ref) })
	}
	for _, u := range workingInlineUpdates {
		after(func() { s.viewsComp().ReconcileWorkingInlineTurn(s.runCtx(), u.Ref, u.Agy, u.TurnBoundary) })
	}
	byTask := map[string][]proto.Session{}
	var standalone []proto.Session
	for _, sess := range unsure {
		if t, ok := s.taskOf(context.Background(), machine, sess.SessionID); ok {
			byTask[t.ID] = append(byTask[t.ID], sess)
		} else {
			standalone = append(standalone, sess)
		}
	}
	for _, sess := range standalone {
		go s.reconnectedTurnEnd(endCtx, machine, sess, now)
	}
	for todo, group := range byTask {
		go s.reconnectedTaskEnd(endCtx, machine, todo, connected, group, now)
	}
	s.roundsSeen(list)      // whose round each conversation is on (owner_preempt.go)
	s.ownerRoundsSeen(list) // the owner-turn gates end with their rounds (relay_drain.go, #6394)
	for _, ref := range a2aIdleRefs {
		after(func() { s.a2aRecipientIdle(context.Background(), ref) })
	}
	s.fleet.dirty.Note(machine, delta)
	s.sessionsChanged(machine)
	s.searchIndex().ObserveSessions(machine, list) // the chat search index reads what changed (searchindex)
	s.durableHistory().ObserveSessions(machine, list)
	// Messages from other conversations, for those no longer running; the todos' links and herdr marks (newest list only, a projected one too: #27746).
	s.fleet.q.lists.Put(machine, DeviceSessions{MachineID: machine, Sessions: list, Connected: connected}, s.logicalHistory().InOrder, func(d DeviceSessions) { s.SessionsChanged(context.Background(), d) })
}

// turnEndSeen is what a working → stopped edge of sess starts: its finished push, the next message's suggestion and the turn's end for the conversations and tasks (TurnEnded). The caller ends a "just me" mark after it (justMeEnded).
func (s *Service) turnEndSeen(ctx context.Context, machine string, sess proto.Session, now time.Time, after func(func())) {
	ctx = s.observeEnd(ctx, machine, now)
	s.delivery().TurnSettling(sess.SessionID)
	ref := SessionRef{MachineID: machine, SessionID: sess.SessionID}
	s.autonomyEngine().ClearExternalDataTurnOnTurnEnded(s.canonical(ref.MachineID), ref.SessionID)
	if s.meetingHooks().TurnEnded(machine, sess.SessionID) { // no finished push, and the other turns' stay as they were
		after(func() { go s.turnEnded(context.Background(), ref, true) })
		return
	}
	background := todoruntime.BackgroundRunning(sess)
	s.autopull.OnTurnEndSeen(s.autopullCanonMachine(machine), sess.SessionID, background)
	end := s.endSupervisionTurn(ctx, sess.SessionID, now, background || limitwait.LimitTakenUp(sess, now))
	s.notifyFinished(machine, sess.SessionID, s.fleet.done.Ended(machine+"/"+sess.SessionID, now, background), end)
	s.suggestNext().TurnEnded(machine, sess) // the next message, when nothing else suggests it (suggest_next.go)
	if !sess.Assistant || sess.IsListedInAgents() {
		_, _ = s.agentPrefs().ClearSnooze(ctx, machine, sess.SessionID, sess.Aliases(), false)
	}
	// A new assistant conversation is named after its first turn; a task from one may be done. After the items of the turn (a channel's answer is read from them). Advance approval clarification turn state synchronously inside inOrder so a delayed TurnEnded goroutine (for example blocked in A2AReady) cannot race out of order against a subsequent turn-start.
	endCtx := context.WithValue(context.WithValue(ctx, supervisionEndKey{}, end), approvalEndHandledKey{}, true)
	after(func() {
		tells := s.fleet.cards.TurnEnded(ref.MachineID, ref.SessionID, s.approvalWindows())
		go func() {
			for _, ix := range tells {
				s.show(ix)
			}
			s.TurnEnded(endCtx, ref)
		}()
	})
}

// reconnectedTurnEnd is sess's stop in the first list of its node's new connection, taken as the end of its turn only once its transcript shows that turn closed (turnEndOf): a node that started again may not know yet that a turn still runs. Not closed or not read: no end. The next working → stopped edge is its end then, or the supervision sweep takes up one that ended unheard (task_turns.go).
func (s *Service) reconnectedTurnEnd(ctx context.Context, machine string, sess proto.Session, observedAt time.Time) {
	gen, conn := s.tasks.turns.ProofEpoch(machine)
	items, read := s.lastTurnItems(ctx, machine, sess.SessionID)
	_, closed := turnEndForSession(sess, items)
	if !read || !closed || taskapp.TurnEndInterrupted(items) {
		s.logf("agent %s/%s listed stopped as its node connected again, with no turn end in its transcript: not taken as one", machine, short(sess.SessionID))
		return
	}
	if taskapp.ProvenStoppedRow(sess) || sess.Status == proto.StatusUnknown {
		s.tasks.turns.NoteProof(sess, conn, gen, false, roundbind.RoundEnd(items))
	}
	prev, ok := s.fleet.list.Previous(machine).Lookup(sess.SessionID)
	if !ok {
		return // no longer listed: that is its turn now
	}
	if status, _, _, _ := prev.LastObservation(); status == proto.StatusWorking {
		return // working again: that is its turn now
	}
	s.turnEndSeen(ctx, machine, sess, observedAt, s.logicalHistory().InOrder)
	s.applyReplyWakes(nil, s.tasks.replyWaits.Observe(machine, sess, observedAt, s.logf))
	s.meetingHooks().JustMeEnded(machine, sess.SessionID, todoruntime.BackgroundRunning(sess))
}

// reconnectedTaskEnd aggregates all unsure reconnect stops for one open task, todo, on one machine connection batch so
// a closed child cannot trigger settlement while its parent (or sibling) on the same reconnect batch is open,
// unreadable, or interrupted.
func (s *Service) reconnectedTaskEnd(ctx context.Context, machine, todo string, conn time.Time, group []proto.Session, observedAt time.Time) {
	now := time.Now()
	for _, sess := range group {
		if taskapp.SessionSettleVeto(sess, now) || taskapp.SessionPendingWorkVeto(sess) || s.queuedFor(sess.SessionID) > 0 {
			return
		}
	}
	rep, _, ok := s.verifyReconnectRows(ctx, machine, todo, conn, group, true)
	if !ok {
		s.logf("agent %s/%s listed stopped as its node connected again, with no turn end in its transcript: not taken as one", machine, short(group[0].SessionID))
		return
	}
	prev, present := s.fleet.list.Previous(machine).Lookup(rep.SessionID)
	if !present {
		return
	}
	if status, _, _, _ := prev.LastObservation(); status == proto.StatusWorking {
		return
	}
	s.turnEndSeen(ctx, machine, rep, observedAt, s.logicalHistory().InOrder)
	for _, sess := range group {
		s.applyReplyWakes(nil, s.tasks.replyWaits.Observe(machine, sess, observedAt, s.logf))
		s.meetingHooks().JustMeEnded(machine, sess.SessionID, todoruntime.BackgroundRunning(sess))
	}
}

func (s *Service) recheckReconnectedTaskTurns(machine string, unsure []proto.Session) {
	if !s.todosLoaded() {
		return
	}
	handled := make(map[string]bool, len(unsure))
	for _, u := range unsure {
		handled[u.SessionID] = true
	}
	ctx := context.Background()
	lists := machineSessions{}
	for _, t := range s.todosWhere(ctx, "*", func(t *Todo) bool { return t.DoneAt == nil && t.Supervision != nil }) {
		hasOnMachine, hasHandled := false, false
		for _, a := range t.Agents {
			if a.Active() && a.MachineID == machine {
				hasOnMachine = true
				if handled[a.SessionID] {
					hasHandled = true
					break
				}
			}
		}
		if !hasOnMachine || hasHandled {
			continue
		}
		s.watchTurn(ctx, t, s.taskAgentsIn(ctx, t, lists))
	}
}

// sessionsChanged: what the apps get of the machine's sessions may have changed: the hub is told, the screen and plan cards follow.
func (s *Service) sessionsChanged(machine string) {
	if _, ok := s.fleetMachineByID(machine, false); !ok {
		return
	}
	if !s.fleet.list.TryPublish(machine, s.archiveMark(), s.todos.gen.Load(), s.store(), s.runCtx(),
		func() { s.sessionsChanged(machine) }) {
		return
	}
	// A node (re)connected or republished its sessions: retry revocation stops that could not be delivered before.
	_ = larkxComponent(s).ReconcileWorkspaceStops(fleetinventory.BackgroundContext(context.Background()), machine)
	list, known := s.publishListAtArchiveMark(machine)
	s.syncPendingInteractionsToNode(machine)
	if known {
		s.syncScreenInteractions(machine, list)
	}
	s.syncPlanInteractions(machine)
	s.endDepartedCodexQuestions(machine)
}

// publishSessions tells the hub the machine's session list as the apps get it now.
func (s *Service) publishSessions(machine string) {
	if _, ok := s.fleetMachineByID(machine, true); !ok {
		return
	}
	s.publishList(machine)
}

// publishList tells the hub the machine's list as the apps get it now, when it is not what it was told last (fleet.sessions); the fleet follows. It returns the list. The list is decorated and told under sentMu: two publishers (FleetUp's lists, a snapshot's changed machines) would otherwise each decorate, then tell in either order, and an older list could land last on the hub and stay there.
func (s *Service) publishList(machine string) []proto.Session {
	list, _ := s.publishListAtArchiveMark(machine)
	s.syncPendingInteractionsToNode(machine)
	return list
}

// publishListAtArchiveMark publishes with a fixed archive read marker when an operation supplies one. Otherwise it takes the current marker under sentMu, as publishList always has. A fixed marker keeps a close completion's publish from treating a newer archive write as activity visible to that close.
func (s *Service) publishListAtArchiveMark(machine string, fixed ...uint64) ([]proto.Session, bool) {
	list, ok, needRefresh := s.publishListAtArchiveMarkLocked(machine, fixed...)
	if ok && needRefresh {
		s.refreshUnknownTagMachines()
	}
	return list, ok
}

func (s *Service) publishListAtArchiveMarkLocked(machine string, fixed ...uint64) ([]proto.Session, bool, bool) {
	f := &s.fleet
	f.sentMu.Lock()
	defer f.sentMu.Unlock()
	// A hub that takes the archived rows apart (#6836) gets the rows the apps see here and the archived ones on their own, when they change: they are the most of a machine that has been used for months, and the hub leaves them out of everything it sends the apps.
	hello := s.hello(context.Background())
	apart := hello.ArchivedApart
	mark := s.archiveMark()
	if len(fixed) > 0 {
		mark = fixed[0]
	}
	pendingBatch, admitted := f.dirty.Consume(machine), false
	defer f.dirty.RestoreIf(machine, pendingBatch, &admitted)
	ixHash := fleetinventory.HashPendingInteractions(f.cards.ViewsOn(machine))
	heldHash := s.fleet.list.HeldDigest(machine)
	repRev, seenRev, todosGen := f.rep.rev.Load(), s.fleet.list.ActivityRevision(), s.todos.gen.Load()
	generation := logicalhistory.PublicationGeneration(s.devs, machine)
	segments := make(logicalhistory.SegmentGenerations)
	list, known, complete, sourceListed, sourceComplete := logicalhistory.ReadSnapshotState(s.devs, machine, nil, true, segments)
	if !known || logicalhistory.PublicationGeneration(s.devs, machine) != generation {
		return nil, false, false
	}
	delivery, ready := f.sent.DeliveryState(machine, generation, sourceListed, sourceComplete, segments, hello.IncompleteSessions)
	if !ready {
		return nil, false, false
	}
	tagsKnownBefore := f.rep.tagsKnown()
	pubCtx := context.Background()
	pubCfg := s.settings(pubCtx) // first: the decoration then has the profile this read caches (it takes no read of its own)
	list = s.decorateSessionSnapshot(machine, list, complete, markPublishedStates)
	f.told.Listed(toldHost{s}, machine, list)
	var archived archiveread.Part
	if apart {
		list, archived = s.splitArchivedList(machine, list, mark)
	} else {
		var err error
		list, _, err = s.archiveInventory(context.Background(), machine, list, mark)
		if err != nil {
			s.logf("load agent archives: %v", err)
		}
		archived = s.agentArchives.snapshot.All() // a hub that takes one list: its rows are in it
	}
	// A deleted conversation's row is the assistant's, never an archived one: it goes with the rows the apps see.
	list = s.deletionRows(context.Background(), machine, list, true)
	hide, reviewWorktrees := s.fleetVisibility(pubCtx, pubCfg, machine, list, archived.Rows, fleetinventory.ArchivedBots(s.agentDirs, machine, archived))
	list = fleetinventory.FilterVisibleSessions(machine, list, hide, reviewWorktrees)
	// Decoration can overlap a replacement of the device connection.
	if !segments.Current(s.devs) || !delivery.Begin(logicalhistory.PublicationGeneration(s.devs, machine)) {
		return nil, false, false
	}
	admitted = true
	archivedOK := !apart || delivery.TellArchivedPatch(archived, hide, hello.ArchivedPatch, s.attachArchivedViews, s.hub.Tell)
	settleDue := s.attachViews(&s.fleet.views, machine, list, false)
	justFinishedDur := justFinishedFor(s.triageCfg(context.Background()))
	due := fleetinventory.EarliestDue(fleetstate.FinishedDue(list, justFinishedDur), settleDue)
	s.noteFinishedDue(machine, due)
	if len(f.cards.Renamed(machine, s.followRow)) > 0 {
		defer func() { go s.refreshPendingCards(machine) }() // after the rows
	}
	f.shownMu.Lock()
	if f.shown == nil {
		f.shown = map[string][]proto.Session{}
	}
	f.shown[machine] = fleetstate.AwaitingReply(s.withoutHubDeleted(machine, list))
	f.shownMu.Unlock()
	msg := s.toldList(machine, list, &f.spaces)
	if hello.TodosTold { // an older hub does not ask
		msg.TodosTold = f.told.Named(toldHost{s}, machine, fleetinventory.RowTodos(list), fleetinventory.RowTodos(archived.Rows))
	}
	mainSession, mainMachine := pubCfg.Main, pubCfg.mainRouteMachine()
	ambient := fleetinventory.NewPublishAmbient().WithRevisions(mark, repRev, seenRev, todosGen).
		WithSnoozeRev(s.agentPrefs().SnoozeRev()).
		WithPolicy(string(s.lang(pubCtx)), justFinishedDur, s.agentPrefs().HideDispatchedAgents(), s.supervisedQuietUnreadEnabled()).
		WithDigests(ixHash, heldHash).WithCounts(len(reviewWorktrees), len(hide), len(msg.Muted)).WithMainRoute(mainSession, mainMachine)
	event, payload := fleetinventory.PreparePublish(&f.dirty, machine, list, pendingBatch, ambient, mainSession, mainMachine, due, time.Now(), hello.SessionsPatch && !delivery.Incomplete(),
		func(dirty map[string]struct{}) (string, rpc.Marshaled) {
			return delivery.PrepareDirty(msg, hello.SessionsPatch, dirty)
		},
		func() (string, rpc.Marshaled) { return delivery.Prepare(msg, hello.SessionsPatch) },
	)
	if event == "" {
		if tagsKnownBefore {
			f.rep.clearUnknownTag(machine)
		}
		return list, true, !tagsKnownBefore && f.rep.tagsKnown()
	}
	if !todoRunsChangedForSessions(s, "fleet", machine, list, true) &&
		s.directionTreeMachine(machine) &&
		fleetinventory.TreeSessionsChanged(&f.shownMu, machine, list) {
		s.refreshDirectionTree(false)
	}
	delivered := s.hub.Tell(event, payload) == nil && archivedOK
	delivery.Finish(delivered)
	if delivered && tagsKnownBefore {
		f.rep.clearUnknownTag(machine)
	}
	s.fleetLive().LiveChanged(false)
	s.publishSidebar(fleetinventory.WithDeferredSeedTagRefresh(context.Background()))
	return list, true, !tagsKnownBefore && f.rep.tagsKnown()
}

// toldList is machine's list as fleet.sessions tells it the hub: its rows, those whose pushes are off, and the order of the Agents list's spaces there, read off the rows' views with the hub's pins left out (spaceorder, docs/protocol/agent-states.md "Space order"), which the hub merges with every other computer's by their keys. The rows' views are attached; orders are the arrays the order is worked out in (the fleet's, under sentMu, or new ones).
func (s *Service) toldList(machine string, list []proto.Session, orders *spaceorderadapt.Orders) assistantwire.FleetSessions {
	return assistantwire.FleetSessions{
		MachineID: wireids.MachineID(machine),
		Sessions:  list,
		Muted:     s.mutedSessions(machine, list),
		Spaces:    orders.FleetSpaces(machine, s.withoutHubDeleted(machine, list), s.pinsNow()),
	}
}

// decoratedApart is decorated told apart at mark (archiveApplied.apart): the rows the apps see, folded as the whole list folds them, and the archived rows.
func (s *Service) decoratedApart(machine string, mark uint64, opts ...inventoryOption) ([]proto.Session, archiveread.Part, bool) {
	list, known := s.decoratedUnarchived(machine, true, opts...)
	if !known {
		return nil, archiveread.Part{}, false
	}
	shown, archived := s.splitArchivedList(machine, list, mark)
	return shown, archived, true
}

func (s *Service) splitArchivedList(machine string, list []proto.Session, mark uint64) ([]proto.Session, archiveread.Part) {
	a, _, err := s.applyArchives(context.Background(), machine, list, mark, true)
	if err != nil {
		s.logf("load agent archives: %v", err)
	}
	shown, archived := a.Apart()
	// The archived rows are not listed in a fold (foldSessions): the visible ones fold as in the whole list, while archived stays in the subagent negative-cache retention set.
	s.foldInventoryWithRetained(machine, shown, archived)
	s.foldSubset(machine, archived.Rows)
	s.decorateConversationWork(machine, shown)
	s.decorateConversationWork(machine, archived.Rows)
	return shown, archived
}

// decoratedUnarchived returns a machine's sessions with the unified states, the pending interaction counts, what the assistant says of its conversations, the work and todos.
func (s *Service) decoratedUnarchived(machine string, useLastGood bool, opts ...inventoryOption) ([]proto.Session, bool) {
	list, known, _ := s.decoratedUnarchivedSnapshot(machine, useLastGood, opts...)
	return list, known
}

func (s *Service) decoratedUnarchivedSnapshot(machine string, useLastGood bool, opts ...inventoryOption) ([]proto.Session, bool, bool) {
	list, known, listComplete := nodeSessionsSnapshot(s, machine, nil, useLastGood)
	if !known {
		return nil, false, false
	}
	return s.decorateSessionSnapshot(machine, list, listComplete, opts...), true, listComplete
}
func (s *Service) decorateSessionSnapshot(machine string, list []proto.Session, listComplete bool, opts ...inventoryOption) []proto.Session {
	if listComplete {
		opts = append(slices.Clip(opts), completeSessionSnapshot)
	}
	return s.decorateInventory(machine, list, true, opts...)
}

type inventoryOption struct {
	publish, pruneComplete, spacesResolved bool
	round                                  *roundCutoffs
}

// roundCutoffs belongs to one live-content inventory round. A non-nil pointer makes inventoryOption comparable for
// slices.Contains while keeping the round's frozen cutoff map out of every comparison.
type roundCutoffs struct{ m map[[2]string]time.Time }

var (
	resolvedAssistantSpaces = inventoryOption{spacesResolved: true} // assistantSessions verified this snapshot
	markPublishedStates     = inventoryOption{publish: true}        // used only by publishListAtArchiveMark
	completeSessionSnapshot = inventoryOption{pruneComplete: true}  // list was read atomically as complete
)

// decorateInventory owns list. Both full and partial reads reuse the publisher's marks.
func (s *Service) decorateInventory(machine string, list []proto.Session, complete bool, opts ...inventoryOption) []proto.Session {
	m, _ := s.fleetMachineByID(machine, false)
	r := &s.fleet.rep
	r.mu.RLock()
	profile, shown, via := r.profile, r.sessions, r.marks
	tagsKnown := r.got || r.seedComplete
	r.mu.RUnlock()
	var mainSession, mainMachine string // unknown before the first cached profile: reading it here waits on the store
	if profile != nil {
		mainSession, mainMachine = profile.Main, cmp.Or(profile.MainMachineID, profile.MachineID)
	}
	cutoffs := s.supersededCutoffs(opts...)
	cutoffMachine := s.canonical(machine)
	counts, toRead, freshCounts, waiting, asking := fleetinventory.CollectPendingCards(
		machine, mainMachine, mainSession, cutoffMachine, cutoffs, s.fleet.cards.ViewsOn(machine),
		cardpolicy.DirectUserInteraction,
		func(cutoff, createdAt, receivedAt time.Time) bool {
			return fleetstate.StaleWait(cutoff, fleetstate.EffectiveWaitAt(createdAt, receivedAt))
		},
	)
	seen := s.fleet.list.SeenForRows(machine, list)
	lang := s.lang(context.Background())
	// The owner's messages to Agents held while their computer is away (internal/devices held.go, #10661): once for the whole list, worded as the rows are.
	var held map[string][]proto.UndeliveredMessage
	if s.devs != nil {
		held = s.devs.HeldMessages(machine, lang)
	}
	raw, cfgKnown := s.cachedSettingsRead()       // the settings as last read: the decoration waits on no store (#41936)
	cfg := s.effective(context.Background(), raw) // with the manager's defaults (the assistant's computer), as settings() gives them
	if complete {
		list = s.fleet.list.AddHeldRows(machine, list, held)
		if cfgKnown { // before the first profile, offline conversations are not kept in this list (nor their marks pruned)
			list = s.preserveOfflineConversations(context.Background(), cfg, machine, list)
		}
	}
	// A done turn nobody has seen is Just finished when it ended after this (#9751).
	finishedSince := time.Now().Add(-justFinishedFor(s.triageCfg(context.Background())))
	dir := m.AssistantCwd() // once, not a path.Join for each row
	asks := s.fleet.asks.Reader(machine, complete)
	defer asks.Done()
	suggested := s.suggestNext().Suggestions(machine)
	quiet := s.tasks.quiet.ForMachine(machine)      // turns of task Agents that had no output (task/quiet)
	upstream := s.fleet.list.UpstreamMarks(machine) // consecutive no-work upstream 5xx turns (fleet_upstream.go)
	bgMatch := s.backgroundMatchOf(context.Background(), machine, raw.BackgroundSupervisor, cmp.Or(raw.BackgroundSupervisorMachineID, raw.MachineID, cfg.MachineID), raw.Main)
	startedMatch := s.startedAssistantMatcher(context.Background(), m)
	if !slices.Contains(opts, resolvedAssistantSpaces) {
		s.logicalHistory().FillPlaceholderSpaces(machine, list, nil)
	}
	publish := slices.Contains(opts, markPublishedStates)
	publishedUnknownTags := false
	for i := range list {
		list[i].MachineID = machine
		list[i].PendingInteractions = counts[list[i].SessionID]
		toRead.Lock(&list[i])
		cutoff, supersededWait := cutoffs[[2]string{cutoffMachine, list[i].SessionID}]
		freshCards := freshCounts[list[i].SessionID]
		if supersededWait {
			// Only waits created at/before the close/release are stale; a card the
			// old session asked after that is live and keeps the full count.
			list[i].PendingInteractions = freshCards
		}
		if !list[i].LogicalPlaceholder {
			list[i].Assistant = sessionauth.IsAssistantSession(&list[i], dir, m.Manager) || startedMatch.Matches(&list[i])
		}
		if !list[i].Assistant && bgMatch.matches(&list[i]) {
			list[i].Assistant = true
		}
		if list[i].Assistant && list[i].Space == "" && !list[i].LogicalPlaceholder {
			list[i].Space = identity.SpaceOf(list[i].Cwd)
		}
		v := shown[list[i].SessionID] // none (the zero view) clears what an earlier decoration put on the row
		if v.MachineID != "" && !s.sameMachine(machine, v.MachineID) {
			v = SessionView{} // another computer's conversation with the same id: none of its view (#25360)
		}
		if v.Title != "" && list[i].Assistant {
			list[i].Title = v.Title // "MMDD | type | topic", the user's own, "Persona" for the main one (titles.go)
		}
		s.agentNaming().NameRow(machine, &list[i])
		if ch := via[[2]string{machine, list[i].SessionID}]; len(ch) > 0 {
			list[i].Channels = ch // where its messages came from (docs/extensions/channels.md "Source markers")
		}
		list[i].Origin, list[i].OriginRef, list[i].OpenedBy = v.Origin, v.OriginRef, v.OpenedBy // origins.go
		fleetinventory.NormalizeAssistantSubagent(&list[i], dir, m.Manager, v.Origin == conversationhistory.OriginSubagent)
		if list[i].Assistant {
			list[i].Archived = v.Archived
			if fleetinventory.ApplyPublishedAssistantTags(&list[i], v.Tags, publish, tagsKnown) {
				publishedUnknownTags = true
			}
			list[i].SetListedInAgents(v.ListedInAgents && list[i].Space == "" && list[i].Origin != conversationhistory.OriginAside)
			fleetinventory.RestoreAsideParent(&list[i])
			models.PrepareAssistantModel(&list[i], v.ModelPick)
			fleetinventory.ApplyQueuedAndUndelivered(&list[i], v.Queued, v.Undelivered)
			fleetstate.ClearStoppedAgentFromAssistant(&list[i])
			s.logicalHistory().ApplyRewindSwitch(context.Background(), &list[i])
		} else if u := idleclose.HeldForSession(held, list[i]); len(u) > 0 {
			kept := u // an Agent's, fresh from HeldMessages; its own variable, so only a row with some is allocated
			list[i].Undelivered = &kept
		}
		if t := seen[list[i].SessionID]; !t.IsZero() || !list[i].LogicalPlaceholder {
			list[i].SeenAt = t
		}
		logicalrow.ApplySeenFallback(&list[i])
		fleetview.LocalizeSession(lang, &list[i])
		if list[i].StartErrorCode != "" {
			list[i].StartError = startfailure.Text(lang, cmp.Or(m.Name, machine), list[i])
		}
		launcherFailure := false
		if models.LauncherTurnFailed(list[i]) {
			s.fleet.rep.mu.RLock()
			launcherFailure = s.fleet.rep.links[[2]string{machine, list[i].SessionID}].Supervised
			s.fleet.rep.mu.RUnlock()
		}
		if launcherFailure && list[i].Status == proto.StatusBlocked {
			list[i].Status = proto.StatusDone
		}
		staleBlockedTerminal := fleetinventory.ApplyWaitAndBackgroundState(
			&list[i], waiting[list[i].SessionID], supersededWait, freshCards, cutoff, fleetstate.AgentState(list[i], list[i].SeenAt),
			fleetstate.FreshActivity, fleetstate.DowngradeState, fleetstate.StateWithBackground, logicalhistory.LogicalDeliveryState,
			fleetstate.BackgroundWaiting, fleetstate.StalledAfterTurn, fleetstate.BackgroundIsWork,
		)
		list[i].UnseenResult = s.pendingUnseenResult(&list[i], quiet)
		list[i].TurnError, list[i].TurnErrorKind = fleetstate.TurnError(list[i])
		// A task Agent's turn with no output: interrupted or stopped, not done (task/quiet, #10187).
		quietbook.PutTurn(&list[i], quiet, lang, func(l i18n.Lang, kind string) string { return quietbook.TurnText(l, kind, silentTurnErrorIn) })
		limitwait.DecorateLimit(&list[i]) // a subscription's usage limit and when it resets (limitwait)
		list[i].TurnErrorCode = models.SessionTurnErrorCode(list[i])
		upstream.Apply(&list[i])
		fleetstate.ClassifyTurnError(&list[i], models.UserTurnError, models.TransientError)
		list[i].SetUpdatesPaused(list[i].Assistant && safetyrefusal.Refused(list[i]), v.UpdatesPausedCount)
		if staleBlockedTerminal {
			list[i].Status = proto.StatusIdle // mask for workOf/decorateAwaits only; restored below
		}
		s.decorateWork(machine, &list[i], asking, finishedSince)
		if staleBlockedTerminal {
			list[i].Status = proto.StatusBlocked
		}
		if launcherFailure && list[i].Work != nil && list[i].Work.On == proto.WaitUser {
			list[i].Work = nil
		}
		decorateAwaits(&list[i], asks)
		if supersededWait && freshCards == 0 {
			settledAt := time.Time{}
			if e, ok := s.workEntry([2]string{cutoffMachine, list[i].SessionID}); ok {
				settledAt = e.SettledTurnAt
			}
			fleetstate.ApplyStaleTurnSuppression(cutoff, &list[i], settledAt)
		}
		archiveread.Settle(&list[i])
		if list[i].SessionID == mainSession && list[i].MachineID == mainMachine && list[i].UnseenResult ||
			convattention.Candidate(list[i].Assistant, list[i].Status, list[i].State, list[i].Starting, list[i].PendingInteractions) {
			s.conversationAttention().Apply(&list[i], mainSession, mainMachine)
		}
		suggestnext.Decorate(&list[i], suggested, func(t string) bool { return risky(t) })
	}
	s.decorateSubagents(context.Background(), machine, list)
	s.models().DecorateReportedModels(context.Background(), list)
	fleetinventory.BackfillSpawnParents(machine, list, s.sameMachine, s.canonical)
	s.decorateTodos(machine, list)
	if len(list) > 0 && s.supervisedQuietUnreadEnabled() {
		fleetinventory.ApplySupervisedQuietUnread(machine, list, s.supervisedSessionDigested)
	}
	s.schedule().ApplyQuietRunUnread(list) // a scheduled run with nothing to report (schedule_quiet.go)
	fleetinventory.FinishDecoratedRows(list, time.Now(), func(s *proto.Session, now time.Time) bool {
		return taskprojection.ForegroundStallSince(s, now).IsZero()
	})
	if publish && publishedUnknownTags {
		r.mu.Lock()
		r.unknownTags.Mark(machine)
		r.mu.Unlock()
	}
	s.fleet.list.FillStateMarks(machine, list, time.Now(), fleetstate.DecorationPublishMode(complete && publish, slices.Contains(opts, completeSessionSnapshot), cfgKnown), s.logf)
	if !complete {
		s.foldSubset(machine, list) // a complete list is folded once its archive is applied (archivedInventory)
		s.decorateConversationWork(machine, list)
	}
	return s.deletionRows(context.Background(), machine, list, false)
}

func (s *Service) fleetVisibility(ctx context.Context, cfg Settings, machine string, groups ...[]proto.Session) (map[[2]string]bool, map[string]bool) {
	hide := logicalrow.MergeHiddenKeys(logicalrow.CloneHiddenKeys(s.reviewerSessions()), fleetinventory.BlockedBots(s.agentDirs, machine, groups...))
	for _, rows := range groups {
		if len(rows) > 0 {
			hide = logicalrow.MergeHiddenKeys(hide, s.hiddenBackgroundRoundForks(ctx, machine, rows), s.shadowedAssistantKeys(cfg, machine, rows))
		}
	}
	return hide, fleetinventory.CollectReviewWorktrees(machine, mustSessionReviews(s), func(e sessionReview) (string, string) { return e.MachineID, e.Worktree })
}

func (s *Service) fleetSessionLookup(ctx context.Context, p assistantwire.FleetSessionLookupParams) (assistantwire.FleetSessionLookupResult, error) {
	var miss assistantwire.FleetSessionLookupResult
	m, ok := s.fleetMachineByID(string(p.MachineID), false)
	if !ok || p.SessionID == "" {
		return miss, nil
	}
	sid := string(p.SessionID)
	if _, deleted, err := s.deletedConversation(ctx, m.ID, sid); err != nil || deleted {
		return miss, err
	}
	mark, cfg := s.archiveMark(), s.settings(ctx)
	row, ok, err := fleetinventory.LookupRow(ctx, m.ID, sid, s.readNodeSession, s.archivedRow, s.HistoryLogicalConversation,
		func() []proto.Session { return s.preserveOfflineConversations(ctx, cfg, m.ID, nil) },
		func(row proto.Session) (proto.Session, bool, error) {
			return s.listedRowLedger(ctx, m.ID, row, mark, true)
		},
		s.decorateArchivedRow)
	if err != nil || !ok || row.IsDeleted() || s.sessionHiddenByHubDeletion(m.ID, row) {
		return miss, err
	}
	one := []proto.Session{row}
	hide, worktrees := s.fleetVisibility(ctx, cfg, m.ID, one)
	if len(fleetinventory.FilterVisibleSessions(m.ID, one, hide, worktrees)) == 0 {
		return miss, nil
	}
	archived := row.Archived && !row.Assistant
	s.attachViews(&fleetcountadapt.Views{}, m.ID, one, archived)
	return assistantwire.FleetSessionLookupResult{Session: &one[0], Found: true, Archived: archived}, nil
}

// decoratedSession decorates one live or archived row without rebuilding the machine's list.
func (s *Service) decoratedSession(machine, sid string) (proto.Session, bool) {
	if row, ok, err := s.deletedConversation(context.Background(), machine, sid); err == nil && ok {
		return s.deletedRow(context.Background(), row), true
	}
	if row, ok := s.listedSession(machine, sid); ok {
		if s.sessionHiddenByHubDeletion(machine, row) {
			return proto.Session{}, false
		}
		return row, true
	}
	row, ok, err := s.archivedRow(context.Background(), machine, sid)
	if err != nil {
		s.logf("load agent archives: %v", err)
	}
	if !ok || s.sessionHiddenByHubDeletion(machine, row) {
		return proto.Session{}, false
	}
	return s.decorateArchivedRow(context.Background(), machine, row), true
}

func (s *Service) decorateArchivedRow(ctx context.Context, machine string, row proto.Session) proto.Session {
	row.SetHiddenByDirectory(s.hiddenByDirectory(machine, row))
	s.agentPrefs().ApplyHiddenSession(machine, &row)
	one := []proto.Session{row}
	s.decorateSubagents(ctx, machine, one)
	s.models().DecorateReportedModels(ctx, one)
	s.foldSubset(machine, one) // what the last complete list folded it as, as for a row the node lists
	s.decorateConversationWork(machine, one)
	return one[0]
}

// listedSession is decoratedSession for a row machine's node lists: false for one only the archive keeps.
func (s *Service) listedSession(machine, sid string) (proto.Session, bool) {
	mark := s.archiveMark()
	row, ok := s.nodeSession(machine, sid)
	if !ok {
		return proto.Session{}, false
	}
	row, ok, err := s.listedRowLedger(context.Background(), machine, row, mark, false)
	if err != nil {
		s.logf("load agent archives: %v", err)
	}
	return row, ok
}

// listedRowLedger applies both ledgers. A read-only lookup must not queue or write activity restores.
func (s *Service) listedRowLedger(ctx context.Context, machine string, row proto.Session, mark uint64, readOnly bool) (proto.Session, bool, error) {
	list := s.decorateInventory(machine, []proto.Session{row}, false)
	var err error
	if readOnly {
		b := &s.agentArchives
		if err = b.lock(ctx); err != nil {
			return proto.Session{}, false, err
		}
		if err = s.loadAgentArchivesLocked(ctx); err == nil {
			archiveread.MarkSessions(machine, list, b.records, b.pending, mark)
		}
		b.unlock()
	} else {
		list, err = s.archivedListed(ctx, machine, list, mark)
	}
	if len(list) == 0 {
		return proto.Session{}, false, err // an unreadable deletion ledger hides assistant rows rather than exposing them
	}
	row = list[0]
	row.SetHiddenByDirectory(s.hiddenByDirectory(machine, row))
	s.agentPrefs().ApplyHiddenSession(machine, &row)
	return row, true, err
}

// verifySecretSession reads the deletion ledger itself, since decorateInventory keeps a non-assistant row while that
// ledger is unreadable, and refuses a deleted or archived row: an unreadable index or ledger is an error, never a pass.
// A live hit with no row is not a pass either: sessions.exists also answers for an alias, which would hide the
// conversation's tombstone, archive record and guest record, so the live probe decides only absence.
func (s *Service) verifySecretSession(ctx context.Context, machine, sid string, assumePresent bool) (proto.Session, bool, bool, error) {
	mark := s.archiveMark()
	row, ok, err := s.readNodeSession(machine, sid)
	if err != nil {
		return proto.Session{}, false, false, err
	}
	if !ok && !assumePresent {
		return proto.Session{}, false, s.probeUnlistedSession(ctx, machine, sid, false).absent, nil
	}
	if !ok {
		row = proto.Session{MachineID: machine, SessionID: sid}
	}
	for _, id := range slices.Compact([]string{sid, row.SessionID}) {
		if _, deleted, err := s.deletedConversation(ctx, machine, id); err != nil || deleted {
			return proto.Session{}, false, deleted, err
		}
	}
	row, ok, err = s.listedRowLedger(ctx, machine, row, mark, false)
	if err != nil || !ok || row.Archived || row.IsDeleted() {
		return proto.Session{}, false, err == nil, err
	}
	return row, true, false, nil
}

// listedSessions are the sessions machine's node lists, each as the apps get it (listedSession, for the whole list, folded as the last complete list was): sessions without the rows only the archive keeps, for a reader of what runs on a machine. Those rows are offline, and every record of the machine is one (they only grow). Without the fleet in this process it is sessions, archive rows and all.
func (s *Service) listedSessions(ctx context.Context, machine string) ([]proto.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !s.fleetOn() || machine == DeviceAll {
		return s.sessions(ctx, machine)
	}
	m, ok := s.fleetMachineByID(machine, false)
	if !ok {
		return nil, ErrNoDevice // as sessions.list says
	}
	mark := s.archiveMark()
	list, known := s.decoratedUnarchived(m.ID, false)
	if !known {
		return nil, errUnknownSessionList
	}
	list, err := s.archivedListed(ctx, m.ID, list, mark)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		s.logf("load agent archives: %v", err)
	}
	for i := range list {
		list[i].SetHiddenByDirectory(s.hiddenByDirectory(m.ID, list[i]))
	}
	s.agentPrefs().ApplyHiddenSessions(m.ID, list)
	s.foldSubset(m.ID, list) // never stored: the fold is the complete list's, archive rows and all (foldInventory)
	s.decorateConversationWork(m.ID, list)
	return list, nil
}

// decorateTodos keeps active/completed ownership separate, with quiet still decided by its own report.
func (s *Service) decorateTodos(mid string, list []proto.Session) {
	r := &s.fleet.rep
	r.mu.RLock()
	fleetinventory.DecorateTodoLinks(mid, list, r.links, r.completed, r.quiet, s.agentPrefs().HideDispatchedAgents())
	r.mu.RUnlock()
}

// decorateConversationWork runs after folding, so Hierarchy.Children and Fold.TodoLinked are the single source for child sessions (cross-machine, multi-level and archive/hide filtered).
func (s *Service) decorateConversationWork(mid string, list []proto.Session) {
	s.todos.decorateWork(list, time.Now(), s.briefingHolds, s.tasks.starts.InFlight, s.fleet.foldBook.TodoLinked(mid))
}

func (s *Service) supervisedQuietUnreadEnabled() bool {
	r := &s.fleet.rep
	r.mu.RLock()
	p := r.profile
	r.mu.RUnlock()
	if p != nil {
		return p.SupervisedTasksQuietUnread
	}
	cfg, _ := s.cachedSettingsRead() // as last read, waiting on no store; before the first profile, off (its default)
	return cfg.supervisedTasksQuietUnreadOn()
}

// supervisedSessionDigested reports whether (machine, session) belongs to an assistant/leader-dispatched supervised task under the opt-in supervised_tasks_quiet_unread mode and has not been replied to by the owner.
func (s *Service) supervisedSessionDigested(machine, session string) bool {
	if !s.supervisedQuietUnreadEnabled() || machine == "" || session == "" {
		return false
	}
	key := [2]string{s.canonical(machine), session}
	r := &s.fleet.rep
	r.mu.RLock()
	link, ok := r.links[key]
	if !ok {
		link, ok = r.completed[key]
	}
	r.mu.RUnlock()
	if !ok || !link.Supervised {
		return false
	}
	engAt, _ := s.fleet.list.LastUserMessage(key[0], session)
	if !engAt.IsZero() && (link.LinkedAt.IsZero() || !engAt.Before(link.LinkedAt)) {
		return false
	}
	return true
}

// cardSessions is the session-list Plans port the card Answer uses: the machine is canonicalized under the card lock
// and the list lock is taken inside it, never the other way round.
type cardSessions struct{ s *Service }

func (c cardSessions) PlanState(machine, session string) (bool, string) {
	canonical := c.s.canonical(machine)
	return c.s.fleet.list.PlanState(machine, canonical, session)
}

// cardWaits is what the schedules ask of the pending cards (schedule.CardWaits).
type cardWaits struct{ s *Service }

func (w cardWaits) WaitFacts(machine, session string) (cards []string, state string, at time.Time, published bool) {
	return w.s.fleet.cards.WaitingOf(machine, session, &w.s.fleet.list)
}

func (w cardWaits) ManagerCardsOf(machine, id string) (int, bool) {
	views := w.s.fleet.cards.ViewsOn(machine)
	b := &w.s.questions
	b.mu.Lock()
	defer b.mu.Unlock()
	return askround.ScheduleCards(views, id, func(ix proto.Interaction) bool {
		q := b.m[ix.ID]
		return q != nil && q.later && !q.telling && !q.releasing && askround.SameOccurrence(q.ix, ix)
	})
}
