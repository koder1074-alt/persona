package taskapp

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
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
	savedPlan  *w.ExternalInboxPlan
	ownersErr  error
	done       bool
}

func (s *delayDispatchStore) ReadyExternalInboxEvents(_ context.Context, now time.Time, _ int) ([]w.ExternalInboxWork, error) {
	if s.done || (!s.savedReady.IsZero() && s.savedReady.After(now)) {
		return nil, nil
	}
	out := make([]w.ExternalInboxWork, len(s.work))
	copy(out, s.work)
	if s.savedPlan != nil && len(out) > 0 {
		cp := *s.savedPlan
		if s.savedPlan.Owner != nil {
			o := *s.savedPlan.Owner
			cp.Owner = &o
		}
		out[0].Plan = &cp
	}
	return out, nil
}
func (*delayDispatchStore) RenewExternalInboxSweepLease(context.Context, *db.ManagerBackgroundLease, time.Duration) error {
	return nil
}
func (s *delayDispatchStore) SaveExternalInboxProgress(_ context.Context, _ string, when time.Time, plan *w.ExternalInboxPlan, done bool) error {
	s.savedReady = when
	if plan != nil {
		cp := *plan
		if plan.Owner != nil {
			o := *plan.Owner
			cp.Owner = &o
		}
		s.savedPlan = &cp
	} else {
		s.savedPlan = nil
	}
	s.done = done
	return nil
}
func (s *delayDispatchStore) RecentExternalInboxOwners(context.Context, w.ExternalRef, string) ([]w.ExternalInboxDelivery, error) {
	return nil, s.ownersErr
}

type delayDispatchHost struct {
	fakeDispatchHost
	gateTier  string
	watchErr  error
	triageErr error
	delivered [][]w.ExternalWatchID
}

func (h *delayDispatchHost) Gate(context.Context, w.ExternalInboxWork, *w.InboxVisibilityConfig) (string, error) {
	return h.gateTier, nil
}

func (h *delayDispatchHost) Triage(ctx context.Context, input w.ExternalTriageInput) ([]w.ExternalVerdict, error) {
	if h.triageErr != nil {
		h.triageCalls++
		return nil, h.triageErr
	}
	return h.fakeDispatchHost.Triage(ctx, input)
}

func (h *delayDispatchHost) Watches(_ context.Context, _ time.Time, _ w.ExternalInboxWork, watches []w.ExternalWatch) error {
	ids := make([]w.ExternalWatchID, 0, len(watches))
	for _, watch := range watches {
		ids = append(ids, watch.ID)
	}
	h.delivered = append(h.delivered, ids)
	return h.watchErr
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

func TestDispatchExternalInboxPreservesDelayedWatchesWhenResumingPlanWithEmptyGateTier(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_human"}}
	todoTarget := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "todo_owner_1"}
	cand := NewExternalCandidate(todoTarget, "Handle incident", "", w.ExternalCandidateOpen,
		w.ExternalPolicy{DeliveryRoute: new(w.ExternalDeliveryAuto)}, true, false, t0)
	delayed60 := w.ExternalWatch{
		ID: "watch_delayed_60",
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef:  ref,
			OnMatch:      w.ExternalWatchActionNotify,
			DelaySeconds: 60,
		},
		Status: w.ExternalWatchActive,
	}
	delayed600 := w.ExternalWatch{
		ID: "watch_delayed_600",
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef:  ref,
			OnMatch:      w.ExternalWatchActionWake,
			DelaySeconds: 600,
		},
		Status: w.ExternalWatchActive,
	}
	work := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Key:  "ev_human_plus_delay",
			Ref:  ref,
			Path: []w.ExternalRef{ref},
		},
		ReceivedAt: t0,
	}
	store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
	sel := NewExternalSelection(ref, []ExternalCandidate{cand}, []w.ExternalWatch{delayed60, delayed600}, t0, false)
	host := &delayDispatchHost{
		fakeDispatchHost: fakeDispatchHost{
			selections: []ExternalSelection{sel},
			verdict:    w.ExternalVerdict{Disposition: "assign", Owner: &todoTarget},
		},
		gateTier: "", // Mirrors inbox_external_worker.go returning "" for human mail/Lark conversations.
	}
	var pace triagepace.Book

	// Pass 1 at t0: triage admits plan and delivers owner; delayed watches are deferred with PendingWatches=true.
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0); err != nil {
		t.Fatalf("sweep at t0: %v", err)
	}
	if store.done {
		t.Fatal("outbox event completed before delayed watches became due")
	}
	if want := t0.Add(60 * time.Second); !store.savedReady.Equal(want) {
		t.Fatalf("saved ready_at = %s, want %s", store.savedReady, want)
	}
	if store.savedPlan == nil || !store.savedPlan.Admitted || !planHasPendingWatches(store.savedPlan) ||
		store.savedPlan.Owner == nil || !store.savedPlan.Owner.Delivered {
		t.Fatalf("saved plan = %+v, want admitted delivered owner with PendingWatches=true", store.savedPlan)
	}
	if host.triageCalls != 1 || len(host.sentOwners) != 1 || len(host.delivered) != 0 {
		t.Fatalf("t0 state: triage=%d sentOwners=%d watches=%+v", host.triageCalls, len(host.sentOwners), host.delivered)
	}

	// Pass 2 at t0+60s: Gate still returns "" for human chat; watch delivery fails transiently.
	// PendingWatches must be preserved for retry without re-triaging or re-sending owner.
	host.watchErr = errors.New("transient notify failure")
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(60*time.Second)); err == nil {
		t.Fatal("expected watch delivery error at t0+60s")
	}
	if store.done || store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) {
		t.Fatalf("transient watch error lost PendingWatches: done=%v plan=%+v", store.done, store.savedPlan)
	}
	if host.triageCalls != 1 || len(host.sentOwners) != 1 || len(host.delivered) != 1 ||
		!slices.Equal(host.delivered[0], []w.ExternalWatchID{"watch_delayed_60"}) {
		t.Fatalf("t0+60s failure state: triage=%d sentOwners=%d watches=%+v", host.triageCalls, len(host.sentOwners), host.delivered)
	}

	// Pass 3 after retry backoff (always <= t0+126s, well before delayed600 at t0+600s):
	// delayed60 succeeds; delayed600 remains deferred to t0+600s.
	host.watchErr = nil
	retryAt := store.savedReady
	secondDue := t0.Add(600 * time.Second)
	if !retryAt.Before(secondDue) {
		t.Fatalf("retry backoff %s unexpectedly reached second watch deadline %s", retryAt, secondDue)
	}
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, retryAt); err != nil {
		t.Fatalf("retry sweep at %s: %v", retryAt, err)
	}
	if store.done {
		t.Fatal("outbox event completed before second delayed watch became due")
	}
	if !store.savedReady.Equal(secondDue) {
		t.Fatalf("saved ready_at after first watch = %s, want %s", store.savedReady, secondDue)
	}
	if store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) {
		t.Fatalf("second delayed watch lost PendingWatches: %+v", store.savedPlan)
	}
	if host.triageCalls != 1 || len(host.sentOwners) != 1 || len(host.delivered) != 2 ||
		!slices.Equal(host.delivered[1], []w.ExternalWatchID{"watch_delayed_60"}) {
		t.Fatalf("retry state: triage=%d sentOwners=%d watches=%+v", host.triageCalls, len(host.sentOwners), host.delivered)
	}

	// Pass 4 at t0+600s: both watches are now due, PendingWatches clears, and outbox completes cleanly.
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, secondDue); err != nil {
		t.Fatalf("sweep at %s: %v", secondDue, err)
	}
	if !store.done {
		t.Fatal("outbox event did not complete once all delayed watches became due")
	}
	if store.savedPlan == nil || !planExplicitNoPendingWatches(store.savedPlan) {
		t.Fatalf("PendingWatches not explicitly false on completion: %+v", store.savedPlan)
	}
	if host.triageCalls != 1 || len(host.sentOwners) != 1 || len(host.delivered) != 3 ||
		!slices.Equal(host.delivered[2], []w.ExternalWatchID{"watch_delayed_60", "watch_delayed_600"}) {
		t.Fatalf("final state: triage=%d sentOwners=%d watches=%+v", host.triageCalls, len(host.sentOwners), host.delivered)
	}
}

func TestDispatchExternalInboxPreservesDelayedWatchAcrossDigestWaitWithEmptyGateTier(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
	ref := w.ExternalRef{Provider: "mail", Channel: "work"}
	delayed := w.ExternalWatch{
		ID: "watch_digest_delay",
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef:  ref,
			OnMatch:      w.ExternalWatchActionNotify,
			DelaySeconds: 60,
		},
		Status: w.ExternalWatchActive,
	}
	work := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Key:  "ev_digest_plus_delay",
			Ref:  ref,
			Path: []w.ExternalRef{ref},
		},
		ReceivedAt: t0,
	}
	store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
	sel := NewExternalSelection(ref, nil, []w.ExternalWatch{delayed}, t0.Add(time.Hour), true)
	host := &delayDispatchHost{
		fakeDispatchHost: fakeDispatchHost{selections: []ExternalSelection{sel}},
		gateTier:         tierAction,
	}
	var pace triagepace.Book

	// Pass 1 at t0: action tier schedules delayed watch at t0+60s while digest waits until t0+1h.
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0); err != nil {
		t.Fatalf("sweep at t0: %v", err)
	}
	if store.done || !store.savedReady.Equal(t0.Add(60*time.Second)) {
		t.Fatalf("t0 saved: done=%v ready=%s", store.done, store.savedReady)
	}
	if store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) || ResumeExternalPlan(store.savedPlan) {
		t.Fatalf("expected non-resumable pending-watch marker plan, got %+v", store.savedPlan)
	}

	// Pass 2 at t0+60s: Gate now returns "" (e.g., newer message advanced cursor), yet delayed watch still fires
	// and digest wait remains non-resumable until t0+1h.
	host.gateTier = ""
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(60*time.Second)); err != nil {
		t.Fatalf("sweep at t0+60s: %v", err)
	}
	if store.done || !store.savedReady.Equal(t0.Add(time.Hour)) {
		t.Fatalf("t0+60s saved: done=%v ready=%s", store.done, store.savedReady)
	}
	if ResumeExternalPlan(store.savedPlan) {
		t.Fatalf("expected non-resumable plan during digest wait, got %+v", store.savedPlan)
	}
	if len(host.delivered) != 1 || !slices.Equal(host.delivered[0], []w.ExternalWatchID{"watch_digest_delay"}) {
		t.Fatalf("t0+60s watches = %+v, want [[watch_digest_delay]]", host.delivered)
	}
}

func TestDispatchExternalInboxPreservesPendingWatchesAcrossFirstPassWatchFailureWithEmptyGateTier(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
	ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_watch_fail"}}
	todoTarget := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "todo_owner_watch_fail"}
	cand := NewExternalCandidate(todoTarget, "Handle incident", "", w.ExternalCandidateOpen,
		w.ExternalPolicy{DeliveryRoute: new(w.ExternalDeliveryAuto)}, true, false, t0)
	immediate := w.ExternalWatch{
		ID: "watch_first_fail",
		ExternalWatchInput: w.ExternalWatchInput{
			ExternalRef: ref,
			OnMatch:     w.ExternalWatchActionNotify,
		},
		Status: w.ExternalWatchActive,
	}
	work := w.ExternalInboxWork{
		ExternalInboxEvent: w.ExternalInboxEvent{
			Key:  "ev_first_watch_fail",
			Ref:  ref,
			Path: []w.ExternalRef{ref},
		},
		ReceivedAt: t0,
	}
	store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
	sel := NewExternalSelection(ref, []ExternalCandidate{cand}, []w.ExternalWatch{immediate}, t0, false)
	host := &delayDispatchHost{
		fakeDispatchHost: fakeDispatchHost{
			selections: []ExternalSelection{sel},
			verdict:    w.ExternalVerdict{Disposition: "assign", Owner: &todoTarget},
		},
		gateTier: tierAction,
		watchErr: errors.New("transient push failure"),
	}
	var pace triagepace.Book

	// Pass 1 at t0: ev.Plan is nil and Watches fails transiently.
	// PendingWatches must be persisted without prematurely admitting a plan.
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0); err == nil {
		t.Fatal("expected first-pass watch failure")
	}
	if store.done {
		t.Fatal("outbox completed on failed watch")
	}
	if store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) || ResumeExternalPlan(store.savedPlan) {
		t.Fatalf("saved plan after first-pass watch failure = %+v, want non-resumable PendingWatches=true", store.savedPlan)
	}
	if len(host.delivered) != 1 || len(host.sentOwners) != 0 {
		t.Fatalf("t0 state: watches=%+v sentOwners=%d", host.delivered, len(host.sentOwners))
	}

	// Pass 2 at retry backoff: Gate now returns "" (human chat / moved cursor), yet PendingWatches retries Watches.
	host.gateTier = ""
	host.watchErr = nil
	retryAt := store.savedReady
	if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, retryAt); err != nil {
		t.Fatalf("retry sweep at %s: %v", retryAt, err)
	}
	if !store.done {
		t.Fatal("outbox event did not complete after watch retry succeeded")
	}
	if store.savedPlan == nil || !planExplicitNoPendingWatches(store.savedPlan) {
		t.Fatalf("PendingWatches not explicitly false on completion: %+v", store.savedPlan)
	}
	if len(host.delivered) < 2 || !slices.Equal(host.delivered[1], []w.ExternalWatchID{"watch_first_fail"}) || len(host.sentOwners) != 1 {
		t.Fatalf("retry final state: watches=%+v sentOwners=%d", host.delivered, len(host.sentOwners))
	}
}

func TestDispatchExternalInboxPreservesPendingWatchesAcrossTriageAndAdmitRetries(t *testing.T) {
	t.Run("digest_wait_then_triage_failure_preserves_delayed_watch", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
		ref := w.ExternalRef{Provider: "mail", Channel: "work"}
		todoTarget := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "todo_digest_triage"}
		cand := NewExternalCandidate(todoTarget, "Handle billing", "", w.ExternalCandidateOpen,
			w.ExternalPolicy{DeliveryRoute: new(w.ExternalDeliveryAuto)}, true, false, t0.Add(30*time.Second))
		delayed := w.ExternalWatch{
			ID: "watch_digest_triage_delay",
			ExternalWatchInput: w.ExternalWatchInput{
				ExternalRef:  ref,
				OnMatch:      w.ExternalWatchActionNotify,
				DelaySeconds: 600,
			},
			Status: w.ExternalWatchActive,
		}
		work := w.ExternalInboxWork{
			ExternalInboxEvent: w.ExternalInboxEvent{
				Key:  "ev_digest_triage_fail",
				Ref:  ref,
				Path: []w.ExternalRef{ref},
			},
			ReceivedAt: t0,
		}
		store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
		sel := NewExternalSelection(ref, []ExternalCandidate{cand}, []w.ExternalWatch{delayed}, t0.Add(30*time.Second), false)
		host := &delayDispatchHost{
			fakeDispatchHost: fakeDispatchHost{
				selections: []ExternalSelection{sel},
				verdict:    w.ExternalVerdict{Disposition: "assign", Owner: &todoTarget},
			},
			gateTier:  tierAction,
			triageErr: errors.New("temporary model outage"),
		}
		var pace triagepace.Book

		// Pass 1 at t0: digest waits until t0+30s while delayed watch is due at t0+600s -> PendingWatches=true persisted.
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0); err != nil {
			t.Fatalf("sweep at t0: %v", err)
		}
		if store.done || store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) || !store.savedReady.Equal(t0.Add(30*time.Second)) {
			t.Fatalf("t0 state: done=%v ready=%s plan=%+v", store.done, store.savedReady, store.savedPlan)
		}

		// Pass 2 at t0+30s: Gate returns "" (human mail), enters triage, and Triage fails transiently.
		// PendingWatches must NOT be overwritten with nil.
		host.gateTier = ""
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(30*time.Second)); err == nil {
			t.Fatal("expected triage failure at t0+30s")
		}
		if store.done || store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) || ResumeExternalPlan(store.savedPlan) {
			t.Fatalf("triage failure wiped PendingWatches: done=%v plan=%+v", store.done, store.savedPlan)
		}
		watchDue := t0.Add(600 * time.Second)
		if !store.savedReady.Before(watchDue) {
			t.Fatalf("triage retry %s unexpectedly passed watch deadline %s", store.savedReady, watchDue)
		}

		// Pass 3 at t0+600s (after retry backoff and watch deadline): Gate is still "", triage recovers,
		// delayed watch fires reliably, owner delivers once, and outbox completes.
		host.triageErr = nil
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, watchDue); err != nil {
			t.Fatalf("recovery sweep at %s: %v", watchDue, err)
		}
		if !store.done {
			t.Fatal("outbox did not complete after triage recovery")
		}
		if len(host.delivered) == 0 || !slices.Equal(host.delivered[0], []w.ExternalWatchID{"watch_digest_triage_delay"}) {
			t.Fatalf("delayed watch lost after triage retry: delivered=%+v", host.delivered)
		}
		if len(host.sentOwners) != 1 {
			t.Fatalf("sentOwners = %d, want 1", len(host.sentOwners))
		}
	})

	t.Run("admit_coalesce_failure_preserves_delayed_watch_on_empty_tier_retry", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 13, 0, 0, 0, time.UTC)
		ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_admit_fail"}}
		todoTarget := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "todo_admit_fail"}
		cand := NewExternalCandidate(todoTarget, "Handle outage", "", w.ExternalCandidateOpen,
			w.ExternalPolicy{DeliveryRoute: new(w.ExternalDeliveryAuto)}, true, false, t0)
		delayed := w.ExternalWatch{
			ID: "watch_admit_fail_delay",
			ExternalWatchInput: w.ExternalWatchInput{
				ExternalRef:  ref,
				OnMatch:      w.ExternalWatchActionNotify,
				DelaySeconds: 600,
			},
			Status: w.ExternalWatchActive,
		}
		work := w.ExternalInboxWork{
			ExternalInboxEvent: w.ExternalInboxEvent{
				Key:  "ev_admit_fail",
				Ref:  ref,
				Path: []w.ExternalRef{ref},
			},
			ReceivedAt: t0,
		}
		store := &delayDispatchStore{
			work:      []w.ExternalInboxWork{work},
			ownersErr: errors.New("transient db timeout"),
		}
		sel := NewExternalSelection(ref, []ExternalCandidate{cand}, []w.ExternalWatch{delayed}, t0, false)
		host := &delayDispatchHost{
			fakeDispatchHost: fakeDispatchHost{
				selections: []ExternalSelection{sel},
				verdict:    w.ExternalVerdict{Disposition: "assign", Owner: &todoTarget},
			},
			gateTier: "",
		}
		var pace triagepace.Book

		// Pass 1 at t0: triage assigns owner and sets watchDeferredAt=t0+600s, then coalesceExternalOwner fails.
		// PendingWatches must be preserved without setting Admitted=true.
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0); err == nil {
			t.Fatal("expected admit coalesceExternalOwner failure")
		}
		if store.done || store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) || ResumeExternalPlan(store.savedPlan) {
			t.Fatalf("admit failure wiped PendingWatches: done=%v plan=%+v", store.done, store.savedPlan)
		}
		watchDue := t0.Add(600 * time.Second)
		if !store.savedReady.Before(watchDue) {
			t.Fatalf("admit retry %s unexpectedly passed watch deadline %s", store.savedReady, watchDue)
		}

		// Pass 2 at t0+600s: store recovers; Gate is still "", delayed watch fires and owner delivers.
		store.ownersErr = nil
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, watchDue); err != nil {
			t.Fatalf("recovery sweep at %s: %v", watchDue, err)
		}
		if !store.done {
			t.Fatal("outbox did not complete after admit recovery")
		}
		if len(host.delivered) == 0 || !slices.Equal(host.delivered[0], []w.ExternalWatchID{"watch_admit_fail_delay"}) {
			t.Fatalf("delayed watch lost after admit retry: delivered=%+v", host.delivered)
		}
		if len(host.sentOwners) != 1 {
			t.Fatalf("sentOwners = %d, want 1", len(host.sentOwners))
		}
	})

	t.Run("triage_action_watch_failure_preserves_pending_watches_on_empty_tier_retry", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)
		ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_act_watch_fail"}}
		todoTarget := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "todo_act_watch_fail"}
		cand := NewExternalCandidate(todoTarget, "Handle alert", "", w.ExternalCandidateOpen,
			w.ExternalPolicy{DeliveryRoute: new(w.ExternalDeliveryAuto)}, true, false, t0)
		immediate := w.ExternalWatch{
			ID: "watch_action_fail",
			ExternalWatchInput: w.ExternalWatchInput{
				ExternalRef: ref,
				OnMatch:     w.ExternalWatchActionNotify,
			},
			Status: w.ExternalWatchActive,
		}
		work := w.ExternalInboxWork{
			ExternalInboxEvent: w.ExternalInboxEvent{
				Key:  "ev_action_watch_fail",
				Ref:  ref,
				Path: []w.ExternalRef{ref},
			},
			ReceivedAt: t0,
		}
		store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
		sel := NewExternalSelection(ref, []ExternalCandidate{cand}, []w.ExternalWatch{immediate}, t0, false)
		host := &delayDispatchHost{
			fakeDispatchHost: fakeDispatchHost{
				selections: []ExternalSelection{sel},
				verdict:    w.ExternalVerdict{Disposition: "assign", Owner: &todoTarget},
			},
			gateTier: "",
			watchErr: errors.New("transient watch notify failure"),
		}
		var pace triagepace.Book

		// Pass 1 at t0: triage assigns owner, action watch fails transiently.
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0); err == nil {
			t.Fatal("expected action watch failure")
		}
		if store.done || store.savedPlan == nil || !planHasPendingWatches(store.savedPlan) || ResumeExternalPlan(store.savedPlan) {
			t.Fatalf("action watch failure wiped PendingWatches: done=%v plan=%+v", store.done, store.savedPlan)
		}

		// Pass 2 at retry backoff: watch recovers while Gate is still "" -> watch retries and succeeds.
		host.watchErr = nil
		retryAt := store.savedReady
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, retryAt); err != nil {
			t.Fatalf("retry sweep at %s: %v", retryAt, err)
		}
		if !store.done {
			t.Fatal("outbox did not complete after action watch retry")
		}
		if len(host.delivered) < 2 || !slices.Equal(host.delivered[1], []w.ExternalWatchID{"watch_action_fail"}) {
			t.Fatalf("watch did not retry: delivered=%+v", host.delivered)
		}
		if len(host.sentOwners) != 1 {
			t.Fatalf("sentOwners = %d, want 1", len(host.sentOwners))
		}
	})
}

func planHasPendingWatches(plan *w.ExternalInboxPlan) bool {
	return plan != nil && plan.PendingWatches != nil && *plan.PendingWatches
}

func planExplicitNoPendingWatches(plan *w.ExternalInboxPlan) bool {
	return plan != nil && plan.PendingWatches != nil && !*plan.PendingWatches
}

func TestExternalInboxPlanPendingWatchesJSONTriState(t *testing.T) {
	// Pre-upgrade JSON omits pending_watches -> unmarshals as nil (unknown/legacy).
	var legacy w.ExternalInboxPlan
	if err := json.Unmarshal([]byte(`{"admitted":true,"owner":{"target":{"id":"todo_1","kind":"todo"},"scope":{"id":"todo_1","kind":"todo"},"delivered":true}}`), &legacy); err != nil {
		t.Fatalf("unmarshal legacy plan: %v", err)
	}
	if legacy.PendingWatches != nil {
		t.Fatalf("legacy plan PendingWatches = %v, want nil", *legacy.PendingWatches)
	}

	// Explicit false marshals `"pending_watches":false` and round-trips as non-nil false.
	explicitFalse := w.ExternalInboxPlan{Admitted: true, PendingWatches: pendingWatchesFlag(false)}
	rawFalse, err := json.Marshal(explicitFalse)
	if err != nil {
		t.Fatalf("marshal explicit false: %v", err)
	}
	if !strings.Contains(string(rawFalse), `"pending_watches":false`) {
		t.Fatalf("marshaled explicit false = %s, want pending_watches:false", rawFalse)
	}
	var roundFalse w.ExternalInboxPlan
	if err := json.Unmarshal(rawFalse, &roundFalse); err != nil {
		t.Fatalf("unmarshal explicit false: %v", err)
	}
	if !planExplicitNoPendingWatches(&roundFalse) {
		t.Fatalf("round-trip explicit false = %+v, want non-nil false", roundFalse)
	}

	// Explicit true marshals `"pending_watches":true` and round-trips as non-nil true.
	explicitTrue := w.ExternalInboxPlan{Admitted: true, PendingWatches: pendingWatchesFlag(true)}
	rawTrue, err := json.Marshal(explicitTrue)
	if err != nil {
		t.Fatalf("marshal explicit true: %v", err)
	}
	if !strings.Contains(string(rawTrue), `"pending_watches":true`) {
		t.Fatalf("marshaled explicit true = %s, want pending_watches:true", rawTrue)
	}
	var roundTrue w.ExternalInboxPlan
	if err := json.Unmarshal(rawTrue, &roundTrue); err != nil {
		t.Fatalf("unmarshal explicit true: %v", err)
	}
	if !planHasPendingWatches(&roundTrue) {
		t.Fatalf("round-trip explicit true = %+v, want non-nil true", roundTrue)
	}
}

func TestDispatchExternalInboxRecoversDelayedWatchesFromPreUpgradePlan(t *testing.T) {
	t.Run("legacy_admitted_delivered_owner_recovers_staged_delayed_watches", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 15, 0, 0, 0, time.UTC)
		ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_legacy_upgrade"}}
		todoTarget := w.ExternalInboxTarget{Kind: w.ExternalTargetTodo, ID: "todo_legacy_owner"}
		cand := NewExternalCandidate(todoTarget, "Handle escalation", "", w.ExternalCandidateOpen,
			w.ExternalPolicy{DeliveryRoute: new(w.ExternalDeliveryAuto)}, true, false, t0)
		delayed60 := w.ExternalWatch{
			ID: "watch_legacy_60",
			ExternalWatchInput: w.ExternalWatchInput{
				ExternalRef:  ref,
				OnMatch:      w.ExternalWatchActionNotify,
				DelaySeconds: 60,
			},
			Status: w.ExternalWatchActive,
		}
		delayed600 := w.ExternalWatch{
			ID: "watch_legacy_600",
			ExternalWatchInput: w.ExternalWatchInput{
				ExternalRef:  ref,
				OnMatch:      w.ExternalWatchActionWake,
				DelaySeconds: 600,
			},
			Status: w.ExternalWatchActive,
		}

		// Simulate a durable outbox row written by the previous hub (no pending_watches JSON key).
		var legacyPlan w.ExternalInboxPlan
		if err := json.Unmarshal([]byte(`{"admitted":true,"owner":{"target":{"id":"todo_legacy_owner","kind":"todo"},"scope":{"id":"todo_legacy_owner","kind":"todo"},"delivered":true}}`), &legacyPlan); err != nil {
			t.Fatalf("unmarshal legacy plan: %v", err)
		}
		work := w.ExternalInboxWork{
			ExternalInboxEvent: w.ExternalInboxEvent{
				Key:  "ev_legacy_human_upgrade",
				Ref:  ref,
				Path: []w.ExternalRef{ref},
			},
			ReceivedAt: t0,
			Plan:       &legacyPlan,
		}
		store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
		sel := NewExternalSelection(ref, []ExternalCandidate{cand}, []w.ExternalWatch{delayed60, delayed600}, t0, false)
		host := &delayDispatchHost{
			fakeDispatchHost: fakeDispatchHost{selections: []ExternalSelection{sel}},
			gateTier:         "",
		}
		var pace triagepace.Book

		// Pass 1 after upgrade at t0+60s: Gate returns "" for human Lark chat; legacy nil PendingWatches
		// recovers delayed60, upgrades plan to explicit PendingWatches=true, and defers to t0+600s.
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(60*time.Second)); err != nil {
			t.Fatalf("upgrade sweep at t0+60s: %v", err)
		}
		if store.done {
			t.Fatal("legacy outbox completed before second delayed watch became due")
		}
		if want := t0.Add(600 * time.Second); !store.savedReady.Equal(want) {
			t.Fatalf("saved ready_at = %s, want %s", store.savedReady, want)
		}
		if !planHasPendingWatches(store.savedPlan) {
			t.Fatalf("legacy plan did not upgrade to explicit PendingWatches=true: %+v", store.savedPlan)
		}
		if host.triageCalls != 0 || len(host.sentOwners) != 0 || len(host.delivered) != 1 ||
			!slices.Equal(host.delivered[0], []w.ExternalWatchID{"watch_legacy_60"}) {
			t.Fatalf("t0+60s state: triage=%d sentOwners=%d watches=%+v", host.triageCalls, len(host.sentOwners), host.delivered)
		}

		// Pass 2 at t0+600s: fires delayed600, writes explicit PendingWatches=false, and completes.
		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(600*time.Second)); err != nil {
			t.Fatalf("sweep at t0+600s: %v", err)
		}
		if !store.done || !planExplicitNoPendingWatches(store.savedPlan) {
			t.Fatalf("final state: done=%v plan=%+v", store.done, store.savedPlan)
		}
		if len(host.delivered) != 2 || !slices.Equal(host.delivered[1], []w.ExternalWatchID{"watch_legacy_60", "watch_legacy_600"}) {
			t.Fatalf("final watches = %+v, want [watch_legacy_60 watch_legacy_600]", host.delivered)
		}
	})

	t.Run("legacy_admitted_ask_completed_plan_recovers_delayed_watch", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 15, 30, 0, 0, time.UTC)
		ref := w.ExternalRef{Provider: "mail", Channel: "work"}
		delayed := w.ExternalWatch{
			ID: "watch_legacy_ask",
			ExternalWatchInput: w.ExternalWatchInput{
				ExternalRef:  ref,
				OnMatch:      w.ExternalWatchActionNotify,
				DelaySeconds: 60,
			},
			Status: w.ExternalWatchActive,
		}
		// After OfferTodo succeeded pre-upgrade, Ask cleared to false leaving only {"admitted":true}.
		var legacyPlan w.ExternalInboxPlan
		if err := json.Unmarshal([]byte(`{"admitted":true}`), &legacyPlan); err != nil {
			t.Fatalf("unmarshal legacy ask plan: %v", err)
		}
		work := w.ExternalInboxWork{
			ExternalInboxEvent: w.ExternalInboxEvent{
				Key:  "ev_legacy_ask_upgrade",
				Ref:  ref,
				Path: []w.ExternalRef{ref},
			},
			ReceivedAt: t0,
			Plan:       &legacyPlan,
		}
		store := &delayDispatchStore{work: []w.ExternalInboxWork{work}}
		sel := NewExternalSelection(ref, nil, []w.ExternalWatch{delayed}, t0, false)
		host := &delayDispatchHost{
			fakeDispatchHost: fakeDispatchHost{selections: []ExternalSelection{sel}},
			gateTier:         "",
		}
		var pace triagepace.Book

		if err := DispatchExternalInbox(t.Context(), host, store, &pace, nil, t0.Add(60*time.Second)); err != nil {
			t.Fatalf("upgrade sweep: %v", err)
		}
		if !store.done || !planExplicitNoPendingWatches(store.savedPlan) {
			t.Fatalf("final state: done=%v plan=%+v", store.done, store.savedPlan)
		}
		if len(host.delivered) != 1 || !slices.Equal(host.delivered[0], []w.ExternalWatchID{"watch_legacy_ask"}) {
			t.Fatalf("watches = %+v, want [[watch_legacy_ask]]", host.delivered)
		}
	})

	t.Run("legacy_fyi_and_explicit_false_do_not_spuriously_run_watches", func(t *testing.T) {
		t0 := time.Date(2026, 12, 24, 16, 0, 0, 0, time.UTC)
		ref := w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_no_watch"}}
		watch := w.ExternalWatch{
			ID: "watch_should_not_run",
			ExternalWatchInput: w.ExternalWatchInput{
				ExternalRef: ref,
				OnMatch:     w.ExternalWatchActionNotify,
			},
			Status: w.ExternalWatchActive,
		}
		sel := NewExternalSelection(ref, nil, []w.ExternalWatch{watch}, t0, false)

		// 1) Pre-upgrade plan downgraded to tierFYI does not fire watches.
		legacyFYI := w.ExternalInboxWork{
			ExternalInboxEvent: w.ExternalInboxEvent{Key: "ev_legacy_fyi", Ref: ref, Path: []w.ExternalRef{ref}},
			ReceivedAt:         t0,
			Plan:               &w.ExternalInboxPlan{Admitted: true},
		}
		storeFYI := &delayDispatchStore{work: []w.ExternalInboxWork{legacyFYI}}
		hostFYI := &delayDispatchHost{
			fakeDispatchHost: fakeDispatchHost{selections: []ExternalSelection{sel}},
			gateTier:         tierFYI,
		}
		var pace triagepace.Book
		if err := DispatchExternalInbox(t.Context(), hostFYI, storeFYI, &pace, nil, t0); err != nil {
			t.Fatalf("legacy FYI sweep: %v", err)
		}
		if !storeFYI.done || len(hostFYI.delivered) != 0 || !planExplicitNoPendingWatches(storeFYI.savedPlan) {
			t.Fatalf("legacy FYI state: done=%v watches=%+v plan=%+v", storeFYI.done, hostFYI.delivered, storeFYI.savedPlan)
		}

		// 2) Post-upgrade plan with explicit PendingWatches=false and empty gate tier does not run watches.
		explicitNo := w.ExternalInboxWork{
			ExternalInboxEvent: w.ExternalInboxEvent{Key: "ev_explicit_no", Ref: ref, Path: []w.ExternalRef{ref}},
			ReceivedAt:         t0,
			Plan:               &w.ExternalInboxPlan{Admitted: true, PendingWatches: pendingWatchesFlag(false)},
		}
		storeNo := &delayDispatchStore{work: []w.ExternalInboxWork{explicitNo}}
		hostNo := &delayDispatchHost{
			fakeDispatchHost: fakeDispatchHost{selections: []ExternalSelection{sel}},
			gateTier:         "",
		}
		if err := DispatchExternalInbox(t.Context(), hostNo, storeNo, &pace, nil, t0); err != nil {
			t.Fatalf("explicit false sweep: %v", err)
		}
		if !storeNo.done || len(hostNo.delivered) != 0 || !planExplicitNoPendingWatches(storeNo.savedPlan) {
			t.Fatalf("explicit false state: done=%v watches=%+v plan=%+v", storeNo.done, hostNo.delivered, storeNo.savedPlan)
		}
	})
}
