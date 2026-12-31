package runtimeextras

import (
	"slices"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// TranscriptQueue lists on the row of a working session what waits in its Claude transcript. What waits in the runtime
// itself is on the row already and stays (Orca, T3 Code, #41192), including count-only internal inputs. When neither a
// visible nor a hidden runtime input remains, the transcript's queue is what the runtime handed over and Claude has not
// read. Claude has those, so the runtime can neither change them nor send them sooner, and the row does not offer it.
func TranscriptQueue(s *proto.Session, queue []string, internal ...int) {
	hiddenOnly := len(internal) > 0 && internal[0] > 0
	if proto.HasQueuedInput(s) || len(queue) == 0 && !hiddenOnly || s.Status != proto.StatusWorking && s.Status != proto.StatusBlocked {
		return
	}
	s.SetQueue(queue, internal...)
	if s.Capabilities != nil {
		caps := *s.Capabilities // rows share it
		caps.QueueEdit, caps.QueueSendNow = proto.Bool(false), proto.Bool(false)
		s.Capabilities = &caps
	}
}

// hideInternalQueued is the final Node projection boundary for runtimes that do not
// already separate their real queue from the composer projection. It only inspects
// structured delivery provenance; ordinary owner text is never matched by wording.
// The complete runtime queue remains available to the runtime's write/recovery code.
func hideInternalQueued(s *proto.Session) {
	own := max(0, len(s.Queued)-int(s.QueuedRelayed))
	if own == 0 {
		return
	}
	hidden := 0
	for _, text := range s.Queued[:own] {
		if structuredSupervision(text) {
			hidden++
		}
	}
	if hidden == 0 {
		return
	}
	visible := make([]string, 0, len(s.Queued))
	oldToNew := make(map[int]int, own)
	internalAt := make([]bool, own)
	for i, text := range s.Queued {
		internal := i < own && structuredSupervision(text)
		if internal {
			internalAt[i] = true
			continue
		}
		oldToNew[i] = len(visible)
		visible = append(visible, text)
	}
	s.Queued = visible
	s.SetQueuedInternal(s.QueuedInternal() + hidden)
	if h := s.Hierarchy; h != nil && len(h.QueuedUnconfirmed) > 0 {
		unconfirmed := make([]int, 0, len(h.QueuedUnconfirmed))
		hiddenUnconfirmed := 0
		for _, i := range h.QueuedUnconfirmed {
			if i >= 0 && i < own && internalAt[i] {
				hiddenUnconfirmed++
				continue
			}
			if at, ok := oldToNew[i]; ok {
				unconfirmed = append(unconfirmed, at)
			} else {
				unconfirmed = append(unconfirmed, i) // malformed/out-of-range values retain their old behavior
			}
		}
		cp := *h
		cp.QueuedUnconfirmed = slices.Clip(unconfirmed)
		s.Hierarchy = &cp
		s.SetQueuedInternalUnconfirmed(s.QueuedInternalUnconfirmed() + hiddenUnconfirmed)
	}
}

func structuredSupervision(text string) bool {
	source := prompts.StructuredItemSource(proto.Item{Role: "user", Kind: proto.KindText, Text: text})
	return source != nil && source.Kind == proto.SourceSupervision
}
