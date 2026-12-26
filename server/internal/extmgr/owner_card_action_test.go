package extmgr

import (
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/proto"
)

// The action of a press on a card with buttons answers the one asking whose token was pressed: not the question that
// took its number later, another card, another channel or another kind; once, within its time.
func TestCardActionIsBoundToItsAsking(t *testing.T) {
	const chat = "examplechat"
	at := time.Date(2026, 1, 2, 3, 4, 5, 678, time.UTC)
	token := channel.AskToken(chat, "ix_card", at)
	take := func(h *Manager, action string, change map[string]any) error {
		p := map[string]any{"interaction_id": "ix_card", "action": action, "channel": chat, "kind": proto.IxPermission, "created_at": at.Format(time.RFC3339Nano)}
		for k, v := range change {
			p[k] = v
		}
		raw, _ := json.Marshal(p)
		_, _, err := h.channelsAppCall(t.Context(), assistantwire.AppCall{AppID: assistantwire.AppInteractions, Method: assistantwire.InteractionsOwnerAction, Params: raw})
		return err
	}
	for name, change := range map[string]map[string]any{
		"the same number asked again": {"created_at": at.Add(time.Nanosecond).Format(time.RFC3339Nano)},
		"another card":                {"interaction_id": "ix_other"},
		"another channel":             {"channel": "otherchat"},
		"no channel":                  {"channel": ""},
		"a kind without buttons":      {"kind": proto.IxElicitation},
		"no kind":                     {"kind": ""},
		"no time":                     {"created_at": nil},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestManager(t)
			action := h.issueCardAction(chat, token)
			if err := take(h, action, change); !errors.Is(err, errNoOwnerAction) {
				t.Fatalf("taken: %v", err)
			}
			if err := take(h, action, nil); err != nil {
				t.Fatalf("its own card after that: %v", err)
			}
			if err := take(h, action, nil); !errors.Is(err, errNoOwnerAction) {
				t.Fatalf("used twice: %v", err)
			}
		})
	}
	t.Run("expired", func(t *testing.T) {
		h := newTestManager(t)
		action := h.issueCardAction(chat, token)
		in := &h.chans.in
		in.mu.Lock()
		a := in.actions[action]
		a.expires = time.Now().Add(-time.Second)
		in.actions[action] = a
		in.mu.Unlock()
		if err := take(h, action, nil); !errors.Is(err, errNoOwnerAction) {
			t.Fatalf("taken: %v", err)
		}
	})
	t.Run("no token", func(t *testing.T) {
		h := newTestManager(t)
		if action := h.issueCardAction(chat, ""); action != "" || take(h, action, nil) == nil {
			t.Fatalf("action %q for no card", action)
		}
	})
	t.Run("pressed twice at once", func(t *testing.T) {
		h := newTestManager(t)
		action := h.issueCardAction(chat, token)
		var taken atomic.Int32
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				if take(h, action, nil) == nil {
					taken.Add(1)
				}
			})
		}
		wg.Wait()
		if taken.Load() != 1 {
			t.Fatalf("taken %d times", taken.Load())
		}
	})
}
