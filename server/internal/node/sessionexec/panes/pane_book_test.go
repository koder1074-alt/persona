package panes

import (
	"maps"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

// paneGrantLog keeps one grant per pane, as the node's registry does, and what the book said to it, with the session the
// pane was bound to at that moment.
type paneGrantLog struct {
	book *PaneBook
	held map[string]string // pane → the session its grant is for
	log  []string
}

func (g *paneGrantLog) note(what, pane string) {
	g.log = append(g.log, what+" "+pane+" of "+g.book.Session(pane))
}

func (g *paneGrantLog) Bind(token, pane, session string, waiting bool) bool {
	if waiting {
		token += " waiting"
	}
	g.note("bind "+token, pane)
	g.held[pane] = session
	return true
}

func (g *paneGrantLog) RebindPane(pane, from, to string) {
	g.note("rebind "+from+" "+to, pane)
	if g.held[pane] == from {
		g.held[pane] = to
	}
}

func (g *paneGrantLog) RevokePane(pane string) {
	g.note("revoke", pane)
	delete(g.held, pane)
}

// sweep is what a scan does before it lets go of the lock: it ends the grants whose session is not the pane's any more.
func (g *paneGrantLog) sweep() {
	maps.DeleteFunc(g.held, func(pane, session string) bool { return g.book.Session(pane) != session })
}

func TestPaneBookOperations(t *testing.T) {
	for _, tc := range []struct {
		name  string
		do    func(b *PaneBook, g PaneGrants)
		panes map[string]string
		log   []string
	}{
		{"first binding", func(b *PaneBook, g PaneGrants) { b.Bind(g, "p3", "c") }, map[string]string{"p1": "a", "p2": "b", "p3": "c"}, []string{"revoke p3 of "}},
		{"repeated binding", func(b *PaneBook, g PaneGrants) { b.Bind(g, "p1", "a") }, map[string]string{"p1": "a", "p2": "b"}, nil},
		{"another session takes the pane", func(b *PaneBook, g PaneGrants) { b.Bind(g, "p1", "c") }, map[string]string{"p1": "c", "p2": "b"}, []string{"revoke p1 of a"}},
		{"the session moves", func(b *PaneBook, g PaneGrants) { b.Bind(g, "p3", "a") }, map[string]string{"p2": "b", "p3": "a"}, []string{"revoke p3 of ", "revoke p1 of "}},
		{"the session moves onto another", func(b *PaneBook, g PaneGrants) { b.Bind(g, "p2", "a") }, map[string]string{"p2": "a"}, []string{"revoke p2 of b", "revoke p1 of "}},
		{"waiting row", func(b *PaneBook, g PaneGrants) { b.BindWaiting(g, "tok", "p1", "w") }, map[string]string{"p1": "w", "p2": "b"}, []string{"bind tok waiting p1 of w"}},
		{"promotion", func(b *PaneBook, g PaneGrants) { b.Promote(g, "p1", "a", "c") }, map[string]string{"p1": "c", "p2": "b"}, []string{"rebind a c p1 of c"}},
		{"grant", func(b *PaneBook, g PaneGrants) { b.BindGrant(g, "tok", "p1", "a", false) }, map[string]string{"p1": "a", "p2": "b"}, []string{"bind tok p1 of a"}},
		{"grant after the pane moved on", func(b *PaneBook, g PaneGrants) { b.BindGrant(g, "tok", "p1", "b", false) }, map[string]string{"p1": "a", "p2": "b"}, nil},
		{"no grant to give", func(b *PaneBook, g PaneGrants) {
			b.BindGrant(g, "", "p1", "a", false)
			b.BindGrant(g, "tok", "p3", "", false)
		}, map[string]string{"p1": "a", "p2": "b"}, nil},
		{"scan", func(b *PaneBook, _ PaneGrants) { b.Relabel("p1", "b") }, map[string]string{"p1": "b", "p2": "b"}, nil},
		{"forget", func(b *PaneBook, g PaneGrants) { b.Forget(g, "p1") }, map[string]string{"p2": "b"}, []string{"revoke p1 of "}},
		{"release", func(b *PaneBook, g PaneGrants) { b.ReleaseIf(g, "p1", "a") }, map[string]string{"p2": "b"}, []string{"revoke p1 of "}},
		{"release after the pane moved on", func(b *PaneBook, g PaneGrants) { b.ReleaseIf(g, "p1", "b") }, map[string]string{"p1": "a", "p2": "b"}, nil},
		{"clear", func(b *PaneBook, g PaneGrants) { b.ClearPane(g, "p1", "a") }, map[string]string{"p2": "b"}, []string{"revoke p1 of "}},
		{"clear after the pane moved on", func(b *PaneBook, g PaneGrants) { b.ClearPane(g, "p1", "b") }, map[string]string{"p1": "a", "p2": "b"}, []string{"revoke p1 of a"}},
		{"restore", func(b *PaneBook, _ PaneGrants) { b.RestoreMissing(map[string]string{"p1": "old", "p3": "c"}) }, map[string]string{"p1": "a", "p2": "b", "p3": "c"}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var b PaneBook
			b.RestoreMissing(map[string]string{"p1": "a", "p2": "b"})
			g := &paneGrantLog{book: &b, held: map[string]string{}}
			tc.do(&b, g)
			if got := maps.Collect(b.All()); !maps.Equal(got, tc.panes) || !slices.Equal(g.log, tc.log) {
				t.Fatalf("panes %v, want %v; grants %q, want %q", got, tc.panes, g.log, tc.log)
			}
		})
	}
}

func TestPaneBookReturnsThePreviousSession(t *testing.T) {
	var b PaneBook
	g := &paneGrantLog{book: &b, held: map[string]string{}}
	got := []string{b.Bind(g, "p", "a"), b.Bind(g, "p", "a"), b.Relabel("p", "b"), b.Bind(g, "p", "c")}
	if want := []string{"", "a", "a", "b"}; !slices.Equal(got, want) {
		t.Fatalf("previous sessions %q, want %q", got, want)
	}
}

// Whatever the order of the operations, no pane keeps a grant for a session that is not the one bound to it.
func TestPaneBookGrantsFollowBindings(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var b PaneBook
		g := &paneGrantLog{book: &b, held: map[string]string{}}
		pane, session := rapid.SampledFrom([]string{"p1", "p2", "p3"}), rapid.SampledFrom([]string{"a", "b", "c"})
		for range rapid.IntRange(1, 30).Draw(t, "steps") {
			p, s := pane.Draw(t, "pane"), session.Draw(t, "session")
			op := rapid.SampledFrom([]string{"bind", "waiting", "grant", "promote", "forget", "release", "clear", "restore", "scan"}).Draw(t, "op")
			before, grant := b.Session(p), g.held[p]
			switch op {
			case "bind":
				b.Bind(g, p, s)
				for other, bound := range b.All() {
					if other != p && bound == s {
						t.Fatalf("%s is still bound to %s after it moved to %s", other, s, p)
					}
				}
			case "waiting":
				b.BindWaiting(g, "tok", p, s)
			case "grant":
				b.BindGrant(g, "tok", p, s, false)
			case "promote":
				if before != "" {
					b.Promote(g, p, before, s)
				}
			case "forget":
				b.Forget(g, p)
			case "release":
				b.ReleaseIf(g, p, s)
			case "clear":
				b.ClearPane(g, p, s)
			case "restore":
				if b.RestoreMissing(map[string]string{p: s}); before != "" && b.Session(p) != before {
					t.Fatalf("the restore took %s from %s", p, before)
				}
			case "scan": // leaves the grant to the sweep, which ends it unless it is the new session's
				if b.Relabel(p, s); g.held[p] != grant {
					t.Fatalf("relabelling %s changed its grant from %q to %q", p, grant, g.held[p])
				}
				if g.sweep(); (g.held[p] != "") != (grant == s) {
					t.Fatalf("the sweep after %s went from %s to %s left the grant of %q as %q", p, before, s, grant, g.held[p])
				}
			}
			for held, owner := range g.held {
				if b.Session(held) != owner {
					t.Fatalf("after %s: %s is bound to %q but its grant is for %q", op, held, b.Session(held), owner)
				}
			}
		}
	})
}
