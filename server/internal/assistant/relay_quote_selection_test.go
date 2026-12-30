//go:build !assistant_shard || assistant_conversation

package assistant

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/task/briefs"
	"github.com/nwverse/persona/server/internal/conversationlog/logwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

func quoteSend(t *testing.T, d *dispatchPolicyHarness, from, to, selector string) proto.ToolResult {
	t.Helper()
	return d.tool(t, from, "conversation_send", `{"id":`+jsonString(to)+`,"text":"prepare the trail map","quote":`+jsonString(selector)+`}`)
}

// Each refusal leaves the node, the durable quote book and the relay rate alone.
func checkQuoteRefusal(t *testing.T, d *dispatchPolicyHarness, selector string, hints ...string) string {
	t.Helper()
	initial := d.f.sent()
	res := quoteSend(t, d, d.mainID, d.leaderID, selector)
	msg := res.Content[0].Text
	if !res.IsError {
		t.Fatalf("quote was accepted: %s", msg)
	}
	for _, hint := range hints {
		if !strings.Contains(msg, hint) {
			t.Errorf("refusal %q does not mention %q", msg, hint)
		}
	}
	var book json.RawMessage
	found, err := d.s.store().Setting(context.Background(), relayQuotesKey, &book)
	if err != nil || found || d.f.sent() != initial {
		t.Errorf("refusal sent %d messages, saved quote book = %t, read error = %v", d.f.sent()-initial, found, err)
	}
	d.s.relays.mu.Lock()
	defer d.s.relays.mu.Unlock()
	if len(d.s.relays.sent) != 0 || len(d.s.relays.quoted) != 0 {
		t.Error("refusal consumed a relay allowance")
	}
	return msg
}

func TestQuoteMeetingBoundary(t *testing.T) {
	needsRecordingModule(t) // a path of the recording module's
	d := newDispatchPolicyHarness(t)
	now := time.Now()
	recClock(d.s, func() time.Time { return now })
	public := ownerItem("trail-map", "prepare the trail map")
	question := ownerItem("meeting-question", "choose a sample color")
	question.ClientMsgID = "just-me-example"
	answer := ownerItem("card-answer", "use the sample shade")
	d.f.setItems(public, question, answer)
	d.s.meetingHooks().JustMeSent("server", d.mainID)
	for _, selector := range []string{"latest", question.ID, question.Text, answer.ID, public.ID} {
		checkQuoteRefusal(t, d, selector, "privately", "meeting", "text")
	}
	// A real Just me mark expires on the service clock. The durable question marker remains.
	now = now.Add(justMeMax + justMeAfter + time.Minute)
	for _, selector := range []string{question.ID, "sample color"} {
		checkQuoteRefusal(t, d, selector, "privately", "meeting", "text")
	}
	question.Queued = true
	answer.Queued = true
	d.f.setItems(public, question, answer)
	msg := checkQuoteRefusal(t, d, "latest", public.ID, answer.ID)
	if strings.Contains(msg, question.ID) || strings.Contains(msg, question.Text) {
		t.Errorf("the choices included a private item: %s", msg)
	}
	question.Queued = false
	d.f.setItems(question)
	checkQuoteRefusal(t, d, "latest", "privately")
	d.f.setItems(public)
	res := quoteSend(t, d, d.mainID, d.leaderID, "latest")
	if res.IsError {
		t.Fatal(res.Content[0].Text)
	}
	d.s.meetingHooks().JustMeSent("server", d.mainID)
	if res := quoteSend(t, d, d.mainID, d.sideID, ""); res.IsError {
		t.Fatal(res.Content[0].Text)
	}
}

func TestQuoteTranscriptSourceTable(t *testing.T) {
	active := logwire.Segment{ID: "segment-active", State: "active", MachineID: "server", SessionID: "active-synthetic"}
	for _, tc := range []struct {
		name, id, root             string
		deleted, duplicate, reject bool
	}{
		{"public root", "root-synthetic", "root-synthetic", false, false, false},
		{"private segment", "active-synthetic", "root-synthetic", false, false, true},
		{"deleted root", "root-synthetic", "root-synthetic", true, false, true},
		{"unique alias", "alias-synthetic", "", false, false, false},
		{"ambiguous alias", "alias-synthetic", "", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDispatchPolicyHarness(t)
			if tc.root != "" {
				c := &db.LogicalConversation{
					MachineID: "server", SessionID: tc.root, Deleted: tc.deleted, Segments: []logwire.Segment{active}}
				st := &memLogicalStore{Store: d.s.store(), convs: map[[2]string]*db.LogicalConversation{{"server", tc.root}: c}}
				if tc.id == active.SessionID {
					st.convs[[2]string{"server", tc.id}] = c
				}
				d.s = newServiceOn(t, d.f, st)
			}
			row := proto.Session{MachineID: "server", SessionID: "active-synthetic", Agent: "agy", Assistant: true, Status: proto.StatusIdle}
			row.SetAliases([]string{"alias-synthetic"})
			rows := []proto.Session{row}
			if tc.root != "" {
				rows = append(rows, proto.Session{MachineID: "server", SessionID: tc.root, Assistant: true, LogicalPlaceholder: true})
			}
			if tc.duplicate {
				rows = append(rows, row)
				rows[1].SessionID = "other-active-synthetic"
			}
			d.f.setSessions("server", rows...)
			got, err := d.s.quoteTranscriptSource(context.Background(), "server", tc.id)
			wantSession := active.SessionID
			if tc.root == tc.id {
				wantSession = tc.root
			}
			if tc.reject && err == nil || !tc.reject && (err != nil || got.session != wantSession) {
				t.Fatalf("source = %+v, err=%v", got, err)
			}
		})
	}
}

func TestConversationToolsResolveQuoteAlias(t *testing.T) {
	for _, tool := range []string{"conversation_send", "conversation_new"} {
		t.Run(tool, func(t *testing.T) {
			d := newDispatchPolicyHarness(t)
			const alias = "logical-alias-synthetic"
			row := proto.Session{MachineID: "server", SessionID: "active-quote-synthetic", Agent: "agy", Assistant: true, Status: proto.StatusIdle}
			row.SetAliases([]string{alias})
			d.f.mu.Lock()
			rows := append(slices.Clone(d.f.sessions["server"]), row)
			d.f.mu.Unlock()
			d.f.setSessions("server", rows...)
			owner := ownerItem("owner-active", "verify the current synthetic request")
			d.f.answerNode(DeviceSessionItems, func(_ string, raw json.RawMessage) (any, error) {
				var p struct {
					SessionID string `json:"session_id"`
				}
				if err := json.Unmarshal(raw, &p); err != nil || p.SessionID != row.SessionID {
					t.Fatalf("read params = %s, err=%v", raw, err)
				}
				return map[string]any{"items": []proto.Item{{ID: "tail", Seq: 2, Role: "assistant", Kind: proto.KindText}},
					"turn_origin": map[string]any{"complete": true, "user_items": []proto.Item{owner}}}, nil
			})
			args := `{"text":"take this","quote":"latest"}`
			if tool == "conversation_send" {
				args = `{"id":` + jsonString(d.leaderID) + `,"text":"take this","quote":"latest"}`
			}
			if res := d.tool(t, alias, tool, args); res.IsError {
				t.Fatalf("%s failed: %s", tool, res.Content[0].Text)
			}
		})
	}
}

func TestQuotePartsReachIndependentBriefs(t *testing.T) {
	d := newDispatchPolicyHarness(t)
	const first, second = "paint the bridge", "mark the west trail"
	owner := ownerItem("park-plan", first+" and "+second)
	d.f.setItems(owner)
	send := quoteSend(t, d, d.mainID, d.leaderID, first)
	if send.IsError {
		t.Fatal(send.Content[0].Text)
	}
	bridge := received(t, d.f, d.mainID)
	start := d.tool(t, d.mainID, "conversation_new", `{"text":"update the path","quote":`+jsonString(second)+`}`)
	if start.IsError {
		t.Fatal(start.Content[0].Text)
	}
	trail := received(t, d.f, d.mainID)
	startMatch := startedConvRe.FindStringSubmatch(start.Content[0].Text)
	if len(startMatch) != 2 {
		t.Fatal(start.Content[0].Text)
	}
	ref := prompts.ParseRelayQuoteID(bridge.Text)
	if ref == "" || ref == owner.ID || ref == prompts.ParseRelayQuoteID(trail.Text) {
		t.Fatalf("distinct parts need distinct references: %q, %q", ref, prompts.ParseRelayQuoteID(trail.Text))
	}
	check := func(sid string, item proto.Item, want string, via ...string) {
		t.Helper()
		d.f.setItems(item)
		b := planBrief(t, d, sid)
		raw, err := json.Marshal(b.Request)
		if err != nil || b.Request == nil || b.Request.Text != want || b.Request.MessageID != owner.ID ||
			!b.Request.At.Equal(quotedAt) || b.Request.Conversation != d.mainID || !slices.Equal(b.Request.Via, via) ||
			!strings.Contains(string(raw), `"part":true`) || strings.Contains(string(raw), "part_ref") {
			t.Fatalf("request = %s, error = %v", raw, err)
		}
	}
	check(startMatch[1], trail, second, d.mainID)
	check(d.leaderID, bridge, first, d.mainID)
	if _, err := d.s.resolveQuote(context.Background(), d.leaderID, second); err == nil {
		t.Fatal("the receiver could select words outside its kept part")
	}
	forward := quoteSend(t, d, d.leaderID, d.sideID, ref)
	if forward.IsError {
		t.Fatal(forward.Content[0].Text)
	}
	next := received(t, d.f, d.leaderID)
	if got := prompts.ParseRelayQuoteID(next.Text); got != ref {
		t.Errorf("forwarded reference = %q, want %q", got, ref)
	}
	check(d.sideID, next, first, d.mainID, d.leaderID)
}

// The brief is bounded, but a passage can be anywhere in the original. Two passages with the same clipped
// prefix must remain distinguishable in the queue and on their next hop.
func TestQuoteLongPartsSurviveQueueAndRestart(t *testing.T) {
	d := newDispatchPolicyHarness(t)
	ctx := context.Background()
	prefix := strings.Repeat("木", briefs.RequestMax)
	first, second := prefix+" east trail", prefix+" west trail"
	owner := ownerItem("park-plan", strings.Repeat("x", briefs.RequestMax+1)+" "+first+" / "+second)
	d.f.setItems(owner)
	var refs []string
	for _, words := range []string{first, second} {
		q, err := d.s.resolveQuote(ctx, d.mainID, words)
		if err != nil || q == nil || q.Text != prefix || !q.Part || !q.Truncated {
			t.Fatalf("selected clipped part: %v, error = %v", q, err)
		}
		d.s.keepQuote(ctx, d.mainID, *q)
		// The relay queue persists in JSON until the receiver can take it.
		msg := relayMsg{From: d.mainID, FromTitle: "Park", Tool: "conversation_send", Text: "update the map", Hop: 1, Quote: q}
		data, err := json.Marshal(msg)
		if err != nil {
			t.Fatal(err)
		}
		var restored relayMsg
		if err := json.Unmarshal(data, &restored); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, prompts.ParseRelayQuoteID(relayText(restored, quoteWords{})))
	}
	if refs[0] == "" || refs[0] == refs[1] {
		t.Fatal("the two clipped parts shared a reference")
	}
	restarted := New(Options{Hub: d.f, Store: func() Store { return d.s.store() }})
	for _, ref := range refs {
		saved := restarted.verifiedQuote(ctx, d.mainID, ref)
		if saved == nil || saved.Reference() != ref || saved.MessageID != owner.ID || saved.Text != prefix || !saved.Truncated {
			t.Fatalf("the saved part with reference %s did not survive", ref)
		}
	}
	// An old whole-message queue record has no part fields and still renders with its source message id.
	var legacy relayMsg
	if err := json.Unmarshal([]byte(`{"quote":{"text":"paint the bridge","message_id":"legacy-message","conversation":"park"}}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if q := relayQuoteOf(legacy.Quote, quoteWords{}); q.Part || q.ID != "legacy-message" || q.Text != "paint the bridge" {
		t.Fatalf("legacy queue quote = %+v", q)
	}
}

func TestQuotePartsShareOneRelayAllowance(t *testing.T) {
	d := newDispatchPolicyHarness(t)
	owner := ownerItem("park-plan", "paint the bridge and mark the west trail")
	owner.TS = time.Now()
	d.f.setItems(owner)
	for _, words := range []string{"paint the bridge", "mark the west trail"} {
		if res := quoteSend(t, d, d.mainID, d.sideID, words); res.IsError {
			t.Fatal(res.Content[0].Text)
		}
	}
	d.s.relays.mu.Lock()
	defer d.s.relays.mu.Unlock()
	if len(d.s.relays.quoted) != 1 || len(d.s.relays.sent[[2]string{d.mainID, d.sideID}]) != 1 {
		t.Fatal("only the first passage from a message to this target should go free")
	}
}

func TestQuoteChecksMeetingMarkAfterTranscriptRead(t *testing.T) {
	needsRecordingModule(t) // a path of the recording module's
	d := newDispatchPolicyHarness(t)
	d.f.setItems(ownerItem("trail-map", "prepare the trail map"))
	d.f.hookReads(receiptHooks{after: func(read int) {
		if read == 1 {
			d.s.meetingHooks().JustMeSent("server", d.mainID)
		}
	}})
	checkQuoteRefusal(t, d, "latest", "privately", "meeting", "text")
}
