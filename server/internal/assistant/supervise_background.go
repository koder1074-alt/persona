package assistant

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/conversation/cardbook"
	"github.com/nwverse/persona/server/internal/assistant/conversation/relay"
	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistant/supervisequeue"
	"github.com/nwverse/persona/server/internal/assistant/supervisionrole"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// backgroundGrace is how long after its start a legacy background conversation counts as there without its machine
var backgroundGrace = 2 * time.Minute

// bgLostMigrateAttempts bounds resolve+migrate retries when ownership changes mid-migration; the last attempt forces Main.
const bgLostMigrateAttempts = 8
const handDispatchGenAttempts = 8

// backgroundOn preserves the legacy availability policy for internal cards and previously addressed notices.
func (s *Service) backgroundOn(cfg Settings) bool {
	return !s.noBackground && (cfg.MainSupervisesOwnTasks == nil || !*cfg.MainSupervisesOwnTasks)
}

// Unlike the legacy card fallback, ordinary follow-up requires an explicit opt-in.
func (s *Service) independentSupervision(cfg Settings) bool {
	return s.backgroundOn(cfg) && cfg.MainSupervisesOwnTasks != nil && cfg.IndependentSupervisionSince != nil && !cfg.IndependentSupervisionSince.IsZero()
}

func (v *Settings) selectMainSupervision(on bool, now time.Time) {
	v.IndependentSupervisionSince = settings.IndependentSince(v.MainSupervisesOwnTasks, v.IndependentSupervisionSince, on, now)
	v.MainSupervisesOwnTasks = &on
}

func (s *Service) mainSupervisesOwnTasks(ctx context.Context) bool {
	return !s.independentSupervision(s.settings(ctx))
}

// Independent follow-up keeps the ledger on Main. Failed starts have a terminal
// timestamp even though the supervisor still needs to inspect them.
func (s *Service) independentFollowup(cfg Settings, g supervisequeue.Signal) bool {
	if !s.independentSupervision(cfg) || cfg.Main == "" || g.Todo == "" || g.P0 || g.DecisionHandback() ||
		g.Breaker != nil || g.TaskResultID != "" || g.BgJob != nil || g.OriginOnly ||
		!supervisequeue.IndependentNotice(g.Kind, g.To, g.Recipient, cfg.Main, cfg.BackgroundSupervisor) {
		return false
	}
	t, ok := s.todoNow(g.Todo)
	if !ok || t.Cancelled() || t.Origin != cfg.Main || t.Supervision == nil || t.Supervision.Supervisor != cfg.Main ||
		t.Supervision.Assigned() || t.IsConcern() || t.DirectionID != "" || !t.CreatedAt.After(*cfg.IndependentSupervisionSince) {
		return false
	}
	if t.FailedStart() {
		return g.Kind == supervisequeue.SigFailed || g.Kind == supervisequeue.SigStuck
	}
	return t.DoneAt == nil && (t.PlanID != "" || len(t.Agents) != 0) && (g.Kind != supervisequeue.SigFailed || g.Remedying)
}

// Prepare outside the delivery locks. A shared cold start can migrate the old reviewer's
// queue and needs dedupMu itself. Recheck the task and the recipient again at dispatch.
func (s *Service) prepareIndependentReviewer(ctx context.Context) string {
	cfg := s.settings(ctx)
	if !s.independentSupervision(cfg) || cfg.Main == "" || cfg.MachineID == "" || supervisionModeOf(cfg) == supervisionModeOff {
		return ""
	}
	b := &s.supervise
	b.mu.Lock()
	pending := slices.Collect(maps.Values(b.pending))
	b.mu.Unlock()
	now := time.Now()
	for _, g := range pending {
		if g.NotBeforePending(now) || !supervisionSignalAllowed(supervisionModeOf(cfg), g) || !s.independentFollowup(cfg, g) {
			continue
		}
		// A slow launch can complete in the shared flight while the durable signal waits.
		probe, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		id, machine, ok := s.resolveBackgroundReviewer(probe, cfg.Main)
		if ok && id != cfg.Main && s.sameMachine(machine, cfg.MachineID) {
			return id
		}
		break
	}
	return ""
}

// Main retains ownership and the decision ladder even when it delegates routine review.
func (s *Service) ownSupervisor(cfg Settings) string {
	return cfg.Main
}

// isBackground: conversation id is the one kept as the background supervisor, on or off. It stays listed, is neither
func (s *Service) isBackground(ctx context.Context, id string) bool {
	if id == "" {
		return false
	}
	cfg := s.settings(ctx)
	return id != cfg.Main && cfg.BackgroundSupervisor == id
}

// backgroundSupervises: self is the legacy background supervisor and has durable evidence for task t. A pre-upgrade
func (s *Service) backgroundSupervises(ctx context.Context, self string, t Todo) bool {
	self = s.supervisionHoldKey(ctx, self) // an attested round fork uses its base's legacy evidence, never its own grant
	if t.Origin == "" || t.Supervision == nil || !s.isBackground(ctx, self) || s.isLeaderRef(t.Supervision.Supervisor) {
		return false
	}
	sup := t.Supervision.Supervisor
	if sup == self {
		return true
	}
	// A later transfer supersedes the grant from an earlier delivery.
	if t.Supervision.Assigned() {
		return false
	}
	if s.legacyBackgroundNotice(ctx, self, t.ID) {
		return true
	}
	// A leader conversation on a runtime without supervision_policy cannot be told anything (digestTarget): its tasks are this route's to review.
	return s.supervisionRoleOf(ctx, sup).IsLeader() && s.runtimeWithoutSupervisionPolicy(ctx, s.directionMachine(ctx, s.settings(ctx), sup), sup)
}

// legacyBackgroundNotice reports whether a real old notice reached this background conversation. The in-memory grant
func (s *Service) legacyBackgroundNotice(ctx context.Context, self, todoID string) bool {
	self = s.supervisionHoldKey(ctx, self)
	b := &s.supervise
	// deliverDigest publishes the grant after a visible send or queue admission, before sendDigest releases dedupMu.
	b.dedupMu.Lock()
	defer b.dedupMu.Unlock()
	b.mu.Lock()
	granted := relay.LegacyGrant(b.legacyBackground, self, todoID)
	b.mu.Unlock()
	if granted {
		return true
	}
	return s.relays.LegacyEvidence(ctx, self, todoID)
}

// noMainOriginFallback identifies only the new delivery fallback that must not become closeout evidence. conversation
func (s *Service) noMainOriginFallback(cfg Settings, conversation string, g supervisequeue.Signal) bool {
	if cfg.Main != "" || conversation != cfg.BackgroundSupervisor || g.Todo == "" {
		return false
	}
	t, ok := s.todoNow(g.Todo)
	return ok && t.Origin == conversation
}

// restoredLegacyBackgroundNotice says whether a structured queue entry is itself evidence of an old background route.
func (s *Service) restoredLegacyBackgroundNotice(cfg Settings, conversation string, g supervisequeue.Signal) bool {
	return g.Kind != supervisequeue.SigAgentSendReplies && g.Todo != "" && !g.OriginOnly && g.To == conversation && !s.noMainOriginFallback(cfg, conversation, g)
}

// rememberLegacyBackground records the tasks whose old notices were delivered or queued for this background
func (s *Service) rememberLegacyBackground(conversation string, list []supervisequeue.Signal) {
	keys := make([]string, 0, len(list))
	b := &s.supervise
	b.mu.Lock()
	b.init()
	for _, g := range list {
		if g.Todo != "" {
			key := relay.LegacyKey(conversation, g.Todo)
			b.legacyBackground[key] = true
			keys = append(keys, key)
		}
	}
	b.mu.Unlock()
	s.relays.RememberLegacy(context.Background(), keys)
}

// followUpWords tells the caller who follows a newly handed-out task: the caller when it supervises the task itself
func (s *Service) followUpWords(ctx context.Context, self, supervisor, task string) string {
	if s.independentFollowup(s.settings(ctx), supervisequeue.Signal{Todo: task, Kind: supervisequeue.SigReview}) {
		return "the background supervisor reviews this task and Main receives escalations"
	}
	if supervisor != "" && supervisor != self {
		return "the main conversation gets a supervision message (📋) when it needs review, and closes it with task_review"
	}
	return "you get a supervision message (📋) when it needs you, and close it with task_review"
}

// ensureBackground confirms the selected reviewer can start another round.
func (s *Service) ensureBackground(ctx context.Context) (id, gone string) {
	return s.background.CheckReviewer(func() (id, gone string) {
		cfg := s.settings(ctx)
		if !s.backgroundOn(cfg) || cfg.Main == "" || cfg.MachineID == "" {
			return "", ""
		}
		id = cfg.BackgroundSupervisor
		if id == "" || id == cfg.Main {
			return "", ""
		}
		if cfg.BackgroundSupervisorMachineID == cfg.MachineID && s.backgroundThere(ctx, cfg, id) {
			if why := s.backgroundOutgrown(ctx, cfg, id); why != "" {
				s.logf("supervise: the legacy background supervisor %s cannot start another clean round (%s); its unread work moves to main", short(id), why)
				return "", id
			}
			return id, ""
		}
		return "", id
	})
}

// backgroundLost takes queued work for gone/unstartable legacy background supervisor old back: known signals are
func (s *Service) backgroundLost(ctx context.Context, old, to, web string) []supervisequeue.Signal {
	return s.backgroundLostWithOpts(ctx, old, to, web, backgroundLostOpts{})
}

// backgroundLostCardsOnly is the evidence-only backstop form: CARD relays migrate, ordinary non-card relays (e.g.
// conversation_send) stay on the old queue for the base semantics instead of being swept. Its caller always
// re-pends the lost signals, so the durable outbox write is ordered before the queue clear.
func (s *Service) backgroundLostCardsOnly(ctx context.Context, old, to, web string) []supervisequeue.Signal {
	return s.backgroundLostWithOpts(ctx, old, to, web, backgroundLostOpts{cardsOnly: true, requeue: true})
}

type backgroundLostOpts struct { // requeue writes the durable outbox before clearing; allow filters that write
	cardsOnly bool
	requeue   bool
	allow     func(supervisequeue.Signal) bool
}

func (s *Service) backgroundLostWithOpts(ctx context.Context, old, to, web string, opts backgroundLostOpts) []supervisequeue.Signal {
	if old == "" || old == to {
		return nil
	}
	b := &s.supervise
	b.mu.Lock()
	lost := b.queued[old]
	b.setQueuedLocked(old, nil)
	for i := range lost {
		if lost[i].To == old && lost[i].Kind != supervisequeue.SigAgentSendReplies {
			// The sent key is recipient-specific for supervisequeue.SigAsk (id() embeds To): delete the mark under the ORIGINAL
			// recipient before clearing To, or the old key survives and rejects the retry.
			if b.sent[lost[i].ID()] == lost[i].Key {
				delete(b.sent, lost[i].ID())
			}
			lost[i].To = "" // regather for main; never route unread work back to the retired conversation
		}
	}
	b.mu.Unlock()
	title := "" // the name of to, for a hand-over of the owner's words that moves there (relayfold/handover.go)
	if to != "" {
		title = short(to)
		if cfg := s.settings(ctx); cfg.MachineID != "" {
			if c, ok := s.session(ctx, cfg.MachineID, to); ok {
				title = s.conversationDisplayName(ctx, c, cfg)
			}
		}
	}
	// Its queue is held back until the messages have moved. The drain owns the head.
	seen, relayReady := s.relays.VacateBackground(ctx, old, func(card string) (time.Time, bool) {
		v, ok := s.fleet.cards.View(card)
		if !ok {
			return time.Time{}, false
		}
		return v.Ix().CreatedAt, true
	})
	lost = supervisequeue.Excluding(lost, seen.Sent, supervisequeue.Signal.Identity)
	var sendingStay cardbook.Stay // the stay the head being sent is bound to; the zero one is no card's
	if seen.Sending {
		sendingStay = cardStayOf(seen.Head)
	}
	if relayReady {
		persistLost := lost // write allowed signals before clearing; failure keeps the old queue
		if opts.allow != nil {
			persistLost = slices.DeleteFunc(slices.Clone(lost), func(g supervisequeue.Signal) bool { return !opts.allow(g) })
		}
		if opts.requeue && len(persistLost) > 0 && !s.relays.RegatherLost(context.Background(), persistLost) {
			s.relays.CancelVacate(old)
			if len(lost) > 0 {
				_ = s.forgetSupervision(ctx, lost, web)
			}
			return lost
		}
		// Repoint routes before publishing relays to `to`; the exact deferred occurrence is excluded, and a zero descriptor excludes nothing.
		s.syncGoneBackgroundCardRoutes(old, to, sendingStay)
		mainMachine := s.canonical(s.settings(ctx).mainRouteMachine())
		// Current ownership is resolved again without a lock (a card can gain a supervised task, or a transfer can move it),
		// and a change of it meanwhile has the resolution made once more.
		for attempt := 0; attempt < bgLostMigrateAttempts; attempt++ {
			gen := s.fleet.cards.Ownership()
			move := &backgroundMove{s: s, ctx: ctx, old: old, to: to, title: title, mainMachine: mainMachine, cards: seen.Cards, headStay: sendingStay,
				gen: gen, last: attempt == bgLostMigrateAttempts-1, dests: s.goneCardDestinations(ctx, to, old, seen.Cards)}
			if goneDestResolvedHook != nil {
				goneDestResolvedHook()
			}
			s.handovers.Mu.Lock() // before the relay lock (handoverBook): hand-overs change before the queue saves
			settled := s.relays.ClearBackground(old, to, seen, opts.cardsOnly, len(lost) > 0, move)
			s.handovers.Mu.Unlock()
			if !settled {
				continue
			}
			// A card whose only independent reviewer is its own session is fail-closed: close it unanswered rather than
			// self-approve. Done off the relay/handover locks. Pin the close to the blocked occurrence: a same-ID
			// newer occurrence must survive.
			for cardID, createdAt := range move.blocked {
				ix, ok := s.pendingIx(cardID)
				if !ok {
					continue
				}
				if createdAt.IsZero() || !ix.CreatedAt.Equal(createdAt) {
					continue // zero identity or a same-ID newer occurrence: never close the current card
				}
				_ = s.resolveRememberedOccurrence(ix, proto.Resolution{Dismiss: true, Reason: "internal_reviewer_unavailable"})
			}
			if move.moved > 0 {
				s.logf("supervise: %d message(s) queued for the background supervisor %s, which is gone, wait for %s now", move.moved, short(old), short(to))
				if cfg := s.settings(ctx); cfg.MachineID != "" {
					if c, ok := s.session(ctx, cfg.MachineID, to); ok {
						s.drainRelays(cfg.MachineID, []proto.Session{c})
					}
					for dst, machine := range move.drains {
						if c, ok := s.session(ctx, machine, dst); ok {
							s.drainRelays(machine, []proto.Session{c})
						}
					}
				}
				s.publish(ctx)
			}
			break
		}
	}
	if len(lost) > 0 {
		s.logf("supervise: %d signal(s) queued for the background supervisor %s, which is gone, are told again", len(lost), short(old))
		s.forgetSupervision(ctx, lost, web)
	}
	return lost
}

// backgroundMove takes the cards of the messages that waited for a background supervisor that is gone to who reviews them
// now (relay.Relocation).
type backgroundMove struct {
	s              *Service
	ctx            context.Context
	old, to, title string
	mainMachine    string
	cards          []string
	headStay       cardbook.Stay // the card of the message that was on its way when the queue was held back
	gen            uint64        // the cards' ownership dests was resolved against
	last           bool          // no further attempt follows
	dests          map[string]goneDest
	now            uint64 // that ownership when the move is made
	moved          int
	drains         map[string]string    // other conversations that got a message, and their computers
	blocked        map[string]time.Time // cards with no independent reviewer, by the occurrence to close unanswered
}

func (m *backgroundMove) Ready() bool {
	m.now = m.s.fleet.cards.Ownership()
	if m.now == m.gen {
		return true
	}
	if !m.last {
		return false
	}
	m.dests = map[string]goneDest{} // bounded retries exhausted: never trust the stale resolution, force to
	for _, c := range m.cards {
		d := goneDest{to: m.to, machine: m.mainMachine}
		if ix, ok := m.s.pendingIx(c); ok && ix.SessionID == m.to {
			d = goneDest{blocked: true}
		}
		m.dests[c] = d
	}
	return true
}

func (m *backgroundMove) HandedOver(ids []string) { m.s.handovers.MovedLocked(ids, m.to, m.title) }

// Move: a card moves with its message in the same step. A route that somebody else moved meanwhile stays, and the message
// with it: the next pass tries again against the ownership of then.
func (m *backgroundMove) Move(msg relay.Message) (to string, stays bool) {
	d, ok := m.dests[msg.Card]
	if !ok {
		d = goneDest{to: m.to, machine: m.mainMachine}
	}
	d = goneDestEffective(m.old, m.to, m.mainMachine, d) // never back to the queue that is given up
	if d.blocked {
		m.block(msg.Card, msg)
		return "", false // fail closed: never queue a card back to its own session
	}
	if msg.Card != "" && !m.s.fleet.cards.FollowMessage(m.old, cardStayOf(msg), cardbook.NewReviewer(d.to, d.machine, d.todo), m.now, m.to) {
		return "", true
	}
	m.moved++
	if d.to != m.to {
		if m.drains == nil {
			m.drains = map[string]string{}
		}
		m.drains[d.to] = d.machine
	}
	return d.to, false
}

// block notes the card of msg to be closed, if that very occurrence, and no newer one of the same id, is still with old.
func (m *backgroundMove) block(card string, msg relay.Message) {
	if !m.s.fleet.cards.StaysWith(m.old, cardStayOf(msg)) {
		return
	}
	if m.blocked == nil {
		m.blocked = map[string]time.Time{}
	}
	m.blocked[card] = msg.CardCreatedAt.UTC()
}

func (m *backgroundMove) Stay(head relay.Message) {
	if goneDestEffective(m.old, m.to, m.mainMachine, m.dests[head.Card]).blocked {
		m.block(head.Card, head)
	}
}

// Emptied: the routes were repointed without the card that was on its way. When its message no longer is, the card goes now.
func (m *backgroundMove) Emptied(head, first relay.Message) {
	d := goneDestEffective(m.old, m.to, m.mainMachine, m.dests[head.Card])
	if !d.blocked {
		m.s.fleet.cards.Repoint(m.old, m.headStay, cardbook.NewReviewer(d.to, d.machine, ""), m.s.settings(m.ctx).Main, m.now)
	} else if head.Card != "" {
		m.block(head.Card, first)
	}
}

// backgroundStranded, from the watch loop: a message still queued for a legacy background supervisor that is gone would
func (s *Service) backgroundStranded(ctx context.Context) {
	cfg := s.settings(ctx)
	// Backstop for a replaced background id the start hook did not migrate (restart with a new cfg): reconcile any
	s.reconcileStaleBackgroundRungs(ctx, cfg)
	id := cfg.BackgroundSupervisor
	if id == "" || id == cfg.Main {
		return
	}
	b := &s.supervise
	b.mu.Lock()
	waiting := len(b.queued[id]) > 0
	b.mu.Unlock()
	if !waiting && s.relays.QueueCount(id) == 0 || cfg.BackgroundSupervisorMachineID == cfg.MachineID && s.backgroundThere(ctx, cfg, id) {
		return
	}
	b.dedupMu.Lock()
	defer b.dedupMu.Unlock()
	mode := s.supervisionMode(ctx)
	allowed := func(g supervisequeue.Signal) bool { return supervisionSignalAllowed(mode, g) }
	lost := s.backgroundLostWithOpts(ctx, id, cfg.Main, s.webBase(ctx), backgroundLostOpts{requeue: true, allow: allowed})
	lost = slices.DeleteFunc(lost, func(g supervisequeue.Signal) bool { return !allowed(g) })
	if len(lost) == 0 {
		return
	}
	s.requeueBackgroundLostSignals(lost)
}

// requeueBackgroundLostSignals restores signals returned by backgroundLost into the pending outbox and re-arms the
// digest, clearing stale sent records so a replaced/retired background's queued supervise signals are told again
// instead of dropped. Caller holds supervise.dedupMu (the same boundary backgroundStranded uses).
func (s *Service) requeueBackgroundLostSignals(lost []supervisequeue.Signal) {
	if len(lost) == 0 {
		return
	}
	b := &s.supervise
	b.mu.Lock()
	defer b.mu.Unlock()
	b.init()
	for _, g := range lost {
		if b.sent[g.ID()] == g.Key {
			delete(b.sent, g.ID())
		}
		if cur, newer := b.pending[g.ID()]; newer {
			g = cur.Over(g)
		}
		b.pending[g.ID()] = g
	}
	live := make([]supervisequeue.Signal, len(lost))
	for i, g := range lost {
		live[i] = b.pending[g.ID()]
	}
	// b.mu is held across the save and the timer: retryDigestLocked mutates b.timer under it, as backgroundStranded did. A
	// fresher durable wake under the same key is never overwritten.
	s.relays.RegatherLost(context.Background(), live)
	s.retryDigestLocked(s.superviseTimings().urgent)
}

// backgroundThere: background supervisor id is still a conversation of the assistant's machine. One started within
func (s *Service) backgroundThere(ctx context.Context, cfg Settings, id string) bool {
	if s.backgroundFresh(cfg, id) {
		return true
	}
	var res struct {
		Session proto.Session `json:"session"`
		OK      bool          `json:"ok"`
	}
	if err := s.call(ctx, cfg.MachineID, DeviceSessionGet, map[string]any{"session_id": id}, &res); err != nil {
		return true
	}
	if res.OK {
		return res.Session.Assistant && !runtimeSessionLacksSupervisionPolicy(res.Session) && !s.backgroundSignedOut(cfg, res.Session)
	}
	if d, ok := s.device(ctx, cfg.MachineID); !ok || !d.Online || !d.Reachable {
		return true
	}
	list, err := s.sessions(ctx, cfg.MachineID)
	if err != nil {
		return true
	}
	listed := false // the node listed since this manager started: an assistant conversation is in its list
	for _, c := range list {
		if c.SessionID == id {
			return c.Assistant && !runtimeSessionLacksSupervisionPolicy(c) && !s.backgroundSignedOut(cfg, c)
		}
		listed = listed || c.Assistant
	}
	return !listed
}
func (s *Service) isPlaceholderBackground(machine string, c proto.Session) bool {
	if c.LogicalPlaceholder || (c.Status == proto.StatusOffline && s.logicalHistory().IsLogicalOfflineRow(c)) {
		return true
	}
	if ns, ok := s.nodeSession(machine, c.SessionID); ok && ns.LogicalPlaceholder {
		return true
	}
	return false
}
func (s *Service) backgroundSessionEligible(cfg Settings, c proto.Session) bool {
	return c.Assistant && !c.IsDeleted() && !c.Archived && !c.LogicalPlaceholder && c.ReadOnlyReason == "" && !runtimeSessionLacksSupervisionPolicy(c) && !s.backgroundSignedOut(cfg, c)
}

// ownershipReviewProbeHook is a test barrier at the start of the reviewer reachability probe; it blocks while the
// caller verifies the background book is not locked across the potentially slow health check.
var ownershipReviewProbeHook func()

// backgroundReviewerAvailable reports whether configured background supervisor id is currently reachable and
func (s *Service) backgroundReviewerAvailable(ctx context.Context, cfg Settings, id string) bool {
	if ownershipReviewProbeHook != nil {
		ownershipReviewProbeHook()
	}
	if id == "" || id == cfg.Main || s.archive().Has(id) {
		return false
	}
	if !s.backgroundOn(cfg) || slices.Contains(s.background.RetiredIDs(), id) {
		return false
	}
	home := s.canonical(cfg.MachineID)
	bgMachine := s.canonical(cmp.Or(cfg.BackgroundSupervisorMachineID, cfg.MachineID))
	if bgMachine == "" {
		return false
	}
	onHome := home == "" || bgMachine == home
	if !onHome && s.independentSupervision(cfg) {
		return false
	}
	if s.backgroundFresh(cfg, id) && onHome {
		return true
	}
	if d, ok := s.device(ctx, bgMachine); ok {
		if !d.Online || !d.Reachable {
			return false
		}
	} else if !onHome {
		return false
	}
	var res struct {
		Session proto.Session `json:"session"`
		OK      bool          `json:"ok"`
	}
	if err := s.call(ctx, bgMachine, DeviceSessionGet, map[string]any{"session_id": id}, &res); err != nil {
		if errors.Is(err, ErrNoDevice) || !onHome {
			return false
		}
		return true
	}
	if res.OK && !s.isPlaceholderBackground(bgMachine, res.Session) {
		return s.backgroundSessionEligible(cfg, res.Session)
	}
	list, err := s.sessions(ctx, bgMachine)
	if err != nil {
		return onHome
	}
	listed := false // the node listed since this manager started: a real assistant conversation is in its list
	for _, c := range list {
		if c.SessionID == id {
			if s.isPlaceholderBackground(bgMachine, c) {
				continue
			}
			return s.backgroundSessionEligible(cfg, c)
		}
		listed = listed || (c.Assistant && !s.isPlaceholderBackground(bgMachine, c))
	}
	return onHome && !listed
}

// backgroundSignedOut: background supervisor c, started before this manager, ended its last turn "Not logged in". It was
func (s *Service) backgroundSignedOut(cfg Settings, c proto.Session) bool {
	at := cfg.BackgroundSupervisorAt
	return models.SignedOut(c) && c.SessionID == cfg.BackgroundSupervisor && at != nil && at.Before(s.born)
}

// backgroundFresh: conversation id is the background supervisor, started within backgroundGrace.
func (s *Service) backgroundFresh(cfg Settings, id string) bool {
	at := cfg.BackgroundSupervisorAt
	return id != "" && id == cfg.BackgroundSupervisor && at != nil && time.Since(*at) < backgroundGrace
}

// startBackground starts an explicitly requested background supervisor on the assistant's machine with what it is for
func (s *Service) startBackground(ctx context.Context) (string, error) {
	sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 100*time.Second)
	defer cancel()
	sctx = context.WithValue(sctx, supervisionStartup{}, supervisionrole.RoleBackground())
	c, err := s.startConversation(sctx, startParams{Text: prompts.RenderSupervisorStart(prompts.SupervisorStart{Owner: s.owner(ctx)}), Purpose: models.PurposeSupervise, Origin: conversationhistory.OriginTask, Source: &proto.MessageSource{Kind: proto.SourceSupervision}})
	if err != nil {
		return "", err
	}
	s.holdPushesForLease(sctx, c.SessionID, supervisionHold{Machine: c.MachineID, receipt: supervisequeue.Legacy(c.SessionID)})
	now := time.Now().UTC()
	s.availStartedBy(c.MachineID, c.SessionID, proto.SourceSupervision, now) // its first round, as every later one (availability.go)
	if _, err := s.updateSettings(sctx, func(v *Settings) error {
		v.BackgroundSupervisor, v.BackgroundSupervisorMachineID, v.BackgroundSupervisorAt = c.SessionID, c.MachineID, &now
		v.BackgroundSupervisorAnnounced = false
		return nil
	}); err != nil {
		return "", err
	}
	s.titleSet(c.MachineID, c.SessionID, i18n.T(s.lang(ctx), "assistant-conversations.background_supervisor"), titleByAssistant)
	s.logf("supervise: started the background supervisor %s on %s", short(c.SessionID), c.MachineID)
	s.settingsChanged(sctx)
	return c.SessionID, nil
}

// backgroundNeeded: one of the signals list explicitly targets the configured legacy background, unread legacy work
func (s *Service) backgroundNeeded(ctx context.Context, cfg Settings, list []supervisequeue.Signal) bool {
	const probe = "\x00background"
	legacy := cfg.BackgroundSupervisor
	if legacy != "" && legacy != cfg.Main {
		b := &s.supervise
		b.mu.Lock()
		waiting := len(b.queued[legacy]) > 0
		b.mu.Unlock()
		if waiting || s.relays.QueueCount(legacy) > 0 {
			return true
		}
	}
	cfg.BackgroundSupervisor, cfg.BackgroundSupervisorMachineID = probe, cfg.MachineID
	for _, g := range list {
		if g.Kind == supervisequeue.SigAgentSendReplies {
			continue
		}
		if legacy != "" && legacy != cfg.Main && g.To == legacy {
			return true
		}
		if _, handled, _ := s.leaderRoute(g); !handled && s.digestTarget(ctx, cfg, g) == probe {
			return true
		}
	}
	return false
}

// backgroundAnnounceReceipt names the announcement among assistant.context's receipts (ContextResult.Receipts): the
const backgroundAnnounceReceipt = "background_supervisor"

// announceBackground: the main conversation is told that the background supervisor follows up its tasks (a default
func (s *Service) announceBackground(ctx context.Context) string {
	cfg := s.settings(ctx)
	id := cfg.BackgroundSupervisor
	if !s.independentSupervision(cfg) || id == cfg.Main || cfg.BackgroundSupervisorAnnounced {
		return ""
	}
	return id
}

// announcedBackground takes the announcement's receipt out of ack, what the node confirms of a message delivered to
func (s *Service) announcedBackground(ctx context.Context, conversation string, ack []assistantwire.ViewErrorReceipt) []assistantwire.ViewErrorReceipt {
	rest := ack[:0:0]
	for _, r := range ack {
		if r.ItemID != backgroundAnnounceReceipt {
			rest = append(rest, r)
			continue
		}
		cfg := s.settings(ctx)
		if conversation != cfg.Main || r.Digest == "" || r.Digest != cfg.BackgroundSupervisor || cfg.BackgroundSupervisorAnnounced {
			continue
		}
		if _, err := s.updateSettings(ctx, func(v *Settings) error { v.BackgroundSupervisorAnnounced = true; return nil }); err != nil {
			s.logf("supervise: note the background supervisor's announcement: %v; it is said again", err)
		}
	}
	return rest
}
