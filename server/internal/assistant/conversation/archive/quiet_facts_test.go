package archive

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/convtags/grouptest"
	"github.com/nwverse/persona/server/internal/assistant/supervisors/supervisionstore"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

func quietArchiveFixture(t *testing.T) (*Archive, *providers, proto.Session) {
	t.Helper()
	a, p := newArchive(t)
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	row := proto.Session{SessionID: "fresh", MachineID: "mac", Assistant: true,
		Status: proto.StatusDone, State: proto.StateIdle, Rev: 3, UpdatedAt: now}
	p.store.SetRaw("assistant.origins", []byte(`{"fresh":{"machine_id":"mac","origin":"task"}}`))
	return a, p, row
}

func quietDirectory() supervisionstore.Directory {
	return supervisionstore.Open(nil, "main", "background", nil).
		Shared(new(supervisionstore.Cache), nil, nil, nil)
}

func TestCheckQuietHumanMessageBeyondPresenceWindowRejectsArchive(t *testing.T) {
	a, p, row := quietArchiveFixture(t)
	p.human = map[[2]string]time.Time{{"mac", row.SessionID}: time.Now().Add(-24 * time.Hour)}
	changed, err := a.CheckQuiet(t.Context(), p.store, quietDirectory(),
		func(context.Context, string, string) (proto.Session, bool) { return row, true },
		"mac", row.SessionID, row.Rev, row.UpdatedAt)
	if err != nil || changed || a.Has(row.SessionID) {
		t.Fatalf("old human message: changed=%v err=%v archived=%v", changed, err, a.Has(row.SessionID))
	}
}

func TestCheckQuietFailsClosedForUnknownFacts(t *testing.T) {
	for _, tc := range []struct {
		name  string
		store func(*providers) any
		seats func() supervisionstore.Directory
	}{
		{"settings read error", func(p *providers) any { p.store.FailKey("assistant", errDown); return p.store }, quietDirectory},
		{"origin read error", func(p *providers) any { p.store.FailKey("assistant.origins", errDown); return p.store }, quietDirectory},
		{"human table unavailable", func(*providers) any { return struct{}{} }, quietDirectory},
		{"supervisor read error", func(p *providers) any { return p.store }, func() supervisionstore.Directory {
			return supervisionstore.Open(&quietFailingRepository{err: errDown}, "main", "background", nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, row := quietArchiveFixture(t)
			seats := tc.seats()
			changed, err := a.CheckQuiet(t.Context(), tc.store(p), seats,
				func(context.Context, string, string) (proto.Session, bool) { return row, true },
				"mac", row.SessionID, row.Rev, row.UpdatedAt)
			if err != nil || changed || a.Has(row.SessionID) {
				t.Fatalf("unknown safety facts: changed=%v err=%v archived=%v", changed, err, a.Has(row.SessionID))
			}
		})
	}
}

func TestCheckQuietRejectsSupervisorMissingFromStaleSnapshot(t *testing.T) {
	for _, id := range []string{"new-space", "new-direction"} {
		t.Run(id, func(t *testing.T) {
			a, p, row := quietArchiveFixture(t)
			row.SessionID = id
			if err := p.store.PutSetting(t.Context(), "assistant.origins", map[string]any{
				id: map[string]any{"machine_id": "mac", "origin": "task", "by": "start"},
			}); err != nil {
				t.Fatal(err)
			}
			cache := new(supervisionstore.Cache)
			healthy := supervisionstore.Open(nil, "main", "background", nil).
				Shared(cache, []string{"old-direction"}, nil, nil)
			if _, known, err := healthy.ActiveSupervisorKnown(t.Context(), "ordinary"); err != nil || !known {
				t.Fatalf("prime healthy directory: known=%v err=%v", known, err)
			}
			cache.Invalidate()
			failing := supervisionstore.Open(&quietFailingRepository{err: errDown}, "main", "background", nil).
				Shared(cache, nil, nil, nil)

			changed, err := a.CheckQuiet(t.Context(), quietHumanStore{Store: p.store}, failing,
				func(context.Context, string, string) (proto.Session, bool) { return row, true },
				"mac", id, row.Rev, row.UpdatedAt)
			if err != nil || changed || a.Has(id) {
				t.Fatalf("stale directory archived new seat: changed=%v err=%v archived=%v", changed, err, a.Has(id))
			}
			for _, step := range p.steps {
				if strings.Contains(step, "end space") {
					t.Fatalf("EndSpaceConversation ran after uncertain supervisor read: %v", p.steps)
				}
			}
		})
	}
}

func TestCheckedSetUserActivityBetweenCheckAndCommitIsRejected(t *testing.T) {
	a, _, _ := quietArchiveFixture(t)
	generation := a.activity.generation("mac", "fresh")
	changed, err := a.checkedSet(t.Context(), checkedArchiveRequest{
		Machine: "mac", ID: "fresh", On: true, By: "schedule_quiet", Generation: generation,
		Check: func(context.Context) (bool, error) {
			a.touchActivity("mac", "fresh")
			return true, nil
		},
	})
	if err != nil || changed || a.Has("fresh") {
		t.Fatalf("stale activity generation committed: changed=%v err=%v", changed, err)
	}
}

func TestCheckedSetAndReopenRaceConvergesVisible(t *testing.T) {
	a, p, row := quietArchiveFixture(t)
	p.human = map[[2]string]time.Time{}
	started := make(chan struct{})
	release := make(chan struct{})
	lookup := func(ctx context.Context, machine, id string) (proto.Session, bool) {
		select {
		case <-started:
		default:
			close(started)
			<-release
		}
		return row, true
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = a.CheckQuiet(t.Context(), p.store, quietDirectory(), lookup,
			"mac", row.SessionID, row.Rev, row.UpdatedAt)
	}()
	<-started
	go func() {
		defer wg.Done()
		a.ReopenForMessage("mac", row.SessionID)
	}()
	// Reopen blocks on the same activity gate. Release the archive check; its
	// second generation read rejects the commit only after a user activity won.
	close(release)
	wg.Wait()
	if a.Has(row.SessionID) {
		t.Fatal("conversation remained archived after concurrent user message")
	}
}

type quietFactsStore struct {
	*grouptest.Store
	repo *quietFailingRepository
}

type quietHumanStore struct{ *grouptest.Store }

func (s quietHumanStore) LastUserMessageAt(context.Context, string, string) (time.Time, bool, error) {
	return time.Time{}, false, nil
}

type quietFailingRepository struct{ err error }

func (r *quietFailingRepository) Transaction(context.Context, func(pgx.Tx) error) error { return r.err }
func (r *quietFailingRepository) Tracks(context.Context) ([]db.Track, error)            { return nil, r.err }
