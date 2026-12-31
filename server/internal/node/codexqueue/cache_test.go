package codexqueue_test

import (
	"errors"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/node/codexqueue"
)

const cacheTTL = 30 * time.Second

func cached(q *codexqueue.WireCache[string], id string) []string {
	texts, _ := q.Cached(id, time.Now(), cacheTTL)
	return texts
}

func waitRefresh(t *testing.T, done <-chan struct{}) {
	t.Helper()
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for codex queue refresh goroutine to exit")
	}
}

// The queue projection cache round-trips immediate and refreshed texts, expires, and clears.
func TestCodexQueueProjectionCache(t *testing.T) {
	var q codexqueue.WireCache[string]
	if got := cached(&q, "thread-x"); got != nil {
		t.Fatalf("cold cache must be nil, got %v", got)
	}
	q.Append("thread-x", "marker one", time.Now(), cacheTTL)
	q.Append("thread-x", "marker two", time.Now(), cacheTTL)
	if got := cached(&q, "thread-x"); len(got) != 2 || got[0] != "marker one" {
		t.Fatalf("immediate projection wrong: %v", got)
	}
	q.Remember("thread-x", []string{"authoritative only"}, time.Now())
	if got := cached(&q, "thread-x"); len(got) != 1 || got[0] != "authoritative only" {
		t.Fatalf("refresh must replace texts: %v", got)
	}
	q.Remember("thread-x", nil, time.Now())
	if got := cached(&q, "thread-x"); len(got) != 0 {
		t.Fatalf("empty refresh must clear rows, got %v", got)
	}
	q.Remember("thread-old", []string{"stale"}, time.Now().Add(-cacheTTL-time.Second))
	if got := cached(&q, "thread-old"); got != nil {
		t.Fatalf("expired projection must be hidden, got %v", got)
	}
}

func TestCodexQueueCacheKeepsInternalCountWithRevision(t *testing.T) {
	var q codexqueue.WireCache[string]
	now := time.Now()
	q.RememberRevision("thread", []string{"A"}, "rev-a", now, 2)
	texts, revision, internal, ok := q.CachedRevisionWithInternal("thread", now, cacheTTL)
	if !ok || revision != "rev-a" || internal != 2 || !slices.Equal(texts, []string{"A"}) {
		t.Fatalf("cached snapshot=%q rev=%q internal=%d ok=%v", texts, revision, internal, ok)
	}
	q.RememberRevision("thread", nil, "rev-empty", now, 0)
	if _, _, internal, _ = q.CachedRevisionWithInternal("thread", now, cacheTTL); internal != 0 {
		t.Fatalf("empty snapshot retained internal=%d", internal)
	}
	q.RememberRevision("uncertain", []string{"A"}, "rev-a", now, 2)
	q.RefreshRevisionInternal("uncertain", "r", func(string, string) ([]string, []string, string, int, error) {
		return nil, nil, "", 0, errors.New("read failed")
	}, nil)
	waitRefresh(t, q.ActiveRefreshDone("uncertain"))
	_, _, internal, unknown := q.ProjectInternal("uncertain", cacheTTL, false, func() ([]string, []string, string, int, error) {
		return nil, nil, "", 0, errors.New("read failed")
	}, nil)
	if !unknown || internal != 2 {
		t.Fatalf("failed refresh discarded hidden count: internal=%d unknown=%v", internal, unknown)
	}

	q.RefreshRevisionInternal("wire", "r", func(string, string) ([]string, []string, string, int, error) {
		return []string{"B"}, []string{"client-b"}, "rev-b", 1, nil
	}, nil)
	done := q.ActiveRefreshDone("wire")
	waitRefresh(t, done)
	texts, revision, internal, ok = q.CachedRevisionWithInternal("wire", time.Now(), cacheTTL)
	if !ok || revision != "rev-b" || internal != 1 || !slices.Equal(texts, []string{"B"}) {
		t.Fatalf("refreshed snapshot=%q rev=%q internal=%d ok=%v", texts, revision, internal, ok)
	}
}

func TestCodexQueueAppendDropsExpiredEntries(t *testing.T) {
	var q codexqueue.WireCache[string]
	q.Remember("thread-expired", []string{"stale-expired"}, time.Now().Add(-cacheTTL-time.Second))
	q.Append("thread-expired", "fresh-new", time.Now(), cacheTTL)
	want := []string{"fresh-new"}
	if got := cached(&q, "thread-expired"); !slices.Equal(got, want) {
		t.Fatalf("Append resurrected expired entries: got %v, want %v", got, want)
	}
}

func TestCodexQueueRefreshDoesNotOverwriteNewerLocalWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		wire  []string
		write func(*codexqueue.WireCache[string])
		want  []string
	}{
		// Synchronous clear (as in Send now) must not be overwritten by the older refresh.
		{"Remember", []string{"stale-from-wire"}, func(q *codexqueue.WireCache[string]) { q.Remember("s", nil, time.Now()) }, nil},
		// Newly appended follow-up must not be wiped by an older empty snapshot.
		{"Append", nil, func(q *codexqueue.WireCache[string]) { q.Append("s", "just-queued", time.Now(), cacheTTL) }, []string{"just-queued"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var q codexqueue.WireCache[string]
			started, release := make(chan struct{}), make(chan struct{})
			q.Refresh("s", "r", func(string, string) ([]string, []string, error) {
				close(started)
				<-release
				return tc.wire, nil, nil
			}, nil)
			<-started
			done := q.ActiveRefreshDone("s")
			tc.write(&q)
			close(release)
			waitRefresh(t, done)
			if got := cached(&q, "s"); !slices.Equal(got, tc.want) {
				t.Fatalf("stale wire refresh overwrote the newer write: got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCodexQueueRefreshRepollsAfterErrorWhenInvalidated(t *testing.T) {
	var q codexqueue.WireCache[string]
	started, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	list := func(string, string) ([]string, []string, error) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
			return nil, nil, errors.New("transient failure")
		}
		return []string{"recovered"}, nil, nil
	}
	q.Refresh("s", "r", list, nil)
	<-started
	done := q.ActiveRefreshDone("s")
	q.Refresh("s", "r", list, nil)
	close(release)
	waitRefresh(t, done)
	want := []string{"recovered"}
	if got := cached(&q, "s"); !slices.Equal(got, want) {
		t.Fatalf("repoll after transient error failed: got %v, want %v", got, want)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("expected 2 list calls (failed + repoll), got %d", got)
	}
}
