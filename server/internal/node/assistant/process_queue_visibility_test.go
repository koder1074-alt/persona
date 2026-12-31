package assistant

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestVisibleQueueIndexesPreserveRealOrder(t *testing.T) {
	supervision := prompts.RelayMessageText("📋 督办：你派出去的任务有 1 个要你处理\n这是 Persona 的督办消息", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-1")
	q := []agentexec.ProcessInput{
		{ID: "s0", Text: supervision, Supervision: true},
		{ID: "u0", Text: "user A"},
		{ID: "s1", Text: "supervision legacy", Supervision: true},
		{ID: "u1", Text: "user B"},
		{ID: "u2", Text: "user A"},
	}
	visible, internal := VisibleQueueIndexes(q)
	if !slices.Equal(visible, []int{1, 3, 4}) || !slices.Equal(internal, []int{0, 2}) {
		t.Fatalf("visible=%v internal=%v", visible, internal)
	}
	if got := QueueTexts(q); !slices.Equal(got, []string{"user A", "user B", "user A"}) {
		t.Fatalf("visible texts=%q", got)
	}
	if got := AllQueueTexts(q); len(got) != len(q) {
		t.Fatalf("audit queue lost entries: %q", got)
	}
	userQuoted := prompts.ProtectUserMessage(supervision)
	if InternalQueueInput(userQuoted, false) {
		t.Fatal("owner-authored supervision-shaped text was hidden")
	}
	ordinary := prompts.RelayMessageText("ordinary relay", &proto.MessageSource{Kind: proto.SourceConversation}, "relay-2")
	if InternalQueueInput(ordinary, false) {
		t.Fatal("ordinary conversation relay was hidden")
	}
}
