package assistant

import (
	"context"

	"github.com/nwverse/persona/server/internal/assistant/conversation/relay"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/relayfold/quoteverify"
	"github.com/nwverse/persona/server/internal/assistant/task/briefs"
)

// A lead receiving quoted owner words holds writable task_plan user_requested until the owner speaks there (#11699).
// ReserveHandover saves before dispatch, including doubt/restart; undo only clears a definitely untaken first try, and the mark persists after the lead role ends. Only task_plan reads it.
// Unquoted messages, answers, untried queues, non-leads and main are exempt; read-only/trusted kinds, orchestration and scheduled rounds still start. Delivered owner words stay verified; other report/follow-up turns retain trust only for a kind its started plan already ran, and new places wait for Start (#12953).

// handoverFor starts a quoted owner-word hand-over when main or a direction lead is either end; opening is for conversation_new before dispatch.
func (s *Service) handoverFor(ctx context.Context, from, to, toTitle string, quote *quoteverify.Request, opening ...bool) (string, func()) {
	if quote == nil || !s.isMain(ctx, from) && !s.isMain(ctx, to) && !s.supervisionRoleOf(ctx, from).IsLeader() && !s.supervisionRoleOf(ctx, to).IsLeader() {
		return "", func() {}
	}
	if len(opening) > 0 && opening[0] {
		return s.handovers.ForOpening(from, to, toTitle, quote.Conversation, quote.MessageID)
	}
	return s.handovers.For(from, to, toTitle, quote.Conversation, quote.MessageID)
}

// bindRelayBooks connects the settings-backed relay books lazily. currentStore reads the latest injected store,
// so tests and manager store swaps do not need to rebind them.
func (s *Service) bindRelayBooks() {
	logf := func(format string, args ...any) {
		if s.logf != nil {
			s.logf(format, args...)
		}
	}
	s.handovers.Bind(func() relayfold.HandoverStore { return s.currentStore() }, logf)
	s.quotes.Bind(func() relayfold.HandoverStore { return s.currentStore() }, logf)
}

// holdForHandover: message msg is about to be sent into conversation to (deliverRelay). When it is a hand-over of the
// owner's quoted words, still kept, and to is a direction's lead, the lead waits from now, saved before the send
// leaves. done takes the try's outcome: a try definitely not taken (sendNotTaken) takes back a mark this try set.
func (s *Service) holdForHandover(to string, msg relay.Message) (done func(err error)) {
	if msg.Handover == "" || !s.supervisionRoleOf(context.Background(), to).IsLeader() || !s.handovers.Kept(msg.Handover) {
		return func(error) {}
	}
	fresh, undo := s.relays.ReserveHandover(to)
	if fresh {
		s.logf("lead %s: a hand-over of the owner's words is sent; its writable plans wait for Start until the owner writes there", short(to))
	}
	return func(err error) {
		if err != nil && sendNotTaken(err) && undo() {
			s.logf("lead %s: the hand-over did not go in; its plans start as before", short(to))
		}
	}
}

func (s *Service) handoverWentInRoot(to string, msg relay.Message) {
	s.handovers.WentIn(to, msg.From, msg.Handover, msg.Answers, msg.At)
}

// noteHandedOver: message msg went into conversation to (relayDelivered). A hand-over that went into a lead marks it,
// also when its try was sent by a version that did not mark it before the send.
func (s *Service) noteHandedOver(to string, msg relay.Message) {
	if msg.Handover == "" || !s.supervisionRoleOf(context.Background(), to).IsLeader() {
		return
	}
	if e, ok := s.handovers.Entry(msg.Handover); !ok || e.To != to || e.State != relayfold.HandoverDelivered && e.State != relayfold.HandoverAnswered {
		return
	}
	s.relays.NoteHandover(to)
}

// handedWords: request r is the owner's message of a kept hand-over delivered into main or a direction's lead.
func (s *Service) handedWords(lead string, r *briefs.BriefRequest) bool {
	if (!s.isMain(context.Background(), lead) && !s.supervisionRoleOf(context.Background(), lead).IsLeader()) || r == nil || r.MessageID == "" {
		return false
	}
	return s.handovers.HandedWords(lead, r.Conversation, r.MessageID)
}
