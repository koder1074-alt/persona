package archive

import (
	"context"
	"sync"
)

// activityBook is the monotonic user-activity generation for a conversation. It is
// process-local: the durable archive row is the cross-restart state, while this
// generation closes the in-process window between a stale read and a commit.
type activityBook struct {
	mu      sync.Mutex
	current map[string]uint64
}

func newActivityBook() *activityBook {
	return &activityBook{current: map[string]uint64{}}
}

func (a *activityBook) generation(machine, id string) uint64 {
	key := machine + "\x00" + id
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.current[key]
}

func (a *activityBook) touch(machine, id string) uint64 {
	key := machine + "\x00" + id
	a.mu.Lock()
	defer a.mu.Unlock()
	a.current[key]++
	return a.current[key]
}

func (a *Archive) touchActivity(machine, id string) {
	if id == "" {
		return
	}
	a.activity.touch(machine, id)
}

// checkedArchiveRequest is an archive write whose eligibility is rechecked under
// the archive/activity serialization lock before the settings commit.
type checkedArchiveRequest struct {
	Machine string
	ID      string
	On      bool
	By      string
	// Generation is the activity generation observed before the live check.
	Generation uint64
	// Check is called while the activity/archive gate is held. It must read the
	// live session and return false when the session changed, is deleted, is no
	// longer quiet, or any other caller-side safety fence fails.
	Check func(context.Context) (bool, error)
}

// checkedSet serializes user activity with an archive write. The check and the
// settings commit run under the same per-archive gate, so a user message cannot
// touch the generation between the check and persistence.
func (a *Archive) checkedSet(ctx context.Context, req checkedArchiveRequest) (bool, error) {
	if req.ID == "" {
		return false, nil
	}
	a.activityGate.Lock()
	defer a.activityGate.Unlock()

	gen := a.activity.generation(req.Machine, req.ID)
	if gen != req.Generation {
		return false, nil
	}
	if req.Check != nil {
		ok, err := req.Check(ctx)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	if a.activity.generation(req.Machine, req.ID) != req.Generation {
		return false, nil
	}
	return a.Set(ctx, req.Machine, req.ID, req.On, req.By)
}
