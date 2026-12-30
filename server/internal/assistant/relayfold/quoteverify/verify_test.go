package quoteverify

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

const (
	testLogical = "logical-synthetic"
	testActive  = "runtime-active-synthetic"
	testOld     = "runtime-old-synthetic"
)

func owner(id, text string, seq int) proto.Item {
	return proto.Item{ID: id, Seq: seq, Role: "user", Kind: proto.KindText, Text: text, ClientMsgID: "client-" + id}
}

func testDeps(t *testing.T, pages map[string]page) (Deps, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var calls []string
	deps := Deps{
		DefaultMachine: func(context.Context) string { return "machine-synthetic" },
		Resolve: func(_ context.Context, machine, self string) (Source, error) {
			return Source{Machine: machine, Session: testActive, PublicID: testLogical, Agent: "claude", Sources: []relayfold.QuoteSource{
				{Machine: machine, Session: testActive, PublicID: testLogical, Agent: "claude", Turns: Turns},
				{Machine: machine, Session: testOld, PublicID: testLogical, SegmentID: "segment-old", Agent: "claude", Turns: Turns},
			}}, nil
		},
		Private:       func(string, string) bool { return false },
		Received:      func(context.Context, proto.Item, *proto.MessageSource) *Request { return nil },
		MinimumWords:  4,
		PrivatePrefix: "just-me-",
	}
	deps.Call = func(_ context.Context, machine, method string, params, out any) error {
		if method != "session.items" || machine != "machine-synthetic" {
			t.Fatalf("unexpected call %s on %s", method, machine)
		}
		var request struct {
			Session string `json:"session_id"`
			Turns   int    `json:"turns"`
		}
		raw, _ := json.Marshal(params)
		if err := json.Unmarshal(raw, &request); err != nil || request.Session == "" || request.Turns <= 0 {
			t.Fatalf("bad read params %s: %v", raw, err)
		}
		mu.Lock()
		calls = append(calls, request.Session)
		mu.Unlock()
		p, ok := pages[request.Session]
		if !ok {
			return errors.New("synthetic transcript missing")
		}
		raw, _ = json.Marshal(p)
		return json.Unmarshal(raw, out)
	}
	return deps, &calls
}

func TestVerifyMapsLogicalIDToActiveRuntimeForLatest(t *testing.T) {
	opened := owner("owner-current", "current synthetic request", 4)
	pages := map[string]page{testActive: {
		Items:      []proto.Item{{ID: "tool-tail", Seq: 5, Role: "assistant", Kind: proto.KindText}},
		TurnOrigin: &proto.TurnOrigin{Complete: true, UserItems: []proto.Item{opened}},
	}}
	deps, calls := testDeps(t, pages)
	got, err := Verify(context.Background(), testLogical, " latest ", deps)
	if err != nil || got == nil || got.MessageID != opened.ID || got.Conversation != testLogical {
		t.Fatalf("latest quote = %+v, %v", got, err)
	}
	if len(*calls) != 1 || (*calls)[0] != testActive {
		t.Fatalf("reads = %v, want only active runtime", *calls)
	}
}

func TestVerifyExactWordsContinueIntoExplicitOldSegment(t *testing.T) {
	pages := map[string]page{
		testActive: {Items: []proto.Item{owner("owner-new", "unrelated newer synthetic words", 2)}},
		testOld:    {Items: []proto.Item{owner("owner-old", "find the historical authorization phrase", 1)}},
	}
	deps, calls := testDeps(t, pages)
	got, err := Verify(context.Background(), testLogical, "historical authorization", deps)
	if err != nil || got == nil || got.MessageID != proto.SegmentItemID("segment-old", "owner-old") {
		t.Fatalf("old-segment quote = %+v, %v", got, err)
	}
	if got.Conversation != testLogical || !strings.Contains(got.Text, "historical authorization") {
		t.Fatalf("verified source/words = %+v", got)
	}
	if len(*calls) != 2 || (*calls)[0] != testActive || (*calls)[1] != testOld {
		t.Fatalf("reads = %v, want newest then old", *calls)
	}
}

func TestVerifyRejectsForgedEmptyAndMissingQuotes(t *testing.T) {
	pages := map[string]page{
		testActive: {Items: []proto.Item{owner("owner-new", "only the real synthetic sentence", 2)}},
		testOld:    {Items: []proto.Item{owner("owner-old", "older real synthetic words", 1)}},
	}
	deps, _ := testDeps(t, pages)
	for _, quote := range []string{"", "   ", "forged phrase nowhere present", "segment-old:owner-old", "segment:segment-old:forged"} {
		got, err := Verify(context.Background(), testLogical, quote, deps)
		if quote == "" || strings.TrimSpace(quote) == "" {
			if err != nil || got != nil {
				t.Fatalf("empty quote = %+v, %v", got, err)
			}
			continue
		}
		if err == nil || got != nil {
			t.Fatalf("invalid quote %q = %+v, %v", quote, got, err)
		}
	}
}

func TestVerifyAcceptsOnlyNamespacedOldMessageID(t *testing.T) {
	pages := map[string]page{
		testActive: {Items: []proto.Item{owner("owner-new", "newer words", 2)}},
		testOld:    {Items: []proto.Item{owner("owner-old", "older words", 1)}},
	}
	deps, _ := testDeps(t, pages)
	got, err := Verify(context.Background(), testLogical, "segment:segment-old:owner-old", deps)
	if err != nil || got == nil || got.MessageID != "segment:segment-old:owner-old" {
		t.Fatalf("namespaced id quote = %+v, %v", got, err)
	}
}

func TestVerifyOldSegmentBudgetIgnoresNonPromptRecords(t *testing.T) {
	for _, noise := range []struct {
		name string
		edit func(*proto.Item)
	}{
		{"wake", func(it *proto.Item) { it.Wake = true; it.Task = &proto.TaskNote{} }},
		{"queued", func(it *proto.Item) { it.Queued = true }},
		{"injected", func(it *proto.Item) {
			it.Injected = &proto.Injected{Kind: proto.InjectedSystem, State: "supervise"}
		}},
	} {
		for _, selector := range []string{"id", "words"} {
			t.Run(noise.name+"/"+selector, func(t *testing.T) {
				items := make([]proto.Item, 0, 11)
				for i := 0; i < 9; i++ {
					items = append(items, owner(fmt.Sprintf("new-%d", i), fmt.Sprintf("newer synthetic request %d", i), i+1))
				}
				automated := owner("automated", "automated transcript record", 10)
				noise.edit(&automated)
				items = append(items, automated)
				pages := map[string]page{
					testActive: {Items: items},
					testOld:    {Items: []proto.Item{owner("owner-old", "find the historical authorization phrase", 1)}},
				}
				deps, calls := testDeps(t, pages)
				var requestedTurns []int
				call := deps.Call
				deps.Call = func(ctx context.Context, machine, method string, params, out any) error {
					var request struct {
						Turns int `json:"turns"`
					}
					raw, _ := json.Marshal(params)
					_ = json.Unmarshal(raw, &request)
					requestedTurns = append(requestedTurns, request.Turns)
					return call(ctx, machine, method, params, out)
				}
				quote := "segment:segment-old:owner-old"
				if selector == "words" {
					quote = "historical authorization"
				}
				got, err := Verify(context.Background(), testLogical, quote, deps)
				if err != nil || got == nil || got.MessageID != "segment:segment-old:owner-old" {
					t.Fatalf("old-segment %s quote = %+v, %v", selector, got, err)
				}
				if len(*calls) != 2 || requestedTurns[0] != Turns || requestedTurns[1] != 1 {
					t.Fatalf("reads=%v turns=%v, want active then old with one remaining turn", *calls, requestedTurns)
				}
			})
		}
	}
}

func TestVerifyNoiseOnlySegmentKeepsFullOldSegmentBudget(t *testing.T) {
	wake := owner("wake-only", "background result", 1)
	wake.Wake = true
	wake.Task = &proto.TaskNote{}
	pages := map[string]page{
		testActive: {Items: []proto.Item{wake}},
		testOld:    {Items: []proto.Item{owner("owner-old", "older real synthetic words", 1)}},
	}
	deps, calls := testDeps(t, pages)
	var requestedTurns []int
	call := deps.Call
	deps.Call = func(ctx context.Context, machine, method string, params, out any) error {
		var request struct {
			Turns int `json:"turns"`
		}
		raw, _ := json.Marshal(params)
		_ = json.Unmarshal(raw, &request)
		requestedTurns = append(requestedTurns, request.Turns)
		return call(ctx, machine, method, params, out)
	}
	got, err := Verify(context.Background(), testLogical, "segment:segment-old:owner-old", deps)
	if err != nil || got == nil || len(*calls) != 2 {
		t.Fatalf("noise-only page quote = %+v, %v; reads=%v", got, err, *calls)
	}
	if requestedTurns[1] != Turns {
		t.Fatalf("old segment turns=%d, want the full %d after zero prompt starts", requestedTurns[1], Turns)
	}
}

func TestTurnStartsUsesRuntimePagerBoundary(t *testing.T) {
	queued := owner("queued", "queued native input", 1)
	queued.Queued = true
	if got := turnStarts(relayfold.QuoteSource{Agent: "agy"}, []proto.Item{queued}, Turns); got != 1 {
		t.Fatalf("AGY steered input consumed %d turns, want native pager count 1", got)
	}
	if got := turnStarts(relayfold.QuoteSource{Agent: "claude"}, []proto.Item{queued}, Turns); got != 0 {
		t.Fatalf("Claude queued input consumed %d turns, want 0", got)
	}
	if got := turnStarts(relayfold.QuoteSource{Agent: "agy", Logical: true}, []proto.Item{queued}, Turns); got != 0 {
		t.Fatalf("logical queued input consumed %d turns, want durable pager count 0", got)
	}
}

func TestVerifyReadFailureAndPrivacyRemainClosed(t *testing.T) {
	deps, _ := testDeps(t, map[string]page{})
	if got, err := Verify(context.Background(), testLogical, "real words", deps); err == nil || got != nil || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("read failure = %+v, %v", got, err)
	}
	deps.Private = func(machine, session string) bool { return session == testActive }
	if got, err := Verify(context.Background(), testLogical, "latest", deps); !errors.Is(err, relayfold.ErrPrivateQuote) || got != nil {
		t.Fatalf("private quote = %+v, %v", got, err)
	}
}

func TestVerifyDoesNotSearchOldSegmentForLatest(t *testing.T) {
	pages := map[string]page{
		testActive: {Items: []proto.Item{owner("owner-current", "current synthetic turn", 2)}},
		testOld:    {Items: []proto.Item{owner("owner-old", "old request must not become current", 1)}},
	}
	deps, calls := testDeps(t, pages)
	if got, err := Verify(context.Background(), testLogical, "latest", deps); err != nil || got == nil || got.MessageID != "owner-current" {
		t.Fatalf("latest current turn = %+v, %v", got, err)
	}
	if len(*calls) != 1 || (*calls)[0] != testActive {
		t.Fatalf("latest reads = %v", *calls)
	}
}

func TestVerifyLatestWithoutContinuousProofFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		front page
	}{
		{"empty active page", page{}},
		{"incomplete origin", page{TurnOrigin: &proto.TurnOrigin{Complete: false}}},
		{"complete origin without user items", page{TurnOrigin: &proto.TurnOrigin{Complete: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := map[string]page{
				testActive: tc.front,
				testOld:    {Items: []proto.Item{owner("owner-old", "old request must not become current", 1)}},
			}
			deps, calls := testDeps(t, pages)
			got, err := Verify(context.Background(), testLogical, "latest", deps)
			if err == nil || got != nil {
				t.Fatalf("latest without proof = %+v, %v", got, err)
			}
			if len(*calls) != 1 || (*calls)[0] != testActive {
				t.Fatalf("reads = %v, old segment was consulted", *calls)
			}
		})
	}
}

func TestVerifyExactWordsRejectIncompleteActivePageBeforeOldSegment(t *testing.T) {
	for _, tc := range []struct {
		name  string
		front page
	}{
		{"partial", page{Partial: true, Items: []proto.Item{owner("owner-new", "newer synthetic words", 2)}}},
		{"fallback", page{Fallback: true, Items: []proto.Item{owner("owner-new", "newer synthetic words", 2)}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pages := map[string]page{
				testActive: tc.front,
				testOld:    {Items: []proto.Item{owner("owner-old", "find the historical authorization phrase", 1)}},
			}
			deps, calls := testDeps(t, pages)
			got, err := Verify(context.Background(), testLogical, "historical authorization", deps)
			if err == nil || got != nil || !strings.Contains(err.Error(), "could not be read") {
				t.Fatalf("incomplete quote = %+v, %v", got, err)
			}
			if len(*calls) != 1 || (*calls)[0] != testActive {
				t.Fatalf("reads = %v, old segment was consulted", *calls)
			}
		})
	}
}

func verifyItems(t *testing.T, items []proto.Item, quote string) (*Request, error) {
	t.Helper()
	deps, _ := testDeps(t, map[string]page{testActive: {Items: items}, testOld: {}})
	return Verify(context.Background(), testLogical, quote, deps)
}

func TestVerifyCurrentTurnSelection(t *testing.T) {
	opening := owner("trail-map", "prepare the trail map", 1)
	relay := proto.Item{ID: "trail-update", Seq: 2, Role: "user", Kind: proto.KindText, Text: "a route update",
		Source: &proto.MessageSource{Kind: proto.SourceConversation, ConversationID: "another-chat"}}
	wake := proto.Item{ID: "wake", Seq: 3, Role: "user", Kind: proto.KindText, Wake: true, Task: &proto.TaskNote{}}
	notice := proto.Item{ID: "notice", Seq: 4, Role: "user", Kind: proto.KindText, Task: &proto.TaskNote{}}
	queued := owner("trail-label", "choose the green label", 5)
	queued.Queued = true
	for _, items := range [][]proto.Item{{opening, relay}, {queued, notice, wake}} {
		if got, err := verifyItems(t, items, "latest"); err == nil || got != nil {
			t.Fatalf("latest = %+v, %v, want refusal", got, err)
		}
	}
	if got, err := verifyItems(t, []proto.Item{opening, relay}, "trail map"); err != nil || got.MessageID != opening.ID {
		t.Fatalf("earlier words = %+v, %v", got, err)
	}
	if got, err := verifyItems(t, []proto.Item{opening, notice, wake}, "latest"); err != nil || got.MessageID != opening.ID {
		t.Fatalf("background continuation = %+v, %v", got, err)
	}
	if _, err := verifyItems(t, []proto.Item{opening, queued, notice, wake}, "latest"); err == nil ||
		!strings.Contains(err.Error(), opening.ID) || !strings.Contains(err.Error(), queued.ID) {
		t.Fatalf("queued choice was not ambiguous: %v", err)
	}
	for _, selector := range []string{queued.ID, queued.Text} {
		if got, err := verifyItems(t, []proto.Item{opening, queued, notice, wake}, selector); err != nil || got.MessageID != queued.ID {
			t.Fatalf("%q = %+v, %v", selector, got, err)
		}
	}
}

func TestVerifyExactWordsAndItemIDs(t *testing.T) {
	older := owner("trail-label", "old route, 四季花園", 1)
	newer := owner("trail-map", "new trail-label, 四季花園\n\twith a bridge", 2)
	notice := proto.Item{ID: "a bridge", Seq: 3, Role: "assistant", Kind: proto.KindText, Text: "route update"}
	for _, selector := range []string{"四季花", "a blue bridge", notice.ID} {
		if got, err := verifyItems(t, []proto.Item{older, newer, notice}, selector); err == nil || got != nil {
			t.Fatalf("invalid selector %q = %+v, %v", selector, got, err)
		}
	}
	for _, tc := range []struct {
		selector, id, words string
		part                bool
	}{
		{older.ID, older.ID, older.Text, false},
		{"四季花園", newer.ID, "四季花園", true},
		{"四季花園\u3000 with", newer.ID, "四季花園\n\twith", true},
		{"new trail-label, 四季花園 with a bridge", newer.ID, newer.Text, false},
	} {
		got, err := verifyItems(t, []proto.Item{older, newer, notice}, tc.selector)
		if err != nil || got.MessageID != tc.id || got.Text != tc.words || got.Part != tc.part {
			t.Errorf("%q = %+v, %v", tc.selector, got, err)
		}
	}
}

func TestPlanSourceTable(t *testing.T) {
	for _, tc := range []struct {
		name        string
		requested   string
		machine     string
		execution   string
		history     []proto.EngineLeg
		wantMachine string
		wantPublic  string
		wantOld     string
	}{
		{name: "root id", requested: testLogical, machine: "machine-a", wantMachine: "machine-a", wantPublic: testLogical},
		{name: "physical segment id", requested: testActive, machine: "machine-a", wantMachine: "machine-a", wantPublic: testActive},
		{name: "execution machine", requested: testLogical, machine: "machine-a", execution: "machine-b", wantMachine: "machine-b", wantPublic: testLogical},
		{name: "older engine stretch stays on row machine", requested: testLogical, machine: "machine-a", execution: "machine-b",
			history: []proto.EngineLeg{{SessionID: testOld}, {SessionID: testActive}, {SessionID: testOld}}, wantMachine: "machine-b", wantPublic: testLogical, wantOld: "machine-a"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := proto.Session{MachineID: tc.machine, SessionID: testActive}
			row.SetExecutionMachineID(wireidsMachine(tc.execution))
			row.SetEngineHistory(tc.history)
			got := Plan(tc.machine, tc.requested, row)
			if len(got) == 0 || got[0].Machine != tc.wantMachine || got[0].Session != testActive || got[0].PublicID != tc.wantPublic {
				t.Fatalf("active source = %+v", got)
			}
			if tc.wantOld != "" && (len(got) != 2 || got[1].Machine != tc.wantOld || got[1].Session != testOld) {
				t.Fatalf("old sources = %+v", got)
			}
		})
	}
}

func TestPlanCarriesRuntimeForTurnBudget(t *testing.T) {
	row := proto.Session{Agent: "agy"}
	row.SetEngineHistory([]proto.EngineLeg{{SessionID: testOld, Agent: "claude"}})
	got := Plan("machine-synthetic", testActive, row)
	if len(got) != 2 || got[0].Agent != "agy" || got[1].Agent != "claude" {
		t.Fatalf("planned runtime boundaries = %+v", got)
	}
}

func wireidsMachine(id string) wireids.MachineID { return wireids.MachineID(id) }
