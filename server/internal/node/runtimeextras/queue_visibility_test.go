package runtimeextras

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestHideInternalQueuedMapsVisibleIndexesAndRelayTail(t *testing.T) {
	supervision := prompts.RelayMessageText("internal digest", &proto.MessageSource{Kind: proto.SourceSupervision}, "relay-s")
	userQuoted := prompts.ProtectUserMessage(supervision)
	row := proto.Session{
		Queued:        []string{supervision, "A", supervision, "B", "relay"},
		QueuedRelayed: 1,
		Hierarchy:     &proto.SessionHierarchy{QueuedUnconfirmed: []int{0, 1, 2, 3, 4}},
	}
	originalHierarchy := row.Hierarchy
	hideInternalQueued(&row)
	if !slices.Equal(row.Queued, []string{"A", "B", "relay"}) || row.QueuedInternal() != 2 || row.QueuedRelayed != 1 {
		t.Fatalf("queued=%q internal=%d relayed=%d", row.Queued, row.QueuedInternal(), row.QueuedRelayed)
	}
	if !slices.Equal(row.Hierarchy.QueuedUnconfirmed, []int{0, 1, 2}) {
		t.Fatalf("unconfirmed=%v", row.Hierarchy.QueuedUnconfirmed)
	}
	if row.Hierarchy == originalHierarchy || !slices.Equal(originalHierarchy.QueuedUnconfirmed, []int{0, 1, 2, 3, 4}) {
		t.Fatal("projection mutated the shared hierarchy")
	}
	hideInternalQueued(&row)
	if row.QueuedInternal() != 2 {
		t.Fatalf("projection was not idempotent: %d", row.QueuedInternal())
	}

	owner := proto.Session{Queued: []string{userQuoted, "ordinary"}}
	hideInternalQueued(&owner)
	if !slices.Equal(owner.Queued, []string{userQuoted, "ordinary"}) || owner.QueuedInternal() != 0 {
		t.Fatalf("owner-authored text was hidden: %q %d", owner.Queued, owner.QueuedInternal())
	}
}

func TestTranscriptQueueAcceptsHiddenOnlySnapshot(t *testing.T) {
	row := proto.Session{Status: proto.StatusWorking}
	TranscriptQueue(&row, nil, 1)
	if len(row.Queued) != 0 || row.QueuedInternal() != 1 {
		t.Fatalf("hidden-only transcript queue: queued=%v internal=%d", row.Queued, row.QueuedInternal())
	}

	empty := proto.Session{Status: proto.StatusWorking}
	TranscriptQueue(&empty, nil, 0)
	if empty.Hierarchy != nil {
		t.Fatalf("empty transcript queue created hierarchy state: %+v", empty.Hierarchy)
	}
}
