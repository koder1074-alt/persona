package integration_test

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/convpins"
	g "github.com/nwverse/persona/server/internal/assistant/convtags/grouptest"
	"github.com/nwverse/persona/server/internal/assistant/settings"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devices"
	"github.com/nwverse/persona/server/internal/modapi"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

type settingsEventNode struct {
	*node
	evMu            sync.Mutex
	settingsEvents  int
	sidebarSettings int
}

func (n *settingsEventNode) Broadcast(ctx context.Context, event w.Broadcast) {
	n.node.Broadcast(ctx, event)
	var fields map[string]json.RawMessage
	if json.Unmarshal(event.Message, &fields) == nil && string(fields["type"]) == `"assistant_settings"` {
		n.evMu.Lock()
		if fields["sidebar"] != nil {
			n.sidebarSettings++
		} else {
			n.settingsEvents++
		}
		n.evMu.Unlock()
	}
}

func (n *settingsEventNode) resetEvents() {
	n.evMu.Lock()
	n.settingsEvents, n.sidebarSettings = 0, 0
	n.evMu.Unlock()
}

func (n *settingsEventNode) settingsEventCounts() (int, int) {
	n.evMu.Lock()
	defer n.evMu.Unlock()
	return n.settingsEvents, n.sidebarSettings
}

func approveLeadersSetting(t *testing.T, svc *assistant.Service, cards <-chan proto.Interaction, leaders []string) proto.ToolResult {
	t.Helper()
	ctx := t.Context()
	raw, err := json.Marshal(map[string]any{"action": "set", "key": "assistant.leaders", "value": leaders})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- svc.Tool(ctx, assistant.ToolCall{
			Name:      "persona_settings",
			MachineID: "mac",
			SessionID: g.Main,
			Arguments: raw,
		})
	}()
	var card proto.Interaction
	select {
	case card = <-cards:
	case res := <-done:
		t.Fatalf("persona_settings returned without approval card: %+v", res)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for assistant.leaders approval card")
	}
	allow := true
	answer, _ := json.Marshal(proto.Resolution{Allow: &allow})
	if _, err := svc.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: answer}); err != nil {
		t.Fatal(err)
	}
	select {
	case res := <-done:
		if res.IsError {
			t.Fatalf("persona_settings set assistant.leaders failed: %+v", res)
		}
		return res
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for persona_settings result")
		return proto.ToolResult{}
	}
}

func TestAssistantLeadersAutoPinsNewDirectionsOnce(t *testing.T) {
	const (
		third  = "conv-d-0004"
		fourth = "conv-e-0005"
	)
	store := &outsideDirStore{
		Store:   new(g.Store),
		outside: map[string]db.OutsideDirection{"dir-outside": {MachineID: "mac", SessionID: "agent-1"}},
	}
	seed(t, store, assistant.Settings{
		Leaders:                  []string{"dir-outside"},
		PinnedDirectionsMigrated: true,
		PinnedConversations: []w.ConversationPin{
			{ConversationID: wireids.ConversationID(third), MachineID: "mac"},
			{ConversationID: wireids.ConversationID(second), MachineID: "mac"},
		},
		AgentConversations: []w.ConversationPlacement{
			{ConversationID: wireids.ConversationID(g.Other), MachineID: "mac"},
		},
	})
	g.Put(t, store, settings.DirectionsKey, map[string]any{
		"dir-outside": map[string]any{"name": "Outside Direction"},
	})
	base := &node{Node: g.Inventory("mac", g.Main, g.Other, second, third, fourth)}
	host := &settingsEventNode{node: base}
	svc := assistant.New(assistant.Options{
		Store:   func() assistant.Store { return store },
		Hub:     g.ObservedHub{Hub: host},
		Modules: []modapi.Module{},
	})

	// 1. Adding a new conversation-backed leader (g.Other) and an already-pinned conversation (second)
	// alongside an existing outside direction:
	// - g.Other is auto-pinned at index 0 and cleared from AgentConversations.
	// - second keeps its existing pin order without duplication.
	// - dir-outside is never pinned.
	// - assistant_settings (without sidebar) is broadcast and explicit Keep includes g.Other.
	host.resetEvents()
	approveLeadersSetting(t, svc, host.Cards, []string{"dir-outside", g.Other, second})
	wantStoredDirectionIDs(t, store, "dir-outside", g.Other, second)
	wantPins(t, profile(t, store), g.Other, third, second)
	if len(profile(t, store).AgentConversations) != 0 {
		t.Fatalf("newly added leader kept AgentConversations placement: %+v", profile(t, store).AgentConversations)
	}
	if nonSidebar, _ := host.settingsEventCounts(); nonSidebar == 0 {
		t.Fatal("expected assistant_settings broadcast without sidebar")
	}
	host.mu.Lock()
	published := host.profile
	host.mu.Unlock()
	if published == nil || !slices.Contains(published.Keep, w.SessionRef{MachineID: "mac", SessionID: g.Other}) {
		t.Fatalf("published profile Keep missing auto-pinned leader: %+v", published)
	}

	// 2. Removing a leader via assistant.leaders preserves its pin state (orthogonal).
	approveLeadersSetting(t, svc, host.Cards, []string{"dir-outside", g.Other})
	wantStoredDirectionIDs(t, store, "dir-outside", g.Other)
	wantPins(t, profile(t, store), g.Other, third, second)

	// 3. Reordering or adding another direction never bounces back a pre-existing unpinned leader.
	// Seed a profile where fourth is already an unpinned active leader (e.g., created while at pin limit).
	restartedStore := new(g.Store)
	atCap := fullProfile()
	atCap.PinnedDirectionsMigrated = true
	seed(t, restartedStore, atCap)
	capHost := &node{Node: g.Inventory("mac", g.Main, g.Other, second, fourth)}
	capSvc := assistant.New(assistant.Options{
		Store:   func() assistant.Store { return restartedStore },
		Hub:     g.ObservedHub{Hub: capHost},
		Modules: []modapi.Module{},
	})
	// At capacity (50/50): adding fourth succeeds without blocking and leaves all 50 pins intact.
	approveLeadersSetting(t, capSvc, capHost.Cards, []string{fourth})
	wantStoredDirectionIDs(t, restartedStore, fourth)
	if !slices.Equal(profile(t, restartedStore).PinnedConversations, atCap.PinnedConversations) {
		t.Fatal("adding leader at pin capacity mutated full pin list")
	}
	// Free two slots, then add g.Other and reorder fourth behind g.Other:
	// only newly added g.Other gets pinned; pre-existing unpinned fourth must stay unpinned.
	edit(t, capSvc, "DELETE", g.Root+"/conversations/pin-0/pin", true)
	edit(t, capSvc, "DELETE", g.Root+"/conversations/pin-1/pin", true)
	approveLeadersSetting(t, capSvc, capHost.Cards, []string{g.Other, fourth})
	wantStoredDirectionIDs(t, restartedStore, g.Other, fourth)
	after := profile(t, restartedStore)
	if len(after.PinnedConversations) != convpins.Limit-1 ||
		after.PinnedConversations[0].ConversationID != wireids.ConversationID(g.Other) ||
		convpins.HasPin(after.PinnedConversations, fourth) {
		t.Fatalf("unexpected pins after adding g.Other with pre-existing unpinned fourth: len=%d first=%+v hasFourth=%v",
			len(after.PinnedConversations), after.PinnedConversations[0], convpins.HasPin(after.PinnedConversations, fourth))
	}

	// Verify state survives restart without re-pinning fourth.
	restarted, _ := manager(restartedStore)
	restartedView := view(t, restarted, "full", true, true)
	if restartedView.PinnedConversations[0].ConversationID != wireids.ConversationID(g.Other) ||
		convpins.HasPin(restartedView.PinnedConversations, fourth) {
		t.Fatalf("restart changed pin state: first=%+v hasFourth=%v", restartedView.PinnedConversations[0], convpins.HasPin(restartedView.PinnedConversations, fourth))
	}
}

type multiMachineFleet struct {
	assistant.Devices
	machines []devices.Summary
	sessions map[string][]proto.Session
}

func (f *multiMachineFleet) Has(id string) bool {
	_, ok := f.Summary(id)
	return ok
}

func (f *multiMachineFleet) ConnectedNodeIDs() []string {
	ids := make([]string, 0, len(f.machines))
	for _, m := range f.machines {
		ids = append(ids, m.ID)
	}
	return ids
}

func (f *multiMachineFleet) List() []devices.Summary { return slices.Clone(f.machines) }

func (f *multiMachineFleet) Summary(id string) (devices.Summary, bool) {
	for _, m := range f.machines {
		if m.ID == id {
			return m, true
		}
	}
	return devices.Summary{}, false
}

func (f *multiMachineFleet) Sessions(machine string) ([]proto.Session, bool) {
	rows, ok := f.sessions[machine]
	if !ok {
		return nil, false
	}
	return slices.Clone(rows), true
}

func (f *multiMachineFleet) AppendSessions(dst []proto.Session, machine string) ([]proto.Session, bool) {
	rows, ok := f.Sessions(machine)
	return append(dst, rows...), ok
}

func (f *multiMachineFleet) SessionsWhere(machine string, keep func(*proto.Session) bool) ([]proto.Session, bool) {
	rows, ok := f.Sessions(machine)
	if !ok {
		return nil, false
	}
	out := rows[:0]
	for i := range rows {
		if keep(&rows[i]) {
			out = append(out, rows[i])
		}
	}
	return out, true
}

func (f *multiMachineFleet) Session(machine, id string) (proto.Session, bool) {
	for _, row := range f.sessions[machine] {
		if row.SessionID == id {
			return row, true
		}
	}
	return proto.Session{}, false
}

func (f *multiMachineFleet) Canonical(id string) string { return id }

func TestAssistantLeadersAutoPinMultiMachine(t *testing.T) {
	const remoteConv = "conv-remote-01"
	store := new(g.Store)
	seed(t, store, assistant.Settings{PinnedDirectionsMigrated: true})
	host := &node{Node: g.Inventory("mac", g.Main)}
	fleet := &multiMachineFleet{
		Devices: host.Fleet(),
		machines: []devices.Summary{
			{ID: "mac", Name: "Mac", Home: "/home/u", Online: true, Reachable: true},
			{ID: "mac-2", Name: "Mac 2", Home: "/home/u", Online: true, Reachable: true},
		},
		sessions: map[string][]proto.Session{
			"mac":   {{MachineID: "mac", SessionID: g.Main, Cwd: "/home/u/.persona/assistant", Assistant: true, Status: proto.StatusIdle}},
			"mac-2": {{MachineID: "mac-2", SessionID: remoteConv, Cwd: "/home/u/.persona/assistant", Assistant: true, Status: proto.StatusIdle}},
		},
	}
	svc := assistant.New(assistant.Options{
		Store:   func() assistant.Store { return store },
		Hub:     g.ObservedHub{Hub: host},
		Devices: fleet,
		Modules: []modapi.Module{},
	})

	approveLeadersSetting(t, svc, host.Cards, []string{remoteConv})
	wantStoredDirectionIDs(t, store, remoteConv)
	want := []w.ConversationPin{{ConversationID: wireids.ConversationID(remoteConv), MachineID: "mac-2"}}
	if got := profile(t, store).PinnedConversations; !slices.Equal(got, want) {
		t.Fatalf("multi-machine pins = %+v, want %+v", got, want)
	}
}

type spawnPinNode struct {
	*handoffNode
	cards chan proto.Interaction
}

func (n *spawnPinNode) Tell(event string, payload any) error {
	if card, ok := payload.(w.FleetInteraction); ok && event == w.EventFleetInteraction && card.Interaction.ToolName == "persona_settings" {
		select {
		case n.cards <- card.Interaction:
		default:
		}
	}
	return nil
}

func TestConversationNewPinAutoPinsOnApproval(t *testing.T) {
	startedConvRe := regexp.MustCompile(`(?:conversation|session)\s+([A-Za-z0-9_-]+)`)
	for _, allow := range []bool{true, false} {
		name := "approve"
		if !allow {
			name = "decline"
		}
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			store := newMemTodoStore()
			seed(t, store, assistant.Settings{PinnedDirectionsMigrated: true})
			base := g.Inventory("mac", g.Main)
			base.Rows = []proto.Session{idleAssistant(g.Main)}
			hn := &handoffNode{Node: base, nextStartID: "spawn-dir-01"}
			sp := &spawnPinNode{handoffNode: hn, cards: make(chan proto.Interaction, 4)}
			svc := assistant.New(assistant.Options{
				Store:   func() assistant.Store { return store },
				Hub:     sp,
				Devices: &handoffDevices{node: hn},
				Modules: []modapi.Module{},
			})

			res := svc.Tool(ctx, assistant.ToolCall{
				Name:      "conversation_new",
				MachineID: "mac",
				SessionID: g.Main,
				Arguments: json.RawMessage(`{"text":"Track release readiness","pin":true}`),
			})
			if res.IsError || len(res.Content) == 0 {
				t.Fatalf("conversation_new failed: %+v", res)
			}
			m := startedConvRe.FindStringSubmatch(res.Content[0].Text)
			if m == nil {
				t.Fatalf("could not parse spawned conversation ID from %q", res.Content[0].Text)
			}
			spawnedID := m[1]

			// Mark first turn done so spawnPinAfterTurn raises the assistant.leaders approval card.
			hn.mu.Lock()
			for i := range hn.Rows {
				if hn.Rows[i].SessionID == spawnedID {
					hn.Rows[i].Status = proto.StatusDone
				}
			}
			hn.mu.Unlock()
			svc.TurnEnded(ctx, assistant.SessionRef{MachineID: "mac", SessionID: spawnedID})

			var card proto.Interaction
			select {
			case card = <-sp.cards:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for spawn pin approval card")
			}

			revBefore := g.ReadRow(t, store, settings.ProfileKey).Rev
			decision := allow
			answer, _ := json.Marshal(proto.Resolution{Allow: &decision})
			if _, err := svc.Action(ctx, assistant.Action{Op: "answer", InteractionID: card.ID, Answer: answer}); err != nil {
				t.Fatal(err)
			}

			if !allow {
				// Declining the card leaves both leaders and pinned_conversations untouched.
				if gotRev := g.ReadRow(t, store, settings.ProfileKey).Rev; gotRev != revBefore {
					t.Fatalf("declined card modified profile rev: got %d, want %d", gotRev, revBefore)
				}
				wantStoredDirectionIDs(t, store)
				wantPins(t, profile(t, store))
				return
			}

			ticker := time.NewTicker(10 * time.Millisecond)
			defer ticker.Stop()
			timeout := time.NewTimer(5 * time.Second)
			defer timeout.Stop()
			for {
				leaders := readLeaderIDs(t, store)
				saved := profile(t, store)
				if slices.Contains(leaders, spawnedID) && convpins.HasPin(saved.PinnedConversations, spawnedID) {
					wantStoredDirectionIDs(t, store, spawnedID)
					wantPins(t, saved, spawnedID)
					return
				}
				select {
				case <-ticker.C:
				case <-timeout.C:
					t.Fatalf("allow=true: final leaders=%v pins=%+v", readLeaderIDs(t, store), profile(t, store).PinnedConversations)
				}
			}
		})
	}
}
