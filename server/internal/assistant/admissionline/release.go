package admissionline

import "sync"

// ReleaseOnce releases the admission claim currently held in a start's release
// slot exactly once and clears the slot. The slot is read at release time, so a
// claim acquired after the guard is installed is still covered. Multiple exit
// paths (the entry defer and the terminal release closure) may call Release;
// the underlying claim release itself is idempotent as well.
type ReleaseOnce struct {
	slot *func()
	once sync.Once
}

// NewReleaseOnce guards the release func stored at slot.
func NewReleaseOnce(slot *func()) *ReleaseOnce {
	return &ReleaseOnce{slot: slot}
}

// Release invokes the held release at most once and clears the slot so a
// second owner cannot release the same claim again.
func (g *ReleaseOnce) Release() {
	g.once.Do(func() {
		if g == nil || g.slot == nil || *g.slot == nil {
			return
		}
		release := *g.slot
		*g.slot = nil
		release()
	})
}
