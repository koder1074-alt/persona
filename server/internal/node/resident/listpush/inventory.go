package listpush

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona/server/internal/node/sessionexec"
	"github.com/nwverse/persona/server/internal/proto"
)

// Inventory remembers the list projection the manager has been told about. It owns the semantic key that suppresses
// unchanged lists, the immutable probe inventory used by stop checks, and the revisions sent in sessions.revs.
type Inventory struct {
	mu      sync.Mutex
	key     string
	keyLen  atomic.Int64
	probe   []proto.Session
	probeAt time.Time
	revs    map[string]int64

	rows           atomic.Int32
	incomplete     atomic.Bool
	queuedInternal atomic.Bool
}

// SetQueuedInternal records whether the manager understands sparse hidden queue counts.
// It reports whether the wire representation changed and the previous send base must reset.
func (i *Inventory) SetQueuedInternal(capable bool) bool {
	return i.queuedInternal.Swap(capable) != capable
}

// ForManager expands hidden entries only for managers that do not understand the sparse count.
// The authoritative inventory keeps the unexpanded rows; callers pass the returned copy to the encoder.
func (i *Inventory) ForManager(list []proto.Session) []proto.Session {
	return proto.LegacyQueuedRows(list, i.queuedInternal.Load())
}

// Record installs the latest visible list and returns its changed revision map and whether its semantic key changed.
func (i *Inventory) Record(list []proto.Session, incomplete bool, now time.Time, checkGen bool, gen *atomic.Uint64, want uint64) (map[string]int64, bool, bool) {
	key := ListKeyWithCompleteness(list, int(i.keyLen.Load()), incomplete)
	i.mu.Lock()
	defer i.mu.Unlock()

	if checkGen && gen != nil && gen.Load() != want {
		return nil, false, false
	}
	changed := key != i.key
	i.key = key
	i.keyLen.Store(int64(len(key)))
	i.probe, i.probeAt = sessionexec.ProbePublication(i.probe, list, incomplete, now)

	var revs map[string]int64
	next := make(map[string]int64, len(list))
	for _, row := range list {
		next[row.SessionID] = row.Rev
		if row.Rev != 0 && i.revs[row.SessionID] != row.Rev {
			if revs == nil {
				revs = map[string]int64{}
			}
			revs[row.SessionID] = row.Rev
		}
	}
	i.revs = next
	return revs, changed, true
}

// BumpGeneration advances the list-generation fence while holding the inventory lock, so a publication cannot pass
// the fence check and then install stale state after the generation changes.
func (i *Inventory) BumpGeneration(gen *atomic.Uint64) uint64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return gen.Add(1)
}

// SwitchGeneration advances the generation and clears the publication baseline atomically for an engine switch.
func (i *Inventory) SwitchGeneration(gen *atomic.Uint64) uint64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	value := gen.Add(1)
	i.key = ""
	i.keyLen.Store(0)
	i.probe, i.probeAt = nil, time.Time{}
	return value
}

// RememberProbe updates the stop-veto inventory without changing the published key or revisions. A sessions.list
// answer is the manager's own copy, not a publication through the push path.
func (i *Inventory) RememberProbe(list []proto.Session, incomplete bool, now time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.probe, i.probeAt = sessionexec.ProbePublication(i.probe, list, incomplete, now)
}

// Key returns the semantic key of the last recorded list.
func (i *Inventory) Key() string {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.key
}

// SetKey installs a key without replacing the inventory. Tests use it to simulate a list answer that updated the
// key before its wire write.
func (i *Inventory) SetKey(key string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.key = key
	i.keyLen.Store(int64(len(key)))
}

// ResetKey makes the next complete publication eligible even when its rows are unchanged.
func (i *Inventory) ResetKey() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.key = ""
	i.keyLen.Store(0)
}

// Probe returns the last complete inventory retained for stop vetoes.
func (i *Inventory) Probe() ([]proto.Session, time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.probe, i.probeAt
}

// SetProbe installs a probe inventory and timestamp.
func (i *Inventory) SetProbe(list []proto.Session, at time.Time) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.probe, i.probeAt = list, at
}

// ResetProbe drops the retained inventory, as an engine switch does.
func (i *Inventory) ResetProbe() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.probe, i.probeAt = nil, time.Time{}
}

// Rev returns the revision last recorded for a session.
func (i *Inventory) Rev(id string) int64 {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.revs[id]
}

// Rows returns the previous inventory's row count used to size the next build.
func (i *Inventory) Rows() int32 { return i.rows.Load() }

// SetRows records the latest gathered row count.
func (i *Inventory) SetRows(n int32) { i.rows.Store(n) }

// Incomplete returns the latest completeness flag.
func (i *Inventory) Incomplete() bool { return i.incomplete.Load() }

// SetIncomplete stores the latest completeness flag and reports the previous value.
func (i *Inventory) SetIncomplete(v bool) bool { return i.incomplete.Swap(v) }
