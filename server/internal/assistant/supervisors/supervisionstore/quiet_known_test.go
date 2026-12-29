package supervisionstore_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	a "github.com/nwverse/persona/server/internal/assistant/supervisors/supervisionstore"
	"github.com/nwverse/persona/server/internal/db"
)

func TestActiveSupervisorKnownDistinguishesNoSeatFromUnknown(t *testing.T) {
	ctx := t.Context()
	cache := new(a.Cache)
	d := a.Open(nil, "main", "background", nil).Shared(cache,
		[]string{"direction-leader"},
		func(_ context.Context, add func(string, string, string)) {
			add("space", "space-leader", "Space")
		}, nil)

	if seat, known, err := d.ActiveSupervisorKnown(ctx, "direction-leader"); err != nil || !known || !seat.IsDirection() {
		t.Fatalf("direction leader: seat=%+v known=%v err=%v", seat, known, err)
	}
	if seat, known, err := d.ActiveSupervisorKnown(ctx, "space-leader"); err != nil || !known || !seat.IsSpace() {
		t.Fatalf("space supervisor: seat=%+v known=%v err=%v", seat, known, err)
	}
	if _, known, err := d.ActiveSupervisorKnown(ctx, "ordinary"); err != nil || !known {
		t.Fatalf("ordinary session must be a known empty result: known=%v err=%v", known, err)
	}

	repo := &knownFailingRepo{err: errors.New("store unavailable")}
	failing := a.Open(repo, "main", "background", nil).Shared(new(a.Cache), nil, nil, nil)
	if _, known, err := failing.ActiveSupervisorKnown(ctx, "space-leader"); err == nil || known {
		t.Fatalf("expired cache with failed refresh: known=%v err=%v", known, err)
	}
}

type knownFailingRepo struct{ err error }

func (r *knownFailingRepo) Transaction(context.Context, func(pgx.Tx) error) error { return r.err }
func (r *knownFailingRepo) Tracks(context.Context) ([]db.Track, error)            { return nil, r.err }

func TestActiveSupervisorKnownRejectsStaleSnapshotAfterFailedRefresh(t *testing.T) {
	ctx := t.Context()
	cache := new(a.Cache)
	healthy := a.Open(nil, "main", "background", nil).Shared(cache, []string{"old-direction"}, nil, nil)
	if _, known, err := healthy.ActiveSupervisorKnown(ctx, "old-direction"); err != nil || !known {
		t.Fatalf("initial healthy read: known=%v err=%v", known, err)
	}

	cache.Invalidate()
	failing := a.Open(&knownFailingRepo{err: errors.New("store unavailable")}, "main", "background", nil).
		Shared(cache, nil, nil, nil)
	if seat, ok := failing.ActiveSupervisor(ctx, "old-direction"); !ok || !seat.IsDirection() {
		t.Fatalf("legacy best-effort read lost the old snapshot: seat=%+v ok=%v", seat, ok)
	}
	if _, known, err := failing.ActiveSupervisorKnown(ctx, "new-space"); known || err == nil {
		t.Fatalf("stale healthy snapshot treated as authoritative: known=%v err=%v", known, err)
	}

	cache.Invalidate()
	recovered := a.Open(nil, "main", "background", nil).Shared(cache, []string{"new-direction"},
		func(_ context.Context, add func(string, string, string)) { add("space", "new-space", "Space") }, nil)
	if _, known, err := recovered.ActiveSupervisorKnown(ctx, "new-space"); err != nil || !known {
		t.Fatalf("recovered refresh: known=%v err=%v", known, err)
	}
	if _, known, err := recovered.ActiveSupervisorKnown(ctx, "new-direction"); err != nil || !known {
		t.Fatalf("recovered direction read: known=%v err=%v", known, err)
	}
}
