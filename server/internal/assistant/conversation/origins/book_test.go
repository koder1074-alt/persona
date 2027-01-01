package origins_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync"
	"testing"
	"testing/synctest"

	"github.com/nwverse/persona/server/internal/assistant/conversation/origins"
	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
)

var errDown = errors.New("database unavailable")

// host is the assistant and its store: a conversation is an assistant's when its list says so, and its first message
// is what reads returns, nothing without reads.
type host struct {
	reads func(machine, id string) (text string, subagent, ok bool)

	mu            sync.Mutex
	saved         json.RawMessage
	saves         int
	unreadable    bool
	unwritable    bool
	told          int // Backfilled
	readBackfills []bool
}

func (h *host) OriginStore() origins.Store { return h }

func (h *host) Setting(_ context.Context, _ string, out any) (bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.unreadable {
		return false, errDown
	}
	if h.saved == nil {
		return false, nil
	}
	return true, json.Unmarshal(h.saved, out)
}

func (h *host) PutSetting(_ context.Context, _ string, value any) (err error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.saves++
	if h.unwritable {
		return errDown
	}
	h.saved, err = json.Marshal(value)
	return err
}

func (h *host) fail(read, write bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unreadable, h.unwritable = read, write
}

func (h *host) Logf(string, ...any)                     {}
func (h *host) SameMachine(a, b string) bool            { return a == b }
func (h *host) AssistantRow(c proto.Session) bool       { return c.Assistant }
func (h *host) SideStarting(string) bool                { return false }
func (h *host) MainConversation(context.Context) string { return "main" }
func (h *host) TitledBy(string) string                  { return "" }
func (h *host) FirstMessage(ctx context.Context, machine, id string) (text string, subagent, ok bool) {
	h.mu.Lock()
	h.readBackfills = append(h.readBackfills, devicewire.IsBackfillRead(ctx))
	h.mu.Unlock()
	if h.reads == nil {
		return "", false, true
	}
	return h.reads(machine, id)
}
func (h *host) Evidence(context.Context) origins.Evidence { return origins.NewEvidence(nil, nil) }
func (h *host) Backfilled(context.Context, []origins.InboxConversation) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.told++
}

// stored is a host whose store has each conversation's origin on computer m, as "who noted it" + " " + "kind".
func stored(t *testing.T, rows map[string][2]string) *host {
	t.Helper()
	all := map[string]any{}
	for id, r := range rows {
		all[id] = map[string]any{"machine_id": "m", "by": r[0], "origin": r[1]}
	}
	raw, err := json.Marshal(all)
	if err != nil {
		t.Fatal(err)
	}
	return &host{saved: raw}
}

// kept is every origin of b as "who noted it" and kind.
func kept(t *testing.T, b *origins.Book) map[string][2]string {
	t.Helper()
	all, read := b.All(t.Context())
	if !read {
		t.Fatal("the origins could not be read")
	}
	out := map[string][2]string{}
	for id, o := range all {
		out[id] = [2]string{o.NotedBy(), o.Kind()}
	}
	return out
}

func chat(id, title string) proto.Session {
	return proto.Session{SessionID: id, Title: title, Assistant: true}
}

func TestCompletedStartOnlyExcludesStartAuthoredOrUnreadableRecords(t *testing.T) {
	for _, tc := range []struct {
		name string
		row  [2]string
		read bool
		want bool
	}{
		{name: "start", row: [2]string{"start", "spawned"}, read: true, want: true},
		{name: "backfill is only a guess", row: [2]string{"backfill", "spawned"}, read: true, want: false},
		{name: "absent", read: true, want: false},
		{name: "unreadable", read: false, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &host{}
			if tc.row[0] != "" {
				h = stored(t, map[string][2]string{"child": tc.row})
			}
			h.fail(!tc.read, false)
			if got := origins.CompletedStart(origins.NewBook(h), t.Context(), "child"); got != tc.want {
				t.Fatalf("CompletedStart = %t, want %t", got, tc.want)
			}
		})
	}
	var nilBook *origins.Book
	if !origins.CompletedStart(nilBook, t.Context(), "child") {
		t.Fatal("a nil book must fail closed")
	}
}

// A backfill whose save fails puts back all it changed: what it judged again, what it took off, what it found new,
// and that it looked at them. The next one finds the same.
func TestFailedBackfillSaveIsPutBack(t *testing.T) {
	before := map[string][2]string{"guess": {"backfill", "user"}, "offline": {"backfill", "user"}, "introduced": {"backfill", "user"}, "started": {"start", "user"}}
	h := stored(t, before)
	h.reads = func(_, id string) (string, bool, bool) { return "", id == "offline", true }
	b := origins.NewBook(h)
	introduced := chat("introduced", "x")
	introduced.SetAgentIntroduced(true)
	introduced.Assistant = false
	list := []proto.Session{chat("guess", "⏰ report"), chat("started", "⏰ report"), chat("new", "Ordinary chat"), introduced}

	h.fail(false, true)
	if _, _, err := b.Backfill(t.Context(), "m", list, true); !errors.Is(err, errDown) {
		t.Fatalf("backfill error = %v", err)
	}
	if got := kept(t, b); !maps.Equal(got, before) || h.told != 0 {
		t.Fatalf("after the failed save %v (told %d times), want %v", got, h.told, before)
	}
	h.fail(false, false)
	if checked, filled, err := b.Backfill(t.Context(), "m", list, false); err != nil || checked != 1 || filled["user"] != 1 {
		t.Fatalf("the new conversation was not looked at again: %d %v %v", checked, filled, err)
	}
	if _, filled, err := b.Backfill(t.Context(), "m", list, true); err != nil || filled["task"] != 1 {
		t.Fatalf("the redo again: %v %v", filled, err)
	}
	want := map[string][2]string{"guess": {"backfill", "task"}, "offline": {"backfill", "subagent"}, "started": {"start", "user"}, "new": {"backfill", "user"}}
	if got := kept(t, b); !maps.Equal(got, want) || h.told != 2 {
		t.Fatalf("after the store is back %v (told %d times), want %v", got, h.told, want)
	}
}

// The background backfill reads one machine's list at a time. Of the lists that come meanwhile only each machine's
// latest waits, and none for a machine whose latest needs nothing.
func TestBackgroundBackfillTakesTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		var mu sync.Mutex
		var reads []string
		running, most := 0, 0
		h := &host{reads: func(machine, id string) (string, bool, bool) {
			mu.Lock()
			reads, running = append(reads, machine+"/"+id), running+1
			most = max(most, running)
			mu.Unlock()
			<-gate
			mu.Lock()
			running--
			mu.Unlock()
			return "Ordinary chat", false, true
		}}
		b := origins.NewBook(h)
		b.Changed("m1", []proto.Session{chat("first", "")})
		synctest.Wait()
		b.Changed("m2", []proto.Session{chat("replaced", "")})
		b.Changed("m2", []proto.Session{chat("latest", "")})
		b.Changed("m3", []proto.Session{chat("third", "")})
		b.Changed("m4", []proto.Session{chat("withdrawn", "")})
		b.Changed("m4", nil)
		synctest.Wait()
		if !slices.Equal(reads, []string{"m1/first"}) {
			t.Fatalf("read %v while the first machine's list is", reads)
		}
		close(gate)
		synctest.Wait()
		slices.Sort(reads)
		if want := []string{"m1/first", "m2/latest", "m3/third"}; !slices.Equal(reads, want) || most != 1 {
			t.Fatalf("read %v, %d at a time, want %v one at a time", reads, most, want)
		}
		b.Changed("m5", []proto.Session{chat("after", "")}) // the turn was given back
		synctest.Wait()
		if got := kept(t, b); len(got) != 4 || got["after"] != [2]string{"backfill", "user"} {
			t.Fatalf("kept %v", got)
		}
	})
}

// A start that says nothing of a visitor keeps the one noted before. A visitor never takes over a conversation a start
// noted as someone else's, only a backfill's guess.
func TestNoteKeepsTheVisitor(t *testing.T) {
	h := stored(t, map[string][2]string{"guess": {"backfill", "user"}, "owner": {"start", "user"}})
	b := origins.NewBook(h)
	theirs := origins.New("m", conversationhistory.OriginChannel, "chat").HeldBy(true, "dm-1")
	for _, id := range []string{"new", "guess"} {
		if changed, err := b.Note(t.Context(), id, theirs); err != nil || !changed {
			t.Fatalf("note the visitor of %s: %v %v", id, changed, err)
		}
		if changed, err := b.Note(t.Context(), id, origins.New("m", conversationhistory.OriginExtension, "ext")); err != nil || !changed {
			t.Fatalf("note %s again: %v %v", id, changed, err)
		}
		o, _ := origins.NewBook(h).Of(t.Context(), id)
		if !o.Is(conversationhistory.OriginExtension) || !o.ByStart() || !o.Visitor() || o.VisitorTree() != "dm-1" {
			t.Fatalf("%s lost its visitor: %+v", id, o)
		}
	}
	saves := h.saves
	for id, n := range map[string]origins.Origin{"owner": theirs, "new": theirs.HeldBy(true, "dm-2")} {
		was, _ := b.Of(t.Context(), id)
		if changed, err := b.Note(t.Context(), id, n); err == nil || changed {
			t.Fatalf("a visitor took over %s: %v %v", id, changed, err)
		}
		if o, _ := b.Of(t.Context(), id); o != was || h.saves != saves {
			t.Fatalf("a refused note changed %s: %+v, want %+v (%d saves)", id, o, was, h.saves-saves)
		}
	}
}

// Nothing is saved while the origins cannot be read: the stored ones would be lost. The next use reads them again.
func TestUnreadOriginsAreNotSavedOver(t *testing.T) {
	before := map[string][2]string{"side": {"start", "aside"}, "ext": {"start", "extension"}}
	h := stored(t, before)
	h.fail(true, false)
	b := origins.NewBook(h)
	ctx := t.Context()
	for name, change := range map[string]func() error{
		"Note":       func() error { _, err := b.Note(ctx, "new", origins.New("m", "", "")); return err },
		"BecameMain": func() error { _, err := b.BecameMain(ctx, "ext"); return err },
		"Promote":    func() error { return b.Promote(ctx, "m", "side") },
		"Backfill": func() error {
			_, _, err := b.Backfill(ctx, "m", []proto.Session{chat("old", "Ordinary chat")}, false)
			return err
		},
		"On": func() error { _, err := b.On(ctx, "m", "side"); return err },
	} {
		if err := change(); err == nil {
			t.Errorf("%s of unread origins reported no error", name)
		}
	}
	b.Changed("m", []proto.Session{chat("old", "Ordinary chat")})
	if b.Drop(ctx, "side") || h.saves != 0 {
		t.Fatalf("%d saves of unread origins", h.saves)
	}
	if _, read := b.All(ctx); read {
		t.Fatal("unread origins read as none")
	}
	h.fail(false, false)
	if got := kept(t, b); !maps.Equal(got, before) {
		t.Fatalf("read again: %v, want %v", got, before)
	}
}

// What a failed save leaves: a start's note is read again from the store, the others are put back at once.
func TestFailedSaveKeepsWhatIsStored(t *testing.T) {
	row := func(ext string) map[string]any {
		return map[string]any{"machine_id": "m", "by": "start", "origin": "aside", "ref": "main", "ext": ext}
	}
	raw, _ := json.Marshal(map[string]any{"side": row("notes")})
	for name, change := range map[string]func(context.Context, *origins.Book) error{
		"Note": func(ctx context.Context, b *origins.Book) error {
			_, err := b.Note(ctx, "side", origins.New("m", conversationhistory.OriginSpawned, "other"))
			return err
		},
		"BecameMain": func(ctx context.Context, b *origins.Book) error { _, err := b.BecameMain(ctx, "side"); return err },
		"Promote":    func(ctx context.Context, b *origins.Book) error { return b.Promote(ctx, "m", "side") },
	} {
		t.Run(name, func(t *testing.T) {
			h := &host{saved: raw}
			b := origins.NewBook(h)
			was, _ := b.Of(t.Context(), "side")
			h.fail(false, true)
			if err := change(t.Context(), b); !errors.Is(err, errDown) {
				t.Fatalf("error = %v", err)
			}
			if o, read := b.Of(t.Context(), "side"); !read || o != was {
				t.Fatalf("after the failed save: %+v, want %+v", o, was)
			}
			h.fail(false, false)
			if err := change(t.Context(), b); err != nil {
				t.Fatal(err)
			}
			if o, _ := origins.NewBook(h).Of(t.Context(), "side"); o == was {
				t.Fatalf("the change was not saved: %+v", o)
			}
		})
	}
}

func TestBackfillMarksFirstMessageAsBackfillRead(t *testing.T) {
	h := &host{
		reads: func(machine, id string) (string, bool, bool) {
			return "hello", false, true
		},
	}
	b := origins.NewBook(h)
	if _, _, err := b.Backfill(t.Context(), "m", []proto.Session{{MachineID: "m", SessionID: "untitled", Assistant: true}}, false); err != nil {
		t.Fatalf("Backfill: %v", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.readBackfills) != 1 || !h.readBackfills[0] {
		t.Fatalf("FirstMessage backfill flags = %v, want [true]", h.readBackfills)
	}
}
