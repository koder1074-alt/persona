package assistant

import (
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/codexq"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/screen"
)

var (
	errNativeQuestionUnavailable  = codexq.ErrUnavailable
	errCodexTerminalReview        = codexq.ErrTerminalReview
	errCodexAnswerQueued          = codexq.ErrQueued
	errCodexAnswerUnconfirmed     = codexq.ErrUnconfirmed
	errInvalidCodexQuestionAnswer = codexq.ErrInvalidAnswer
)

func (s *Service) persistNativeIntent(ctx context.Context, ix proto.Interaction, intent *db.CodexQuestionIntent) error {
	st, ok := s.store().(codexq.IntentStore)
	if !ok {
		return errNoTable
	}
	return codexq.PersistIntent(ctx, historyTimeout, st, ix, intent)
}

type nativeQuestionOutcome struct {
	p *pending
	codexq.Outcome
}

func (p *pending) interruptAuthorized() bool {
	return p.answerIntent != nil && p.answerIntent.InterruptAuthorized
}

func (p *pending) displayInteraction() proto.Interaction {
	canSkip := p.codex && p.nativeCanSkip || !p.codex && p.ix.CanCancel
	return codexq.DisplayInteraction(p.ix, p.answerDelivery, p.nativeTerminalOnly, p.nativeSourceUnknown, p.answerWaitReason, p.answerInterruptRequested, canSkip)
}

// codexCard is the manager's side of answering one Codex card (codexq.DeliveryHooks, codexq.LocalHooks): the card's
// pending entry p, the card ix as it was when the answer started, and the machine its codex.answer goes to.
type codexCard struct {
	s       *Service
	p       *pending
	ix      proto.Interaction
	machine string
}

func (s *Service) deliverCodexAnswer(ctx context.Context, p *pending, r proto.Resolution, by string) {
	ix := p.ix
	codexq.Deliver(ctx, ix, r, by, codexAnswerTimeout, p.answerInterrupt, p.answerRecheck, codexCard{s, p, ix, ix.MachineID})
}

func (c codexCard) IsCurrent() bool {
	return c.s.fleet.isCurrentCard(c.p)
}

func (c codexCard) Show() { c.s.showCodexAnswer(c.p) }

func (c codexCard) CallNode(ctx context.Context, params map[string]any) error {
	return c.s.nodeCall(ctx, c.machine, "codex.answer", params, nil)
}

func (c codexCard) SetWait(reason string) bool {
	var changed bool
	c.s.fleet.withLock(func() {
		changed = c.p.answerWaitReason != reason
		c.p.answerWaitReason = reason
	})
	return changed
}

func (c codexCard) LogWait(reason string) {
	c.s.logf("Codex answer waiting session=%s card=%s reason=%s", c.ix.SessionID, c.ix.ID, reason)
}

func (c codexCard) MarkFailure(ctx context.Context, code string) {
	c.s.fleet.withLock(func() {
		if !c.s.fleet.isCurrentCardLocked(c.p) {
			return
		}
		if c.p.answerIntent != nil && (code == screen.InputDraft || code == screen.DialogOpen) {
			if err := c.s.persistNativeIntent(ctx, c.ix, nil); err == nil {
				c.p.answerIntent = nil
			} else {
				code = proto.AnswerUnconfirmed
			}
		}
		c.p.answerDelivery = c.p.answerDelivery.AfterAttempt(code)
	})
}

func (c codexCard) Finish(res proto.Resolution, who, failure string) {
	c.s.finishCodexAnswer(c.p, res, who, failure)
}

func (s *Service) showCodexAnswer(p *pending) {
	if ix, ok := s.fleet.cardDisplayIfCurrent(p); ok {
		s.show(ix)
	}
}

func (s *Service) recordCodexEndLocked(ix proto.Interaction, at time.Time) {
	s.fleet.recordCodexEndLocked(ix, at)
}

// skipNativeCodexQuestionLocked retires the card on Persona. An async question is a message that Codex already
// acknowledged, and its reply transports accept only actual user input. Serialize the durable write with rollout
// reconciliation, so a scan cannot republish the same call while the owner is skipping it.
func (s *Service) skipNativeCodexQuestionLocked(ctx context.Context, p *pending, r proto.Resolution, by string) ([]*pending, error) {
	st := s.fleetStore()
	if st == nil {
		return nil, errNoTable
	}
	if err := codexq.PersistSkip(ctx, st, p.ix, r, by, historyTimeout); err != nil {
		return nil, err
	}
	now := time.Now()
	var olderCards []*pending
	for id, open := range s.fleet.interactions {
		if !open.codex || !open.ix.IsNativeCodexQuestion() || !codexq.SameNativeCall(open.ix, p.ix) {
			continue
		}
		s.fleet.removeCardByIDLocked(id, open)
		s.recordCodexEndLocked(open.ix, now)
		if open != p {
			olderCards = append(olderCards, open)
		}
	}
	return olderCards, nil
}

func (s *Service) finishCodexAnswer(p *pending, r proto.Resolution, by, failure string) {
	ix := p.ix
	if ix.IsNativeCodexQuestion() && failure == "" {
		told := redacted(ix, r)
		s.settleNativeQuestion(nativeQuestionOutcome{p: p, Outcome: codexq.Settled(endStatus(r), by, &told)})
		return
	}
	var status string
	var kept *proto.Resolution
	var ok bool
	s.fleet.withLock(func() {
		if !s.fleet.isCurrentCardLocked(p) {
			return
		}
		s.fleet.removeCardLocked(p)
		p.answerDelivery = p.answerDelivery.AfterAttempt(failure)
		status, kept = codexq.FinishState(failure, func() string { return endStatus(r) }, func() proto.Resolution { return redacted(ix, r) })
		if kept != nil {
			s.recordCodexEndLocked(ix, time.Now())
			p.answeredBy, p.answeredReason, p.answeredWith = r.AnsweredBy, r.Reason, r.Answers
		}
		ok = true
	})
	if !ok {
		return
	}
	if err := s.recordEndOccurrenceStrictBy(ix, status, by, kept); err != nil {
		s.logf("record Codex answer delivery: %v", err)
	}
	s.notifyCodexSettled(p, ix, status, by, kept)
}

func (s *Service) settleNativeQuestion(out nativeQuestionOutcome) {
	p, ix := out.p, out.p.ix
	var settled bool
	var err error
	s.fleet.withLock(func() {
		if !s.fleet.isCurrentCardLocked(p) || out.TurnAborted() && p.interruptAuthorized() {
			return
		}
		if err = s.recordEndOccurrenceStrictBy(ix, out.Status(), out.By(), out.Resolution()); err != nil {
			return
		}
		s.fleet.removeCardLocked(p)
		s.recordCodexEndLocked(ix, time.Now())
		p.answerDelivery = p.answerDelivery.AfterAttempt("")
		if res := out.Resolution(); res != nil {
			p.answeredBy, p.answeredReason, p.answeredWith = res.AnsweredBy, res.Reason, res.Answers
		}
		settled = true
	})
	if err != nil {
		s.logf("persist native question receipt: %v", err)
		return
	}
	if !settled {
		return
	}
	if out.Status() == "resolved" {
		s.notifyCodexSettled(p, ix, out.Status(), out.By(), out.Resolution())
		return
	}
	s.finished(p)
}

func (s *Service) notifyCodexSettled(p *pending, ix proto.Interaction, status, by string, res *proto.Resolution) {
	if res != nil {
		s.channelsEnded(ix, res)
	}
	s.finished(p)
	// Only the winning settlement owns the receipt. A native inventory update
	// may settle the card on the bus reader, so never wait for a node call here.
	if status == "resolved" && by == db.EndedByAssistant && !(ix.Kind == proto.IxPermission && res != nil && res.Allow != nil && *res.Allow) && res != nil && res.AnsweredBy == proto.AnsweredByAssistant && res.ReceiptMessage != "" {
		go s.deliverAttribution(context.Background(), ix, res.ReceiptMessage, nil)
	}
	if res != nil {
		s.interactionResolvedSoon(context.Background(), InteractionResolved{Interaction: ix, Resolution: *res, Status: status})
	}
}
