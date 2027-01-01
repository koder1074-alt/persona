// Package titles owns the assistant's conversation titles: the stored record per session, its load and save, and the
// rules that decide whether a title is pending, auto-named or refined. The model call that names a conversation stays
// in the assistant root; the locked state transitions are operations here.
//
//persona:layer application
package titles

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/agentnaming"
	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	"github.com/nwverse/persona/server/internal/proto"
)

const (
	// Key is the settings key the title map is stored under.
	Key = "assistant.titles"
	// pending is a title the hub noted before the first turn.
	pending = conversationhistory.TitlePending
	// auto is a title the naming model gave.
	auto = conversationhistory.TitleAuto
	// ByExtension marks a title an extension rename hinted.
	ByExtension = "extension"
)

// Store reads and writes the title map in the manager settings store.
type Store interface {
	Setting(ctx context.Context, key string, out any) (bool, error)
	PutSetting(ctx context.Context, key string, value any) error
}

// Core is the minimal settings-store and logging port the title book needs. The store is fetched on every use so a
// store swapped after construction is picked up, as in the assistant's archive owner.
type Core interface {
	Store() Store
	Logf(format string, args ...any)
}

// record is one conversation's title record as stored. The codex handle is transient and never serialized.
type record struct {
	MachineID string    `json:"machine_id"`
	Title     string    `json:"title,omitempty"`
	By        string    `json:"by"`
	Started   time.Time `json:"started"`
	// Tries counts the automatic namings that ended without an answer; the stand-in stays until later turns.
	Tries int `json:"tries,omitempty"`
	// Hint is the extension's rename, read by the naming model.
	Hint string `json:"hint,omitempty"`
	// Refine records the unused early refinement.
	Refine bool `json:"refine,omitempty"`

	codex *agentnaming.CodexTitle
}

// awaitsName reports whether the hub should name the conversation after its next turn.
func (t *record) awaitsName() bool {
	return t.By == pending || t.By == auto && t.Tries > 0 && t.Tries < maxTries
}

// awaitsRefinement reports whether the early refinement is still unused.
func (t *record) awaitsRefinement() bool {
	return t != nil && t.By == auto && t.Refine
}

// naming is one naming run for a conversation; endedAgain reports a turn that ended while the model was working.
type naming struct {
	endedAgain bool
}

// View is the title to show, with the machine recorded for it.
type View struct {
	title     string
	machineID string
}

// Title is the display title.
func (v View) Title() string { return v.title }

// MachineID is the computer the title record belongs to.
func (v View) MachineID() string { return v.machineID }

// LiveView names a session row before its stored title snapshot is available.
func LiveView(title string) View { return View{title: title} }

// WithLiveSessions fills missing display titles from live session rows.
func WithLiveSessions(views map[string]View, sessions []proto.Session) map[string]View {
	if views == nil {
		views = map[string]View{}
	}
	for _, sess := range sessions {
		if views[sess.SessionID].Title() == "" {
			views[sess.SessionID] = LiveView(sess.Title)
		}
	}
	return views
}

// Turn is an in-flight naming run and the record it started from; it is an opaque token for Finish and Commit.
type Turn struct {
	id       string
	rec      *record
	naming   *naming
	started  time.Time
	hint     string
	refining bool
}

// Started is the conversation's start time the model names from.
func (t *Turn) Started() time.Time { return t.started }

// Hint is the extension hint the model reads.
func (t *Turn) Hint() string { return t.hint }

// Refining reports whether this run spends the early refinement opportunity.
func (t *Turn) Refining() bool { return t.refining }

// Book is the title map and the lock that guards it.
type Book struct {
	core Core

	mu     sync.Mutex
	loaded bool
	m      map[string]*record
	naming map[string]*naming
}

// Bind attaches the assistant's store/log port. It is set once at Service construction; the store itself is read
// per operation so a later store swap is followed.
func (b *Book) Bind(core Core) { b.core = core }

func (b *Book) store() Store {
	if b.core == nil {
		return nil
	}
	return b.core.Store()
}

func (b *Book) logf(format string, args ...any) {
	if b.core != nil {
		b.core.Logf(format, args...)
	}
}

// Loaded reports whether the stored map was read at least once.
func (b *Book) Loaded() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.loaded
}

// loadLocked reads the map once; a failed read leaves it unloaded so nothing is saved over it.
func (b *Book) loadLocked(ctx context.Context) bool {
	if b.loaded {
		return true
	}
	m := map[string]*record{}
	if st := b.store(); st != nil {
		if _, err := st.Setting(ctx, Key, &m); err != nil {
			b.logf("load assistant titles: %v", err)
			return false
		}
	}
	if m == nil {
		m = map[string]*record{}
	}
	b.m, b.loaded = m, true
	return true
}

// saveLocked forgets pending records older than a day and persists the map. The caller holds the lock.
func (b *Book) saveLocked(ctx context.Context) bool {
	st := b.store()
	if st == nil {
		return true
	}
	for id, t := range b.m {
		if t.By == pending && time.Since(t.Started) > 24*time.Hour {
			delete(b.m, id)
		}
	}
	saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := st.PutSetting(saveCtx, Key, b.m); err != nil {
		b.logf("save assistant titles: %v", err)
		return false
	}
	return true
}

// InsertPending notes a conversation the hub just started, to name after its first turn. An existing record is kept.
// A pending record is never published by the caller.
func (b *Book) InsertPending(machine, id string, started time.Time, codex *agentnaming.CodexTitle) {
	if id == "" {
		return
	}
	rec := &record{MachineID: machine, By: pending, Started: started.UTC(), codex: codex}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return
	}
	if _, ok := b.m[id]; ok {
		return
	}
	b.m[id] = rec
	b.saveLocked(context.Background())
	if rec.codex != nil {
		rec.codex.Start()
	}
}

// Fixed notes a conversation already named by a fixed rule (scheduled task, inbox twin): kind and topic build the
// "MMDD | kind | topic" title now. It returns true when the fixed title is visible and the caller publishes; the
// result is true even when the conversation already had a record, as the old insert path published in that case too.
// A failed read returns false and publishes nothing.
func (b *Book) Fixed(machine, id string, started time.Time, kind, topic string, loc *time.Location, inbox bool) bool {
	if id == "" || kind == "" {
		return false
	}
	rec := &record{MachineID: machine, By: pending, Started: started.UTC()}
	topic = CleanTopic(topic)
	if topic == "" {
		topic = "新对话" // i18n-ignore: part of the stored title, the same text as before the move
	}
	rec.Title, rec.By = Day(started, loc)+" | "+kind+" | "+topic, conversationhistory.TitleByTask
	if inbox {
		rec.By = conversationhistory.TitleByInbox
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return false
	}
	if _, ok := b.m[id]; !ok {
		b.m[id] = rec
		b.saveLocked(context.Background())
	}
	return true
}

// Set records a user or assistant rename and replaces the automatic title. It reports whether the change was stored.
func (b *Book) Set(machine, id, title, by string) bool {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return false
	}
	t := b.m[id]
	if t == nil {
		t = &record{MachineID: machine}
		b.m[id] = t
	}
	t.Title, t.By = title, by
	t.Tries, t.Refine = 0, false
	b.saveLocked(context.Background())
	if t.codex != nil {
		t.codex.Update(title, false)
	}
	return true
}

// Hinted records an extension rename as a hint for the naming model; a same hint is a no-op.
func (b *Book) Hinted(machine, id, hint string) bool {
	hint = strings.Join(strings.Fields(hint), " ")
	if hint == "" {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return false
	}
	t := b.m[id]
	switch {
	case t == nil:
		b.m[id] = &record{MachineID: machine, Title: hint, By: ByExtension, Hint: hint}
	case t.By == ByExtension:
		t.Title, t.Hint = hint, hint
	case t.Hint == hint:
		return false
	default:
		t.Hint = hint
	}
	b.saveLocked(context.Background())
	return true
}

// Of returns the record's naming source and start time.
func (b *Book) Of(id string) (by string, started time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return "", time.Time{}
	}
	if t := b.m[id]; t != nil {
		return t.By, t.Started
	}
	return "", time.Time{}
}

// Machine returns the computer recorded for a conversation's title.
func (b *Book) Machine(id string) string {
	if id == "" {
		return ""
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return ""
	}
	if t := b.m[id]; t != nil {
		return t.MachineID
	}
	return ""
}

// Snapshot returns the titles to show, by session id; ok is false while the store could not be read.
func (b *Book) Snapshot() (map[string]View, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return nil, false
	}
	out := make(map[string]View, len(b.m))
	for id, t := range b.m {
		if t.Title != "" {
			out[id] = View{title: t.Title, machineID: t.MachineID}
		}
	}
	return out, true
}

// Cached returns a title from memory without loading the store: the hot path for interaction title resolution
// fails closed until the map is loaded.
func (b *Book) Cached(id string) (View, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loaded {
		return View{}, false
	}
	t := b.m[id]
	if t == nil || t.Title == "" {
		return View{}, false
	}
	return View{title: t.Title, machineID: t.MachineID}, true
}

// Begin starts a naming run. The isMain predicate is evaluated only after the record is known to need naming, and
// while holding the title lock; the settings read it performs takes no title lock and no settings path calls back
// into the title book, so the order is title lock -> settings lock with no reverse edge. It returns false when no
// run starts (skip, already running, or main conversation).
func (b *Book) Begin(id string, isMain func() bool) (*Turn, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.loadLocked(context.Background()) {
		return nil, false
	}
	t := b.m[id]
	if t == nil || !t.awaitsName() && !t.awaitsRefinement() {
		return nil, false
	}
	if run := b.naming[id]; run != nil {
		run.endedAgain = true
		return nil, false
	}
	if isMain != nil && isMain() { // it has no title: not worth a model call (#1313)
		delete(b.m, id)
		b.saveLocked(context.Background())
		return nil, false
	}
	if b.naming == nil {
		b.naming = map[string]*naming{}
	}
	run := &naming{}
	b.naming[id] = run
	return &Turn{id: id, rec: t, naming: run, started: t.Started, hint: t.Hint, refining: t.awaitsRefinement()}, true
}

// Finish ends a run and reports whether a turn ended while it was in flight and the refinement is still due.
func (b *Book) Finish(turn *Turn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.naming, turn.id)
	again := turn.naming.endedAgain && b.m[turn.id].awaitsRefinement()
	return again
}

// ConsumeRefinement spends the early refinement opportunity before the model call, restoring it when the save fails.
func (b *Book) ConsumeRefinement(turn *Turn) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	rec := b.m[turn.id]
	if rec != turn.rec || !rec.awaitsRefinement() {
		return false
	}
	rec.Refine = false
	if !b.saveLocked(context.Background()) {
		rec.Refine = true
		return false
	}
	return true
}

// CommitAuto stores the model's title after rechecking identity and the naming state. It returns false when the
// conversation was renamed or the state changed during the model call.
func (b *Book) CommitAuto(turn *Turn, title string, final, provisional, refining bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	rec := b.m[turn.id]
	if title == "" || rec != turn.rec ||
		(refining && (rec.By != auto || rec.Title == title)) ||
		(!refining && !rec.awaitsName()) {
		return false
	}
	rec.Title, rec.By = title, auto
	if !refining {
		rec.Refine = provisional
		if final {
			rec.Tries = 0
		} else {
			rec.Tries++
		}
	}
	b.saveLocked(context.Background())
	if rec.codex != nil {
		rec.codex.Update(title, true)
	}
	return true
}

// Day is MMDD of t in the user's time zone (the hub runs UTC, so 00:30 in Shanghai is the previous day).
func Day(t time.Time, loc *time.Location) string { return t.In(loc).Format("0102") }

// maxTries is how many namings a conversation gets when none of them ends with an answer (a gateway that is down,
// calls that keep timing out): the stand-in title stays after that.
const maxTries = 3
