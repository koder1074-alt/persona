package fleetinventory

import (
	"slices"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestApplyQueuedPreservesHiddenNodeCountAndRelayTail(t *testing.T) {
	row := proto.Session{Queued: []string{"user A"}}
	row.SetQueuedInternal(2)
	ApplyQueuedAndUndelivered(&row, []string{"from another conversation"}, nil)
	if !slices.Equal(row.Queued, []string{"user A", "from another conversation"}) || row.QueuedRelayed != 1 {
		t.Fatalf("queue=%q relayed=%d", row.Queued, row.QueuedRelayed)
	}
	if row.QueuedInternal() != 2 || proto.OwnQueuedLen(row) != 1 {
		t.Fatalf("internal=%d own=%d", row.QueuedInternal(), proto.OwnQueuedLen(row))
	}
	if got := proto.WaitingQueuedCount(row); got != 3 { // user A + two hidden; relay excluded
		t.Fatalf("runtime waiting=%d, want 3", got)
	}
	if !proto.HasQueuedInput(row) || row.QueuedRelayed == 0 {
		t.Fatal("mixed queue no longer counts as pending work")
	}
}
