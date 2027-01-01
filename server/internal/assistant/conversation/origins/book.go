// Package origins owns where the assistant's conversations come from: the stored record per conversation, its load,
// save and restore after a failed save, the starts that note an origin before their computer answers, and the backfill
// of conversations from before origins were noted.
//
// An origin is the user's own (the app, a channel's /new) or one the hub opened by itself (the Inbox's AI twin, a
// scheduled task, conversation_new, a plugin's /agent); docs/protocol/protocol.md "Origin of assistant chats". It is
// noted when the hub starts the conversation and never changes, except when a side chat is promoted or an extension's
// conversation becomes the main one. What the backfill cannot tell is the user's.
//
//persona:layer application
package origins

import (
	"cmp"
	"context"
	"errors"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	"github.com/nwverse/persona/server/internal/proto"
)

// Key is the settings key the origins are stored under.
const Key = "assistant.origins"

// Store reads and writes the origins in the manager's settings store.
type Store interface {
	Setting(ctx context.Context, key string, out any) (bool, error)
	PutSetting(ctx context.Context, key string, value any) error
}

// Host is what the book asks of the assistant.
type Host interface {
	OriginStore() Store // nil without a store; asked for on every use
	Logf(format string, args ...any)
	SameMachine(a, b string) bool
	// AssistantRow reports whether c runs in one of this manager's assistant directories or a meeting room.
	AssistantRow(c proto.Session) bool
	// SideStarting reports whether a side chat is starting on machine: it picks its id before its origin is noted.
	SideStarting(machine string) bool
	MainConversation(ctx context.Context) string
	// TitledBy is who named conversation id ("" for nobody).
	TitledBy(id string) string
	// FirstMessage is the conversation's first user text, or that it starts with a subagent notice; ok is false while
	// the transcript cannot be read.
	FirstMessage(ctx context.Context, machine, id string) (text string, subagent, ok bool)
	// Evidence is what the hub still knows of the conversations it opened before origins were noted.
	Evidence(ctx context.Context) Evidence
	// Backfilled hears that a backfill changed the book, with the Inbox conversations it found.
	Backfilled(ctx context.Context, inbox []InboxConversation)
}

// Book is every conversation's origin, by session id, and the lock that guards them.
type Book struct {
	host Host

	mu     sync.Mutex
	loaded bool
	m      map[string]*record // an entry is replaced, never changed in place
	// checked: the sessions the backfill has seen since the hub started (an origin it could not save is tried again
	// after a restart, not on every list).
	checked map[string]bool
	running bool
	pending map[string][]proto.Session              // latest list needing a backfill, by machine
	holds   conversationhistory.OriginHolds[record] // the starts that noted an id before asking its computer (Release)
}

// NewBook is the book over host's store, read on first use.
func NewBook(host Host) *Book { return &Book{host: host} }

var errUnread = errors.New("conversation origins unavailable")

// loadLocked reads the book once; b.mu is held. A failed read leaves it unloaded (nothing is saved over it).
func (b *Book) loadLocked(ctx context.Context) bool {
	if b.loaded {
		return true
	}
	m := map[string]*record{}
	if st := b.host.OriginStore(); st != nil {
		if _, err := st.Setting(ctx, Key, &m); err != nil {
			b.host.Logf("conversation origins operation=load outcome=unavailable reason=store_read")
			return false
		}
	}
	if m == nil {
		m = map[string]*record{}
	}
	b.m, b.loaded = m, true
	if b.checked == nil {
		b.checked = map[string]bool{}
	}
	return true
}

func (b *Book) saveLocked(ctx context.Context) error {
	st := b.host.OriginStore()
	if st == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return st.PutSetting(ctx, Key, b.m)
}

// Of is conversation id's origin; read is false while the book cannot be read, when there is none either.
func (b *Book) Of(ctx context.Context, id string) (o Origin, read bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if read = b.loadLocked(ctx); read {
		o = originOf(b.m[id])
	}
	return o, read
}

// CompletedStart reports id as already owned by a start-authored origin record. Unreadable state fails closed for
// legacy recipient inference; a missing record or backfill guess may still belong to an unreturned old-node start.
func CompletedStart(b *Book, ctx context.Context, id string) bool {
	if b == nil {
		return true
	}
	o, read := b.Of(ctx, id)
	return !read || o.ByStart()
}

// Cached is conversation id's origin as far as the book is in memory; it never reads the store.
func (b *Book) Cached(id string) Origin {
	b.mu.Lock()
	defer b.mu.Unlock()
	return originOf(b.m[id])
}

// On is conversation id's origin when it may be on machine ("" for any), none otherwise.
func (b *Book) On(ctx context.Context, machine, id string) (Origin, error) {
	if id == "" {
		return Origin{}, nil
	}
	o, read := b.Of(ctx, id)
	if !read {
		return Origin{}, errUnread
	}
	if machine == "" || o.OnMachine(machine, b.host.SameMachine) {
		return o, nil
	}
	return Origin{}, nil
}

// Inbox reports whether conversation id is an Inbox processing conversation that may be on machine. read is false only
// while the book cannot be read: a conversation without a record is none, while the backfill catches up.
func (b *Book) Inbox(ctx context.Context, machine, id string) (inbox, read bool) {
	o, read := b.Of(ctx, id)
	return o.InboxOn(machine, b.host.SameMachine), read
}

// StartedOn reports whether this manager opened conversation id on machine; false while the book cannot be read.
func (b *Book) StartedOn(ctx context.Context, machine, id string) bool {
	o, _ := b.Of(ctx, id)
	return o.startedOn(machine, b.host.SameMachine)
}

// StartedAnyOn reports whether this manager opened any conversation on machine.
func (b *Book) StartedAnyOn(ctx context.Context, machine string) bool {
	return len(b.StartedIDs(ctx, machine)) > 0
}

// StartedIDs are the conversations this manager opened on machine; none while the book cannot be read.
func (b *Book) StartedIDs(ctx context.Context, machine string) map[string]struct{} {
	found, _ := b.Where(ctx, func(o Origin) bool { return o.startedOn(machine, b.host.SameMachine) })
	ids := make(map[string]struct{}, len(found))
	for id := range found {
		ids[id] = struct{}{}
	}
	return ids
}

// All are copies of every origin, by session id; read is false while the book cannot be read.
func (b *Book) All(ctx context.Context) (all map[string]Origin, read bool) {
	return b.Where(ctx, func(Origin) bool { return true })
}

// OfEach are copies of the origins of ids that have one; none while the book cannot be read.
func (b *Book) OfEach(ctx context.Context, ids []string) map[string]Origin {
	b.mu.Lock()
	defer b.mu.Unlock()
	found := map[string]Origin{}
	if !b.loadLocked(ctx) {
		return found
	}
	for _, id := range ids {
		if r := b.m[id]; r != nil {
			found[id] = originOf(r)
		}
	}
	return found
}

// Where are copies of the origins keep takes, by session id. keep runs under the book's lock.
func (b *Book) Where(ctx context.Context, keep func(Origin) bool) (found map[string]Origin, read bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(ctx) {
		return nil, false
	}
	found = map[string]Origin{}
	for id, r := range b.m {
		if o := originOf(r); o.noted && keep(o) {
			found[id] = o
		}
	}
	return found, true
}

// Note records a new conversation's origin, replacing any backfill guess and keeping a visitor noted before. changed
// is false when the book has it already. An error: not noted (the book unread or unsaved, or n a visitor's while a
// start noted id someone else's: never theirs).
func (b *Book) Note(ctx context.Context, id string, n Origin) (changed bool, err error) {
	if id == "" {
		return false, nil
	}
	next := n.rec
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(ctx) || next.DM != "" && b.m[id] != nil && b.m[id].By != byBackfill && b.m[id].DM != next.DM {
		return false, errors.New("the conversations' origins could not be read, or name it someone else's")
	}
	old := b.m[id]
	before := originOf(old).rec
	next.Visitor, next.DM = next.Visitor || before.Visitor, cmp.Or(before.DM, next.DM)
	next.By, next.At = byStart, time.Now().UTC()
	if old != nil && old.By == byStart && old.Origin == next.Origin && old.Ref == next.Ref && old.Ext == next.Ext && old.Visitor == next.Visitor && old.DM == next.DM {
		return false, nil // the computer alone is no change
	}
	b.m[id] = &next
	b.holds.Noted(id, old == nil, next)
	err = b.saveLocked(ctx)
	b.loaded = err == nil // read again after a failed save: what is saved is what holds
	if err != nil {
		b.host.Logf("conversation origins operation=save outcome=unavailable reason=store_write machine_id=%s session_id=%s", next.MachineID, id)
	}
	return true, err
}

// BecameMain drops the extension that opened conversation id, which becomes the main one: it is the user's from then
// on, also once another one is main. An error (the book could not be read or saved) leaves it as it was.
func (b *Book) BecameMain(ctx context.Context, id string) (changed bool, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(ctx) {
		return false, errors.New("the conversations' origins could not be read")
	}
	old := b.m[id]
	if old == nil || old.Ext == "" {
		return false, nil
	}
	mine := *old
	mine.Ext = ""
	return b.replaceLocked(ctx, id, old, mine)
}

// Promote makes side chat id on machine the user's own conversation. An error leaves it a side chat.
func (b *Book) Promote(ctx context.Context, machine, id string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(ctx) {
		return errors.New("side question origin is unavailable")
	}
	old := b.m[id]
	o := originOf(old)
	if !o.Is(conversationhistory.OriginAside) && !o.Is(conversationhistory.OriginUser) || !o.OnMachine(machine, b.host.SameMachine) {
		return errors.New("that conversation is not a side question")
	}
	next := *old
	next.Origin, next.Ref = conversationhistory.OriginUser, ""
	_, err := b.replaceLocked(ctx, id, old, next)
	return err
}

func (b *Book) replaceLocked(ctx context.Context, id string, old *record, next record) (bool, error) {
	b.m[id] = &next
	if err := b.saveLocked(ctx); err != nil {
		b.m[id] = old
		return false, err
	}
	return true, nil
}

// ReconcileInbox looks once more in the store for an entry the memory lacks, on the first refusal of conversation id
// on machine: only an Inbox conversation a start noted is taken. Ordinary access is never inferred from titles,
// transcripts or a backfill guess.
func (b *Book) ReconcileInbox(ctx context.Context, machine, id string) {
	st := b.host.OriginStore()
	b.mu.Lock()
	defer b.mu.Unlock()
	if st == nil || !b.loaded || machine == "" || id == "" || b.m[id] != nil || b.checked[id] {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var saved map[string]*record
	if ok, err := st.Setting(ctx, Key, &saved); !ok || err != nil {
		return
	}
	if o := originOf(saved[id]); o.InboxOn(machine, b.host.SameMachine) && o.ByStart() {
		b.m[id] = saved[id]
	}
}

// Drop forgets conversation id's origin (a meeting's room deleted with its transcript); false when there was none.
func (b *Book) Drop(ctx context.Context, id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(ctx) || b.m[id] == nil {
		return false
	}
	delete(b.m, id)
	if err := b.saveLocked(ctx); err != nil {
		b.host.Logf("save conversation origins: %v", err)
	}
	return true
}

// Begin holds id for a start that notes its origin before its computer is asked; Release ends it.
func (b *Book) Begin(id string) { b.holds.Begin(id) }

// Answered is told how the request of a start holding id ended: unsent says its computer never got it.
func (b *Book) Answered(id string, unsent bool) { b.holds.Answered(id, unsent) }

// Fresh reports whether only the start under way noted id, and nothing has answered it yet.
func (b *Book) Fresh(id string) bool { return b.holds.Fresh(id) }

// Release ends a start's hold on id: the note goes with the last hold unless a conversation may run under id
// (conversationhistory.OriginHolds). It reports whether the note went.
func (b *Book) Release(ctx context.Context, id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if read := b.loadLocked(ctx); !b.holds.End(b.m, id, read) {
		return false
	}
	err := b.saveLocked(ctx)
	b.loaded = err == nil // as Note: what is saved is what holds
	if err != nil {
		b.host.Logf("conversation origins operation=forget outcome=unavailable reason=store_write session_id=%s", id)
	}
	return true
}
