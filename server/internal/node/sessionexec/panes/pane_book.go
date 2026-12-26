// Package panes holds which session runs in which terminal pane. It is a package of its own so that nothing else, the
// rest of sessionexec included, can reach the bindings except through PaneBook's operations.
//
//persona:layer library
package panes

import (
	"iter"
	"maps"
)

// PaneGrants is what the pane book needs of the grants bound to panes. A grant is good for one pane and the session in
// it, so it ends, or moves on, together with the binding.
type PaneGrants interface {
	// Bind gives token to session in pane; waiting: the pane's Codex has no thread yet.
	Bind(token, pane, session string, waiting bool) bool
	// RebindPane moves the pane's grant from oldSession to newSession.
	RebindPane(pane, oldSession, newSession string)
	// RevokePane ends the pane's grants.
	RevokePane(pane string)
}

// PaneBook is which session runs in which terminal pane, and the only writer of it. The operations that end a binding
// take the grants and end those of the pane in the same call. It has no lock of its own: the caller holds the one that
// guards it (the node's) for the whole call, so nobody sees a new binding with an old grant. The zero value is empty.
type PaneBook struct {
	sessions map[string]string // pane → session
}

// Session is the session bound to pane, "" for none.
func (b *PaneBook) Session(pane string) string { return b.sessions[pane] }

// All goes through the bindings, pane and session. The caller holds the lock until it is done.
func (b *PaneBook) All() iter.Seq2[string, string] { return maps.All(b.sessions) }

func (b *PaneBook) set(pane, session string) {
	if b.sessions == nil {
		b.sessions = map[string]string{}
	}
	b.sessions[pane] = session
}

// Bind records that session runs in pane, as its start or one of its hooks said, and returns the session bound there
// before. The session leaves any other pane. Every hook comes through here: an unchanged binding keeps its grant.
func (b *PaneBook) Bind(grants PaneGrants, pane, session string) (previous string) {
	previous = b.sessions[pane]
	if previous != session {
		grants.RevokePane(pane)
	}
	for other, bound := range b.sessions {
		if other != pane && bound == session {
			b.Forget(grants, other)
		}
	}
	b.set(pane, session)
	return previous
}

// BindWaiting gives pane to the waiting row of a Codex just started in it, and the start's token to that row.
func (b *PaneBook) BindWaiting(grants PaneGrants, token, pane, wait string) {
	b.set(pane, wait)
	grants.Bind(token, pane, wait, true)
}

// BindGrant gives token to session if pane is still bound to it. A start without a token has no grant to give.
func (b *PaneBook) BindGrant(grants PaneGrants, token, pane, session string, waiting bool) {
	if token != "" && session != "" && b.sessions[pane] == session {
		grants.Bind(token, pane, session, waiting)
	}
}

// Promote gives the pane of a waiting row to the thread its Codex turned out to run, and the row's grant with it.
func (b *PaneBook) Promote(grants PaneGrants, pane, wait, thread string) {
	b.set(pane, thread)
	grants.RebindPane(pane, wait, thread)
}

// Relabel gives pane to the id a scan lists its agent under and returns the one before. It ends no grant and leaves the
// session's other panes: the scan sweeps the grants against all it found before it lets go of the lock.
//
// Transitional: it is the one way to change a binding without ending its grant, and it is only for the three places the
// scan commit uses it today (a manual Codex pane's waiting row, a fallback id upgraded, a Cursor pane's new
// conversation). It goes when the scan commit moves here. Do not add a caller: use Bind.
func (b *PaneBook) Relabel(pane, session string) (previous string) {
	previous = b.sessions[pane]
	b.set(pane, session)
	return previous
}

// Forget drops whatever pane was bound to.
func (b *PaneBook) Forget(grants PaneGrants, pane string) {
	delete(b.sessions, pane)
	grants.RevokePane(pane)
}

// ReleaseIf drops the binding of pane if it is still session's; another session's stays, with its grant.
func (b *PaneBook) ReleaseIf(grants PaneGrants, pane, session string) {
	if b.sessions[pane] == session {
		b.Forget(grants, pane)
	}
}

// ClearPane ends session in a pane whose agent has quit for a fresh one. A session bound there since keeps the binding,
// but no grant given before the agent quit outlives it.
func (b *PaneBook) ClearPane(grants PaneGrants, pane, session string) {
	if b.sessions[pane] == session {
		delete(b.sessions, pane)
	}
	grants.RevokePane(pane)
}

// RestoreMissing takes the saved bindings of the panes that have none. What a hook or a start said since is newer, so it
// stays, and no grant ends.
func (b *PaneBook) RestoreMissing(saved map[string]string) {
	for pane, session := range saved {
		if _, bound := b.sessions[pane]; !bound {
			b.set(pane, session)
		}
	}
}
