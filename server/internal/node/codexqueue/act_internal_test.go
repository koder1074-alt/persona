package codexqueue

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestEditRemainingPreservesInterleavedInternalCount(t *testing.T) {
	hidden := prompts.RelayMessageText("hidden supervision", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-hidden")
	wire := &queueWire{answers: map[string]func(map[string]any) (any, error){
		"thread/queue/list": func(map[string]any) (any, error) {
			return map[string]any{"data": []any{queued("s0", hidden), queued("a", "A"), queued("s1", hidden), queued("b", "B")}}, nil
		},
	}}
	edit, err := PlanEdit([]int{1}, []string{"A", "B"})
	if err != nil {
		t.Fatal(err)
	}
	entry, err := edit.Find(t.Context(), NewThread(wire.call, "thread-1"))
	if err != nil || entry.ID() != "a" {
		t.Fatalf("find=%q err=%v", entry.ID(), err)
	}
	texts, _, internal := ProjectSnapshot(edit.Remaining())
	if internal != 2 || !slices.Equal(texts, []string{"B"}) {
		t.Fatalf("remaining texts=%v internal=%d", texts, internal)
	}
}

func TestSteerRemainingPreservesInterleavedInternalCount(t *testing.T) {
	hidden := prompts.RelayMessageText("hidden supervision", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-hidden")
	entries := []map[string]any{queued("s0", hidden), queued("a", "A"), queued("s1", hidden), queued("b", "B")}
	remaining := slices.Clone(entries)
	wire := &queueWire{answers: map[string]func(map[string]any) (any, error){
		"thread/queue/list": func(map[string]any) (any, error) {
			return map[string]any{"data": remaining}, nil
		},
		"thread/queue/delete": func(p map[string]any) (any, error) {
			id := p["queuedSubmissionId"]
			remaining = slices.DeleteFunc(remaining, func(entry map[string]any) bool { return entry["id"] == id })
			return map[string]any{"deleted": true}, nil
		},
		"turn/steer": func(map[string]any) (any, error) { return map[string]any{"turnId": "turn-1"}, nil },
	}}
	queue := NewThread(wire.call, "thread-1")
	before, err := queue.List(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	left, err := queue.Steer(t.Context(), Revision("thread-1", before), "turn-1", neverConsumed(), func(Entry) {})
	if err != nil {
		t.Fatal(err)
	}
	texts, _, internal := ProjectSnapshot(left)
	if internal != 2 || !slices.Equal(texts, []string{"B"}) {
		t.Fatalf("remaining texts=%v internal=%d", texts, internal)
	}
}
