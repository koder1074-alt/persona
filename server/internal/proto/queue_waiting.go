package proto

import "slices"

// QueuedInternal is the number of hidden inputs held by the runtime. It lives in sparse session
// metadata so an ordinary row keeps its allocation size.
func (s Session) QueuedInternal() int {
	if s.Hierarchy == nil {
		return 0
	}
	return int(s.Hierarchy.QueuedInternal)
}

// QueuedInternalUnconfirmed is the hidden counterpart of QueuedUnconfirmed.
func (s Session) QueuedInternalUnconfirmed() int {
	if s.Hierarchy == nil {
		return 0
	}
	return int(s.Hierarchy.QueuedInternalUnconfirmed)
}

// SetQueuedInternalUnconfirmed records how many hidden entries have unknown delivery outcomes.
func (s *Session) SetQueuedInternalUnconfirmed(n int) {
	h := s.hierarchy()
	h.QueuedInternalUnconfirmed = uint16(min(max(n, 0), 65535))
	s.setHierarchy(h)
}

// SetQueuedInternal records how many internal inputs the display projection omitted.
func (s *Session) SetQueuedInternal(n int) {
	n = min(max(n, 0), 65535)
	if n == 0 && s.Hierarchy == nil {
		return
	}
	if s.Hierarchy != nil && int(s.Hierarchy.QueuedInternal) == n && (n != 0 || s.Hierarchy.QueuedInternalUnconfirmed == 0) {
		return
	}
	h := s.hierarchy()
	h.QueuedInternal = uint16(n)
	if n == 0 {
		h.QueuedInternalUnconfirmed = 0
	}
	s.setHierarchy(h)
	if s.Hierarchy != nil && s.Hierarchy.empty() {
		s.Hierarchy = nil
	}
}

// SetQueue updates the visible texts and the hidden real-queue count together.
func (s *Session) SetQueue(texts []string, internal ...int) {
	s.Queued = texts
	if len(internal) > 0 {
		s.SetQueuedInternal(internal[0])
	}
}

// RestoreLegacyQueuedInternal returns the pre-capability queue projection: owner-visible entries, then hidden
// runtime entries, then manager relays. It does not mutate s or its shared backing array.
func (s Session) RestoreLegacyQueuedInternal() []string {
	count := s.QueuedInternal()
	if count == 0 {
		return s.Queued
	}
	hidden := make([]string, count)
	for i := range hidden {
		hidden[i] = "Persona supervision is queued" // compatibility only; never sent to a capable manager
	}
	relayed := min(int(s.QueuedRelayed), len(s.Queued))
	own := s.Queued[:len(s.Queued)-relayed]
	out := make([]string, 0, len(s.Queued)+len(hidden))
	out = append(out, own...)
	out = append(out, hidden...)
	out = append(out, s.Queued[len(s.Queued)-relayed:]...)
	return out
}

// ApplyLegacyQueuedInternal switches a copy of the row to the pre-capability queue contract. Hidden entries become
// ordinary busy placeholders, and their unknown-delivery entries become old-style unconfirmed positions. Owner-visible
// positions do not move because placeholders are inserted after the runtime-owned part and before manager relays.
func (s *Session) ApplyLegacyQueuedInternal() {
	hidden := s.QueuedInternal()
	if hidden == 0 {
		return
	}
	unconfirmed := min(s.QueuedInternalUnconfirmed(), hidden)
	own := OwnQueuedLen(*s)
	s.Queued = s.RestoreLegacyQueuedInternal()
	h := s.hierarchy()
	h.QueuedInternal, h.QueuedInternalUnconfirmed = 0, 0
	for i := 0; i < unconfirmed; i++ {
		h.QueuedUnconfirmed = append(h.QueuedUnconfirmed, own+i)
	}
	s.setHierarchy(h)
}

// LegacyQueuedRows copies only rows whose queue representation changes for a manager without queued_internal.
// Capable peers receive the original slice and no prompt text is added to the wire.
func LegacyQueuedRows(list []Session, capable bool) []Session {
	if capable {
		return list
	}
	var out []Session
	for i := range list {
		if list[i].QueuedInternal() == 0 {
			continue
		}
		if out == nil {
			out = slices.Clone(list)
		}
		out[i].ApplyLegacyQueuedInternal()
	}
	if out != nil {
		return out
	}
	return list
}

// HasQueuedInput reports whether the row's Queued projection is non-empty or the runtime still holds
// hidden internal inputs. It preserves the old len(Queued)>0 checks while adding the omitted work.
func (s Session) HasQueuedInput() bool {
	return len(s.Queued) > 0 || s.QueuedInternal() > 0
}

// HasQueuedInput accepts both row values and row pointers.
func HasQueuedInput[S Session | *Session](s S) bool {
	switch row := any(s).(type) {
	case Session:
		return row.HasQueuedInput()
	case *Session:
		return row != nil && row.HasQueuedInput()
	default:
		return false
	}
}

// OwnQueuedLen is the runtime's visible queue length before manager-held relays.
func OwnQueuedLen(s Session) int {
	return max(0, len(s.Queued)-int(s.QueuedRelayed))
}

// WaitingQueued is the messages in s's own runtime queue that still wait to be sent: neither the relayed ones nor those
// already written whose delivery is unconfirmed (QueuedUnconfirmed). The runtime passes the unconfirmed ones over, and
// one can stay for good (#41339), so they hold nothing else back. It can share s.Queued: do not change it.
func WaitingQueued(s Session) []string {
	own := s.Queued[:OwnQueuedLen(s)]
	if s.Hierarchy == nil || !slices.ContainsFunc(s.Hierarchy.QueuedUnconfirmed, func(i int) bool { return i >= 0 && i < len(own) }) {
		return own
	}
	waiting := make([]string, 0, len(own))
	for i, text := range own {
		if !slices.Contains(s.Hierarchy.QueuedUnconfirmed, i) {
			waiting = append(waiting, text)
		}
	}
	return waiting
}

// WaitingQueuedCount counts real waiting runtime inputs, including confirmed hidden internal ones. Visible
// unconfirmed entries are excluded exactly as in WaitingQueued; QueuedInternalUnconfirmed subtracts hidden
// entries whose delivery outcome is unknown rather than assuming every internal runtime has a command receipt.
func WaitingQueuedCount(s Session) int {
	return len(WaitingQueued(s)) + max(0, s.QueuedInternal()-s.QueuedInternalUnconfirmed())
}
