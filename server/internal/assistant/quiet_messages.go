package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/channelpace"
	"github.com/nwverse/persona/server/internal/assistant/conversation/relay"
	"github.com/nwverse/persona/server/internal/assistant/custody/custodyadapt"
	"github.com/nwverse/persona/server/internal/assistant/directionwake/daemonalert"
	"github.com/nwverse/persona/server/internal/assistant/handoffstats"
	"github.com/nwverse/persona/server/internal/assistant/keptwatch"
	"github.com/nwverse/persona/server/internal/assistant/kernel/assembly"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/assistant/undelivered"
	"github.com/nwverse/persona/server/internal/assistantwire"
	kitoutcome "github.com/nwverse/persona/server/internal/domainkit/outcome"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
	"github.com/nwverse/persona/server/internal/textfmt"
)

func (s *Service) quietMessageRoutes() {
	s.handle(assistantwire.RouteConversationQuietMessages, keptwatch.QuietMessageHandler(decodeBody, s.postQuietMessage))
	s.handle(assistantwire.RouteConversationRelaysDeliver, keptwatch.DeliverHandler(s.resumeUpdates))
}

func (s *Service) postQuietMessage(ctx context.Context, rawTargetID string, in assistantwire.QuietMessageRequest, caller keptwatch.QuietCaller) (assistantwire.QuietMessageReceipt, *keptwatch.QuietMessageError) {
	return keptwatch.PostQuietMessage(ctx, rawTargetID, in, caller, &s.quietMessages, validSessionID, s.canonical, quietServiceHost{s: s})
}

func (s *Service) findQuietTargetSession(ctx context.Context, targetID, preferred string) (string, proto.Session, bool) {
	devices := s.devices(ctx)
	ids := make([]string, 0, len(devices))
	for _, d := range devices {
		ids = append(ids, d.ID)
	}
	return keptwatch.FindTargetSession(ctx, targetID, preferred, ids, s.canonical, s.sessions, s.findSession)
}

// quietMessageNode handles the local node.sock RPC conversation.quiet_send.
func (s *Service) quietMessageNode(ctx context.Context, machine string, in assistantwire.QuietSendRequest) assistantwire.QuietSendReply {
	caller := keptwatch.NodeQuietCaller("cli:"+cmp.Or(s.canonical(machine), "local"), "external:cli")
	res, qerr := s.postQuietMessage(ctx, in.ConversationID.String(), keptwatch.QuietSendToMessageRequest(in), caller)
	return keptwatch.QuietSendNodeReply(res, qerr)
}

func quietSendNodeInvalidReply(message string) assistantwire.QuietSendReply {
	return keptwatch.QuietSendNodeReply(assistantwire.QuietMessageReceipt{}, keptwatch.NewQuietMessageError(http.StatusBadRequest, "invalid_params", message, 0))
}

// daemonAlertNode handles conversation.daemon_alert after the node's localOwner check. All policy is in daemonalert;
// this method only supplies one profile/target snapshot and the existing relay adapter.
func (s *Service) daemonAlertNode(ctx context.Context, machine string, in assistantwire.DaemonAlertRequest) assistantwire.DaemonAlertReply {
	cfg := s.settings(ctx)
	host := daemonalert.NewHost(cfg.Main, cmp.Or(machine, cfg.mainRouteMachine()), cfg.DaemonAlert.Targets(), quietServiceHost{s: s})
	return s.relays.DaemonAlert(ctx, in, host)
}

// quietServiceHost adapts Service to the read-only conversation ports shared by keptwatch and daemonalert.
type quietServiceHost struct{ s *Service }

func (h quietServiceHost) MainConfig(ctx context.Context) (string, string) {
	cfg := h.s.settings(ctx)
	return cfg.Main, cfg.mainRouteMachine()
}
func (h quietServiceHost) FindTargetSession(ctx context.Context, targetID, preferred string) (string, proto.Session, bool) {
	return h.s.findQuietTargetSession(ctx, targetID, preferred)
}
func (h quietServiceHost) Session(ctx context.Context, machine, targetID string) (proto.Session, bool) {
	return h.s.session(ctx, machine, targetID)
}
func (h quietServiceHost) IsArchived(ctx context.Context, targetID string) (bool, error) {
	archives, err := h.s.archive().Snapshot(ctx)
	return archives.Has(targetID), err
}
func (h quietServiceHost) IsDeleted(ctx context.Context, machine, targetID string) (bool, error) {
	_, deleted, err := h.s.deletedConversation(ctx, machine, targetID)
	return deleted, err
}
func (h quietServiceHost) IsGuest(ctx context.Context, machine, targetID string) (bool, error) {
	_, guest, err := h.s.guestOf(ctx, machine, targetID)
	return guest, err
}
func (h quietServiceHost) IsAside(ctx context.Context, machine, targetID string) (bool, bool) {
	_, aside, known, _ := h.s.asideParent(ctx, machine, targetID)
	return aside, known
}
func (h quietServiceHost) IsBackgroundOrRoom(targetID string) (bool, bool) {
	return h.s.isBackgroundSession(context.Background(), targetID), h.s.isRoom(targetID)
}
func (h quietServiceHost) IsZeroTurnPlaceholder(ctx context.Context, machine, targetID string) bool {
	return h.s.logicalHistory().IsZeroTurnPlaceholderConversation(ctx, machine, targetID)
}
func (h quietServiceHost) DirectionOutside(ctx context.Context, targetID string) (bool, bool) {
	d, known, loaded := h.s.directions().Snapshot(ctx, targetID)
	return known && d.Outside != nil, loaded
}
func (h quietServiceHost) SupervisorSeat(ctx context.Context, targetID string) (bool, bool, bool, string, json.RawMessage) {
	seat, active := h.s.activeSupervisor(ctx, targetID)
	return active, seat.IsDirection(), seat.IsSpace(), seat.Space, seat.Outside
}
func (h quietServiceHost) RowSpace(ctx context.Context, c proto.Session) (string, bool) {
	return h.s.logicalHistory().ConversationRowSpace(ctx, c)
}
func (h quietServiceHost) ExtensionHides(ctx context.Context, c proto.Session) bool {
	return h.s.extensionHidesConversation(ctx, c)
}
func (h quietServiceHost) IsDuplicate(targetID, idempotencyKey string, now time.Time) (int, time.Time, bool, bool) {
	return h.s.relays.ExternalDuplicate(targetID, idempotencyKey, now)
}
func (h quietServiceHost) KeepLater(targetID, onceID, from, fromTitle, state, text string, now time.Time) (int, time.Time, bool, bool, error) {
	msg := relay.Message{OnceID: onceID, From: from, FromTitle: fromTitle, Tool: relay.ExternalQuietTool, State: state, Text: text, At: now}
	qCount, expAt, dup, err := h.s.relays.KeepQuiet(targetID, msg, now, h.s.lang(context.Background()))
	return qCount, expAt, dup, errors.Is(err, relay.ErrLaterQueueFull), err
}
func (h quietServiceHost) Publish(ctx context.Context) {
	if h.s.hub != nil {
		h.s.publish(ctx)
	}
}
func (h quietServiceHost) DeliverObserved(ctx context.Context, machine, targetID string, c proto.Session, in assistantwire.DaemonAlertMessage, taint *proto.ContentTaint) (string, error) {
	msg := relay.Message{From: in.Source, FromTitle: in.SourceTitle, Tool: assistantwire.DaemonAlertTool, Key: in.Key, Title: in.Title, State: in.Severity, Text: in.Text, At: h.s.relays.Now().UTC(), ContentTaint: taint}
	return h.s.deliverObservedEvent(ctx, machine, targetID, c, true, msg, observedEventOptions{
		EventOptions: relay.EventOptions{Method: assistantwire.MethodConversationDaemonAlert, Targeted: true, Replace: true, QueueMost: daemonalert.QueueMost},
		logFrom:      "daemon alert " + in.Source, goneCode: assistantwire.CodeConversationNotFound,
	})
}
func (h quietServiceHost) QueuedFor(targetID string) int { return h.s.relays.QueueCount(targetID) }

// resumeUpdates is the owner's "deliver now", also "Resume updates" after a safety refusal: then one turn may go in.
func (s *Service) resumeUpdates(ctx context.Context, id string) (int, error) {
	n, err := s.deliverKeptRelays(ctx, id)
	if machine := s.conversationMachine(ctx, id, ""); err == nil && s.refusalCloses(ctx, machine, id) {
		s.relays.ResumeUpdates(id)
		go s.drainConversations(machine, []string{id})
		s.schedule().WakeSchedule()
		s.a2aHop.A2ASignal()
	}
	return n, err
}

// deliverKeptRelays moves a snapshot as one owner-requested notice, preserving the kept provenance block.
func (s *Service) deliverKeptRelays(ctx context.Context, id string) (int, error) {
	machine, c, ok := s.findQuietTargetSession(ctx, id, s.settings(ctx).mainRouteMachine())
	if !ok || machine == "" || !c.Assistant || c.PaneID != "" || c.IsDeleted() || c.Archived || s.archive().Has(id) {
		return 0, &rpc.Error{Code: "not_found", Message: "conversation not found"}
	}
	if _, guest, err := s.guestOf(ctx, machine, id); err != nil || guest {
		return 0, &rpc.Error{Code: "permission_denied", Message: "conversation is not owned here"}
	}
	var waits schedule.DelayedWaitDoc
	if st := s.store(); st != nil {
		if _, err := st.Setting(ctx, schedule.DelayedWaitsKey, &waits); err != nil {
			return 0, err
		}
	}
	items, err := s.relays.ReleaseKept(ctx, id, s.location(ctx), answerLanguage(s.hello(ctx).Locale))
	if errors.Is(err, relay.ErrReserved) && s.refused(ctx, machine, id) {
		return 0, nil // they go in with that delivery, which waits for Resume updates itself (safetyrefusal)
	}
	if err != nil {
		return 0, err
	}
	s.relays.RetryNow(ctx, id)
	if len(items) > 0 {
		senders := keptwatch.WakeSenders(items, relay.WakeSender)
		keptEffects{s}.MarkConclusions(ctx, items)
		s.cancelFanoutWakes(context.WithoutCancel(ctx), id, senders)
		for _, wait := range waits.Waits {
			if wait.Fanout != nil && wait.Fanout.Target == id && slices.Contains(senders, wait.Fanout.Sender) {
				s.sendFanout.stopTimer(wait.ID)
			}
		}
		s.publish(context.WithoutCancel(ctx))
	}
	go s.drainConversations(machine, []string{id})
	return len(items), nil
}

// conversation_send with wake: false (#11614, #12867). Every turn of a supervising conversation re-reads its whole
// context, so a message that only acknowledges or informs should not start one. The relay ledger keeps it
// (relay.Ledger.KeepQuiet), and it goes in, as a context block in front of it, with the next message delivered there for any
// other reason: a supervision message, another conversation's message, a scheduled follow-up, a notice, or an owner message
// sent with a client_msg_id from an app/web client (via assistant.send_params and settled on session.assistant_sent, or
// retried from undelivered). It never starts a turn of its own, costs no hop and no place in the relay rate, and is never
// guessed from its words. While kept, it shows above the composer (relay.Ledger.WaitingSenders) and clears once consumed.

// keepRelayLater keeps msg for conversation to, answering how many wait there now; false: it was not kept.
func (s *Service) keepRelayLater(to string, msg relay.Message) (int, bool) {
	n, _, _, err := s.relays.KeepQuiet(to, msg, time.Now(), s.lang(context.Background()))
	return n, err == nil
}

func (s *Service) managedAssistantConversation(ctx context.Context, machine, sid string) bool {
	if sid == "" || s.isGuest(ctx, machine, sid) {
		return false
	}
	cfg := s.settings(ctx)
	if cfg.Main != "" && cfg.Main == sid && (machine == cfg.mainRouteMachine() || s.sameMachine(machine, cfg.mainRouteMachine())) {
		return true
	}
	c, known := s.session(ctx, machine, sid)
	return known && c.Assistant && c.PaneID == ""
}

// forgetUnusedCarry drops what the owner's message clientMsgID was to carry, unless it waits to be sent again.
func (s *Service) forgetUnusedCarry(ctx context.Context, sid, clientMsgID string) {
	if s.relays.CarriesForOwner(ctx, sid, clientMsgID) && !s.keptMessages().HasKept(ctx, sid, clientMsgID) {
		s.relays.ForgetOwner(ctx, sid, clientMsgID)
	}
}

func (s *Service) withOwnerRelayLater(ctx context.Context, machine, sid, clientMsgID string, p map[string]any, allowNewCarry bool) (func(bool), error) {
	if clientMsgID == "" || !s.managedAssistantConversation(ctx, machine, sid) {
		return func(bool) {}, nil
	}
	if !keptwatch.CanCarryOwner(p, meetingSource(p)) {
		s.forgetUnusedCarry(ctx, sid, clientMsgID)
		return func(bool) {}, nil
	}
	carry, done, err := s.relays.FreezeForOwner(ctx, sid, clientMsgID, allowNewCarry, s.location(ctx), answerLanguage(s.hello(ctx).Locale))
	if err != nil || carry.Text == "" {
		return done, err
	}
	later, err := s.budgetQuietRelays(ctx, machine, sid, keptwatch.OwnerOnce(clientMsgID), carry)
	if err != nil {
		done(false)
		return func(bool) {}, nil
	}
	if text, _ := p["text"].(string); text != "" {
		p["text"] = later + "\n" + text
	} else {
		p["text"] = later
	}
	for _, it := range carry.Items {
		s.autonomyEngine().AttachRelayCarryTaint(s.canonical(machine), sid, p, it.ContentTaint, time.Now())
	}
	s.humanSent.markReplyOnly(sid, clientMsgID)
	return done, nil
}

func (s *Service) withRelayLater(ctx context.Context, machine string, p map[string]any) (func(taken bool), error) {
	id, _ := p["session_id"].(string)
	text, ok := p["text"].(string)
	if id == "" || !ok || meetingSource(p) || strings.HasPrefix(strings.TrimSpace(text), "/") {
		return func(bool) {}, nil
	}
	once, _ := p["once_id"].(string)
	carry, done, err := s.relays.FreezeForSend(ctx, id, once, s.location(ctx), answerLanguage(s.hello(ctx).Locale))
	if err != nil || carry.Text == "" {
		return done, err
	}
	later, err := s.budgetQuietRelays(ctx, machine, id, once, carry)
	if err != nil {
		return done, err
	}
	p["text"] = later + "\n" + text
	for _, it := range carry.Items {
		s.autonomyEngine().AttachRelayCarryTaint(s.canonical(machine), id, p, it.ContentTaint, time.Now())
	}
	return done, nil
}

// budgetQuietRelays folds carried quiet relays over the FYI budget into one expandable event. Its excerpt lists every
// relay (sender, time, start of the text) rather than a cut of the joined text, which showed only the first relay and
// left the rest unseen unless the receiver expanded the event (#34743). The folded block stays within the budget.
func (s *Service) budgetQuietRelays(ctx context.Context, machine, session, once string, carry relay.Carry) (string, error) {
	text := carry.Text
	if len(text) <= eventFYIBytes {
		return text, nil
	}
	// A relay the sender's wake cap held back was meant to start a turn, and riding this delivery drops its wake: it goes
	// in whole, as it would have had it woken the receiver, and only the others are folded (#34760).
	if held, others := keptwatch.SplitWakeCapHeld(carry.Items, func(m relay.Message) bool { return m.DeferredWake && m.WakeAt.IsZero() }); len(held) > 0 {
		loc, language := s.location(ctx), answerLanguage(s.hello(ctx).Locale)
		whole := prompts.RenderRelayLater(prompts.RelayLater{Language: language, Items: relay.LaterItems(held, loc)})
		if len(whole) <= eventRelayBytes {
			if len(others) == 0 {
				return whole, nil
			}
			folded, err := s.budgetQuietRelays(ctx, machine, session, once, relay.NewCarry(others, loc, language))
			if err != nil {
				return "", err
			}
			return whole + "\n" + folded, nil
		}
	}
	const closing = "\n</persona-context>"
	head, rest, _ := strings.Cut(text, "\n")
	instruction, _, _ := strings.Cut(rest, "\n")
	event := systemEvent{budget: eventFYIBytes, key: once, title: "Quiet conversation relays", source: "conversations",
		status: "fyi", payload: text}
	frame := len(head) + len(instruction) + len(closing) + 2 + len(textfmt.SystemEventJSON(strings.Repeat("0", eventIDLen), textfmt.NewSystemEvent(event.key, event.title, event.source, event.status, event.link, event.payload, event.excerpt, event.excerptBytes), ""))
	event.excerptBytes = max(eventFYIBytes-frame, eventExcerptBytes)
	event.excerpt = relayfold.Index(relay.LaterItems(carry.Items, s.location(ctx)), answerLanguage(s.hello(ctx).Locale), event.excerptBytes)
	body, err := s.budgetSystemEvent(ctx, machine, session, event)
	if err != nil {
		return "", err
	}
	return head + "\n" + instruction + "\n" + body + closing, nil
}

func (s *Service) sweepKeptRelays(ctx context.Context, now time.Time) {
	notes, due, saved := s.relays.SweepKept(ctx, now)
	if !saved || len(notes)+len(due) == 0 {
		return
	}
	for _, n := range due {
		to, detail := n.UnreadEvent()
		s.workEvent("", to, "kept_unread", detail)
	}
	st := s.settings(ctx)
	custodian := func(to string) string {
		var facts custodyadapt.Facts
		s.custodyPlaces(ctx, map[string]bool{to: true}, &facts)
		chain, f := kitoutcome.Unpack(facts.ResolveConversation(st.Main, to))
		for _, r := range custodyadapt.Levels(chain) {
			if f == nil && r.Session != "" && r.Session != to {
				return r.Session
			}
		}
		return st.Main
	}
	title := func(to string) string {
		if c, ok := s.session(ctx, s.directionMachine(ctx, st, to), to); ok {
			return s.conversationDisplayName(ctx, c, st)
		}
		return ""
	}
	keptwatch.Tell(notes, due, s.location(ctx), answerLanguage(s.hello(ctx).Locale), custodian, title, func(to, about, text string) {
		s.relayOrQueueOn(ctx, s.directionMachine(ctx, st, to), to, relay.Message{From: about, FromTitle: "Persona", Tool: keptwatch.Tool,
			Text: text, At: now.UTC()})
	})
}

func (s *Service) handoffEvent(to, event, kind string, handed time.Time) {
	if !handed.IsZero() {
		s.workEvent("", to, event, handoffstats.Detail(kind, handed))
	}
}

func (s *Service) handoffDelivered(to string, msg relay.Message) {
	if msg.ConversationSend() {
		s.handoffEvent(to, handoffstats.TakenEvent, handoffstats.Send, msg.At)
	} else if msg.Tool == relay.SuperviseTool {
		signals, _ := supervisequeue.DecodeSignals[supervisequeue.Signal](msg.Signals)
		for _, g := range signals {
			if relay.SignalClass(g).AtOnce() {
				s.handoffEvent(to, handoffstats.TakenEvent, handoffstats.KindOf(relay.SignalClass(g)), g.At)
			}
		}
	}
}

func (s *Service) handoffsPending(ctx context.Context) []handoffstats.Pending {
	var out []handoffstats.Pending
	s.supervise.mu.Lock()
	for _, g := range s.supervise.pending {
		if g.Kind != "" && relay.SignalClass(g).AtOnce() {
			out = append(out, handoffstats.NewPending(handoffstats.KindOf(relay.SignalClass(g)), g.At))
		}
	}
	s.supervise.mu.Unlock()
	return append(out, s.relays.PendingHandoffs(ctx)...)
}

// undeliveredSide is the Service's field for the owner's messages that could not go in: the component, and the lock
// its book is kept under. The lock is the root's because the supervisor's settle book
// (decision_supervisor_reply.go) holds it over its look at a kept message, so a choice waiting on the message is
// claimed in the same step as the message's drop.
type undeliveredSide struct {
	mu        sync.Mutex
	component atomic.Pointer[undelivered.Component]
}

// keptMessage is one kept owner message under its name from before the move; the supervisor's settle book and the
// root's integration tests use it.
type keptMessage = undelivered.KeptMessage

const undeliveredGiveUp = undelivered.GiveUp

// keptMessages is the Service's kept owner messages (internal/assistant/undelivered). A Service gets them at their
// first use, a Service a test builds as a literal too.
func (s *Service) keptMessages() *undelivered.Component {
	if c := s.undelivered.component.Load(); c != nil {
		return c
	}
	s.undelivered.component.CompareAndSwap(nil, assembly.NewUndelivered(s, s, &s.undelivered.mu, assembly.UndeliveredPorts{
		AppLang: s.appLang,
		ClaimSupervisorSettleLocked: func(k keptMessage) func(context.Context) {
			p, ok := s.claimKeptSupervisorSettleLocked(k)
			return func(ctx context.Context) { s.settleKeptSupervisorChoice(ctx, k, p, ok) }
		},
		Computers:             func() Devices { return s.devs },
		ConversationAvailable: s.conversationAvailable,
		ConversationDisabled:  s.healthWriteDisabled,
		DrainQueued: func(machine, id string) {
			if s.relays.QueueCount(id) > 0 {
				go s.drainConversations(machine, []string{id})
			}
		},
		ForgetOwnerRelayLater: func(ctx context.Context, sid, mid string) { s.relays.ForgetOwner(ctx, sid, mid) },
		Hub:                   func() Hub { return s.hub },
		LogicalOwnerAction: func(w http.ResponseWriter, r *http.Request, sid, mid string, retry bool) bool {
			return s.logicalHistory().LogicalOwnerAction(w, r, sid, mid, retry)
		},
		LogicalInputConversation: s.logicalHistory().LogicalInputConversation,
		LogicalSwitchUnderWay:    s.logicalSwitchUnderWay,
		MarkSupervisorSettleKept: s.markSupervisorSettleKept,
		MessageParams:            s.messageParams,
		ReapSupervisorSettles:    s.reapSupervisorSettles,
		RelayLaterOwnerOutcome: func(ctx context.Context, sid, mid string, delivered bool) {
			s.relays.OwnerOutcome(ctx, sid, mid, delivered)
		},
		SettleReaction: func(ctx context.Context, r ConversationSent) {
			s.reactions().Settle(ctx, r)
			channelpace.ApplyKeptOutcome(r,
				func() bool { return s.keptMessages().HasEntry(ctx, r.SessionID, r.ClientMsgID) },
				func(machine, sid, mid string) { s.channels().KeptDelivered(ctx, machine, sid, mid) },
				func(machine, sid, mid string) (string, string, bool) {
					return s.channels().KeptRef(ctx, machine, sid, mid)
				},
				s.recallChannelRun)
		},
		VoidHumanSend: func(session, id string) {
			s.humanSent.voidSend(session, id)
		},
		WithOwnerRelayLater: s.withOwnerRelayLater,
	}))
	return s.undelivered.component.Load()
}

func (s *Service) undeliveredLocked(ctx context.Context) bool {
	return s.keptMessages().LoadLocked(ctx)
}

func (s *Service) keptLocked(sid, mid string) *keptMessage {
	return s.keptMessages().KeptLocked(sid, mid)
}
