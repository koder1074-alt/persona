// Hand-over records for quoted owner words passed between a direction's leads
// (#11699). The book owns its settings persistence and transition order; the
// assistant root keeps the relay queue and decides which conversations are
// leads. Wire fields stay exported on the unexported record behind Handover so
// the settings JSON and the root's existing test fixtures do not change shape.
//
//persona:layer library
package relayfold

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
)

const (
	HandoversKey         = "assistant.handovers"
	HandoverMemory       = 14 * 24 * time.Hour
	HandoversKept        = 64
	HandoverQueued       = "queued"
	HandoverDelivered    = "delivered"
	HandoverAnswered     = "answered"
	HandoverNotDelivered = "not_delivered"
	HandoverGone         = "gone"
	// HandoverStartUncertain marks a conversation_new whose preassigned start may have run. Unlike a relay-queue
	// queued row, it has no queue record from which HandoverMarks could learn that delivery is in doubt.
	HandoverStartUncertain = "start_uncertain"
)

// handoverMoves are the states a hand-over comes to each state from ("": a send not accepted yet). Nothing else moves
// it, so a state is never undone, and an answer needs a hand-over that went in.
var handoverMoves = map[string][]string{
	HandoverQueued:       {""},
	HandoverDelivered:    {"", HandoverQueued},
	HandoverAnswered:     {HandoverDelivered},
	HandoverNotDelivered: {HandoverQueued},
}

// handover is one hand-over of the owner's words.
type handover struct {
	ID      string `json:"id"`
	From    string `json:"from"`
	To      string `json:"to"`
	ToTitle string `json:"to_title"`
	// opening is a conversation_new attempt that may answer before its start RPC returns. It lives only in Pending.
	opening bool
	// Conversation and MessageID: where the owner wrote the words (the quote's; for a part of a message, that message).
	Conversation string    `json:"conversation"`
	MessageID    string    `json:"message_id"`
	State        string    `json:"state"`
	Code         string    `json:"code,omitempty"`
	At           time.Time `json:"at"`
	ChangedAt    time.Time `json:"changed_at"`
	AnswerAt     time.Time `json:"answer_at,omitzero"`
	ResentAt     time.Time `json:"resent_at,omitzero"`
}

// Handover is the persisted record. Its fields are the settings wire format.
type Handover = handover

// HandoverStore is the settings half of the assistant Store.
type HandoverStore interface {
	Setting(ctx context.Context, key string, out any) (bool, error)
	PutSetting(ctx context.Context, key string, v any) error
}

// handoverBook holds the hand-overs. Mu is taken before the relay lock, never after it. M and Pending are exported
// only for the root's white-box tests, which age and inspect records directly; production goes through the methods.
type handoverBook struct {
	Mu      sync.Mutex
	Loaded  bool
	M       map[string]Handover
	Pending map[string]Handover
	// Replying: by hand-over, when a reply being sent now named it, in memory.
	Replying   map[string]time.Time
	replySeq   uint64
	replyClaim map[string]uint64
	// openingBaselines keeps legacy-node identity evidence out of the comparable, persisted Handover record.
	openingBaselines map[string]openingBaseline

	deps atomic.Pointer[bookDeps]
}

type openingBaseline struct {
	existing  map[string]struct{}
	known     bool
	uncertain bool
}

// bookDeps is immutable after publication; store itself reads the Service's current store on every load.
type bookDeps struct {
	store func() HandoverStore
	logf  func(string, ...any)
}

// HandoverBook is the root service's value type; the alias keeps its name out of the exported-record ratchet.
type HandoverBook = handoverBook

// Bind supplies lazily-read settings and logging. The store function is called on every load, so test store swaps
// and manager store replacement take effect without rebinding.
func (b *HandoverBook) Bind(store func() HandoverStore, logf func(string, ...any)) {
	if b.deps.Load() == nil {
		b.deps.CompareAndSwap(nil, &bookDeps{store: store, logf: logf})
	}
}

func (b *HandoverBook) log(format string, args ...any) {
	d := b.deps.Load()
	if d != nil && d.logf != nil {
		d.logf(format, args...)
	}
}

func (b *HandoverBook) settings() HandoverStore {
	d := b.deps.Load()
	if d == nil || d.store == nil {
		return nil
	}
	return d.store()
}

func shortID(id string) string {
	if len(id) > 8 {
		return id[:8]
	}
	return id
}

func (b *HandoverBook) LoadLocked(ctx context.Context) bool {
	if b.Loaded {
		return true
	}
	m := map[string]Handover{}
	if st := b.settings(); st != nil {
		if _, err := st.Setting(ctx, HandoversKey, &m); err != nil {
			b.log("load hand-overs: %v", err)
			return false
		}
	}
	if m == nil {
		m = map[string]Handover{}
	}
	b.M, b.Loaded = m, true
	return true
}

// SaveLocked forgets entries older than HandoverMemory and, past HandoversKept, the oldest, then saves the rest.
func (b *HandoverBook) SaveLocked(now time.Time) {
	ids := make([]string, 0, len(b.M))
	for id, e := range b.M {
		if now.Sub(e.At) > HandoverMemory {
			delete(b.M, id)
			continue
		}
		ids = append(ids, id)
	}
	if len(ids) > HandoversKept {
		slices.SortFunc(ids, func(x, y string) int { return b.M[x].At.Compare(b.M[y].At) })
		for _, id := range ids[:len(ids)-HandoversKept] {
			delete(b.M, id)
		}
	}
	st := b.settings()
	if st == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := st.PutSetting(ctx, HandoversKey, b.M); err != nil {
		b.log("save hand-overs: %v", err)
	}
}

// For starts a hand-over of the quoted owner words from to's conversation. It becomes an entry only once the send is
// accepted; the returned forget drops it when the send was refused before that.
func (b *HandoverBook) For(from, to, toTitle, conversation, messageID string) (string, func()) {
	return b.forAttempt(from, to, toTitle, conversation, messageID, false)
}

// ForOpening starts a conversation_new attempt whose recipient may answer before the start RPC returns.
func (b *HandoverBook) ForOpening(from, to, toTitle, conversation, messageID string) (string, func()) {
	b.Mu.Lock()
	b.pruneExpiredOpeningsLocked(time.Now().UTC())
	b.Mu.Unlock()
	return b.forAttempt(from, to, toTitle, conversation, messageID, true)
}

func (b *HandoverBook) forAttempt(from, to, toTitle, conversation, messageID string, opening bool) (string, func()) {
	now := time.Now().UTC()
	e := Handover{ID: "handover_" + randomID(8), From: from, To: to, ToTitle: toTitle,
		Conversation: conversation, MessageID: messageID, At: now, ChangedAt: now, opening: opening}
	b.Mu.Lock()
	if b.Pending == nil {
		b.Pending = map[string]Handover{}
	}
	b.Pending[e.ID] = e
	b.Mu.Unlock()
	return e.ID, func() {
		b.Mu.Lock()
		delete(b.Pending, e.ID)
		delete(b.openingBaselines, e.ID)
		b.Mu.Unlock()
	}
}

// BindOpening records the actual recipient of a start that is still pending.
func (b *HandoverBook) BindOpening(id, to, title string) {
	if id == "" || to == "" {
		return
	}
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if e, ok := b.Pending[id]; ok {
		e.To = to
		if title != "" {
			e.ToTitle = title
		}
		b.Pending[id] = e
	}
}

// NoteOpeningSessions records the complete session list before a legacy-node start. Incomplete or unreadable lists
// stay nil so uniqueness of the start alone cannot identify an early sender.
func (b *HandoverBook) NoteOpeningSessions(id string, sessions []proto.Session, complete bool) {
	if id == "" {
		return
	}
	var existing map[string]struct{}
	if complete {
		existing = make(map[string]struct{}, len(sessions))
		for _, session := range sessions {
			existing[session.SessionID] = struct{}{}
		}
	}
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if e, ok := b.Pending[id]; ok && e.opening {
		if b.openingBaselines == nil {
			b.openingBaselines = map[string]openingBaseline{}
		}
		b.openingBaselines[id] = openingBaseline{existing: existing, known: true}
	}
}

// KeepLegacyUncertain retains an unresolved old-node start whose outcome is unknown. Its complete baseline is the
// only evidence that a later sender may be the child; no recipient ID is guessed at settlement time.
func (b *HandoverBook) KeepLegacyUncertain(id string) bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	e, ok := b.Pending[id]
	if !ok || !e.opening {
		return false
	}
	if e.To != "" {
		now := time.Now().UTC()
		promoted := false
		if b.LoadLocked(context.Background()) {
			if b.ChangeLocked(id, now, func(e *Handover, now time.Time) bool {
				return b.Move(e, HandoverQueued, HandoverStartUncertain, now)
			}) {
				b.SaveLocked(now)
				promoted = true
			}
		}
		if !promoted {
			if b.openingBaselines == nil {
				b.openingBaselines = map[string]openingBaseline{}
			}
			baseline := b.openingBaselines[id]
			baseline.uncertain = true
			b.openingBaselines[id] = baseline
		}
		return true
	}
	baseline, checked := b.openingBaselines[id]
	if !checked || !baseline.known || baseline.existing == nil {
		return false
	}
	baseline.uncertain = true
	b.openingBaselines[id] = baseline
	return true
}

// pruneExpiredOpeningsLocked drops unresolved or unsettled opening entries past HandoverMemory.
func (b *HandoverBook) pruneExpiredOpeningsLocked(now time.Time) {
	for id, e := range b.Pending {
		if e.opening && now.Sub(e.At) > HandoverMemory {
			delete(b.Pending, id)
			delete(b.openingBaselines, id)
		}
	}
}

// LegacyUncertain reports whether id is a retained uncertain old-node opening.
func (b *HandoverBook) LegacyUncertain(id string) bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	return b.openingBaselines[id].uncertain
}

// OpeningPending reports whether an exact in-flight start still owns this unresolved opening.
func (b *HandoverBook) OpeningPending(id string) bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	e, ok := b.Pending[id]
	return ok && e.opening
}

// DropLegacyUncertain removes an unresolved recovery attempt when a later ambiguous start makes identity unsafe.
// Persisted, already-bound uncertain handovers remain valid and are not deleted.
func (b *HandoverBook) DropLegacyUncertain(asker string) {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	for id, e := range b.Pending {
		if e.opening && e.From == asker && e.To == "" && b.openingBaselines[id].uncertain {
			delete(b.Pending, id)
			delete(b.openingBaselines, id)
		}
	}
}

// claimedByOtherLocked reports whether actual is already claimed by another pending or persisted handover.
// Caller holds b.Mu and has loaded b.M.
func (b *HandoverBook) claimedByOtherLocked(id, actual string) bool {
	for otherID, other := range b.Pending {
		if otherID != id && other.To == actual {
			return true
		}
	}
	for otherID, other := range b.M {
		if otherID != id && other.To == actual {
			return true
		}
	}
	return false
}

// isLegacyAssistantCandidate reports whether row can be a newly spawned top-level assistant conversation.
func isLegacyAssistantCandidate(row proto.Session) bool {
	return row.SessionID != "" &&
		row.Assistant &&
		row.PaneID == "" &&
		!row.Archived &&
		!row.LogicalPlaceholder &&
		!row.IsDeleted() &&
		!row.HiddenByDirectory() &&
		!row.IsAgentIntroduced() &&
		!row.IsAssistantSubagent() &&
		row.Origin != "meeting"
}

// LegacyUncertainAsker returns the unique asker with a retained opening that this sender may answer.
func (b *HandoverBook) LegacyUncertainAsker(target, actual string) string {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if !b.LoadLocked(context.Background()) {
		return ""
	}
	b.pruneExpiredOpeningsLocked(time.Now().UTC())
	asker := ""
	for id, e := range b.Pending {
		if e.opening && e.From == target && e.To == "" && b.openingBaselines[id].uncertain {
			if _, existed := b.openingBaselines[id].existing[actual]; !existed && !b.claimedByOtherLocked(id, actual) {
				if asker != "" && asker != e.From {
					return ""
				}
				asker = e.From
			}
		}
	}
	return asker
}

// ResolveOpening binds one unresolved opening from asker to actual when the start catalog uniquely identifies it.
func (b *HandoverBook) ResolveOpening(asker, actual string, exclude ...func(string) bool) {
	b.resolveOpening(asker, actual, "", exclude...)
}

// ResolveOpeningID resolves the exact opening associated with the current spawned start.
func (b *HandoverBook) ResolveOpeningID(id, asker, actual string, exclude ...func(string) bool) {
	b.resolveOpening(asker, actual, id, exclude...)
}

func (b *HandoverBook) resolveOpening(asker, actual, onlyID string, exclude ...func(string) bool) {
	if asker == "" || actual == "" {
		return
	}
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if !b.LoadLocked(context.Background()) {
		return
	}
	b.pruneExpiredOpeningsLocked(time.Now().UTC())
	openings := 0
	for _, e := range b.Pending {
		if e.opening && e.From == asker {
			openings++
		}
	}
	if openings != 1 {
		return
	}
	var found string
	for id, e := range b.Pending {
		if !e.opening || e.From != asker || e.To != "" || onlyID != "" && id != onlyID {
			continue
		}
		baseline, checked := b.openingBaselines[id]
		if !checked || !baseline.known || baseline.existing == nil {
			continue
		}
		if _, existed := baseline.existing[actual]; existed {
			continue
		}
		if len(exclude) > 0 && exclude[0] != nil && exclude[0](actual) {
			continue
		}
		if b.claimedByOtherLocked(id, actual) {
			continue
		}
		found = id
	}
	if e, ok := b.Pending[found]; ok {
		e.To = actual
		b.Pending[found] = e
	}
}

// SettleOpening completes a start with its actual recipient, or retains an uncertain preassigned start as queued.
// It returns false when persistence failed and the opening remains bound in Pending so the caller must not forget it.
func (b *HandoverBook) SettleOpening(id, promised, actual, title string, uncertain bool) bool {
	if id == "" {
		return true
	}
	if actual != "" {
		b.BindOpening(id, actual, title)
		if b.Set(id, HandoverDelivered, "", nil) {
			return true
		}
		return !b.OpeningPending(id)
	}
	if promised != "" && uncertain {
		b.BindOpening(id, promised, title)
		if b.Set(id, HandoverQueued, HandoverStartUncertain, nil) {
			return true
		}
		return !b.OpeningPending(id)
	}
	return true
}

// SettleLegacyOpening binds a newly observed old-node child and persists it as an uncertain-start request.
func (b *HandoverBook) SettleLegacyOpening(id, actual, title string) bool {
	if actual == "" || !b.KeepLegacyUncertain(id) {
		return false
	}
	b.BindOpening(id, actual, title)
	return b.Set(id, HandoverQueued, HandoverStartUncertain, nil)
}

// RecoverLegacyUncertainStart performs the old-node failure settlement in one step. It retains an unresolved opening
// when the baseline is complete, and binds the unique newly observed child that has no completed-start origin.
func (b *HandoverBook) RecoverLegacyUncertainStart(id string, observed []proto.Session, complete bool, completed func(string) bool) (retained bool) {
	if !b.KeepLegacyUncertain(id) {
		return false
	}
	if complete {
		if candidate := b.LegacyOpeningCandidate(id, observed, completed); candidate != "" {
			b.SettleLegacyOpening(id, candidate, "")
		}
	}
	return true
}

// LegacyOpeningCandidate returns the sole observed top-level assistant session absent from the baseline and not
// already owned by a completed start or another handover. An empty result is ambiguous or not yet visible and must
// remain unresolved.
func (b *HandoverBook) LegacyOpeningCandidate(id string, observed []proto.Session, completed func(string) bool) string {
	b.Mu.Lock()
	if !b.LoadLocked(context.Background()) {
		b.Mu.Unlock()
		return ""
	}
	b.pruneExpiredOpeningsLocked(time.Now().UTC())
	current, ok := b.Pending[id]
	if !ok || !current.opening {
		b.Mu.Unlock()
		return ""
	}
	baseline := b.openingBaselines[id]
	claimed := map[string]struct{}{}
	for otherID, other := range b.Pending {
		if otherID == id {
			continue
		}
		if other.opening && other.To == "" {
			b.Mu.Unlock()
			return ""
		}
		if other.To != "" {
			claimed[other.To] = struct{}{}
		}
	}
	for otherID, other := range b.M {
		if otherID != id && other.To != "" {
			claimed[other.To] = struct{}{}
		}
	}
	b.Mu.Unlock()
	if !baseline.known || baseline.existing == nil {
		return ""
	}
	candidate := ""
	for _, row := range observed {
		if !isLegacyAssistantCandidate(row) {
			continue
		}
		if _, reserved := claimed[row.SessionID]; reserved {
			continue
		}
		if _, existed := baseline.existing[row.SessionID]; existed || completed != nil && completed(row.SessionID) {
			continue
		}
		if candidate != "" {
			return ""
		}
		candidate = row.SessionID
	}
	return candidate
}

func randomID(n int) string {
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

// Change runs change on id under the lock and saves when it changed something. A pending hand-over is offered with
// state ""; one past HandoverMemory is not offered.
func (b *HandoverBook) Change(id string, change func(e *Handover, now time.Time) bool) bool {
	if id == "" {
		return false
	}
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if !b.LoadLocked(context.Background()) {
		return false
	}
	now := time.Now().UTC()
	if !b.ChangeLocked(id, now, change) {
		return false
	}
	b.SaveLocked(now)
	return true
}

// ChangeLocked is Change's step without the save; Mu is held and the book loaded.
func (b *HandoverBook) ChangeLocked(id string, now time.Time, change func(e *Handover, now time.Time) bool) bool {
	e, ok := b.M[id]
	if !ok {
		if e, ok = b.Pending[id]; !ok {
			return false
		}
	}
	if now.Sub(e.At) > HandoverMemory || !change(&e, now) {
		return false
	}
	if e.State != "" {
		e.opening = false
	}
	b.M[id] = e
	delete(b.Pending, id)
	delete(b.openingBaselines, id)
	return true
}

// Move moves e to state (code: why it was not delivered) when the transition table allows it, and logs the change.
func (b *HandoverBook) Move(e *Handover, state, code string, now time.Time) bool {
	allowed := slices.Contains(handoverMoves[state], e.State)
	if state == HandoverAnswered && e.State == HandoverQueued && e.Code == HandoverStartUncertain {
		allowed = true
	}
	if !allowed {
		return false
	}
	e.State, e.Code, e.ChangedAt = state, code, now
	what := state
	if code != "" {
		what += " (" + code + ")"
	}
	b.log("hand-over %s from %s to %s: %s", e.ID, shortID(e.From), shortID(e.To), what)
	return true
}

// Set moves id to state when its transition and check allow it, then saves. A pending one becomes an entry here.
func (b *HandoverBook) Set(id, state, code string, check func(Handover) bool) bool {
	return b.Change(id, func(e *Handover, now time.Time) bool {
		return (check == nil || check(*e)) && b.Move(e, state, code, now)
	})
}

// WentIn records that msg's hand-over went into to, and that the answer it carries answered another hand-over.
func (b *HandoverBook) WentIn(to, from, id, answers string, at time.Time) {
	b.Change(id, func(e *Handover, now time.Time) bool {
		if e.From != from || e.To != to || !b.Move(e, HandoverDelivered, "", now) {
			return false
		}
		if !e.AnswerAt.IsZero() {
			b.Move(e, HandoverAnswered, "", now)
		}
		return true
	})
	b.Change(answers, func(e *Handover, now time.Time) bool {
		if e.From != to || e.To != from {
			return false
		}
		if !ClaimHolds(*e, at) {
			b.log("hand-over %s from %s to %s: an answer named before it was sent again does not count",
				e.ID, shortID(e.From), shortID(e.To))
			return false
		}
		if e.State == HandoverQueued && e.AnswerAt.IsZero() && e.Code != HandoverStartUncertain {
			e.AnswerAt = now
			b.log("hand-over %s from %s to %s: an answer went in while it is in doubt",
				e.ID, shortID(e.From), shortID(e.To))
			return true
		}
		if e.Code == HandoverStartUncertain {
			e.AnswerAt = now
		}
		return b.Move(e, HandoverAnswered, "", now)
	})
}

// Retried forgets answers named before another try: an earlier answer went elsewhere.
func (b *HandoverBook) Retried(id string) {
	b.Change(id, func(e *Handover, now time.Time) bool {
		if e.State != HandoverQueued {
			return false
		}
		e.AnswerAt, e.ResentAt = time.Time{}, now
		b.log("hand-over %s from %s to %s: sent again; an answer named before does not count",
			e.ID, shortID(e.From), shortID(e.To))
		return true
	})
}

// Ended marks id as not delivered for good with code.
func (b *HandoverBook) Ended(id, code string) {
	b.Set(id, HandoverNotDelivered, code, nil)
}

// MovedLocked repoints queued hand-overs to another receiver, or ends them when to is empty. The caller holds Mu,
// taken before the relay lock, so the hand-overs change before the queue that moves them is saved.
func (b *HandoverBook) MovedLocked(ids []string, to, title string) {
	if len(ids) == 0 || !b.LoadLocked(context.Background()) {
		return
	}
	now := time.Now().UTC()
	changed := false
	for _, id := range ids {
		changed = b.ChangeLocked(id, now, func(e *Handover, now time.Time) bool {
			queued := false
			if e.State == "" { // its message is in the queue, its queued not written yet (queueRelay)
				queued = b.Move(e, HandoverQueued, "", now)
			}
			if to == "" {
				return b.Move(e, HandoverNotDelivered, HandoverGone, now) || queued
			}
			if e.State != HandoverQueued {
				return queued
			}
			b.log("hand-over %s from %s: its message moved from %s to %s",
				e.ID, shortID(e.From), shortID(e.To), shortID(to))
			e.To, e.ToTitle, e.ChangedAt = to, title, now
			e.AnswerAt, e.ResentAt = time.Time{}, now
			return true
		}) || changed
	}
	if changed {
		b.SaveLocked(now)
	}
}

type handoverMarks func(asker, replier string) (answered map[string][]time.Time, inDoubt map[string]bool)

// openToAnswerLocked selects the oldest eligible hand-over, preferring delivered requests to those in doubt.
// The caller holds Mu through selection and any subsequent claim.
func (b *HandoverBook) openToAnswerLocked(from, to string, marks handoverMarks) string {
	if !b.LoadLocked(context.Background()) {
		return ""
	}
	now := time.Now().UTC()
	b.pruneExpiredOpeningsLocked(now)
	var open []Handover
	for _, e := range b.Pending {
		if e.opening && e.From == to && e.To == from && !ClaimHolds(e, b.Replying[e.ID]) && now.Sub(e.At) <= HandoverMemory {
			open = append(open, e)
		}
	}
	for _, e := range b.M {
		if e.From == to && e.To == from && !ClaimHolds(e, b.Replying[e.ID]) && now.Sub(e.At) <= HandoverMemory &&
			(e.State == HandoverDelivered || e.State == HandoverQueued && e.AnswerAt.IsZero()) {
			open = append(open, e)
		}
	}
	if len(open) == 0 {
		return ""
	}
	var answered map[string][]time.Time
	var inDoubt map[string]bool
	if marks != nil {
		answered, inDoubt = marks(to, from)
	}
	slices.SortFunc(open, func(x, y Handover) int {
		if xd, yd := x.State == HandoverDelivered, y.State == HandoverDelivered; xd != yd {
			if xd {
				return -1
			}
			return 1
		}
		return cmp.Or(x.At.Compare(y.At), strings.Compare(x.ID, y.ID))
	})
	for _, e := range open {
		claimed := slices.ContainsFunc(answered[e.ID], func(at time.Time) bool { return ClaimHolds(e, at) })
		startUncertain := e.State == HandoverQueued && e.Code == HandoverStartUncertain
		if claimed || e.State == HandoverQueued && !startUncertain && !inDoubt[e.ID] {
			continue
		}
		return e.ID
	}
	return ""
}

// HasOpen reports whether a reply from this sender to this recipient could answer a hand-over without claiming it.
func (b *HandoverBook) HasOpen(from, to string, marks handoverMarks) bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	return b.openToAnswerLocked(from, to, marks) != ""
}

// ToAnswer claims the hand-over a reply would answer and returns its ID and a release for the claim.
func (b *HandoverBook) ToAnswer(from, to string, marks handoverMarks) (string, func()) {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	id := b.openToAnswerLocked(from, to, marks)
	if id == "" {
		return "", func() {}
	}
	if b.Replying == nil {
		b.Replying = map[string]time.Time{}
	}
	if b.replyClaim == nil {
		b.replyClaim = map[string]uint64{}
	}
	b.replySeq++
	claim := b.replySeq
	b.Replying[id] = time.Now().UTC()
	b.replyClaim[id] = claim
	if e, ok := b.Pending[id]; ok && e.opening {
		if b.Move(&e, HandoverDelivered, "", time.Now().UTC()) {
			e.opening = false
			b.M[id] = e
			delete(b.Pending, id)
			delete(b.openingBaselines, id)
			b.SaveLocked(time.Now().UTC())
		}
	}
	return id, func() {
		b.Mu.Lock()
		if b.replyClaim[id] == claim {
			delete(b.Replying, id)
			delete(b.replyClaim, id)
		}
		b.Mu.Unlock()
	}
}

// ClaimHolds reports whether a reply at at still answers e: one before e was sent again or moved does not.
func ClaimHolds(e Handover, at time.Time) bool {
	return !at.IsZero() && !at.Before(e.ResentAt)
}

// Entry returns id as currently kept.
func (b *HandoverBook) Entry(id string) (Handover, bool) {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if !b.LoadLocked(context.Background()) {
		return Handover{}, false
	}
	e, ok := b.M[id]
	return e, ok
}

// Kept reports that id is pending or inside the retention window.
func (b *HandoverBook) Kept(id string) bool {
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if _, ok := b.Pending[id]; ok {
		return true
	}
	if !b.LoadLocked(context.Background()) {
		return false
	}
	e, ok := b.M[id]
	return ok && time.Since(e.At) <= HandoverMemory
}

// HandedWords reports whether the quoted message messageID from conversation was delivered into lead.
func (b *HandoverBook) HandedWords(lead, conversation, messageID string) bool {
	if messageID == "" {
		return false
	}
	msg, _, _ := strings.Cut(messageID, "#")
	b.Mu.Lock()
	defer b.Mu.Unlock()
	if !b.LoadLocked(context.Background()) {
		return false
	}
	for _, e := range b.M {
		id, _, _ := strings.Cut(e.MessageID, "#")
		if e.To == lead && id == msg && e.Conversation == conversation &&
			(e.State == HandoverDelivered || e.State == HandoverAnswered) {
			return true
		}
	}
	return false
}
