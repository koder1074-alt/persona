package keptwatch

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/sessionauth"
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

func TestFailedStartWithoutCompleteBaselineClearsOlderLegacyOpening(t *testing.T) {
	book := &relayfold.HandoverBook{}
	book.Bind(func() relayfold.HandoverStore { return nil }, nil)
	oldID, forgetOld := book.ForOpening("main", "", "Old", "main", "owner-1")
	defer forgetOld()
	book.NoteOpeningSessions(oldID, []proto.Session{{SessionID: "main", Assistant: true}}, true)
	if !book.KeepLegacyUncertain(oldID) {
		t.Fatal("retain old legacy opening")
	}

	// A later quoted start without a complete baseline that definitely did not send must not clear oldID.
	notSentID, forgetNotSent := book.ForOpening("main", "", "NotSent", "main", "owner-2")
	if FailedStart(book, "main", notSentID, "", false, nil, false, nil) {
		t.Fatal("not-sent opening without baseline must not retain")
	}
	forgetNotSent()
	if !book.LegacyUncertain(oldID) {
		t.Fatal("not-sent later opening dropped older retained legacy opening")
	}

	// A later quoted start without a complete baseline that may have started is discarded and must clear oldID
	// so the discarded start's child cannot steal oldID.
	newerID, forgetNewer := book.ForOpening("main", "", "Newer", "main", "owner-3")
	if FailedStart(book, "main", newerID, "", false, nil, true, nil) {
		t.Fatal("uncertain opening without baseline must not retain")
	}
	forgetNewer()
	if book.LegacyUncertain(oldID) || book.OpeningPending(oldID) {
		t.Fatal("discarded uncorrelatable uncertain start left older unresolved legacy opening pending")
	}
	if asker := book.LegacyUncertainAsker("main", "child-from-newer"); asker != "" {
		t.Fatalf("LegacyUncertainAsker still matched older opening after uncorrelatable start: %q", asker)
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

func TestObserveIsolatedLegacySessions(t *testing.T) {
	cat := sessionauth.NewStartCatalog("", "spawned", false, false, "main")
	want := []proto.Session{{SessionID: "child-1"}}

	t.Run("isolated_single_start_recovers", func(t *testing.T) {
		var starts sessionauth.Starts
		beforeSeq, beforeIdle := starts.IdleSeq("server")
		done := starts.Begin("server", "", cat)
		// Unrelated start on another machine must not block "server".
		otherDone := starts.Begin("other-box", "", cat)
		defer otherDone()
		done()

		called := false
		got, ok := ObserveIsolatedLegacySessions(&starts, "server", beforeSeq, beforeIdle, func() ([]proto.Session, bool) {
			called = true
			return want, true
		})
		if !called || !ok || len(got) != 1 || got[0].SessionID != "child-1" {
			t.Fatalf("isolated start did not observe: called=%v ok=%v got=%+v", called, ok, got)
		}
	})

	t.Run("prior_active_start_defers", func(t *testing.T) {
		var starts sessionauth.Starts
		prior := starts.Begin("server", "", cat)
		beforeSeq, beforeIdle := starts.IdleSeq("server")
		done := starts.Begin("server", "", cat)
		prior()
		done()

		called := false
		if _, ok := ObserveIsolatedLegacySessions(&starts, "server", beforeSeq, beforeIdle, func() ([]proto.Session, bool) {
			called = true
			return want, true
		}); ok || called {
			t.Fatalf("prior active start was not deferred: called=%v ok=%v", called, ok)
		}
	})

	t.Run("overlapping_sibling_still_active_or_exited_defers", func(t *testing.T) {
		for _, releaseSibling := range []bool{false, true} {
			var starts sessionauth.Starts
			beforeSeq, beforeIdle := starts.IdleSeq("server")
			done := starts.Begin("server", "", cat)
			sib := starts.Begin("server", "", cat)
			if releaseSibling {
				sib()
			} else {
				defer sib()
			}
			done()

			called := false
			if _, ok := ObserveIsolatedLegacySessions(&starts, "server", beforeSeq, beforeIdle, func() ([]proto.Session, bool) {
				called = true
				return want, true
			}); ok || called {
				t.Fatalf("releaseSibling=%v: overlapping sibling was not deferred: called=%v ok=%v", releaseSibling, called, ok)
			}
		}
	})

	t.Run("sibling_starts_during_list_defers", func(t *testing.T) {
		for _, releaseDuring := range []bool{false, true} {
			var starts sessionauth.Starts
			beforeSeq, beforeIdle := starts.IdleSeq("server")
			done := starts.Begin("server", "", cat)
			done()

			var late func()
			_, ok := ObserveIsolatedLegacySessions(&starts, "server", beforeSeq, beforeIdle, func() ([]proto.Session, bool) {
				late = starts.Begin("server", "", cat)
				if releaseDuring {
					late()
				}
				return want, true
			})
			if !releaseDuring && late != nil {
				late()
			}
			if ok {
				t.Fatalf("releaseDuring=%v: sibling starting during list was not rejected", releaseDuring)
			}
		}
	})

	t.Run("aside_start_defers", func(t *testing.T) {
		var starts sessionauth.Starts
		beforeSeq, beforeIdle := starts.IdleSeq("server")
		done := starts.Begin("server", "", cat)
		asideDone := starts.BeginAside("server", "main")
		defer asideDone()
		done()

		called := false
		if _, ok := ObserveIsolatedLegacySessions(&starts, "server", beforeSeq, beforeIdle, func() ([]proto.Session, bool) {
			called = true
			return want, true
		}); ok || called {
			t.Fatalf("active aside start was not deferred: called=%v ok=%v", called, ok)
		}
	})
}

func TestAssistantRowsFiltersNonAssistantSubagentDeletedAndAcceptsRawManagerAssistant(t *testing.T) {
	deleted := proto.Session{
		SessionID: "deleted-asst",
		Assistant: true,
		Hierarchy: &proto.SessionHierarchy{Deleted: true},
	}
	agentIntro := proto.Session{
		SessionID: "agent-intro",
		Assistant: true,
	}
	agentIntro.SetAgentIntroduced(true)

	in := []proto.Session{
		{SessionID: ""},
		{SessionID: "coding-agent", Assistant: false, Cwd: "/code/app"},
		{SessionID: "terminal-pane", Assistant: false, PaneID: "%1", Cwd: "/home/u/.persona/assistant"},
		{SessionID: "subagent-row", Assistant: true, IsSubagent: true},
		agentIntro,
		deleted,
		{SessionID: "archived-asst", Assistant: true, Archived: true},
		{SessionID: "placeholder-asst", Assistant: true, LogicalPlaceholder: true},
		{SessionID: "meeting-row", Assistant: true, Origin: sessionauth.OriginMeeting},
		{SessionID: "meeting-cwd", Assistant: false, Cwd: "/home/u/.persona/guest-meeting/m1"},
		{SessionID: "other-mgr", Assistant: false, Cwd: "/home/u/.persona/assistant-other"},
		{SessionID: "raw-node-asst", Assistant: false, Cwd: "/home/u/.persona/assistant"},
		{SessionID: "hub-decorated-asst", Assistant: true},
	}

	isAsst := func(c proto.Session) bool {
		return c.Assistant || (c.PaneID == "" && c.Cwd == "/home/u/.persona/assistant")
	}
	got := AssistantRows(in, isAsst)
	if len(got) != 2 || got[0].SessionID != "raw-node-asst" || !got[0].Assistant || got[1].SessionID != "hub-decorated-asst" || !got[1].Assistant {
		t.Fatalf("AssistantRows = %+v, want [raw-node-asst(Assistant=true), hub-decorated-asst(Assistant=true)]", got)
	}
	gotNil := AssistantRows(in, nil)
	if len(gotNil) != 1 || gotNil[0].SessionID != "hub-decorated-asst" {
		t.Fatalf("AssistantRows(nil) = %+v, want [hub-decorated-asst]", gotNil)
	}
}
