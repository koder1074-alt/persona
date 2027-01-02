package keptwatch

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestFailedStartRetentionRequiresRecoverableUncertainLegacyStart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		startID   string
		complete  bool
		uncertain bool
		retain    bool
	}{
		{name: "uncertain complete legacy", complete: true, uncertain: true, retain: true},
		{name: "definitely not sent", complete: true},
		{name: "incomplete baseline", uncertain: true},
		{name: "preassigned recipient", startID: "child-given", complete: true, uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			book := &relayfold.HandoverBook{}
			book.Bind(func() relayfold.HandoverStore { return nil }, nil)
			id, forget := book.ForOpening("main", "", "New", "main", "owner-1")
			if tc.complete {
				book.NoteOpeningSessions(id, nil, true)
			}
			if tc.startID != "" {
				book.BindOpening(id, tc.startID, "")
			}
			retain := FailedStart(book, "main", id, tc.startID, tc.complete, nil, tc.uncertain, func() ([]proto.Session, bool) {
				return nil, false
			})
			if retain != tc.retain {
				t.Fatalf("retain = %t, want %t", retain, tc.retain)
			}
			if !retain {
				forget()
			}
			_, pending := book.Pending[id]
			if pending != retain {
				t.Fatalf("pending = %t, want retained = %t", pending, retain)
			}
			if tc.startID != "" && tc.uncertain {
				if e, ok := book.Entry(id); !ok || e.State != relayfold.HandoverQueued || e.Code != relayfold.HandoverStartUncertain {
					t.Fatalf("preassigned uncertain entry = %+v, ok=%v", e, ok)
				}
			}
			forget()
		})
	}
}

func TestFailedStartClearsRetainedLegacyOpeningOnUncertainUnquotedStart(t *testing.T) {
	book := &relayfold.HandoverBook{}
	book.Bind(func() relayfold.HandoverStore { return nil }, nil)
	oldID, forgetOld := book.ForOpening("main", "", "Old", "main", "owner-1")
	defer forgetOld()
	book.NoteOpeningSessions(oldID, nil, true)
	if !book.KeepLegacyUncertain(oldID) {
		t.Fatal("retain old legacy opening")
	}

	// Pre-dispatch or not-sent unquoted failure must not clear the retained opening.
	if FailedStart(book, "main", "", "", false, nil, false, nil) {
		t.Fatal("not-sent unquoted failure must not retain")
	}
	if !book.LegacyUncertain(oldID) {
		t.Fatal("not-sent unquoted failure dropped retained legacy opening")
	}

	// Uncertain unquoted start without a preassigned ID must clear older unresolved recovery regardless of node capability.
	if FailedStart(book, "main", "", "", false, nil, true, nil) {
		t.Fatal("uncertain unquoted failure must not retain")
	}
	if book.LegacyUncertain(oldID) {
		t.Fatal("uncertain unquoted failure left older unresolved legacy opening behind")
	}
}
