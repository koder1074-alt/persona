package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/nwverse/persona/server/internal/assistant/agentdelivery"
	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/availability"
	"github.com/nwverse/persona/server/internal/assistant/conversation/archive"
	directionowner "github.com/nwverse/persona/server/internal/assistant/conversation/direction"
	"github.com/nwverse/persona/server/internal/assistant/conversation/origins"
	"github.com/nwverse/persona/server/internal/assistant/conversation/relay"
	titlebook "github.com/nwverse/persona/server/internal/assistant/conversation/titles"
	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	"github.com/nwverse/persona/server/internal/assistant/convpins"
	"github.com/nwverse/persona/server/internal/assistant/convtags"
	"github.com/nwverse/persona/server/internal/assistant/keptwatch"
	"github.com/nwverse/persona/server/internal/assistant/kernel/assembly"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/outboundonce"
	"github.com/nwverse/persona/server/internal/assistant/reconcile"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/relaypriority"
	"github.com/nwverse/persona/server/internal/assistant/requestrole"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistant/spaceborrow"
	"github.com/nwverse/persona/server/internal/assistant/spaceprofile"
	"github.com/nwverse/persona/server/internal/assistant/spaceprofile/spaceprofileadapt"
	"github.com/nwverse/persona/server/internal/assistant/startops"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	kitoutcome "github.com/nwverse/persona/server/internal/domainkit/outcome" // the package's tests declare an outcome
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// archive is the owner of the archived conversations (conversation/archive). The root gives it its providers.
func (s *Service) archive() *archive.Archive {
	if a := s.archived.Load(); a != nil {
		return a
	}
	h := archiveHost{s}
	s.archived.CompareAndSwap(nil, archive.New(s, h, h, h, h))
	return s.archived.Load()
}

// archiveHost is the archive's settings, conversations, directions and spaces, each method one provider's.
type archiveHost struct{ s *Service }

func (h archiveHost) Main(ctx context.Context) string { return h.s.settings(ctx).Main }

func (h archiveHost) Commit(ctx context.Context, id string, f *archive.Filing) error {
	seat := archiveSeat{id: id}
	_, err := h.s.updateProfile(ctx, func(v *Settings, _ settings.ProfileEdit) error { seat.v = v; return nil }, profileEditOptions{
		leaders: func(leaders *[]string, w settings.ProfileEdit) error {
			seat.leaders = leaders
			return f.Change(ctx, seat, w)
		},
		sideRowOnly: func(Settings) bool { return !f.ProfileChanged() },
		save: func(ctx context.Context, w settings.ProfileEdit, profile storedSettings) error {
			return f.Save(ctx, w, profile)
		}})
	return err
}

func (h archiveHost) Changed(ctx context.Context) { h.s.settingsChanged(ctx) }
func (h archiveHost) Publish(ctx context.Context) { h.s.publish(ctx) }

func (h archiveHost) Available(ctx context.Context, machine, id string) error {
	return h.s.conversationAvailable(ctx, machine, id)
}

func (h archiveHost) CheckDeleted(ctx context.Context, w archive.Write, machine, id string) error {
	return convpins.CheckDeleted(ctx, w, machine, id, h.s.sameMachine)
}

func (h archiveHost) MarkSeen(ctx context.Context, machine, id string) {
	h.s.fleet.list.MarkRead(ctx, activityHost{h.s}, machine, id, time.Time{})
}

func (h archiveHost) ClearCache(ctx context.Context, machine, id string) {
	_ = h.s.call(ctx, machine, "assistant.cache_clear", map[string]any{"session_id": id}, nil)
}

func (h archiveHost) HandOver(ctx context.Context, id string) { h.s.handOverArchivedSide(ctx, id) }

func (h archiveHost) Direction(ctx context.Context, id string) (outside, known bool) {
	d, _, known := h.s.directions().Snapshot(ctx, id)
	return d.Outside != nil, known
}

func (h archiveHost) Unavailable() error                    { return errDirectionUnavailable }
func (h archiveHost) Finish(ctx context.Context, id string) { h.s.finishEndedDirection(ctx, id) }

func (h archiveHost) EndSpaceConversation(ctx context.Context, id string) error {
	return h.s.supervisors(ctx).EndSpaceConversation(ctx, id, "archived")
}

func (h archiveHost) CatalogChanged() { h.s.invalidateSpaceCatalog() }

// archiveSeat is conversation id's place in v and in its leaders, which updateProfile hands out for the change.
type archiveSeat struct {
	id      string
	v       *Settings
	leaders *[]string
}

func (p archiveSeat) IsMain() bool         { return p.v.Main == p.id }
func (p archiveSeat) IsBackground() bool   { return p.v.BackgroundSupervisor == p.id }
func (p archiveSeat) LeadsDirection() bool { return slices.Contains(*p.leaders, p.id) }
func (p archiveSeat) StepDown()            { convpins.End(p.leaders, p.id) }
func (p archiveSeat) Unpin() bool          { return p.v.Lists.Drop(p.id) }

var sessionIDRe = lazyre.New(`^[A-Za-z0-9._-]{1,128}$`)
var legacySuperviseEntryIDRe = lazyre.New(`(?m)^\d+\.\s+任务「[^\n]*?」（(todo_[A-Za-z0-9]+)(，链接 [^\n]+)?）：`) // i18n-ignore: pre-signals rendered entry header, not display copy
func validSessionID(id string) bool                                                                      { return sessionIDRe.MatchString(id) }

// relayRouteFor reads the route of a message from self from the settings.
func (s *Service) relayRouteFor(ctx context.Context, self string) relay.Route {
	cfg := s.settings(ctx)
	route := relay.Route{MaxHops: autonomy.EffectiveRelayMaxHops(cfg.Permissions.SavedPolicy(), cfg.RelayMaxHops)}
	if cfg.Main != "" && cfg.Main == self {
		route.FromMain, route.Supervisors = true, s.supervisors(ctx).ActiveIDs(ctx)
	}
	return route
}

// relayText is the message as the receiver gets it (prompts/assistant/relay.md). w says where and when a carried
func relayText(msg relay.Message, w quoteWords) string {
	return prompts.RenderRelay(prompts.Relay{FromID: msg.From, FromTitle: msg.FromTitle, Tool: msg.Tool, Hop: msg.Hop, MaxHops: cmp.Or(w.maxHops, autonomy.DefaultRelayMaxHops), Language: w.lang, Priority: msg.Priority, Text: msg.Text, Quote: relayQuoteOf(msg.Quote, w)})
}

// queueRelay keeps a message for a conversation until it may go in: its turn ended and the owner is not talking in it
func (s *Service) queueRelay(to string, msg relay.Message) int {
	n := s.relays.Enqueue(to, msg)
	if n > 0 {
		s.handovers.Set(msg.Handover, relayfold.HandoverQueued, "", nil)
		go s.ReleaseHeldAsks(to)
	}
	return n
}

// QueueWake durably queues a wake notification for conversation to, coalescing repeated
// untried wakes sharing the same (target, reason) key under CAS protection.
func (s *Service) QueueWake(_ context.Context, to, from, fromTitle, tool, wakeReason, text string, at time.Time, signals ...string) (int, error) {
	msg := relay.Message{From: from, FromTitle: fromTitle, Tool: tool, WakeReason: wakeReason, Text: text, At: at.UTC()}
	if len(signals) > 0 {
		msg.Signals = signals[0]
	}
	return s.queueRelayDurable(to, msg)
}

// RunConversationPatrol executes one level-triggered conversation reconciliation sweep.
func (s *Service) RunConversationPatrol(ctx context.Context, now time.Time) reconcile.PatrolReport {
	if h := s.hello(ctx).Assistant; h.Standby || h.DRQuarantine {
		return reconcile.PatrolReport{}
	}
	return s.relays.RunPatrol(ctx, now, conversationPatrolSource{s})
}

type conversationPatrolSource struct{ s *Service }

func (p conversationPatrolSource) ListPatrolSnapshots(ctx context.Context) ([]reconcile.ConversationPatrolSnapshot, bool) {
	here, pending := p.s.settings(ctx), p.s.pendingInteractions()
	view, relayOK := p.s.relays.PatrolView(ctx)
	var snaps []reconcile.ConversationPatrolSnapshot
	seen, complete := map[string]bool{}, relayOK
	for _, machine := range p.s.assistantMachines(ctx, here) {
		rows, err := p.s.sessions(ctx, machine)
		if err != nil {
			complete = false
			continue
		}
		for _, c := range rows {
			if !c.Assistant || c.IsAssistantSubagent() || c.IsDeleted() || c.Archived || seen[c.SessionID] {
				continue
			}
			seen[c.SessionID] = true
			m := cmp.Or(c.MachineID, machine)
			at := view[c.SessionID]
			hasPending := slices.ContainsFunc(pending, func(ix proto.Interaction) bool {
				return ix.SessionID == c.SessionID && p.s.sameMachine(ix.MachineID, m)
			})
			_, guest, guestErr := p.s.guestOf(ctx, m, c.SessionID)
			snaps = append(snaps, reconcile.NewConversationPatrolSnapshot(m, c.SessionID, c, hasPending, at.Queue, relayOK,
				time.Time{}, at.Sending, false, at.Owner, c.Origin == conversationhistory.OriginInbox || guest || guestErr != nil, false))
		}
	}
	return snaps, complete
}
func (p conversationPatrolSource) DrainConversation(_ context.Context, machine, conv string) bool {
	return p.s.drainConversations(machine, []string{conv})
}
func (p conversationPatrolSource) SendQueuedNow(ctx context.Context, machine, conv string) error {
	return p.s.call(ctx, machine, reconcile.MethodSessionQueueSendNow, map[string]any{"session_id": conv}, nil)
}
func (p conversationPatrolSource) Logf(format string, args ...any) { p.s.logf(format, args...) }

// queueRelayDurable is the supervision delivery boundary. Unlike best-effort conversation relays, a supervision
func (s *Service) queueRelayDurable(to string, msg relay.Message) (int, error) {
	if !supervisionRelayAllowed(s.supervisionMode(context.Background()), msg) {
		return 0, errSupervisionSuppressed // nothing the mode drops waits in a queue (supervise_switch.go)
	}
	n, err := s.relays.EnqueueDurable(to, msg)
	if err != nil {
		return 0, err
	}
	if msg.TodoDeliveryID != "" {
		ctx, cancel := context.WithTimeout(context.Background(), relayWriteTimeout)
		if err := s.noteTodoRelay(ctx, msg, false); err != nil {
			s.logf("to-do Outbox: could not record relay admission: %v", err)
		}
		cancel()
	}
	go s.ReleaseHeldAsks(to)
	return n, nil
}

// Both the node listing and the current metadata must identify an ordinary session.
func (s *Service) ordinaryAnswerTarget(ctx context.Context, machine, to string) bool {
	if cfg, known := s.savedSettings(ctx); !known || to == "" || to == cfg.Main || to == cfg.BackgroundSupervisor {
		return false
	}
	row, listed := s.nodeSession(machine, to)
	m, found := s.fleetMachineByID(machine, false)
	if s.devs == nil {
		list, _, complete, err := s.sessionsMutedWithCompleteness(ctx, machine)
		row, listed, _ = matchListedSession(list, to)
		listed = listed && complete && err == nil
	}
	c, ok := s.session(ctx, machine, to)
	o, read := s.origins().Of(ctx, to)
	_, guest, err := s.guestOf(ctx, machine, to)
	return listed && (s.devs == nil || found && !fleetIsAssistant(m, row)) && ok && read && !o.Noted() && err == nil && !guest &&
		supervisequeue.OrdinaryAnswerRows(to, row, c, s.isAssistantRow)
}

// sendRelay chooses the transport on every attempt, including answers queued by older managers.
func (s *Service) sendRelay(ctx context.Context, machine, to string, msg relay.Message) (superviseRoundReply, bool, error) {
	if machine == "" && msg.Tool == relay.SuperviseTool {
		machine = s.directionMachineNow(ctx, to)
	}
	ctx, unfence := s.writerLease.Bind(ctx) // through the node call: it ends when the lease is no longer surely ours
	defer unfence()
	if err := context.Cause(ctx); errors.Is(err, db.ErrWriterLeaseLost) {
		return superviseRoundReply{}, false, beforeNodeWrite(DeviceAssistantSend, err) // the next manager sends what is still queued
	}
	if !supervisionRelayAllowed(s.supervisionMode(ctx), msg) {
		return superviseRoundReply{}, false, errSupervisionSuppressed // the last look before the send: a timer or a drain that was already running
	}
	if msg.Tool == relay.SuperviseTool && s.runtimeWithoutSupervisionPolicy(ctx, machine, to) {
		return superviseRoundReply{}, false, s.supervisionRuntimeRefusal(ctx, machine)
	}
	source, onceID := msg.Source(), relay.MessageID(to, msg)
	text, spilled, err := s.budgetRelayEvent(ctx, machine, to, onceID, msg)
	if err != nil {
		return superviseRoundReply{}, false, beforeNodeWrite(DeviceAssistantSend, err)
	}
	if source != nil && source.Kind == proto.SourceSupervision {
		if turn := s.ownerResultRelayTurn(ctx, to, msg); turn != "" {
			source.ConversationID, source.TaskResultTurnID = to, turn
		}
	}
	cardWakes := s.cardWakesForRelay(to, onceID, msg)
	if block := s.agyRelayBlock(ctx, machine, to, msg); block != "" {
		ctx = context.WithValue(ctx, agyRelayContextKey{}, agyRelayContext{machine: machine, session: to, onceID: onceID, block: block})
	}
	hold := s.shouldHoldSupervisionPushes(ctx, to, msg)
	method := DeviceAssistantSend
	params := map[string]any{"session_id": to, "text": text, "message_source": source}
	if err := s.tasks.replyImages.LoadSignalImagesToParams(ctx, s.store(), params, msg.DecisionImageRefs); err != nil {
		return superviseRoundReply{}, false, beforeNodeWrite(DeviceAssistantSend, err)
	}
	autonomy.PutContentTaint(params, msg.ContentTaint)
	relaypriority.ApplyRelayInterject(params, msg.Interject, msg.Owner, relaypriority.BoolPtrOn(s.settings(ctx).RelayNoInterruptOwnerTurn), s.a2aHop.A2AOwnerTurnActive(to, time.Now()),
		msg.InterruptAttempted || relaypriority.DigestSignalsInterruptAttempted(msg.Signals))
	if msg.Tool == relay.AskAnswerTool && s.ordinaryAnswerTarget(ctx, machine, to) {
		method, params["client_msg_id"] = DeviceSessionSendOnce, onceID
	} else {
		params["resume_only"], params[holdPushesParam], params["once_id"] = true, hold, onceID
		if err := s.models().Relay(ctx, machine, to, s.conversationModelPurpose(ctx, machine, to), msg.HoldsSupervisionTurn(), s.supervisionRoleOf(ctx, to).IsLeader() || s.isTaskConversation(ctx, machine, to) || s.startedByTask(to), params, s.resolveLogicalSendModel); err != nil {
			return superviseRoundReply{}, false, err
		}
	}
	// Keep the attempt ID in the transcript even when the runtime has no logical input receipt.
	if spilled || source != nil || msg.TodoDeliveryID != "" || len(cardWakes) > 0 || strings.TrimSpace(text) != "" && agentdelivery.RelayWords(text) == "" {
		params["text"] = prompts.RelayMessageText(text, source, onceID)
	}
	if msg.StandalonePermission() {
		cfg := s.settings(ctx)
		ix, pending := s.fleet.cards.Woken(cardWakeOf(msg, to), time.Now())
		if !pending || s.canonical(s.directionMachine(ctx, cfg, to)) != s.canonical(machine) || s.directoryHiddenSession(ix.MachineID, ix.SessionID) {
			return superviseRoundReply{}, false, errStandalonePermissionStale
		}
		ctx = context.WithValue(ctx, routedWakeKey{}, routedWake{To: to, Card: msg.Card, At: msg.At, Routed: msg.CardRouted})
	}
	s.availability().AvailInput(machine, to, relayKind(msg), time.Now())
	var res superviseRoundReply
	background := msg.Tool == relay.SuperviseTool && s.isBackground(ctx, to)
	var receipt *supervisequeue.Receipt
	if background {
		receipt = supervisequeue.Sending(to, msg.TriedAt)
	}
	if msg.HoldsSupervisionTurn() && hold {
		// Register only after admission, but before dispatch: a fast MCP call may precede assistant.send's answer.
		res.holdLease, err = s.holdPushesForLease(ctx, to, supervisionHold{
			Machine: machine, RelayID: onceID, Stalled: stallRefsOf(msg), receipt: receipt})
		if err != nil {
			return superviseRoundReply{}, false, beforeNodeWrite(DeviceAssistantSend, err)
		}
	}
	// A supervision message rendered as a round starts from the first turn (supervise_round.go): what the text says
	round := background && !backgroundKeepsContext(s.settings(ctx)) && prompts.IsSuperviseRound(msg.Text)
	if round {
		params[superviseRoundParam] = true
	}
	if msg.Private {
		// Just me covers the original turn, not a later terminal-result turn.
		s.meetingHooks().JustMeSent(machine, to)
	}
	if len(cardWakes) > 0 {
		if err := s.keepCardWakes(ctx, cardWakes); err != nil {
			if msg.HoldsSupervisionTurn() && hold {
				_ = s.rollbackSupervisionHold(ctx, to, res.holdLease)
			}
			return superviseRoundReply{}, false, beforeNodeWrite(DeviceAssistantSend, err)
		}
	}
	// A hand-over of the owner's words into a lead holds its writable plans from before the send (relay_lead_hold.go).
	handed := s.holdForHandover(to, msg)
	// Background, scheduled, supervision, and extension-event turns do not originate from a user's device;
	s.clearConversationOriginDevice(to)
	rollbackFollowup := func() {}
	if msg.Tool == relay.PushDeliveryFailedTool {
		rollbackFollowup = s.deliveryFollowupTurnSent(to)
	} else {
		s.clearDeliveryFollowupTurn(to)
	}
	steerIssuedAt := time.Now().UTC()
	if !msg.FromPerson() {
		ctx = safetyrefusal.Automatic(ctx)
	}
	err = s.call(ctx, machine, method, params, &res)
	if background && res.SessionID != "" {
		s.bindSupervisionReceiver(ctx, to, res.holdLease, res.SessionID, false)
		s.registerBackgroundRoundFork(ctx, machine, res.SessionID, to)
	}
	if err != nil {
		if supervisequeue.IsSteerTimeout(err) {
			go missingReplyOf(s).WatchSteerTimeout(s.runCtx(), machine, to, steerIssuedAt)
		}
		if !supervisequeue.RelayInDoubt(err) {
			rollbackFollowup()
		}
		if msg.HoldsSupervisionTurn() && !supervisequeue.RelayInDoubt(err) { // in doubt, callers defer and confirm against transcript
			_ = s.rollbackSupervisionHold(ctx, to, res.holdLease)
		}
		handed(err)
		return res, round, supervisequeue.RelaySendError(err, method == DeviceSessionSendOnce, !msg.DoubtedAt.IsZero())
	}
	s.relays.Reached(to) // it took a message: cards go to it again (#38697)
	return res, round, nil
}

// relayDeliveryText sends cards, notices, supervision messages and answers as written.
func relayDeliveryText(msg relay.Message, w quoteWords) string {
	if msg.ApprovalResultMarker != "" {
		return msg.ApprovalResultMarker + "\n" + msg.Text
	}
	if msg.CardRetried || msg.StandalonePermission() || msg.Tool == relay.NoticeTool || msg.Tool == relay.SuperviseTool || msg.Tool == relay.AskAnswerTool || msg.Tool == relay.ExtensionEventTool || msg.Tool == assistantwire.DaemonAlertTool || msg.NoticeSource() {
		return msg.Text
	}
	return relayText(msg, w)
}

// relayDelivered notes a message that went into conversation to: the hop it is working on, or the report turn a
func (s *Service) relayDelivered(ctx context.Context, to string, msg relay.Message) {
	s.relayDeliveredWithLater(ctx, to, msg, true)
}

func (s *Service) relayDeliveredWithLater(ctx context.Context, to string, msg relay.Message, settleLater bool) {
	s.relays.FinishSend(ctx, to, msg, settleLater)
	s.handoffDelivered(to, msg) // what it hands over is taken now (handoffstats)
	if msg.Tool == assistantwire.DaemonAlertTool {
		// Reaching the conversation starts the 10-minute same-key cooldown and returns without NoteReportTurn,
		// so the supervisor's answer gets no automatic phone-push marker from this alert.
		s.relays.DaemonDelivered(to, msg.From, msg.Key, msg.State)
		return
	}
	if msg.StandalonePermission() {
		if ix, ok := s.fleet.cards.NoteDelivered(cardWakeOf(msg, to), time.Now()); ok { // a chain card's rung holds it from now
			s.workEvent(ix.MachineID, ix.SessionID, "ask_internal_delivered", map[string]any{"id": ix.ID, "to": to})
		}
		return
	}
	if msg.Tool == relay.SuperviseTool {
		s.backgroundRoundDelivered(ctx, to, msg, time.Now())
		s.askRelayDelivered(to, msg)
		if signals, ok := supervisequeue.DecodeSignals[supervisequeue.Signal](msg.Signals); ok {
			s.noteStuckWakeReceived(ctx, to, msg, signals)
			s.markTaskResultOutcome(ctx, signals, assistantwire.TaskResultDelivered)
			s.prMergeWakeTold(ctx, signals)
			s.parkedDueDelivered(ctx, signals)
			s.todoReadyTold(ctx, signals)
			s.parentCloseoutTold(ctx, signals)
			s.noteToldSignals(ctx, to, msg, signals)
		}
		if !s.shouldHoldSupervisionPushes(ctx, to, msg) {
			s.fleet.done.NoteReportTurn(to, time.Now())
		}
		return
	}
	if msg.Tool == relay.ChatReplyTool {
		s.chatReplyDelivered(to, msg) // others' words: no hop of any chain; the next one about that chat waits its gap
		return
	}
	if msg.Tool != relay.SpawnNoticeTool && msg.NoticeSource() {
		return // Only a spawned conversation's notice participates in its relay chain.
	}
	if msg.Tool == relay.NoticeTool || msg.Tool == relay.AskAnswerTool {
		s.fleet.done.NoteReportTurn(to, time.Now()) // the answer to a task's notice (or to the owner's late call) is pushed however quick it was (#3438)
		return
	}
	if msg.Tool == relay.ExtensionEventTool { // not a hop of any chain; the answer to a warning or a critical one is pushed, an info one's goes by the device's setting
		if msg.State != assistantwire.EventSeverityInfo {
			s.fleet.done.NoteReportTurn(to, time.Now())
		}
		return
	}
	s.handoverWentInRoot(to, msg) // the hand-over of the owner's words it is, or answers (relayfold/handover.go)
	s.noteHandedOver(to, msg)     // and a lead it went into waits for the owner before writable work (relay_lead_hold.go)
	s.tellRelayResumed(ctx, to, s.relays.Delivered(ctx, to, msg, settleLater))
}

// --- the tools (definitions in prompts/mcp/assistant) ---
func (s *Service) assistantConversation(ctx context.Context, id string) (proto.Session, error) {
	return s.spaceConversation(ctx, id, nil)
}
func (s *Service) spaceConversation(ctx context.Context, id string, in *string) (proto.Session, error) {
	cfg := s.settings(ctx)
	machines := []string{cfg.MachineID}
	if in == nil || *in == "" {
		machines = s.conversationLookupMachines(ctx, cfg, id)
	}
	return s.lookupConversationOnMachines(ctx, machines, id, func(c proto.Session) bool { return in == nil || spaceOf(c) == *in })
}
func (s *Service) conversationLookupMachines(ctx context.Context, cfg Settings, id string) []string {
	machines, seen := []string{cfg.MachineID}, map[string]bool{s.canonical(cfg.MachineID): true}
	add := func(m string) {
		if canon := s.canonical(m); m != "" && !seen[canon] {
			seen[canon], machines = true, append(machines, m)
		}
	}
	if trimmed := strings.TrimSpace(id); trimmed != "" {
		add(s.directionMachine(ctx, cfg, trimmed))
	}
	for _, m := range s.assistantMachines(ctx, cfg) {
		add(m)
	}
	return machines
}
func (s *Service) spaceConversationOnMachine(ctx context.Context, machine, id string, in *string) (proto.Session, error) {
	return s.lookupConversationOnMachines(ctx, []string{machine}, id, func(c proto.Session) bool { return in == nil || spaceOf(c) == *in })
}
func (s *Service) lookupConversationOnMachines(ctx context.Context, machines []string, id string, allow func(proto.Session) bool, readPrefix ...bool) (proto.Session, error) {
	if len(machines) == 0 {
		return proto.Session{}, errors.New("the assistant's machine is not configured")
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return proto.Session{}, errors.New("id is required")
	}
	registered := func(prefix string) []proto.Session {
		return slices.DeleteFunc(s.lookupRegisteredConversations(ctx, prefix), func(c proto.Session) bool {
			return !slices.ContainsFunc(machines, func(machine string) bool { return s.sameMachine(c.MachineID, machine) })
		})
	}
	c, err := conversationhistory.Lookup(machines, id, len(readPrefix) > 0 && readPrefix[0], allow,
		func(machine string) ([]proto.Session, error) { return s.sessions(ctx, machine) }, registered, s.canonical,
		func(rows []proto.Session) []proto.Session {
			return s.dedupeAssistantConversations(s.settings(ctx), rows)
		})
	if errors.Is(err, ErrNoDevice) {
		return proto.Session{}, errors.New("the assistant's machine is not configured")
	}
	return c, err
}
func (s *Service) conversations(ctx context.Context, withArchived bool, space string) ([]proto.Session, string) {
	return s.conversationsInScope(ctx, withArchived, space, spaceprofileadapt.DefaultScope(space))
}

// conversationsInScope lists the assistant's conversations matched by scope for callerSpace across this manager's
func (s *Service) conversationsInScope(ctx context.Context, withArchived bool, callerSpace string, scope spaceprofile.ListScope) (list []proto.Session, main string) {
	here := s.settings(ctx)
	for _, machine := range s.assistantMachines(ctx, here) {
		if machine == "" {
			continue
		}
		all, _ := s.sessions(ctx, machine)
		for _, c := range all {
			if !c.Assistant || c.IsAssistantSubagent() || c.IsDeleted() || (!withArchived && c.Archived) {
				continue
			}
			targetSpace := spaceOf(c)
			if s.crossSpaceDenied(ctx, callerSpace, targetSpace) || spaceprofileadapt.CheckListScope(scope, targetSpace) != nil {
				continue
			}
			c.MachineID = cmp.Or(c.MachineID, machine)
			list = append(list, c)
		}
	}
	listedIDs := map[string]bool{}
	for _, c := range list {
		listedIDs[c.SessionID] = true
	}
	for _, c := range s.registeredSpaceSessions(ctx, withArchived) {
		if listedIDs[c.SessionID] {
			continue // never let a DB placeholder replace a row a computer actually listed
		}
		targetSpace := spaceOf(c)
		if s.crossSpaceDenied(ctx, callerSpace, targetSpace) || spaceprofileadapt.CheckListScope(scope, targetSpace) != nil {
			continue
		}
		list = append(list, c)
	}
	if !s.crossSpaceDenied(ctx, callerSpace, "") && spaceprofileadapt.CheckListScope(scope, "") == nil {
		list = s.preserveOfflineConversations(ctx, here, "", list)
	}
	return s.dedupeAssistantConversations(here, list), here.Main
}

func (s *Service) resolveListScopeJSON(ctx context.Context, self string, raw json.RawMessage) (string, spaceprofile.ListScope, error) {
	callerSpace, _ := s.knownSpace(ctx, self)
	resolved, f := kitoutcome.Unpack(spaceprofileadapt.ResolveListScopeJSON(callerSpace, string(raw)))
	if f != nil {
		return "", resolved, errors.New("invalid scope: use own, main, all, or a space slug")
	}
	return callerSpace, resolved, nil
}

// conversationName is how a conversation is called in tool results and relayed messages.
func conversationName(c proto.Session, main string) string {
	if c.SessionID == main {
		return "主对话"
	}
	if t, ok := supervisequeue.ConversationTitle(c); ok { // not named yet: the folder's name or Claude Code's default
		return t
	}
	return "新对话"
}

// Former chats may have been renamed or resumed. Use replacement order and
func (s *Service) formerMainList(ctx context.Context, self string, list []proto.Session, limit int) (string, error) {
	cfg := s.settings(ctx)
	if self == "" || self != cfg.Main {
		return "", errors.New("former_main is only available to the current main chat")
	}
	var rows []string
	loc := s.location(ctx)
	for _, f := range cfg.Former {
		if len(rows) >= limit {
			break
		}
		if f.SessionID == "" || f.SessionID == self || !slices.ContainsFunc(list, func(c proto.Session) bool {
			return c.SessionID == f.SessionID && s.sameMachine(c.MachineID, f.MachineID)
		}) || s.isAside(ctx, f.SessionID) {
			continue
		}
		rows = append(rows, fmt.Sprintf("- %s · main until %s", f.SessionID, f.Until.In(loc).Format(time.RFC3339)))
	}
	if len(rows) == 0 {
		return "No visible former main chats.", nil
	}
	return strings.Join(rows, "\n"), nil
}
func (s *Service) toolConversationsList(ctx context.Context, self string, args json.RawMessage) (string, error) {
	var a struct {
		Query           string `json:"query"`
		Tag             string `json:"tag"`
		IncludeArchived bool   `json:"include_archived"`
		FormerMain      bool   `json:"former_main"`
		Limit           int    `json:"limit"`
	}
	_ = json.Unmarshal(args, &a)
	if a.Limit <= 0 {
		a.Limit = 30
	}
	a.Limit = min(a.Limit, 100)
	callerSpace, scope, err := s.resolveListScopeJSON(ctx, self, args)
	if err != nil {
		return "", err
	}
	list, main := s.conversationsInScope(ctx, a.IncludeArchived || a.FormerMain, callerSpace, scope)
	if a.FormerMain {
		if a.Query != "" || a.Tag != "" {
			return "", errors.New("omit query and tag when using former_main")
		}
		return s.formerMainList(ctx, self, list, a.Limit)
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].UpdatedAt.After(list[j].UpdatedAt) })
	q := strings.ToLower(strings.TrimSpace(a.Query))
	tag := strings.TrimSpace(a.Tag)
	loc := s.location(ctx)
	var b strings.Builder
	n := 0
	pending := s.pendingInteractions()
	for _, c := range list {
		if c.SessionID != self && s.isAside(ctx, c.SessionID) {
			continue // a side chat folds under its conversation and takes no messages (aside_policy.go)
		}
		name := conversationName(c, main)
		if q != "" && !strings.Contains(strings.ToLower(name+"\n"+c.LastText), q) {
			continue
		}
		if tag != "" && !convtags.HasTag(c, tag) {
			continue
		}
		if n >= a.Limit {
			n++
			continue
		}
		n++
		var marks []string
		if c.SessionID == main {
			marks = append(marks, "main")
		}
		if c.SessionID == self {
			marks = append(marks, "this conversation")
		}
		if c.Status == proto.StatusWorking || c.Starting {
			marks = append(marks, "running")
		} else if mark := s.logicalHistory().ConversationExecutionViewWith(ctx, c.MachineID, c.SessionID, c, false, pending, false).ListMark(); mark != "" {
			marks = append(marks, mark)
		}
		if c.Archived {
			marks = append(marks, "archived")
		}
		if c.Agent == "codex" {
			marks = append(marks, "codex")
		}
		if seat, ok := s.activeSupervisor(ctx, c.SessionID); ok && seat.IsSpace() {
			marks = append(marks, "leader", "space:"+seat.Space)
		} else if sp := spaceOf(c); sp != callerSpace {
			marks = append(marks, "space:"+cmp.Or(sp, "main"))
		}
		fmt.Fprintf(&b, "- %s 「%s」", c.SessionID, name)
		if len(marks) > 0 {
			fmt.Fprintf(&b, " [%s]", strings.Join(marks, ", "))
		}
		if c.Tags != nil && len(*c.Tags) > 0 {
			fmt.Fprintf(&b, " · tags: %s", strings.Join(*c.Tags, ", "))
		}
		if p := s.convProjects.Project(ctx, s.store(), c.SessionID); p != "" {
			fmt.Fprintf(&b, " · project: %s", p)
		}
		if !c.UpdatedAt.IsZero() {
			fmt.Fprintf(&b, " · last active %s (%s)", c.UpdatedAt.In(loc).Format("01-02 15:04"), ago(c.UpdatedAt))
		}
		if t := oneLine(c.LastText); t != "" {
			fmt.Fprintf(&b, "\n  last: %s", clip(t, 160))
		}
		b.WriteString("\n")
	}
	if n == 0 {
		var filters []string
		if q != "" {
			filters = append(filters, fmt.Sprintf("query %q", a.Query))
		}
		if tag != "" {
			filters = append(filters, fmt.Sprintf("tag %q", tag))
		}
		if len(filters) > 0 {
			return "No conversation matches " + strings.Join(filters, " and ") + ".", nil
		}
		return "No conversations.", nil
	}
	head := fmt.Sprintf("%d conversation(s), newest activity first", n)
	if !a.IncludeArchived {
		head += " (archived ones left out)"
	}
	if tag != "" {
		head += fmt.Sprintf(" (tag %q)", tag)
	}
	if n > a.Limit {
		head += fmt.Sprintf("; the first %d", a.Limit)
	}
	return head + ":\n" + b.String(), nil
}
func (s *Service) toolConversationRead(ctx context.Context, self string, args json.RawMessage) (string, error) {
	var a struct {
		ID, Segment, Query string
		Turns              int  `json:"turns"`
		IncludeSegments    bool `json:"include_segments"`
		transcriptReadOptions
	}
	_ = json.Unmarshal(args, &a)
	if text, handled, err := s.borrow().Read(ctx, self, args); handled { // borrow_space (#29609)
		return text, err
	}
	if _, err := textfmt.NormalizeTranscriptMode(a.Mode); err != nil {
		return "", err
	}
	c, err := s.accessibleConversationOnMachine(ctx, "", self, a.ID, true)
	if err != nil {
		return "", err
	}
	items, notice, segments, err := s.logicalHistory().ReadConversation(ctx, c, a.Turns, a.IncludeSegments, a.Segment, a.Query)
	if err != nil {
		return "", err
	}
	head := fmt.Sprintf("「%s」 %s (%s)", conversationName(c, s.settings(ctx).Main), c.SessionID, stateNames[c.State]) +
		s.logicalHistory().ConversationExecutionView(c.MachineID, c.SessionID, c, false).ReadHeaderSuffix(c.State)
	return readTranscriptText(ctx, notice+head, s.logicalHistory().ReadLink(ctx, c.SessionID, a.Query), items, a.transcriptReadOptions) + segments, nil
}
func (s *Service) toolConversationRename(ctx context.Context, self string, args json.RawMessage) (string, error) {
	var a struct {
		ID        string `json:"id"`
		Name      string `json:"name"`
		Kind      string `json:"kind"`
		Topic     string `json:"topic"`
		UserAsked bool   `json:"user_asked"`
	}
	_ = json.Unmarshal(args, &a)
	c, err := s.accessibleConversation(ctx, self, a.ID)
	if err != nil {
		return "", err
	}
	if c.SessionID == s.settings(ctx).Main {
		return "", errors.New("the main conversation is always shown as 主对话: it has no title to change")
	}
	if seat, _ := s.activeSupervisor(ctx, c.SessionID); seat.IsDirection() {
		if d := s.directions().Of(c.SessionID); d != nil && d.NameBy == directionowner.ByUser && !a.UserAsked {
			return "", errors.New("the user named this direction themselves: rename it only when they ask you to, and then pass user_asked")
		}
		name := strings.TrimSpace(a.Name)
		if name == "" {
			name = strings.TrimSpace(a.Topic) // compatible with older callers that supplied kind/topic
		}
		if name == "" {
			return "", errors.New("name is required for a direction: use its project-supervisor name without a date or kind prefix")
		}
		raw, _ := json.Marshal(map[string]string{"id": c.SessionID, "name": name})
		return s.toolDirectionName(ctx, self, raw) // retains the existing main-only direction-name permission
	}
	if !slices.Contains(titleKinds, a.Kind) {
		return "", fmt.Errorf("kind must be one of %s", strings.Join(titleKinds, " / "))
	}
	topic := titleTopic(a.Topic)
	if topic == "" {
		return "", errors.New("topic is empty")
	}
	by, started := s.titles.Of(c.SessionID)
	if by == titleByUser && !a.UserAsked {
		return "", fmt.Errorf("the user named this conversation 「%s」 themselves: rename it only when they ask you to, and then pass user_asked", c.Title)
	}
	if started.IsZero() { // started before titles were kept: today's day is the best guess
		started = time.Now()
	}
	title := titlebook.Day(started, s.location(ctx)) + " | " + a.Kind + " | " + topic
	if err := s.confirmCrossSpaceMutation(ctx, self, c, "conversation_rename", title, "rename "+conversationName(c, s.settings(ctx).Main)+" to "+title, args, "nothing changed"); err != nil {
		return "", err
	}
	who := titleByAssistant
	if a.UserAsked {
		who = titleByUser // the user's choice, said in words: it stays like one typed in the app
	}
	if err := s.renameConversation(ctx, c, title, who); err != nil {
		return "", err
	}
	if c.SessionID == self {
		return fmt.Sprintf("Renamed this conversation to 「%s」.", title), nil
	}
	return fmt.Sprintf("Renamed %s to 「%s」.", c.SessionID, title), nil
}
func (s *Service) toolConversationArchive(ctx context.Context, self string, args json.RawMessage, on bool) (string, error) {
	var a struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(args, &a)
	c, err := s.accessibleConversation(ctx, self, a.ID)
	if err != nil {
		if !on { // an archived conversation may be long out of the node's list: the id alone will do
			if id := strings.TrimSpace(a.ID); s.archive().Has(id) {
				callerSpace, _ := s.knownSpace(ctx, self)
				if !s.crossSpaceDenied(ctx, callerSpace, s.notedSpaces(ctx, []string{id})[id]) {
					_, err := s.archive().Set(ctx, s.settings(ctx).MachineID, id, false, titleByAssistant)
					if err != nil {
						return "", err
					}
					return fmt.Sprintf("Unarchived %s.", id), nil
				}
			}
		}
		return "", err
	}
	name := conversationName(c, s.settings(ctx).Main)
	action := map[bool]string{true: "archive", false: "unarchive"}[on]
	if err := s.confirmCrossSpaceMutation(ctx, self, c, "conversation_"+action, "", action+" "+name, args, "nothing changed"); err != nil {
		return "", err
	}
	changed, err := s.archive().Set(ctx, c.MachineID, c.SessionID, on, titleByAssistant)
	if err != nil {
		return "", err
	}
	switch {
	case !changed && on:
		return fmt.Sprintf("「%s」 was archived already.", name), nil
	case !changed:
		return fmt.Sprintf("「%s」 is not archived.", name), nil
	case !on:
		return fmt.Sprintf("Unarchived 「%s」: it is back in the list.", name), nil
	case c.SessionID == self:
		return "Archived this conversation: it is out of the list (under 已归档). This turn finishes as usual; a new message from the user brings it back.", nil
	}
	return fmt.Sprintf("Archived 「%s」 (under 已归档 in the app; nothing is deleted).", name), nil
}
func (s *Service) toolConversationNew(ctx context.Context, self string, args json.RawMessage) (string, error) {
	var a struct {
		Text      string   `json:"text"`
		MachineID string   `json:"machine_id"`
		Tags      []string `json:"tags"`
		Quote     string   `json:"quote"`
		Tier      string   `json:"tier"`
		Pin       bool     `json:"pin"`
		Task      bool     `json:"task"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", err
	}
	if strings.TrimSpace(a.Text) == "" {
		return "", errors.New("text is empty")
	}
	targetMachine := strings.TrimSpace(a.MachineID)
	if targetMachine != "" {
		d, ok := s.device(ctx, targetMachine)
		if !ok {
			return "", fmt.Errorf("no machine %q", targetMachine)
		}
		targetMachine = d.ID
	}
	// Validate the tags before anything is started: an over-long or over-count call must not leave a conversation
	tags, err := convtags.NormalizeTags(a.Tags)
	if err != nil {
		return "", err
	}
	if err := s.dispatchNewConversationGuard(ctx, self); err != nil {
		return "", err
	}
	from, err := s.relayFrom(ctx, self)
	if err != nil {
		return "", err
	}
	quote, err := s.resolveQuote(ctx, self, a.Quote) // before ReserveSend: a refused quote uses up no rate
	if err != nil {
		return "", err
	}
	var tierChoice models.TierPick
	var speed models.AssistantStartSpeed // the preset's faster speed, where the conversation can start on it
	a.Tier = strings.TrimSpace(a.Tier)
	if a.Tier != "" {
		// Pick the tier's candidate for the computer where the conversation will start.
		tierChoice, err = s.models().PickTierCandidate(ctx, a.Tier, models.TierFacts{Machine: cmp.Or(targetMachine, s.settings(ctx).MachineID)})
		if err != nil {
			return "", err
		}
	}
	preset := tierChoice.Tier
	counted := time.Now()
	adm, err := s.relays.ReserveSend(s.relayRouteFor(ctx, self), self, relay.NewKey, counted) // an opening message is a request, never an answer
	if err != nil {
		return "", err
	}
	started := false
	defer func() {
		if !started {
			s.relays.RefundSend(self, relay.NewKey, counted) // nothing started: it costs no place (#10099)
		}
	}()
	msg := relay.Message{From: self, FromTitle: from, Tool: "conversation_new", Text: a.Text, Hop: adm.Hop, At: time.Now().UTC(), Quote: quote}
	if quote != nil {
		s.keepQuote(ctx, self, *quote) // before it starts: its first turn may hand out work at once
	}
	sctx, cancel := context.WithTimeout(ctx, 100*time.Second)
	defer cancel()
	words := s.quoteWords(sctx, quote)
	space, err := s.knownSpace(ctx, self)
	if err != nil {
		return "", err
	}
	event := s.conversationOpeningEvent(sctx, msg)
	openingID, startID, forgetOpening, target := "", "", func() {}, s.canonical(cmp.Or(targetMachine, s.settings(ctx).MachineID))
	legacySeq, legacyIdle, legacyComplete := uint64(0), false, false
	if quote != nil && !a.Task && (s.isMain(ctx, self) || s.supervisionRoleOf(ctx, self).IsLeader()) {
		legacySessions, preassigned := ([]proto.Session)(nil), s.nodeAnnounced(target, nodeproto.StartSessionID) && (space == "" || preset.Launcher != "") && s.models().HonorsPreassignedSessionID(sctx, target, preset.Launcher, a.Tier != "")
		if !preassigned {
			legacySeq, legacyIdle = s.startingAssistants.IdleSeq(target)
			existing, _, complete, listErr := s.sessionsMutedWithCompleteness(sctx, target)
			legacySessions, legacyComplete = keptwatch.CompleteSessions(existing, complete, listErr)
		}
		openingID, forgetOpening = s.handoverFor(ctx, self, "", "", quote, true)
		startID = keptwatch.BeginOpening(&s.handovers, openingID, preassigned, legacySessions, legacyComplete, newStartSessionID)
	}
	defer func() { forgetOpening() }()
	sctx, attempt := startops.Track(sctx, nil)
	c, err := s.startSystemEvent(sctx, targetMachine, event, func(machine, body string) (proto.Session, error) {
		delivery := msg
		delivery.Text, speed = body, s.models().AssistantStartSpeedOf(sctx, cmp.Or(machine, s.settings(sctx).MachineID), preset)
		params := StartParams{Task: a.Task, TaskText: a.Text, Text: prompts.MessageSourceText(relayText(delivery, words), msg.Source()), MachineID: machine, Space: space, Origin: conversationhistory.OriginSpawned, OriginRef: self, Launcher: preset.Launcher, Model: preset.Model, Effort: preset.Effort, ServiceTier: speed.ServiceTier(), RequireLauncher: a.Tier != "", Visitor: requestrole.NotOwner(ctx), DMVisitor: requestrole.Visitor(ctx)}
		params.NewSessionID = startID
		if a.Task {
			return s.startUserWith(sctx, params, s.startSignedIn)
		}
		return s.startSignedIn(keptwatch.WithConversationOpening(sctx, openingID), params)
	})
	if err != nil && c.SessionID == "" {
		if keptwatch.FailedStart(&s.handovers, self, openingID, startID, legacyComplete, func(id string) bool { return origins.CompletedStart(s.origins(), ctx, id) }, attempt.MayHaveStarted(err), func() ([]proto.Session, bool) {
			return keptwatch.ObserveIsolatedLegacySessions(&s.startingAssistants, target, legacySeq, legacyIdle, func() ([]proto.Session, bool) {
				observed, _, complete, listErr := s.sessionsMutedWithCompleteness(sctx, target)
				return s.deletionRows(sctx, target, keptwatch.AssistantRows(observed, s.isAssistantRow), false), listErr == nil && complete
			})
		}) {
			forgetOpening = func() {}
		}
		return "", err
	}
	forgetOpening = keptwatch.SettledForget(&s.handovers, openingID, startID, c.SessionID, conversationName(c, s.settings(ctx).Main), forgetOpening)
	started = true
	pin := ""
	if a.Pin {
		pin = c.MachineID
	}
	// Followed until it reports back: a turn that fails or ends without a word tells self (spawned.go, #4669).
	pinKept := s.relays.Spawned(ctx, c.SessionID, self, pin, adm.Hop)
	s.titleNew(c.MachineID, c.SessionID, time.Now())
	if err != nil {
		return "", err
	}
	note := ""
	if quote != nil {
		note = relayfold.QuoteNote(quote.MessageID, quote.Part)
	}
	lang := s.lang(ctx)
	if a.Tier != "" {
		run := models.ModelTier{Launcher: c.Launcher, Model: c.Model, Effort: c.Effort, Speed: speed.Speed()}
		note += " " + i18n.T(lang, "assistant-conversations.started_on", i18n.Args{"run": run.Runs()}) + speed.Note(lang)
		row := models.ModelRoutingOf(tierChoice, c.MachineID)
		row.SessionID = c.SessionID
		s.models().RecordModelRouting(ctx, row)
		pick := models.ModelPick{MachineID: c.MachineID, Launcher: preset.Launcher, Model: preset.Model, Effort: preset.Effort, At: time.Now().UTC(), Source: assistantwire.ModelPickSourceTier}
		if err := s.models().SetModelPick(sctx, c.SessionID, &pick); err != nil {
			note += " " + i18n.T(lang, "assistant-conversations.pick_save_failed", i18n.Args{"error": err.Error()})
		}
	}
	if a.Pin && pinKept {
		note += " " + i18n.T(lang, "assistant-conversations.pin_requested")
		// A short first turn can finish before the start call returns its session ID.
		if child, ok := s.session(ctx, c.MachineID, c.SessionID); ok && child.Status == proto.StatusDone {
			s.spawnPinAfterTurn(ctx, c.MachineID, c.SessionID)
		}
	} else if a.Pin {
		note += " " + i18n.T(lang, "assistant-conversations.pin_save_failed")
	}
	if len(tags) > 0 {
		if _, err := s.setConversationTags(sctx, c.MachineID, c.SessionID, tags, titleByAssistant); err != nil {
			note += fmt.Sprintf(" Its tags could not be saved: %v", err)
		} else {
			note += " It is born with tags: " + strings.Join(tags, ", ") + "."
		}
	}
	if a.Task {
		note += " Task: " + taskapp.ConversationID(c) + "."
	}
	return fmt.Sprintf("Started conversation %s; it is working on the message now and is named after its first turn. It shows up in the app's sidebar.%s", c.SessionID, note), nil
}
func (s *Service) toolConversationSend(ctx context.Context, self string, args json.RawMessage) (string, error) {
	var a struct {
		ID        string `json:"id"`
		Text      string `json:"text"`
		Quote     string `json:"quote"`
		Wake      *bool  `json:"wake"`
		WakeBy    string `json:"wake_by"`
		Priority  string `json:"priority"`
		Interrupt bool   `json:"interrupt"`
	}
	if err := json.Unmarshal(args, &a); err != nil {
		return "", fmt.Errorf("invalid conversation_send arguments: %w", err)
	}
	if strings.TrimSpace(a.Text) == "" {
		return "", errors.New("text is empty")
	}
	mode, wakeAt, err := keptwatch.ValidateWakeArgs(a.Wake, a.WakeBy, a.Quote, time.Now(), s.location(ctx))
	if err != nil {
		return "", err
	}
	if normP, err := relaypriority.Parse(a.Priority); err != nil {
		return "", err
	} else if mode != keptwatch.WakeImmediate && (normP != "" || a.Interrupt) {
		return "", errors.New("priority and interrupt require waking the receiver: send without wake: false")
	}
	c, err := s.accessibleConversation(ctx, self, a.ID)
	if err != nil {
		return "", err
	}
	if !s.healthOn() && runSpace(c) == SpaceHealth {
		return "", errHealthDisabled
	}
	side, fromSide := ctx.Value(asideCallerKey{}).(asideCallerRef)
	toSource := fromSide && side.source == self && side.source == c.SessionID && side.session != self
	if c.SessionID == self && !toSource {
		return "", errors.New("that is this conversation: you can't send a message to yourself")
	}
	if s.isAside(ctx, c.SessionID) {
		return "", errors.New("that conversation is a read-only side chat: it takes messages only from the owner")
	}
	if c.LogicalPlaceholder && !s.logicalHistory().IsZeroTurnPlaceholderConversation(ctx, c.MachineID, c.SessionID) {
		// The registration and durable history may be fully readable, but no listed physical segment can take a write.
		return "", logicalRefusal(ctx, "unlisted")
	}
	if err := s.dispatchSendGuard(ctx, self, c.MachineID, c.SessionID, a.Text); err != nil {
		return "", err
	}
	if err := s.confirmCrossSpaceMutation(ctx, self, c, "conversation_send", a.Text, conversationName(c, s.settings(ctx).Main)+"\n\n"+a.Text, args, "nothing was sent"); err != nil {
		return "", err
	}
	// Authority checks above use the source; relay identity must retain the actual side sender.
	if toSource {
		self = side.session
	}
	keptwatch.ResolveSpawnedOpening(&s.handovers, &s.startingAssistants, s.canonical(cmp.Or(toolCallerMachine(ctx), s.settings(ctx).MachineID)), c.SessionID, self, func(id string) bool { return origins.CompletedStart(s.origins(), ctx, id) })
	openHandover := s.handovers.HasOpen(self, c.SessionID, s.relays.HandoverMarks)
	from, err := s.relayFrom(ctx, self)
	if err != nil {
		return "", err
	}
	if mode != keptwatch.WakeImmediate && openHandover {
		return "", keptwatch.ErrOpenHandover
	}
	ct := s.autonomyEngine().PropagateTaint(ctx, "", self, nil, a.Text, nil, "", false, time.Now())
	if mode == keptwatch.WakeNever {
		n, ok := s.keepRelayLater(c.SessionID, relay.Message{From: self, FromTitle: from, Tool: "conversation_send", Text: a.Text, At: time.Now().UTC(), NoWake: true, ContentTaint: ct})
		if !ok {
			return "", errors.New("not kept: the relay state could not be read or saved; try again shortly")
		}
		s.relays.ReportSpawn(self, c.SessionID) // a quiet report still answers the conversation that opened this one
		s.publish(ctx)                          // the receiver shows it waiting above its composer
		return fmt.Sprintf("Kept for %q without waking it (%d kept there): it goes in with the next message that conversation gets for anything else. No reply will come from it; no need to send it again.", conversationName(c, s.settings(ctx).Main), n), nil
	}
	if mode == keptwatch.WakeByDeadline {
		now := time.Now().UTC() // quiet deadline: kept DeferredWake+WakeAt with a durable wait; natural wake cancels it
		n, ok := s.keepRelayLater(c.SessionID, relay.Message{From: self, FromTitle: from, Tool: "conversation_send", Text: a.Text, At: now, DeferredWake: true, WakeAt: wakeAt, ContentTaint: ct})
		if !ok {
			return "", errors.New("not kept: the relay state could not be read or saved; try again shortly")
		}
		s.scheduleDeferredWake(ctx, self, c.SessionID, c.MachineID, wakeAt, now)
		s.relays.ReportSpawn(self, c.SessionID)
		s.publish(ctx)
		return keptwatch.KeptDeadlineAnswer(conversationName(c, s.settings(ctx).Main), n, wakeAt, s.location(ctx), now), nil
	}
	quote, err := s.resolveQuote(ctx, self, a.Quote) // before ReserveSend: a refused quote uses up no rate
	if err != nil {
		return "", err
	}
	cfg := s.settings(ctx)
	route := s.relayRouteFor(ctx, self)
	normPriority, effectiveUrgent, effectiveInterject, err := relaypriority.ValidateRelay(a.Priority, a.Interrupt, quote != nil, route.FromMain, cfg.UrgentRelay)
	if err != nil {
		return "", err
	}
	fanoutAccepted, fanoutAt := false, time.Now()
	if quote == nil && !openHandover && (!cfg.UrgentRelay || !effectiveUrgent) {
		admitted, prev, hadPrev := s.admitFanout(ctx, self, c.SessionID, fanoutAt)
		if !admitted {
			n, ok := s.keepRelayLater(c.SessionID, relay.Message{From: self, FromTitle: from, Tool: "conversation_send", Text: a.Text, At: fanoutAt.UTC(), DeferredWake: true, ContentTaint: ct})
			if !ok {
				return "", errors.New("not kept: the relay state could not be read or saved; try again shortly")
			}
			due := s.scheduleDeferredWake(ctx, self, c.SessionID, c.MachineID, time.Time{}, fanoutAt)
			s.relays.ReportSpawn(self, c.SessionID)
			s.publish(ctx)
			return keptwatch.KeptAnswer(conversationName(c, cfg.Main), n, due.Sub(fanoutAt)), nil
		}
		defer func() {
			if !fanoutAccepted {
				s.sendFanout.Restore(self, c.SessionID, prev, hadPrev, fanoutAt)
			}
		}()
	}
	route.Queue = true
	now := time.Now()
	if quote != nil && quote.MessageID != "" && now.Sub(quote.At) <= relay.HopMemory {
		route.Quote = quote.Conversation + "/" + quote.MessageID // the owner's own request: free once per target (#10400)
	}
	adm, err := s.relays.ReserveSend(route, self, c.SessionID, now)
	if err != nil {
		return "", err
	}
	hop, answer := adm.Hop, adm.Answer
	msg := relay.Message{From: self, FromTitle: from, Tool: "conversation_send", Text: a.Text, Hop: hop, Answer: answer, At: time.Now().UTC(), Quote: quote, ContentTaint: ct}
	if effectiveUrgent {
		msg.Priority = normPriority
	}
	if !adm.Due.IsZero() {
		msg.Due = adm.Due.UTC()
	}
	if quote != nil {
		s.keepQuote(ctx, self, *quote) // before it goes in: the receiver may hand out work in the turn it starts
	}
	name := conversationName(c, cfg.Main)
	var forget, release func()
	msg.Handover, forget = s.handoverFor(ctx, self, c.SessionID, name, quote)
	defer forget()
	msg.Answers, release = s.handovers.ToAnswer(self, c.SessionID, s.relays.HandoverMarks)
	defer release()
	back := ""
	if quote != nil {
		back = relayfold.QuoteNote(quote.MessageID, quote.Part)
	}
	if s.archive().ReopenForMessage(c.MachineID, c.SessionID) {
		back = " It was archived; it is back in the list."
	}
	if !msg.Due.IsZero() {
		n := s.queueRelay(c.SessionID, msg)
		if n == 0 {
			return "", errors.New("not sent: the relay queue could not be read; try again shortly")
		}
		fanoutAccepted = true
		s.publish(ctx)                                 // the receiver shows it waiting above its composer
		s.drainRelays(c.MachineID, []proto.Session{c}) // a timer takes it in when its time comes
		at := msg.Due.In(s.location(ctx))
		return fmt.Sprintf("Queued for %q: %d %s in the last %d minutes already (at most %d). It goes in at about %s (in %d min), once, after what waits before it (%d waiting); no need to send it again.%s", name, adm.Count, adm.What, int(relay.RateWindow.Minutes()), adm.Limit, at.Format("15:04"), int(math.Ceil(time.Until(msg.Due).Minutes())), n, back), nil
	}
	interject := effectiveInterject && c.Status == proto.StatusWorking && !c.Starting &&
		!s.relays.IsReserved(c.SessionID) &&
		!s.logicalHistory().DirectionClearInProgress(ctx, c.MachineID, c.SessionID) &&
		relaypriority.OwnerTurnPreemptAllowed(relaypriority.BoolPtrOn(s.settings(ctx).RelayNoInterruptOwnerTurn), s.a2aHop.A2AOwnerTurnActive(c.SessionID, time.Now()), quote != nil)
	running := c.Status == proto.StatusWorking || c.Starting
	if !interject && (running || s.relays.Waits(c.SessionID, msg, cfg.UrgentRelay) || s.logicalHistory().DirectionClearInProgress(ctx, c.MachineID, c.SessionID)) {
		n := s.queueRelay(c.SessionID, msg)
		if n == 0 {
			return "", errors.New("not queued: the relay queue could not be read or saved; try again shortly")
		}
		fanoutAccepted = true
		s.relays.ReportSpawn(self, c.SessionID)
		s.a2aHop.HoldConversationInTurn(ctx, c.MachineID, c.SessionID, relay.ToHopConv(msg))
		s.publish(ctx) // the receiver shows it waiting above its composer
		if running {
			s.drainIfIdle(ctx, c.MachineID, c.SessionID)
			return fmt.Sprintf("%q is running: the message is queued (%d waiting) for a tool result or delivery after the turn.%s", name, n, back), nil
		}
		s.drainRelays(c.MachineID, []proto.Session{c}) // deliver eligible messages after the current turn
		return fmt.Sprintf("%q has messages waiting: the message is queued (%d waiting) and goes in after them.%s%s", name, n, s.relays.Behind(c.SessionID, self), back), nil
	}
	msg.Interject = interject
	kept, err := s.tryDirectRelayWithHold(ctx, c.MachineID, c.SessionID, &msg)
	msg.Interject = false // queued delivery uses the normal turn boundary
	if err == nil {
		fanoutAccepted = true
		s.relays.ReportSpawn(self, c.SessionID)
		if kept {
			s.publish(ctx)
			return i18n.T(s.lang(ctx), "assistant-conversations.relay_kept_for_next_turn", i18n.Args{"name": name, "note": back}), nil
		}
		if interject {
			return fmt.Sprintf("Sent urgently to %q (%s) by interjecting into its running turn.%s", name, c.SessionID, back), nil
		}
		return fmt.Sprintf("Sent to 「%s」 (%s).%s", name, c.SessionID, back), nil
	}
	f := relayFailureOf(err)
	msg.InterruptAttempted = msg.InterruptAttempted || supervisequeue.IsSteerTimeout(err) // persisted for retry; watcher armed in sendRelay (#33624 Q5/Q6)
	if !msg.DeliveryQueued && f != supervisequeue.FailureInDoubt && !supervisequeue.Paced(f) && f != supervisequeue.FailureOriginUnavailable {
		return "", err
	}
	if !interject && msg.TriedAt.IsZero() && !errors.Is(err, safetyrefusal.ErrWaits) { // waiting is no failure
		s.relays.NoteDirectMiss(c.SessionID, msg, time.Now())
	}
	n := s.queueRelay(c.SessionID, msg)
	if n == 0 {
		return "", fmt.Errorf("the relay queue could not be saved: %w", err)
	}
	fanoutAccepted = true
	s.relays.ReportSpawn(self, c.SessionID)
	s.publish(ctx)
	if !msg.TriedAt.IsZero() {
		s.relays.ArmDrain(c.MachineID, c.SessionID, relay.LookGap)
		lang := s.lang(ctx)
		if msg.DeliveryQueued {
			return i18n.T(lang, "assistant-conversations.relay_queued_at_receiver", i18n.Args{
				"name": name, "waited": relaypriority.FormatWait(time.Since(msg.TriedAt), lang), "note": back}), nil
		}
		return i18n.T(lang, "assistant-conversations.relay_pending_confirmation", i18n.Args{"name": name, "note": back}), nil
	}
	if interject {
		s.a2aHop.HoldConversationInTurn(ctx, c.MachineID, c.SessionID, relay.ToHopConv(msg))
		s.drainIfIdle(ctx, c.MachineID, c.SessionID)
	} else {
		s.scheduleQueuedRetry(c.MachineID, c.SessionID, err, self) // the answer below tells self
	}
	return fmt.Sprintf("%q could not take the message now (%v): it is queued (%d waiting) and goes in once it can.%s", name, err, n, back), nil
}

// relayFrom is the sending conversation's name (its message's hop is what ReserveSend says).
func (s *Service) relayFrom(ctx context.Context, self string) (string, error) {
	if self == "" {
		return "", errors.New("only a Persona conversation can do this")
	}
	name := "另一段对话"
	if c, err := s.assistantConversation(ctx, self); err == nil {
		name = conversationName(c, s.settings(ctx).Main)
	}
	return name, nil
}

// selfSpace is the space of conversation self ("" the assistant's own, and for a caller that is no conversation), and
func (s *Service) selfSpace(ctx context.Context, self string) (string, bool) {
	if self == "" {
		return "", true
	}
	if seat, _ := s.activeSupervisor(ctx, self); seat.IsSpace() {
		return seat.Space, true
	}
	machine := s.directionMachine(ctx, s.settings(ctx), self)
	c, ok := s.callerSpaceSession(ctx, machine, self)
	if !ok {
		cwd := s.callerCwd(ctx, machine, self)
		return runSpace(proto.Session{Cwd: cwd}), cwd != ""
	}
	return spaceOf(c), true
}
func (s *Service) knownSpace(ctx context.Context, self string) (string, error) {
	space, _ := s.selfSpace(ctx, self)
	return space, nil
}
func (s *Service) crossSpaceDenied(ctx context.Context, callerSpace, targetSpace string) bool {
	return targetSpace != "" && targetSpace != callerSpace && s.trackPolicy(ctx, targetSpace).DeniesMainRead()
}
func (s *Service) confirmOutboundOrErr(ctx context.Context, machine, self, targetMachine, targetSession, tool, text, summary string, args json.RawMessage, nothing string) error {
	ok, outcome, err := s.outboundGate().ConfirmTo(ctx, machine, self, targetMachine, targetSession, false, tool, text, summary, args)
	if err == nil && !ok {
		return errors.New(outboundonce.NotDone(outcome, "The user declined on the phone: "+nothing+".", nothing))
	}
	return err
}
func (s *Service) confirmCrossSpaceMutation(ctx context.Context, self string, target proto.Session, tool, text, summary string, args json.RawMessage, nothing string) error {
	callerSpace, known := s.selfSpace(ctx, self)
	mainRelay := callerSpace != "" && tool == "conversation_send" && s.isMain(ctx, target.SessionID)
	if known && !mainRelay && spaceOf(target) == callerSpace {
		return nil
	}
	return s.confirmOutboundOrErr(ctx, "", self, target.MachineID, target.SessionID, tool, text, summary, args, nothing)
}

// borrowHost is spaceborrow's Host: a private space's one-time, read-only borrow by the owner's own main turn (#29609).
type borrowHost struct{ s *Service }          // a named field: an embedded *Service makes the compiler write a wrapper per Service method
func (s *Service) borrow() spaceborrow.Borrow { return spaceborrow.New(borrowHost{s}) }
func (h borrowHost) Call(ctx context.Context, device, method string, params, out any) error {
	return h.s.Call(ctx, device, method, params, out)
}
func (h borrowHost) Lang(ctx context.Context) i18n.Lang { return h.s.Lang(ctx) }
func (h borrowHost) Enabled(ctx context.Context) bool {
	return *cmp.Or(h.s.settings(ctx).CrossSpaceBorrow, new(false))
}
func (h borrowHost) MainCaller(ctx context.Context, self string) (string, bool) {
	cfg := h.s.settings(ctx)
	_, aside := ctx.Value(asideCallerKey{}).(asideCallerRef)
	if self == "" || self != cfg.Main || aside || toolSetOf(ctx) != "" || interactionOrigin(ctx) == conversationhistory.OriginInbox || isOutwardReader(ctx) {
		return "", false
	}
	machine := h.s.directionMachine(ctx, cfg, self)
	_, guest, err := h.s.guestOf(ctx, machine, self)
	return machine, machine != "" && err == nil && !guest
}
func (h borrowHost) Isolated(ctx context.Context, space string) bool {
	return h.s.trackPolicy(ctx, space).DeniesMainRead()
}
func (h borrowHost) Conversations(ctx context.Context, space string) []proto.Session {
	list, _ := h.s.conversations(ctx, false, space)
	return list
}
func (h borrowHost) Ask(ctx context.Context, ix proto.Interaction) (proto.Resolution, error) {
	return h.s.Ask(withCard(ctx, cardSecretForm), ix)
}
func (s *Service) accessibleConversation(ctx context.Context, self, id string) (proto.Session, error) {
	return s.accessibleConversationOnMachine(ctx, "", self, id)
}
func (s *Service) accessibleConversationOnMachine(ctx context.Context, machine, self, id string, readPrefix ...bool) (proto.Session, error) {
	callerSpace, _ := s.knownSpace(ctx, self)
	machines := []string{machine}
	if machine == "" {
		machines = s.conversationLookupMachines(ctx, s.settings(ctx), id)
	}
	for _, m := range machines {
		if row, ok, err := s.deletedConversation(ctx, m, id); err != nil {
			return proto.Session{}, err
		} else if ok && !s.crossSpaceDenied(ctx, callerSpace, row.Space) {
			return proto.Session{}, s.conversationAvailable(ctx, row.Machine, id)
		}
	}
	return s.lookupConversationOnMachines(ctx, machines, id, func(c proto.Session) bool { return !s.crossSpaceDenied(ctx, callerSpace, spaceOf(c)) }, readPrefix...)
}

// taskConversationHost adapts existing task persistence and conversation delivery; it keeps no additional state.
type taskConversationHost struct{ s *Service }

func (h taskConversationHost) Lang(ctx context.Context) i18n.Lang { return h.s.lang(ctx) }
func (h taskConversationHost) Load(ctx context.Context) error     { return h.s.ensureTodosLoaded(ctx) }
func taskConversationLinks(task Todo) []db.TodoAgentRow {
	links := make([]db.TodoAgentRow, 0, len(task.Agents))
	for _, a := range task.Agents {
		links = append(links, db.TodoAgentRow{MachineID: a.MachineID, SessionID: a.SessionID, Via: a.Via, DismissedAt: a.DismissedAt})
	}
	return links
}
func taskConversationRead(task Todo) taskapp.ConversationTask {
	return taskapp.RestoreConversationTask(db.TodoRow{ID: task.ID, Title: task.Title, Notes: task.Notes, Origin: task.Origin}, taskConversationLinks(task), task.Supervision != nil, task.DoneAt != nil || task.CancelledAt != nil)
}
func (h taskConversationHost) Find(id string) (taskapp.ConversationTask, bool) {
	task, exists := h.s.todoNow(id)
	return taskConversationRead(task), exists
}
func (h taskConversationHost) Insert(ctx context.Context, id, request string, session proto.Session) (taskapp.ConversationTask, error) {
	row := h.s.newTaskTodoRow(ctx, id, clip(oneLine(request), 140), request, session.SessionID, "", "", "", "", "")
	row.ItemType = db.ItemTypeTask
	task, err := h.s.insertTodo(ctx, row)
	return taskConversationRead(task), err
}
func (h taskConversationHost) Link(ctx context.Context, id string, session proto.Session) error {
	task, _ := h.s.todoNow(id)
	return h.s.linkTodoAgentMembership(ctx, id, session.MachineID, session.SessionID, task.Title, session.Cwd, session.Agent, "", "manual", taskapp.ConversationVia, todoAgentLinkMode{started: true})
}
func (h taskConversationHost) Supervisor(ctx context.Context, session proto.Session) string {
	space, known := h.s.conversationSpace(ctx, session.SessionID)
	if session.SessionID == "" || !known || h.s.privateSupervisor(ctx, space) || driftTrackPolicyBlocked(h.s.trackPolicy(ctx, space)) {
		return ""
	}
	if rs := runSpace(session); rs != "" && rs != space && (h.s.privateSupervisor(ctx, rs) || driftTrackPolicyBlocked(h.s.trackPolicy(ctx, rs))) {
		return ""
	}
	return h.s.settings(ctx).Main
}
func (h taskConversationHost) Supervise(ctx context.Context, id, origin string) error {
	return h.s.superviseTodo(ctx, id, origin, nil, 0)
}
func (h taskConversationHost) Overview(ctx context.Context, id, origin string) {
	if _, err := h.s.appendFeedAt(ctx, origin, feedTask, id, nil, time.Now()); err != nil {
		h.s.logf("task %s: overview: %v", id, err)
	}
}
func (h taskConversationHost) Send(ctx context.Context, p StartParams, session proto.Session) error {
	text := p.Text
	if p.Origin == "" || p.Origin == conversationhistory.OriginUser {
		text = prompts.ProtectUserMessage(text)
	}
	params := map[string]any{"session_id": session.SessionID, "text": text, "client_msg_id": taskapp.ConversationMessageID(session)}
	if len(p.Images) > 0 {
		params["images"] = p.Images
	}
	params, err := h.s.SendParams(ctx, SendParams{MachineID: session.MachineID, SessionID: session.SessionID, Params: params})
	if err != nil {
		return err
	}
	return h.s.sendOnce(ctx, session.MachineID, params)
}
func (h taskConversationHost) Archive(ctx context.Context, session proto.Session) {
	_, _ = h.s.archive().Set(ctx, session.MachineID, session.SessionID, true, titleByUser)
}
func (h taskConversationHost) Start(ctx context.Context, p StartParams, start func(context.Context, StartParams) (proto.Session, error)) (proto.Session, error) {
	return h.s.startUserWith(ctx, p, start)
}
func (h taskConversationHost) Tasks() []taskapp.ConversationTask {
	h.s.todos.mu.RLock()
	defer h.s.todos.mu.RUnlock()
	tasks := make([]taskapp.ConversationTask, 0)
	for _, task := range h.s.todos.todos {
		tasks = append(tasks, taskConversationRead(*task))
	}
	return tasks
}
func (h taskConversationHost) Root(ctx context.Context, session string) string {
	return h.s.logicalSessionRoot(ctx, session)
}
func (s *Service) taskConversationOf(ctx context.Context, machine, session string) (Todo, bool, error) {
	id, found, err := taskapp.ConversationOf(ctx, taskConversationHost{s}, machine, session)
	task, _ := s.todoNow(id)
	return task, found, err
}
func taskConversationBinding(task Todo) (SessionRef, bool) {
	return taskapp.ConversationBinding(task.ID, taskConversationLinks(task))
}

// availStartedBy: the manager itself started machine's assistant conversation session for source
// (supervise_background.go, supervise_background_test.go).
func (s *Service) availStartedBy(machine, session, source string, now time.Time) {
	s.availability().AvailStartedBy(machine, session, source, now)
}

const (
	// roundEvent and roundOther are the round the metrics record and the source of one nobody saw start
	// (supervise_background_test.go).
	roundEvent = availability.RoundEvent
	roundOther = availability.RoundOther
	// askByOwner is a card the owner answered (supervise_withdraw_needs_user_test.go).
	askByOwner = availability.AskByOwner
	// taskReviewedEvent is the review a conversation or a task leader's agent gave (tasks_test.go,
	// schedule_todo_escalation_test.go).
	taskReviewedEvent = availability.TaskReviewedEvent
)

func (s *Service) availability() *availability.Component {
	if c := s.avail.c.Load(); c != nil {
		return c
	}
	s.avail.c.CompareAndSwap(nil, assembly.NewAvailability(s, s, s, assembly.AvailabilityPorts{
		AssistantConversation: s.assistantCwdConversation,
		CloseRound:            s.availRoundEnds,
		ConversationMachine:   s.directionMachineNow,
		IsBackground:          s.isBackground,
		IsLeader:              func(ctx context.Context, id string) bool { return s.supervisionRoleOf(ctx, id).IsLeader() },
		IsMain:                s.isMain,
		Models:                s.models,
		OpenRound:             s.availRoundOpen,
		OpenTasks:             s.availOpenTasks,
		QueuedConversations:   s.availabilityQueued,
		RenameRound:           s.availRoundRenamed,
		StartRound:            s.availRoundStarts,
		TaskAsks:              s.availAsks,
		WorkEvent:             s.workEvent,
		WorkEvents:            s.availWorkEvents,
	}))
	return s.avail.c.Load()
}

// availRound is one round of an assistant conversation: who started it (the round* constants and the message
// sources) and when it started.
type availRound struct {
	source  string
	started time.Time
}

// availBook is the root's side of the availability metrics in one Service field: the rounds the manager saw, in
// memory (a restart loses the round under way), and the component that reads them. The component's own book stands
// beside it and reaches the rounds through the four methods below, which take this book's lock on their own; a caller
// of theirs holds no lock of it.
type availBook struct {
	mu     sync.Mutex
	rounds map[[2]string]availRound // the rounds under way
	ended  map[[2]string]availRound // each conversation's latest round that ended (availLastRound)
	// c is the availability component, made on first use (availability()).
	c atomic.Pointer[availability.Component]
}

// init makes the maps on first use; with b.mu held.
func (b *availBook) init() {
	if b.rounds == nil {
		b.rounds, b.ended = map[[2]string]availRound{}, map[[2]string]availRound{}
	}
}

// availRoundOpen is the round under way in machine's conversation session: who started it and when; false when none
// is.
func (s *Service) availRoundOpen(machine, session string) (source string, started time.Time, open bool) {
	b := &s.avail
	b.mu.Lock()
	defer b.mu.Unlock()
	round, open := b.rounds[[2]string{machine, session}]
	return round.source, round.started, open
}

// availRoundStarts notes a round from source starting in machine's conversation session at at, in place of any round
// still in the book for it.
func (s *Service) availRoundStarts(machine, session, source string, at time.Time) {
	b := &s.avail
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	b.rounds[[2]string{machine, session}] = availRound{source: source, started: at}
}

// availRoundRenamed makes the round of machine's new conversation session to's when it is from's (a round seen
// starting before its source was known): the open one, else, with none open, the latest that ended (a first message
// a usage limit refused at once can end before its start answers); false when there is none or it has another source.
func (s *Service) availRoundRenamed(machine, session, from, to string) bool {
	b := &s.avail
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	k := [2]string{machine, session}
	book := b.rounds
	round, found := book[k]
	if !found {
		book = b.ended
		round, found = book[k]
	}
	if !found || round.source != from {
		return false
	}
	round.source = to
	book[k] = round
	return true
}

// availRoundEnds takes the round of machine's conversation session out of the book as it ends and keeps it as the
// conversation's latest (availLastRound): who started it and when; false when none was under way.
func (s *Service) availRoundEnds(machine, session string) (source string, started time.Time, ok bool) {
	b := &s.avail
	b.mu.Lock()
	defer b.mu.Unlock()
	k := [2]string{machine, session}
	round, ok := b.rounds[k]
	if !ok {
		return source, started, false
	}
	b.init()
	delete(b.rounds, k)
	b.ended[k] = round
	return round.source, round.started, true
}

// availLastRound is machine's assistant conversation session's latest round that ended, as this manager saw it start
// (its source: who started it); false when none ended since the manager started.
func (s *Service) availLastRound(machine, session string) (availRound, bool) {
	b := &s.avail
	b.mu.Lock()
	defer b.mu.Unlock()
	round, ok := b.ended[[2]string{machine, session}]
	return round, ok
}

// acceptedAsk is one answered task card as the root reads it out: the availability read takes its own
// availability.TaskAsk, which goes with the metrics (#24055).
type acceptedAsk struct {
	kind, who string
	after     float64
}

// availabilityAsks are the answered task cards since since, for supervise_withdraw_needs_user_test.go, which reads
// them by these names (#19908 owns that file).
func (s *Service) availabilityAsks(ctx context.Context, since time.Time) []acceptedAsk {
	var out []acceptedAsk
	for _, a := range s.availAsks(ctx, since) {
		out = append(out, acceptedAsk{kind: a.Kind, who: a.Who, after: a.After})
	}
	return out
}

// availAsks are the task cards (a supervised task's decision or conclusion, a deployed task's "Please verify") asked
// since since and answered, as the acceptance book still has them: by the owner, the task's supervisor, or by default
// at a reversible decision's deadline. A card whose task was closed or asked again is no longer in the book.
func (s *Service) availAsks(ctx context.Context, since time.Time) []availability.TaskAsk {
	var out []availability.TaskAsk
	for _, a := range s.accept.Passed(ctx, since) {
		t := availability.TaskAsk{Kind: "verify", Who: availability.AskByOwner, After: max(a.AcceptedAt.Sub(a.AskedAt).Seconds(), 0)}
		switch {
		case a.IsDecision():
			t.Kind = "decision"
		case a.Conclusion:
			t.Kind = "conclusion"
		}
		switch {
		case a.ByDefault:
			t.Who = availability.AskWhoDefault
		case a.BySupervisor, a.ByAssistant:
			t.Who = availability.AskWhoSupervisor
		case a.Superseded:
			// Its supervisor moved on or took it back (supersedeDecision): ended without the owner's answer, never theirs.
			t.Who = availability.AskWhoDismissed
		}
		out = append(out, t)
	}
	return out
}

// availabilityQueued are the conversations with system messages waiting now.
func (s *Service) availabilityQueued(ctx context.Context, now time.Time) []availability.QueuedNow {
	out := s.relays.Availability(ctx, now)
	for i := range out {
		out[i].Main = s.isMain(ctx, out[i].Conversation)
	}
	slices.SortFunc(out, func(a, b availability.QueuedNow) int {
		return cmp.Or(cmp.Compare(b.OldestSeconds, a.OldestSeconds), cmp.Compare(a.Conversation, b.Conversation))
	})
	return out
}

// availWorkEvents are the work events since since, oldest first; false when the assistant runs without a database.
func (s *Service) availWorkEvents(ctx context.Context, since time.Time) ([]db.WorkEvent, bool, error) {
	st := s.workDB()
	if st == nil {
		return nil, false, nil
	}
	events, err := st.WorkEvents(ctx, since)
	return events, true, err
}

// availOpenTasks is how many tasks are open now; -1 when the to-dos are not loaded.
func (s *Service) availOpenTasks() int {
	s.todos.mu.RLock()
	defer s.todos.mu.RUnlock()
	if !s.todos.loaded {
		return -1
	}
	n := 0
	for _, t := range s.todos.todos {
		if t != nil && t.DoneAt == nil && !t.Cancelled() {
			n++
		}
	}
	return n
}
