package transcripttail

import (
	"context"
	"os"
	"sync"
	"time"
)

const (
	queueSettlePoll = 150 * time.Millisecond
	queueSettleWait = 2500 * time.Millisecond
)

// FollowQueueChanges follows native queue-operation writes for a bounded settle window.
func FollowQueueChanges(ctx context.Context, path string, beforeSize int64, beforeMod time.Time, changed func()) {
	if path == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, queueSettleWait)
	defer cancel()
	tick := time.NewTicker(queueSettlePoll)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			st, err := os.Stat(path)
			if err == nil && (st.Size() != beforeSize || !st.ModTime().Equal(beforeMod)) {
				beforeSize, beforeMod = st.Size(), st.ModTime()
				changed()
			}
		}
	}
}

// GoWatchQueueChanges tracks a queue mutation in the background and joins the Node's existing first-input wait group.
func GoWatchQueueChanges(wg *sync.WaitGroup, parent context.Context, path string, beforeSize int64, beforeMod time.Time, changed func()) {
	if path == "" {
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		FollowQueueChanges(parent, path, beforeSize, beforeMod, changed)
	}()
}
