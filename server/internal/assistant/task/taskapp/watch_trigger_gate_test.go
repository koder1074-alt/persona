package taskapp

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/triagepace"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func TestExternalFilterExcludeBotsAndMatchBodyOnly(t *testing.T) {
	t.Run("exclude_bots filters structural bot signals without dropping humans", func(t *testing.T) {
		filter := &w.ExternalPreFilter{ExcludeBots: true}
		for _, tc := range []struct {
			name string
			ev   w.ExternalInboxEvent
			want bool
		}{
			{"bot kind", w.ExternalInboxEvent{Kind: w.ExternalEventKind(w.InboxItemKindBot), Senders: []string{"Alert Bot"}}, false},
			{"bot_handoff kind", w.ExternalInboxEvent{Kind: w.ExternalEventKind(w.InboxItemKindBotHandoff), Senders: []string{"Helper"}}, false},
			{"lark app cli_ sender", w.ExternalInboxEvent{Kind: "group", Senders: []string{"Oncall Bot", "cli_a1b2c3d4"}}, false},
			{"github [bot] sender", w.ExternalInboxEvent{Kind: "comment", Senders: []string{"dependabot[bot]"}}, false},
			{"formatted (bot) sender", w.ExternalInboxEvent{Kind: "comment", Senders: []string{"ci-bot[bot] (bot)"}}, false},
			{"literal bot sender", w.ExternalInboxEvent{Kind: "group", Senders: []string{"Bot"}}, false},
			{"human lark open_id", w.ExternalInboxEvent{Kind: "group", Senders: []string{"Alice", "ou_123456"}}, true},
			{"human email", w.ExternalInboxEvent{Kind: "dm", Senders: []string{"Abbott", "abbott@example.com"}}, true},
			{"human robotics team", w.ExternalInboxEvent{Kind: "group", Senders: []string{"Robotics Team"}}, true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				if got := ExternalFilterMatches(filter, tc.ev); got != tc.want {
					t.Fatalf("ExcludeBots=true match=%v, want %v (ev=%+v)", got, tc.want, tc.ev)
				}
				// Backward compatibility: ExcludeBots=false keeps matching all events.
				if !ExternalFilterMatches(&w.ExternalPreFilter{}, tc.ev) {
					t.Fatalf("ExcludeBots=false rejected ev=%+v", tc.ev)
				}
			})
		}
	})

	t.Run("match_body_only ignores title for keywords and mentions", func(t *testing.T) {
		evTitleOnly := w.ExternalInboxEvent{
			Title:   "Billing Oncall @alice",
			Summary: "Good morning everyone",
			Body:    "Good morning everyone",
		}
		evBodyMatch := w.ExternalInboxEvent{
			Title:   "General Chat",
			Summary: "short preview",
			Body:    "Please check the billing invoice @alice",
		}
		evSummaryFallback := w.ExternalInboxEvent{
			Title:   "General Chat",
			Summary: "Need billing review",
		}

		// Legacy default (MatchBodyOnly=false) still matches Title.
		if !ExternalFilterMatches(&w.ExternalPreFilter{Keywords: []string{"billing"}}, evTitleOnly) {
			t.Fatal("default filter should match keyword in title")
		}
		if !ExternalFilterMatches(&w.ExternalPreFilter{Mentions: []string{"@alice"}}, evTitleOnly) {
			t.Fatal("default filter should match mention in title")
		}

		// MatchBodyOnly=true ignores Title and matches only newest Body (or Summary when Body is empty).
		if ExternalFilterMatches(&w.ExternalPreFilter{Keywords: []string{"billing"}, MatchBodyOnly: true}, evTitleOnly) {
			t.Fatal("match_body_only matched keyword present only in title")
		}
		if ExternalFilterMatches(&w.ExternalPreFilter{Mentions: []string{"@alice"}, MatchBodyOnly: true}, evTitleOnly) {
			t.Fatal("match_body_only matched mention present only in title")
		}
		if !ExternalFilterMatches(&w.ExternalPreFilter{Keywords: []string{"billing"}, Mentions: []string{"@alice"}, MatchBodyOnly: true}, evBodyMatch) {
			t.Fatal("match_body_only missed keyword and mention in body")
		}
		if !ExternalFilterMatches(&w.ExternalPreFilter{Keywords: []string{"billing"}, MatchBodyOnly: true}, evSummaryFallback) {
			t.Fatal("match_body_only missed keyword in summary fallback when body is empty")
		}
	})
}

type delayDispatchStore struct {
	work       []w.ExternalInboxWork
	savedReady time.Time
	done       bool
}

func (s *delayDispatchStore) ReadyExternalInboxEvents(_ context.Context, now time.Time, _ int) ([]w.ExternalInboxWork, error) {
	if s.done || (!s.savedReady.IsZero() && s.savedReady.After(now)) {
		return nil, nil
	}
	return s.work, nil
}
func (*delayDispatchStore) RenewExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease, time.Duration) error {
	return nil
}
func (s *delayDispatchStore) SaveExternalInboxProgress(_ context.Context, _ string, when time.Time, _ *w.ExternalInboxPlan, done bool) error {
	s.savedReady = when
	s.done = done
	return nil
}
func (*delayDispatchStore) RecentExternalInboxOwners(context.Context, w.ExternalRef, string) ([]w.ExternalInboxDelivery, error) {
	return nil, nil
}

type delayDispatchHost struct {
	fakeDispatchHost
	delivered [][]w.ExternalWatchID
}

func (h *delayDispatchHost) Watches(_ context.Context, _ time.Time, _ w.ExternalInboxWork, watches []w.ExternalWatch) error {
	ids := make([]w.ExternalWatchID, 0, len(watches))
	for _, watch := range watches {
		ids = append(ids, watch.ID)
	}
	h.delivered = append(h.delivered, ids)
	return nil
}

func TestDispatchExternalInboxDefersDelayedWatchesAndDeliversImmediateFirst(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_ops"}}
	immediateWatch := w.ExternalWatch{
		ID: "watch_now",
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef: ref,
			OnMatch:     w.ExternalWatchActionNotify,
		},
		Status: w.ExternalWatchActive,
	}
	delayedWatch := w.ExternalWatch{
		ID: "watch_delayed",
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef:  ref,
			OnMatch:      w.ExternalWatchActionWake,
			DelaySeconds: 60,
		},
		Status: w.ExternalWatchActive,
	}
	work := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Key:       "ev_delay_1",
			Ref:       ref,
			Path:      []w.ExternalRef{ref},
			WatchOnly: true,
		},
		ReceivedAt: t0,
	}
	store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
	host := &delayDispatchHost{
		fakeDispatchHost: fakeDispatchHost{
			selections: []ExternalSelection{
				NewExternalSelection(ref, nil, []w.ExternalWatch{immediateWatch, delayedWatch}, t0, false),
			},
		},
	}
	var pace triagepace.Book

	// Sweep at t0: immediateWatch delivers immediately; delayedWatch defers the outbox row to t0+60s.
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0); err != nil {
		t.Fatalf("sweep at t0: %v", err)
	}
	if store.done {
		t.Fatal("outbox event completed before delayed watch became due")
	}
	if want := t0.Add(60 * time.Second); !store.savedReady.Equal(want) {
		t.Fatalf("saved ready_at = %s, want %s", store.savedReady, want)
	}
	if len(host.delivered) != 1 || !slices.Equal(host.delivered[0], []w.ExternalWatchID{"watch_now"}) {
		t.Fatalf("t0 delivered = %+v, want [[watch_now]]", host.delivered)
	}

	// Sweep at t0+30s: still before ready_at, nothing runs.
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(30*time.Second)); err != nil {
		t.Fatalf("sweep at t0+30s: %v", err)
	}
	if store.done || len(host.delivered) != 1 {
		t.Fatalf("early sweep fired prematurely: done=%v delivered=%+v", store.done, host.delivered)
	}

	// Sweep at t0+60s: delayedWatch is now due and outbox event completes.
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(60*time.Second)); err != nil {
		t.Fatalf("sweep at t0+60s: %v", err)
	}
	if !store.done {
		t.Fatal("outbox event did not complete once delayed watch became due")
	}
	if len(host.delivered) != 2 || !slices.Equal(host.delivered[1], []w.ExternalWatchID{"watch_now", "watch_delayed"}) {
		t.Fatalf("t0+60s delivered = %+v, want watch_delayed included", host.delivered)
	}
}
