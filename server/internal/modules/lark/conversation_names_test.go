package lark

import (
	"context"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

type countingConversationNamer struct {
	fakeCore
	batch, single int
}

func (h *countingConversationNamer) ConversationNames(sessions []proto.Session, main string) map[string]string {
	h.batch++
	names := make(map[string]string, len(sessions))
	for _, sess := range sessions {
		names[sess.SessionID] = sess.Title
	}
	return names
}

func (h *countingConversationNamer) ConversationName(sess proto.Session, main string) string {
	h.single++
	return sess.Title
}

func TestConversationsCardUsesBatchConversationNames(t *testing.T) {
	svc := newTestService(t, newFakeHub())
	svc.ch().sessions["server"] = []proto.Session{{SessionID: "c1", Title: "Direction"}}
	counter := &countingConversationNamer{fakeCore: svc}
	turns := newTurns(host{Host: counter, Start: given(svc)})
	core := core{h: turns.h, t: turns}
	if _, _ = core.conversationsCard(context.Background()); counter.batch != 1 || counter.single != 0 {
		t.Fatalf("batch=%d single=%d, want one batch and no single lookup", counter.batch, counter.single)
	}
}

func TestListCommandUsesBatchConversationNames(t *testing.T) {
	svc := newTestService(t, newFakeHub())
	svc.ch().sessions["server"] = []proto.Session{{SessionID: "c1", Title: "Direction"}}
	counter := &countingConversationNamer{fakeCore: svc}
	turns := newTurns(host{Host: counter, Start: given(svc)})
	core := core{h: turns.h, t: turns}
	core.botCommand(context.Background(), FeishuFeatures{Main: true}, "om_list", "/list", "", "")
	if counter.batch != 1 || counter.single != 0 {
		t.Fatalf("/list batch=%d single=%d, want one batch and no single lookup", counter.batch, counter.single)
	}
}
