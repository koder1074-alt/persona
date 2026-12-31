package codexqueue

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// deliveryServer is one session's queue on its app-server: what it still lists, and how often each entry went into a turn.
type deliveryServer struct {
	session  string
	listed   []map[string]any
	queued   int
	ran      map[string]int
	paused   bool
	failures []string // what the next calls of a Send now answer: "" or a failure
	during   func()   // runs once while the entry goes into its turn
	reading  func()   // runs once after a list was read and before it is answered
}

func (s *deliveryServer) fails(what string) bool {
	if i := slices.Index(s.failures, what); i >= 0 {
		s.failures = slices.Delete(s.failures, i, i+1)
		return true
	}
	return false
}

func once(f *func()) {
	if run := *f; run != nil {
		*f = nil
		run()
	}
}

func (s *deliveryServer) remove(id any) {
	s.listed = slices.DeleteFunc(s.listed, func(e map[string]any) bool { return e["id"] == id })
}

func (s *deliveryServer) call(ctx context.Context, method string, params, result any) error {
	lost := errors.New("connection closed")
	wire := &queueWire{answers: map[string]func(map[string]any) (any, error){
		"thread/queue/list": func(map[string]any) (any, error) {
			data := slices.Clone(s.listed)
			once(&s.reading)
			return map[string]any{"data": data}, nil
		},
		"turn/steer": func(map[string]any) (any, error) {
			if s.fails("deliver") {
				return nil, lost
			}
			s.ran[s.listed[0]["id"].(string)]++
			once(&s.during)
			return map[string]any{"turnId": "turn"}, nil
		},
		"thread/queue/start": func(p map[string]any) (any, error) {
			if s.fails("deliver") {
				return nil, lost
			}
			s.ran[p["queuedSubmissionId"].(string)]++
			once(&s.during)
			if !s.fails("delete") {
				s.remove(p["queuedSubmissionId"])
			}
			return map[string]any{"turn": map[string]any{"id": "turn"}}, nil
		},
		"thread/queue/delete": func(p map[string]any) (any, error) {
			if s.fails("delete") {
				return nil, lost
			}
			s.remove(p["queuedSubmissionId"])
			if s.fails("delete reply") {
				return nil, lost
			}
			return map[string]any{"deleted": true}, nil
		},
	}}
	return wire.call(ctx, method, params, result)
}

// However the clicks, retries, lost answers, waits and lists of several sessions interleave, an entry goes into a turn
// at most once, a click on one that never ran does send it, and in the end each has run exactly once.
func TestRapidSendNowDeliversEachEntryOnce(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		var book Withdrawals
		now := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
		servers := make([]*deliveryServer, 2)
		added := 0
		enqueue := func(s *deliveryServer) {
			added++
			s.queued++ // the sessions say the same things; twice the same in one queue is refused (planCodexQueuedEntry)
			entry := queued(fmt.Sprintf("q%d", added), fmt.Sprintf("message %d", s.queued))
			if rapid.Bool().Draw(rt, "typed in Codex itself") {
				delete(entry, "clientUserMessageId")
			}
			s.listed = append(s.listed, entry)
		}
		for i := range servers {
			servers[i] = &deliveryServer{session: fmt.Sprintf("s%d", i), ran: map[string]int{}}
			enqueue(servers[i])
		}
		click := func(s *deliveryServer) {
			if len(s.listed) == 0 {
				return
			}
			head, begun := s.listed[0]["id"].(string), now // the time a request began may be older than what others wrote since
			failed := slices.Contains(s.failures, "deliver")
			var ids []string
			for _, e := range s.listed {
				ids = append(ids, e["id"].(string))
			}
			took := func(e Entry) {
				book.NoteDelivered(s.session, e)
				book.MarkConsumed(s.session, e.ClientMsgID(), begun)
			}
			consumed := func(e Entry) bool { return book.Delivered(s.session, e) }
			first := s.ran[head] == 0
			q := NewThread(s.call, "thread-1")
			if s.paused {
				_, _ = q.Start(t.Context(), displayedRevision(ids...), consumed, func(e Entry, _ string) { took(e) })
			} else {
				_, _ = q.Steer(t.Context(), displayedRevision(ids...), "turn", consumed, took)
			}
			if first && !failed && s.ran[head] != 1 {
				rt.Fatalf("%s: the first click on %s sent it %d times", s.session, head, s.ran[head])
			}
		}
		refresh := func(s *deliveryServer) {
			_, ids, _, _, err := book.Snapshot(t.Context(), s.session, NewThread(s.call, "thread-1"))
			if err != nil {
				rt.Fatal(err)
			}
			book.ObserveSnapshot(s.session, "", "thread-1", ids, SourceWire, true, now, time.Hour, nil)
		}
		pick := func(what string) *deliveryServer { return rapid.SampledFrom(servers).Draw(rt, what) }
		rt.Repeat(map[string]func(*rapid.T){
			"enqueue": func(*rapid.T) { enqueue(pick("session")) },
			"click": func(rt *rapid.T) {
				s := pick("session")
				s.paused = rapid.Bool().Draw(rt, "after an interrupt")
				s.failures = rapid.SliceOfN(rapid.SampledFrom([]string{"deliver", "delete", "delete reply"}), 0, 2).Draw(rt, "failures")
				click(s)
				s.failures = nil
			},
			"another session finishes first": func(rt *rapid.T) {
				s, other := servers[0], servers[1]
				if rapid.Bool().Draw(rt, "swap") {
					s, other = other, s
				}
				s.during = func() {
					now = now.Add(time.Second)
					other.failures = []string{"delete"}
					click(other)
					other.failures = nil
				}
				click(s)
				s.during = nil
			},
			"list read before a delivery": func(rt *rapid.T) {
				s := pick("session")
				s.reading = func() {
					s.failures = []string{"delete"}
					enqueue(s)
					click(s)
					s.failures = nil
				}
				refresh(s)
			},
			"list": func(*rapid.T) { refresh(pick("session")) },
			"wait": func(rt *rapid.T) {
				now = now.Add(time.Duration(rapid.IntRange(1, 30).Draw(rt, "minutes")) * time.Minute)
			},
			"": func(rt *rapid.T) {
				for _, s := range servers {
					for id, times := range s.ran {
						if times > 1 {
							rt.Fatalf("%s: %s ran %d times", s.session, id, times)
						}
					}
				}
			},
		})
		for _, s := range servers {
			s.paused = false
			for range len(s.listed) {
				click(s)
			}
			refresh(s)
			if len(s.listed) != 0 || len(book.delivered[s.session]) != 0 {
				rt.Fatalf("%s: left %v listed and %v noted", s.session, s.listed, book.delivered[s.session])
			}
		}
		total := 0
		for _, s := range servers {
			for id, times := range s.ran {
				if times != 1 {
					rt.Fatalf("%s: %s ran %d times", s.session, id, times)
				}
				total++
			}
		}
		if total != added {
			rt.Fatalf("%d of %d entries ran", total, added)
		}
	})
}

// A request that began before another session's delivery must not end that one's mark with its own older time, and only
// time of its own ends a mark.
func TestConsumedMarkOutlivesAnOlderRequest(t *testing.T) {
	var w Withdrawals
	early := time.Date(2026, 12, 31, 9, 0, 0, 0, time.UTC)
	late := early.Add(2 * time.Second)
	w.MarkConsumed("b", "cid", late)
	w.MarkConsumed("a", "cid", early)
	w.MarkConsumed("b", "cid", early)
	if w.MarkWithdrawn("b", "cid", late.Add(consumedKeep)) {
		t.Fatal("an older request ended a newer mark")
	}
	if !w.MarkWithdrawn("b", "cid", late.Add(consumedKeep+time.Second)) {
		t.Fatal("the mark outlived its time")
	}
}
