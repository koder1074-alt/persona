package proto

import (
	"encoding/json"
	"slices"
	"testing"

	"pgregory.net/rapid"
)

func TestWaitingQueued(t *testing.T) {
	written := func(at ...int) *SessionHierarchy { return &SessionHierarchy{QueuedUnconfirmed: at} }
	for _, tc := range []struct {
		name    string
		queued  []string
		relayed uint16
		h       *SessionHierarchy
		want    []string
	}{
		{name: "empty"},
		{name: "waiting", queued: []string{"a", "b"}, want: []string{"a", "b"}},
		{name: "written, not confirmed", queued: []string{"a"}, h: written(0)},
		{name: "one written, one waiting", queued: []string{"a", "b"}, h: written(0), want: []string{"b"}},
		{name: "positions outside the runtime's own part", queued: []string{"a", "relayed"}, relayed: 1, h: written(0, 0, 1, 7, -1)},
		{name: "relayed only", queued: []string{"relayed"}, relayed: 1},
		{name: "list cut away", relayed: 3, h: written(0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := WaitingQueued(Session{Queued: tc.queued, QueuedRelayed: tc.relayed, Hierarchy: tc.h}); !slices.Equal(got, tc.want) {
				t.Errorf("WaitingQueued = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestHiddenInternalQueueCount(t *testing.T) {
	var s Session
	if s.QueuedInternal() != 0 || s.HasQueuedInput() {
		t.Fatalf("zero row has hidden work: %+v", s)
	}
	s.Queued = []string{"user"}
	s.SetQueuedInternal(2)
	s.SetQueuedInternalUnconfirmed(1)
	if s.QueuedInternal() != 2 || !s.HasQueuedInput() || WaitingQueuedCount(s) != 2 {
		t.Fatalf("unknown hidden delivery must not block: count=%d waiting=%d", s.QueuedInternal(), WaitingQueuedCount(s))
	}
	s.SetQueuedInternalUnconfirmed(0)
	s.Hierarchy.QueuedUnconfirmed = []int{0}
	if got := WaitingQueuedCount(s); got != 2 {
		t.Fatalf("waiting after unconfirmed visible entry=%d, want 2 hidden only", got)
	}
	s.Hierarchy.QueuedUnconfirmed = nil
	raw, err := s.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var decoded Session
	if err := decoded.UnmarshalJSON(raw); err != nil {
		t.Fatal(err)
	}
	if decoded.QueuedInternal() != 2 || !slices.Equal(decoded.Queued, []string{"user"}) {
		t.Fatalf("decoded queued=%v internal=%d", decoded.Queued, decoded.QueuedInternal())
	}
	var unconfirmed Session
	unconfirmed.SetQueuedInternal(2)
	unconfirmed.SetQueuedInternalUnconfirmed(1)
	rawUnconfirmed, _ := unconfirmed.MarshalJSON()
	var decodedUnconfirmed Session
	if err := decodedUnconfirmed.UnmarshalJSON(rawUnconfirmed); err != nil || decodedUnconfirmed.QueuedInternalUnconfirmed() != 1 {
		t.Fatalf("decoded internal unconfirmed=%d err=%v", decodedUnconfirmed.QueuedInternalUnconfirmed(), err)
	}
	s.CutLegacyList()
	if s.HasQueuedInput() || s.QueuedInternal() != 0 || s.QueuedRelayed != 0 {
		t.Fatalf("list cut left queue state: %+v", s)
	}
	s.SetQueuedInternal(0)
	s.SetQueuedInternalUnconfirmed(0)
	if s.Hierarchy != nil {
		t.Fatal("zero internal count retained empty hierarchy")
	}

	orphan := Session{}
	orphan.SetQueuedInternalUnconfirmed(1)
	orphan.SetQueuedInternal(0)
	if orphan.QueuedInternalUnconfirmed() != 0 || orphan.Hierarchy != nil {
		t.Fatalf("orphan hidden-unconfirmed state survived zero internal count: %+v", orphan.Hierarchy)
	}
}

func TestLegacyQueuedRowsPreserveBusyAndUnconfirmedPositions(t *testing.T) {
	row := Session{Queued: []string{"A", "relay"}, QueuedRelayed: 1}
	row.SetQueuedInternal(1)
	list := []Session{row}
	if got := LegacyQueuedRows(list, true); len(got[0].Queued) != 2 || got[0].QueuedInternal() != 1 {
		t.Fatalf("capable projection=%q internal=%d", got[0].Queued, got[0].QueuedInternal())
	}
	got := LegacyQueuedRows(list, false)
	if len(got[0].Queued) != 3 || got[0].Queued[1] == "" || got[0].QueuedInternal() != 0 || WaitingQueuedCount(got[0]) != 2 {
		t.Fatalf("legacy projection=%q internal=%d waiting=%d", got[0].Queued, got[0].QueuedInternal(), WaitingQueuedCount(got[0]))
	}
	if len(row.Queued) != 2 || row.QueuedInternal() != 1 {
		t.Fatal("legacy projection mutated its input")
	}
	row.SetQueuedInternalUnconfirmed(1)
	got = LegacyQueuedRows([]Session{row}, false)
	if WaitingQueuedCount(got[0]) != 1 || !slices.Contains(got[0].Hierarchy.QueuedUnconfirmed, 1) || got[0].Queued[2] != "relay" {
		t.Fatalf("legacy unknown receipt: waiting=%d unconfirmed=%v queued=%q", WaitingQueuedCount(got[0]), got[0].Hierarchy.QueuedUnconfirmed, got[0].Queued)
	}
}

func TestOldManagerDecodeIgnoresInternalFieldsButKeepsBusyQueue(t *testing.T) {
	row := Session{}
	row.SetQueuedInternal(1)
	row.SetQueuedInternalUnconfirmed(1)
	wire, err := row.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire, &fields); err != nil {
		t.Fatal(err)
	}
	delete(fields, "queued_internal")
	delete(fields, "queued_internal_unconfirmed")
	legacy, _ := json.Marshal(fields)
	var old Session
	if err := old.UnmarshalJSON(legacy); err != nil {
		t.Fatal(err)
	}
	old.Queued = row.RestoreLegacyQueuedInternal()
	old.Hierarchy = &SessionHierarchy{QueuedUnconfirmed: []int{0}}
	if len(old.Queued) != 1 || !old.HasQueuedInput() || WaitingQueuedCount(old) != 0 {
		t.Fatalf("old manager queued=%q waiting=%d", old.Queued, WaitingQueuedCount(old))
	}
}

// Whatever the row says, a message that still waits is listed, in order, and one already written never is.
func TestWaitingQueuedProperties(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		queued := rapid.SliceOfN(rapid.StringN(0, 3, -1), 0, 6).Draw(t, "queued")
		relayed := rapid.Uint16Range(0, 8).Draw(t, "relayed")
		written := rapid.SliceOfN(rapid.IntRange(-2, 8), 0, 8).Draw(t, "written")
		before := slices.Clone(queued)
		own := queued[:max(0, len(queued)-int(relayed))]
		var want []string
		for i, text := range own {
			if !slices.Contains(written, i) {
				want = append(want, text)
			}
		}
		s := Session{Queued: queued, QueuedRelayed: relayed, Hierarchy: &SessionHierarchy{QueuedUnconfirmed: written}}
		if got := WaitingQueued(s); !slices.Equal(got, want) {
			t.Fatalf("WaitingQueued = %q, want %q of the runtime's own %q", got, want, own)
		}
		if !slices.Equal(queued, before) {
			t.Fatalf("the row's queue changed from %q to %q", before, queued)
		}
		s.Hierarchy = nil
		if got := WaitingQueued(s); !slices.Equal(got, own) {
			t.Fatalf("with nothing unconfirmed %q wait, want all of %q", got, own)
		}
	})
}
