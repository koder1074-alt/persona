package assistant

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"

	"github.com/nwverse/persona/server/internal/node/codexqueue"
	"github.com/nwverse/persona/server/internal/proto"
)

// ListedCodexQueueTexts is the wire text of each entry the session list shows.
func ListedCodexQueueTexts(entries []CodexQueueEntry) []string {
	display := queueDisplay(entries)
	texts := make([]string, 0, len(entries))
	for i := range entries {
		if text := display[i]; codexqueue.Listed(text) && !InternalQueueInput(entries[i].Text(), false) {
			texts = append(texts, text)
		}
	}
	return texts
}

// CodexInternalCount counts real submissions hidden from composer indexes.
func CodexInternalCount(entries []CodexQueueEntry) int {
	count := 0
	for _, entry := range entries {
		if InternalQueueInput(entry.Text(), false) {
			count++
		}
	}
	return count
}

// CodexQueueRevision binds the displayed positions to the persistent submissions.
// A text-only optimistic projection cannot authorize a destructive edit.
func CodexQueueRevision(thread string, entries []CodexQueueEntry) string {
	display := queueDisplay(entries)
	ids := []string{thread}
	seen := make(map[string]bool)
	for i, e := range entries {
		internal := InternalQueueInput(e.Text(), false)
		if (codexqueue.Listed(display[i]) || internal) && (e.ID() == "" || seen[e.ID()]) {
			return ""
		}
		seen[e.ID()] = true
		if codexqueue.Listed(display[i]) || internal {
			ids = append(ids, e.ID())
		}
	}
	if len(ids) == 1 {
		return ""
	}
	raw, _ := json.Marshal(ids)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// PlanCodexQueueEdit projects the listed entries into display texts and images,
// validates the keep list, which holds positions among those, and partitions
// the edit into positions among all entries. An entry the session list leaves
// out is never dropped, and keeps its place among the ones that stay. ok is
// false when a kept position is out of range or repeated; the returned
// texts/images still populate the answer returned with the refusal.
func PlanCodexQueueEdit(entries []CodexQueueEntry, keep []int) (queue []string, images [][]proto.Image, drop, again []int, ok bool) {
	display := queueDisplay(entries)
	var listed []int // the entry at each listed position
	var shown []CodexQueueEntry
	for i, e := range entries {
		if text := display[i]; codexqueue.Listed(text) && !InternalQueueInput(e.Text(), false) {
			listed, shown = append(listed, i), append(shown, e)
			queue = append(queue, codexqueue.DisplayText(text))
		}
	}
	images = CodexQueueImages(shown)
	kept := map[int]bool{}
	for _, k := range keep {
		if k < 0 || k >= len(listed) || kept[listed[k]] {
			return queue, images, nil, nil, false
		}
		kept[listed[k]] = true
	}
	// The queue to end with: the kept ones take the places of the listed ones that stay, in the order of keep.
	var final []int
	next := 0
	for i := range entries {
		switch {
		case !codexqueue.Listed(display[i]) || InternalQueueInput(entries[i].Text(), false):
			final = append(final, i)
		case kept[i]:
			final = append(final, listed[keep[next]])
			next++
		}
	}
	same := 0
	for same < len(final) && final[same] == same {
		same++
	}
	moved := !slices.IsSorted(final[same:])
	if moved {
		for _, i := range final[same:] {
			if InternalQueueInput(entries[i].Text(), false) {
				// Codex has no atomic reorder. Moving this suffix would delete and recreate an
				// internal submission, changing its identity and FIFO position. Fail before writes.
				return queue, images, nil, nil, false
			}
		}
	}
	if moved {
		again = final[same:]
	}
	for i := same; i < len(entries); i++ {
		if !slices.Contains(final, i) {
			drop = append(drop, i)
		}
	}
	return queue, images, drop, again, true
}

// A standalone attachment normally has no list position. If a move leaves
// two identical inputs, expose the extra copy for removal without changing
// the payload that Codex receives.
func queueDisplay(entries []CodexQueueEntry) []string {
	texts := make([]string, len(entries))
	seen := make(map[[sha256.Size]byte]bool)
	for i, e := range entries {
		texts[i] = e.Text()
		if texts[i] != "" {
			continue
		}
		raw, _ := json.Marshal(e.inputs)
		key := sha256.Sum256(raw)
		if seen[key] {
			texts[i] = "📎"
		}
		seen[key] = true
	}
	return texts
}
