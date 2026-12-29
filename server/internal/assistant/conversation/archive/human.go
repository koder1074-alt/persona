package archive

import (
	"context"
	"time"
)

// LastHumanMessageAt reports durable owner-message evidence for a session. known
// is false when the store cannot answer, so callers fail closed. found is true
// for any non-zero recorded owner-message time, however old.
func LastHumanMessageAt(ctx context.Context, store any, machine, id string) (at time.Time, found, known bool) {
	st, ok := store.(interface {
		LastUserMessageAt(context.Context, string, string) (time.Time, bool, error)
	})
	if !ok {
		return time.Time{}, false, false
	}
	at, found, err := st.LastUserMessageAt(ctx, machine, id)
	if err != nil {
		return time.Time{}, false, false
	}
	return at, found, true
}
