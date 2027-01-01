package assistant

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"github.com/nwverse/persona/server/internal/assistant/fleetstate"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/safetyrefusal"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/approvaldurable"
	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistant/conversation/relay"
	"github.com/nwverse/persona/server/internal/assistant/keptwatch"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func relayFailureOf(err error) int {
	code, coded := supervisequeue.ErrorCode(err)
	return supervisequeue.ClassifyRelayFailure(err, code, coded, logicalSwitchingReason, CodeMachineOffline, CodeNodeClosed)
}

func sendNotTaken(err error) bool {
	// A handover rolls its hold back before the relay returns to the queue.
	// It needs the same pre-write evidence, including on older nodes.
	err = supervisequeue.WithWriterRefusal(err)
	code, _ := supervisequeue.ErrorCode(err)
	return supervisequeue.SendNotTaken(err, relayFailureOf(err), code, CodeMachineOffline)
}

// refusedForGood: the relay send failed with err, and the conversation will never take the message.
func refusedForGood(err error) bool {
	return err != nil && relayFailureOf(err) == supervisequeue.FailureRefused
}

// answerUnreadable tells the owner once that their card answer's delivery could not be confirmed because the target
// conversation history cannot be read, and that Persona keeps checking. The id and related key derive only from the
// target and the answer's sender, never from the answer text or the delivery id.
func (s *Service) answerUnreadable(ctx context.Context, machine, to string, msg relay.Message) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	lang := s.lang(ctx)
	c, listed := s.session(ctx, machine, to)
	name := supervisequeue.OwnerConversationName(lang, to, s.settings(ctx).Main, short(to), c, listed)
	sum := sha256.Sum256([]byte(to + "\x00" + msg.From))
	digest := hex.EncodeToString(sum[:8])
	s.push(withCard(ctx, cardRelayRefusal), assistantwire.Notification{
		ID:         "answer_unreadable_" + digest,
		DeviceID:   machine,
		SessionID:  to,
		RelatedKey: "answer.unreadable." + digest,
		Level:      assistantwire.LevelP1,
		Title:      i18n.T(lang, "assistant-conversations.answer_unreadable_title"),
		Body:       i18n.T(lang, "assistant-conversations.answer_unreadable", i18n.Args{"conversation": name}),
	})
}

// relayRefused retains a review receipt with the message until the task ledger can store it.
func (s *Service) relayRefused(machine, to string, head *relay.Message, err error) (stays bool, then func(context.Context)) {
	msg := *head
	code, _ := supervisequeue.ErrorCode(err)
	ctx := context.Background()
	cards := s.cardsCarried(to, msg)
	if supervisequeue.FoldsRefusalNotice(code) { // it takes no message at all: the cards waiting on it move on now (#38697)
		s.relays.NoteUnreachable(to, code)
		go s.askTick(time.Now())
	}
	what := "it leaves the queue; the owner is told"
	defer func() { s.logf("relay %s to %s: refused for good (%s): %s", msg.Tool, short(to), code, what) }()
	push := func(ctx context.Context) { s.reportRelayRefused(ctx, machine, to, msg.Tool, code) }
	switch {
	case msg.StandalonePermission():
		s.workEvent(machine, to, "ask_internal_delivery_failed", map[string]any{"id": msg.Card, "to": to, "code": code})
		what = "its card moves on when its hold ends, or now when the conversation takes no message"
		return false, func(ctx context.Context) { s.tellCardsRefused(ctx, machine, to, code, cards) }
	case msg.Tool == relay.SuperviseTool:
		what = "delivery stopped; the owner is told"
		outcome := assistantwire.TaskResultRetryable
		if !supervisequeue.ReviewRefusalRetryable(code, !msg.TriedAt.IsZero(), !msg.DoubtedAt.IsZero(), msg.DeliveryQueued, sendNotTaken(err)) {
			outcome = assistantwire.TaskResultUnconfirmed
		}
		if code == proto.CodeOrchestratorOverrideUnsupported {
			// Commit the receipt before retiring the outbox item.
			if !s.saveReviewRefusal(ctx, to, msg, outcome) {
				what = "the task receipt is pending"
				head.ReviewRefusal = outcome
				if head.TriedAt.IsZero() {
					head.TriedAt = msg.At // keep the attempted payload out of digest replacement
				}
				return true, nil
			}
			return false, func(ctx context.Context) {
				s.tellCardsRefused(ctx, machine, to, code, cards)
				push(ctx)
			}
		}
		return false, func(ctx context.Context) {
			s.tellCardsRefused(ctx, machine, to, code, cards)
			s.markRelayTaskResultOutcome(ctx, msg, outcome)
			push(ctx)
		}
	case msg.Tool == relay.AskAnswerTool && supervisequeue.TerminalInputRefusal(err, code) && s.settings(ctx).Main == to:
		return false, push
	case msg.Tool == relay.AskAnswerTool:
		switch supervisequeue.AnswerFallback((*relay.Stored)(&msg), err, supervisionRefusalCode(code), relay.ApprovalResultFrom) {
		case supervisequeue.NotifyApprovalUnconfirmed:
			what = "approval result " + relay.MessageID(to, msg) + " remains unconfirmed after retry and leaves the queue. The owner is notified"
			return false, func(ctx context.Context) { approvaldurable.NotifyUnconfirmed(ctx, s, s, machine, to, msg, false) }
		case supervisequeue.NotifyOwner:
			return false, push
		case supervisequeue.KeepApproval:
			what = "an approval result stays queued"
			return true, nil
		}
		here := s.settings(ctx)
		if here.Main == "" || here.Main == to || !s.moveRelay(here.Main, msg) {
			what = "the answer stays queued until the main conversation can take it"
			return true, nil
		}
		what = "the main conversation took the fallback"
		return false, func(ctx context.Context) {
			s.publish(ctx)
			s.drainIfIdle(ctx, here.mainRouteMachine(), here.Main)
		}
	case msg.Tool == "conversation_send" || msg.Tool == "conversation_new":
		// The notice is saved before the message leaves the queue: after that nobody could write it again.
		notice, ok := s.relayRefusedNotice(ctx, machine, to, msg, prompts.RelayRefused{Code: code})
		if notice.OnceID = "relay-refused-" + relay.MessageID(to, msg); ok && !s.queueRelaySaved(msg.From, notice) {
			what = "it stays queued: the notice to its sender could not be saved"
			return true, nil
		}
		what = "its sender is told"
		s.handovers.Ended(msg.Handover, code) // a hand-over of the owner's words it carried (relayfold/handover.go)
		return false, func(ctx context.Context) {
			s.publish(ctx)
			s.drainIfIdle(ctx, s.directionMachine(ctx, s.settings(ctx), msg.From), msg.From)
		}
	case msg.Tool == relay.NoticeTool && strings.HasPrefix(msg.From, coordWakeFrom):
		what = "it leaves the queue; silent coordination wake does not push"
		return false, nil
	case msg.Tool == assistantwire.DaemonAlertTool:
		what = "it leaves the queue; local daemon alert does not push"
		return false, nil
	case msg.Tool == relay.NoticeTool && (msg.State == "needs" || msg.State == "failed"):
		what = "the push it stood for goes out"
		return false, func(ctx context.Context) { s.quietNoticeRefused(ctx, msg) }
	case msg.Tool == relay.PushDeliveryFailedTool:
		what = "it leaves the queue; push delivery failure already recorded"
		return false, nil
	case msg.Tool == relay.ChatReplyTool:
		// The chat's later batches wait the gap as after one that went in, and the owner is pushed once for this
		s.chatReplyRefused(to, msg)
		return false, func(ctx context.Context) {
			if s.chatReplyRefusalDue(to) {
				push(ctx)
			} else {
				s.logf("relay chat_reply to %s: the owner was told of an earlier chat reply", short(to))
			}
		}
	}
	// Persona's own notices: a quiet task's other notices, a task's end, a spawned conversation's notice, a chat's
	return false, push
}

// moveRelay queues msg, which another conversation refused, for conversation to instead, once: a copy already
func (s *Service) moveRelay(to string, msg relay.Message) bool {
	msg.ClearAttemptState() // no try of it went to to
	return s.queueRelaySaved(to, msg)
}

// queueRelaySaved queues msg for conversation to and reports whether the queue that holds it is saved. When the save
// fails the queue is as before and the caller still has msg; a copy already there is enough.
func (s *Service) queueRelaySaved(to string, msg relay.Message) bool {
	saved, added := s.relays.EnqueueOnce(to, msg)
	if added {
		go s.ReleaseHeldAsks(to) // as queueRelay: a turn to holds with its own question lets go of it for the answer
	}
	return saved
}

// reportRelayRefused pushes the owner that conversation to refused a message of kind tool for good (code): it was not
func (s *Service) reportRelayRefused(ctx context.Context, machine, to, tool, code string) {
	on := s.logicalExecutionMachine(ctx, machine, to)
	if !s.relays.TakeRefusalDue(on, to, code) { // a conversation that refuses every message is pushed once (#36759)
		s.logf("relay to %s: refused for good again (%s); the owner was already told", short(to), code)
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	lang := s.lang(ctx)
	args := i18n.Args{}
	if supervisionRefusalCode(code) {
		args = s.supervisionLauncherArgs(ctx, machine, lang)
	}
	s.push(withCard(ctx, cardRelayRefusal), Notification{DeviceID: machine, SessionID: to, Title: i18n.T(lang, "assistant-conversations.relay_delivery_failed"), Body: i18n.T(lang, supervisequeue.RefusedBodyKey(tool, relay.SuperviseTool, code, supervisionRefusalCode(code)), args)})
}

// reportRelaySetupHeld notifies the owner that messages queued for conversation to, which runs on computer on, are held until
// the setup there is fixed, or that one may not have gone in (supervisequeue.InputUnconfirmed).
func (s *Service) reportRelaySetupHeld(ctx context.Context, machine, on, to, code string, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	lang, launcher := s.lang(ctx), supervisequeue.ExtractMissingLauncher(err, code)
	c, listed := s.session(ctx, machine, to)
	if listed && launcher == "" {
		launcher = strings.TrimSpace(c.Launcher)
	}
	name := supervisequeue.OwnerConversationName(lang, to, s.settings(ctx).Main, short(to), c, listed)
	if launcher == "" {
		if pick, ok := s.models().ModelPickOf(ctx, machine, to); ok {
			launcher = strings.TrimSpace(pick.Launcher)
		}
	}
	s.push(withCard(ctx, cardRelayRefusal), supervisequeue.SetupHeldNotice(lang, machine, to, name, code, launcher, on))
}

// Repeated unconfirmed notices for the same receiver fold in Later (#33163).
func (s *Service) reportSupervisionUnconfirmed(ctx context.Context, machine, to string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	target, _ := s.nonOwnerCardTarget(ctx, machine, to)
	if target == "" {
		s.logf("relay to %s: supervision send unconfirmed; no conversation is configured to take the notice", short(to))
		return
	}
	title, text := keptwatch.SupervisionUnconfirmedNoticeText(s.lang(ctx), 1)
	if _, ok := s.keepRelayLater(target, relay.Message{
		From: to, FromTitle: title, Tool: cardRelayRefusal, OnceID: keptwatch.SupervisionUnconfirmedOnceID(to),
		Text: text, At: time.Now().UTC(), FoldCount: 1,
	}); !ok {
		s.logf("relay to %s: supervision send unconfirmed; the notice for %s could not be kept", short(to), short(target))
		return
	}
	s.publish(ctx)
}

// refusalCloses reports whether automatic messages wait outside conversation id on machine (safetyrefusal).
func (s *Service) refusalCloses(ctx context.Context, machine, id string) bool {
	return !s.relays.Resumed(id) && s.refused(ctx, machine, id)
}
func (s *Service) refusalClosesRow(machine string, c proto.Session) bool {
	return !s.relays.Resumed(c.SessionID) && s.refusedRow(machine, c)
}
func (s *Service) refused(ctx context.Context, machine, id string) bool {
	c, ok := s.nodeSession(machine, id) // what the node said last; the hub's copy of the row may be older
	if s.devs == nil {
		c, ok = s.session(ctx, machine, id)
	}
	return ok && s.refusedRow(machine, c)
}
func (s *Service) refusedRow(machine string, c proto.Session) bool {
	c.TurnErrorCode = models.SessionTurnErrorCode(c)
	return safetyrefusal.Refused(c) && (c.Assistant || s.listedAssistant(machine, c.SessionID))
}

// refusalStops is refusalCloses for a message that wants in now: the owner is told once that messages wait there.
func (s *Service) refusalStops(ctx context.Context, machine, id string) bool {
	closed := s.refusalCloses(ctx, machine, id)
	if closed {
		s.tellRefusal(machine, id)
	}
	return closed
}
func (s *Service) tellRefusal(machine, id string) {
	if !s.relays.MarkTold(id) {
		return
	}
	go func() {
		s.reportRelaySetupHeld(s.runCtx(), machine, machine, id, safetyrefusal.NoticeCode, nil)
		s.publish(s.runCtx())
	}()
}

// tellRelayRefused gives msg's sender one line saying its message to conversation to was not delivered and will not
func (s *Service) tellRelayRefused(ctx context.Context, machine, to string, msg relay.Message, about prompts.RelayRefused) {
	if notice, ok := s.relayRefusedNotice(ctx, machine, to, msg, about); ok {
		s.relayOrQueue(ctx, msg.From, notice)
	}
}

// relayRefusedNotice is that line; false when msg has no sender to tell.
func (s *Service) relayRefusedNotice(ctx context.Context, machine, to string, msg relay.Message, about prompts.RelayRefused) (relay.Message, bool) {
	if msg.From == "" || msg.From == to {
		return relay.Message{}, false
	}
	name := short(to)
	if c, ok := s.session(ctx, machine, to); ok {
		name = s.conversationDisplayName(ctx, c, s.settings(ctx))
	}
	about.Language, about.Tool, about.ID, about.Title, about.Excerpt = answerLanguage(s.hello(ctx).Locale), msg.Tool, to, name, clip(oneLine(msg.Text), 120)
	return relay.Message{From: to, FromTitle: "对话「" + name + "」", Tool: relay.RefusedTool, State: supervisequeue.NoticeState(about), Text: prompts.RenderRelayRefused(about), // i18n-ignore: the queue's label, as the task notices'
		At: time.Now().UTC()}, true
}

// cardsCarried are the cards msg took to conversation to, those that still wait there: its own, or those a supervision
// message told of.
func (s *Service) cardsCarried(to string, msg relay.Message) []proto.Interaction {
	if msg.Tool != relay.SuperviseTool {
		return s.fleet.cards.StillWith(to, []string{msg.Card}, msg.CardCreatedAt)
	}
	var ids []string
	signals, _ := supervisequeue.DecodeSignals[supervisequeue.Signal](msg.Signals)
	for _, g := range signals {
		if id, _, _ := strings.Cut(g.Key, "@"); g.Kind == supervisequeue.SigAsk && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return s.fleet.cards.StillWith(to, ids, time.Time{})
}

// tellCardsRefused tells the conversations that raised cards why conversation to did not get them (#44214). The line goes
// in with the next message there: the card moves on by itself, so it is not worth a turn of its own.
func (s *Service) tellCardsRefused(ctx context.Context, machine, to, code string, cards []proto.Interaction) {
	for _, ix := range cards {
		notice, ok := s.relayRefusedNotice(ctx, machine, to, relay.Message{From: ix.SessionID, Tool: ix.ToolName, Text: noticeAsk(ix)}, prompts.RelayRefused{Code: code, Card: true})
		if ok {
			notice.OnceID, notice.Internal = "card-refused-"+ix.ID+"-"+to, true
			s.keepRelayLater(ix.SessionID, notice)
		}
	}
}

// tellRelayResumed tells the conversations in told that what they sent conversation to goes in again, for their next turn.
func (s *Service) tellRelayResumed(ctx context.Context, to string, told []string) {
	for _, from := range told {
		c, _ := s.session(ctx, s.conversationMachine(ctx, to, ""), to)
		name := cmp.Or(s.conversationDisplayName(ctx, c, s.settings(ctx)), short(to))
		s.keepRelayLater(from, relay.Message{From: to, FromTitle: name, Tool: relay.RefusedTool, OnceID: "relay-resumed-" + to, Text: prompts.RenderRelayResumed(prompts.RelayResumed{ID: to, Title: name}), At: time.Now().UTC(), Internal: true})
	}
}

// quietNoticeRefused: the conversation refused quiet task msg.From's notice for good, so the push the notice stood
func (s *Service) quietNoticeRefused(ctx context.Context, msg relay.Message) {
	t, ok := s.todoNow(msg.From)
	if !ok {
		return
	}
	switch msg.State {
	case "needs":
		ix, ok := s.pendingUnroutedIx(msg.Card)
		if msg.Card == "" {
			ix, ok = s.newestUnroutedTaskCard(t)
		}
		if !ok {
			return
		}
		if ix.Kind == proto.IxPermission && s.handNonOwnerCard(ix) {
			return
		}
		if !s.pushQuietPlan(s.withTask(ix)) && !s.muted(ix.MachineID, ix.SessionID) {
			if esc, wasEsc := s.escalatedCardOf(ctx, ix); wasEsc {
				if esc.InApp() {
					return
				}
				if esc.Explicit() {
					level, key, why := esc.Push()
					s.notifyInteractionWithEscalation(s.withTask(ix), s.machineName(ix.MachineID), s.fleetLive().LinkCovers(ix), true, level, key, why)
					return
				}
			}
			s.notifyInteractionAt(s.withTask(ix), s.machineName(ix.MachineID), s.fleetLive().LinkCovers(ix), "", "", "")
		}
	case "failed":
		machine, reason := "", ""
		for _, a := range t.Agents {
			if a.StartError != "" {
				machine, reason = a.MachineID, a.StartError
			}
		}
		s.notifyTaskFailed(ctx, t, machine, reason)
	}
}

// unroutedCard: p is a pending card no supervisor route holds that a refused notice may stand for. An internal question
// the owner was never told of is not one: it waits in the app without ringing, and must not hide the card that is.
func unroutedCard(v fleetstate.ActiveCardView) bool {
	ix := v.Ix()
	return !v.Claimed() && !v.Routed() && !ix.Delegating && (v.Told() || !cardpolicy.InternalQuestion(ix))
}

// pendingUnroutedIx returns a still-pending card that is neither claimed nor held by a supervisor route.
func (s *Service) pendingUnroutedIx(id string) (proto.Interaction, bool) {
	if id == "" {
		return proto.Interaction{}, false
	}
	v, ok := s.fleet.cards.View(id)
	if !ok || !unroutedCard(v) {
		return proto.Interaction{}, false
	}
	return v.Ix(), true
}

// newestUnroutedTaskCard is the newest pending card of task t's agents not held by a supervisor route.
func (s *Service) newestUnroutedTaskCard(t Todo) (proto.Interaction, bool) {
	want := map[string]map[string]bool{}
	for _, a := range t.Agents {
		if a.ReleasedAt != nil {
			continue
		}
		if want[a.MachineID] == nil {
			want[a.MachineID] = map[string]bool{}
		}
		want[a.MachineID][a.SessionID] = true
	}
	var newest proto.Interaction
	found := false
	for _, v := range s.fleet.cards.Views() {
		if !want[v.MachineID()][v.SessionID()] || !unroutedCard(v) {
			continue
		}
		if ix := v.Ix(); !found || ix.CreatedAt.After(newest.CreatedAt) {
			newest, found = ix, true
		}
	}
	return newest, found
}

// refusedDirect: a direct try of msg into conversation to failed with err. A refusal for good is handled by msg's kind
func (s *Service) refusedDirect(ctx context.Context, machine, to string, msg relay.Message, err error) bool {
	return s.refusedDirectRelay(ctx, machine, to, &msg, err)
}

func (s *Service) refusedDirectRelay(ctx context.Context, machine, to string, msg *relay.Message, err error) bool {
	if !refusedForGood(err) {
		return false
	}
	stays, then := s.relayRefused(machine, to, msg, err)
	if then != nil {
		then(ctx)
	}
	return !stays
}

func stopUnconfirmedRelay(ctx context.Context, s *Service, to string, head relay.Message) bool {
	notice := relay.Message{From: to, Tool: relay.RefusedTool, OnceID: "relay-unconfirmed-" + relay.MessageID(to, head), At: s.relays.Now().UTC(),
		Text: i18n.T(s.lang(ctx), "assistant-conversations.relay_retry_stopped", i18n.Args{"excerpt": clip(oneLine(head.Text), 120)})}
	stopped := head
	stopped.RetryStopped = true
	return s.relays.EnqueueCancellation(ctx, to, head, stopped, notice)
}
