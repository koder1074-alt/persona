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
			retain := FailedStart(book, id, tc.startID, tc.complete, nil, tc.uncertain, func() ([]proto.Session, bool) {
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
			forget()
		})
	}
}
