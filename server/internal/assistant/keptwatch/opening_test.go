package keptwatch

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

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

type flakyHandoverStore struct {
	failRead bool
	raw      []byte
}

func (s *flakyHandoverStore) Setting(_ context.Context, _ string, out any) (bool, error) {
	if s.failRead {
		return false, errors.New("handovers unavailable")
	}
	if len(s.raw) == 0 {
		return false, nil
	}
	return true, json.Unmarshal(s.raw, out)
}

func (s *flakyHandoverStore) PutSetting(_ context.Context, _ string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.raw = raw
	return nil
}

func TestSettlementReadFailureRetainsPendingOpeningForSuccessAndUncertainStart(t *testing.T) {
	for _, tc := range []struct {
		name      string
		uncertain bool
	}{
		{name: "successful start settlement read failure"},
		{name: "uncertain preassigned start settlement read failure", uncertain: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &flakyHandoverStore{failRead: true}
			book := &relayfold.HandoverBook{}
			book.Bind(func() relayfold.HandoverStore { return store }, nil)
			id, forget := book.ForOpening("main", "", "New", "main", "owner-1")
			startID := BeginOpening(book, id, true, nil, false, func() string { return "child-pre" })

			if tc.uncertain {
				if !FailedStart(book, "main", id, startID, false, nil, true, nil) {
					t.Fatal("FailedStart must retain Pending when SettleOpening cannot load the handover store")
				}
				forget = func() {}
			} else {
				forget = SettledForget(book, id, startID, "child-pre", "Child", forget)
			}
			forget()
			if !book.OpeningPending(id) {
				t.Fatal("pending opening was dropped after settlement read failure")
			}

			// Once the handover store recovers, the child's reply must still match and settle the opening.
			store.failRead = false
			if !book.HasOpen("child-pre", "main", nil) {
				t.Fatal("retained pending opening was not recognized after store recovery")
			}
			gotID, release := book.ToAnswer("child-pre", "main", nil)
			defer release()
			if gotID != id {
				t.Fatalf("ToAnswer = %q, want %q", gotID, id)
			}
			book.WentIn("main", "child-pre", "", gotID, time.Now().UTC())
			if e, ok := book.Entry(id); !ok || e.State != relayfold.HandoverAnswered {
				t.Fatalf("settled entry = %+v, ok=%v, want answered", e, ok)
			}
		})
	}
}

func TestBindStartedOpeningBindsBeforeOriginAndRelease(t *testing.T) {
	store := &flakyHandoverStore{}
	book := &relayfold.HandoverBook{}
	book.Bind(func() relayfold.HandoverStore { return store }, nil)
	id, forget := book.ForOpening("main", "", "Initial", "main", "owner-1")
	defer forget()
	BeginOpening(book, id, false, []proto.Session{{SessionID: "main"}}, true, nil)

	// No-op without opening context or actual session ID.
	BindStartedOpening(t.Context(), book, "child-1")
	BindStartedOpening(WithConversationOpening(t.Context(), id), book, "")
	if book.HasOpen("child-1", "main", nil) {
		t.Fatal("opening bound without both opening context and session ID")
	}

	// Binding records child-1 immediately while preserving initial title until settlement supplies a final one.
	BindStartedOpening(WithConversationOpening(t.Context(), id), book, "child-1")
	if !book.HasOpen("child-1", "main", nil) {
		t.Fatal("bound pending opening not recognized by HasOpen")
	}
	if book.HasOpen("other-child", "main", nil) {
		t.Fatal("unrelated child matched bound opening")
	}
	if got := book.Pending[id].ToTitle; got != "Initial" {
		t.Fatalf("BindStartedOpening clobbered existing title: got %q, want %q", got, "Initial")
	}
}
