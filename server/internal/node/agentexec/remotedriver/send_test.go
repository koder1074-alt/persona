package remotedriver

import (
	"context"
	"encoding/json"
	"io"
	"reflect"
	"testing"

	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// What a request sends, field by field: an empty one is left out, except where the empty value says something of its own.
func TestSendRequest(t *testing.T) {
	guest := &agentexec.GuestIsolation{Token: "tok", Policy: agentexec.GuestPolicy{Kind: "guest", Tools: []string{"kb"}, Cwd: "/g", StripBuiltinTools: true, IsolateOwnerSetup: true}}
	for _, c := range []struct {
		name string
		req  agentexec.SendRequest
		sent string // beside session_id and text
	}{
		{"nothing said", agentexec.SendRequest{}, `{}`},
		{"no pictures", agentexec.SendRequest{Delivery: agentexec.Delivery{Images: []proto.Image{}}}, `{}`},
		{"its id, and a relay's", agentexec.SendRequest{Delivery: agentexec.Delivery{ClientMsgID: "m-1"}, OnceID: "relay-1"}, `{"client_msg_id":"m-1","once_id":"relay-1"}`},
		{"a relay's id is not its own", agentexec.SendRequest{OnceID: "relay-1"}, `{"once_id":"relay-1"}`},
		{"an empty id", agentexec.SendRequest{EmptyID: true}, `{"client_msg_id":""}`},
		{"the turn", agentexec.SendRequest{Delivery: agentexec.Delivery{Images: []proto.Image{{Mime: "image/png", Data: "aW1n"}}}, Steer: true, WakeOnSend: true, Mode: "plan",
			PermissionMode: "default", Model: "m", Effort: "high", FallbackModel: "f", FallbackEffort: "low", Orchestrator: &proto.OrchestratorConfig{Planner: "p"}},
			`{"images":[{"mime":"image/png","data":"aW1n"}],"steer":true,"a2a_wake_on_send":true,"mode":"plan","permission_mode":"default","model":"m","effort":"high",
			"fallback_model":"f","fallback_effort":"low","orchestrator":{"planner":"p"}}`},
		{"read-only", agentexec.SendRequest{EnforceReadonly: true}, `{"enforce_readonly":true}`},
		{"read-only in a sandbox, on an account", agentexec.SendRequest{EnforceReadonly: true, ReadonlySandbox: []string{"bwrap"}, Channel: &agentexec.ChannelSpec{ID: "corp", AuthMode: "oauth"}},
			`{"enforce_readonly":true,"readonly_sandbox":["bwrap"],"channel":{"id":"corp","auth_mode":"oauth"}}`},
		{"back on its own account", agentexec.SendRequest{NativeChannel: true}, `{"native_channel":true}`},
		{"after a compaction", agentexec.SendRequest{RequireIdle: true, RequireCompaction: "g-1"}, `{"require_idle":true,"require_compaction_generation":"g-1"}`},
		{"a compaction", agentexec.SendRequest{CompactOnly: true, SilentCompaction: true, Compaction: "g-2"}, `{"compact_only":true,"silent_compaction":true,"compaction_generation":"g-2"}`},
		{"an assistant's", agentexec.SendRequest{Assistant: true, Env: map[string]string{"K": "V"}, Context: "now", Supervision: new("rules"), Opening: &agentexec.Opening{Revision: 2, HideSkills: []string{"/s"}},
			MemoryDir: new("/m"), MemoryRules: "remember", RestartWorker: true},
			`{"assistant":true,"env":{"K":"V"},"context":"now","supervision_instructions":"rules","opening":{"revision":2,"hide_skills":["/s"]},"memory_dir":"/m","memory_instructions":"remember","restart_worker":true}`},
		{"structured supervision source", agentexec.SendRequest{Source: &proto.MessageSource{Kind: proto.SourceSupervision}},
			`{"message_source":{"kind":"supervision"}}`},
		{"an assistant's, empty but said", agentexec.SendRequest{Env: map[string]string{}, Supervision: new(""), MemoryDir: new(""), Origin: new("")}, `{"env":{},"supervision_instructions":"","memory_dir":"","origin":""}`},
		{"a router's", agentexec.SendRequest{Profile: "router", BuiltinTools: []string{}}, `{"session_profile":"router","builtin_tools":[]}`},
		{"Cursor's", agentexec.SendRequest{AssistantSession: "c-1", Lang: "ja"}, `{"assistant_session_id":"c-1","lang":"ja"}`},
		{"where it may write", agentexec.SendRequest{Writes: agentexec.NewWriteBoundary(true, []string{"bwrap"}, "key", 7)},
			`{"assistant_write_boundary":true,"assistant_sandbox":["bwrap"],"assistant_write_profile":"key","assistant_write_generation":7}`},
		{"no write boundary, said", agentexec.SendRequest{Writes: agentexec.NewWriteBoundary(false, nil, "", 0)}, `{"assistant_write_boundary":false}`},
		{"a guest's", agentexec.SendRequest{Guest: guest}, `{"guest_token":"tok","guest_policy":{"kind":"guest","tools":["kb"],"cwd":"/g","strip_builtin_tools":true,"isolate_owner_setup":true}}`},
		{"the Inbox's", agentexec.SendRequest{Origin: new("inbox"), OriginToken: "tok", InboxPolicy: &agentexec.InboxPolicy{DenyReadPaths: []string{"/k"}, ForbidElicitation: true}},
			`{"origin":"inbox","origin_token":"tok","inbox_policy":{"deny_read_paths":["/k"],"forbid_elicitation":true,"force_command_ask":false}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			conn := newFakeConn()
			c.req.Text = "hi"
			if _, err := New(conn, Capabilities{}).Send(t.Context(), testBinding(), c.req); err != nil {
				t.Fatal(err)
			}
			calls := conn.snapshot()
			if len(calls) != 1 || calls[0].method != "session.send" {
				t.Fatalf("calls %+v", calls)
			}
			var got, want map[string]any
			sent, _ := json.Marshal(calls[0].params)
			if err := json.Unmarshal(sent, &got); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(c.sent), &want); err != nil {
				t.Fatal(err)
			}
			want["session_id"], want["text"] = "sess-1", "hi"
			if !reflect.DeepEqual(got, want) {
				t.Errorf("sent %s, want %v", sent, want)
			}
		})
	}
}

// How an answer is read: queued apart from delivered, each part by itself, and no answer that was accepted as a failure.
func TestSendAnswer(t *testing.T) {
	const delivered, queued = agentexec.SendDelivered, agentexec.SendQueued
	for answer, want := range map[string]agentexec.SendAnswer{
		``:                              {Outcome: delivered},
		`null`:                          {Outcome: delivered},
		`"fine"`:                        {Outcome: delivered},
		`{}`:                            {Outcome: delivered},
		`{"ok":false}`:                  {Outcome: delivered},
		`{"queued":true}`:               {Outcome: queued},
		`{"queued":"true"}`:             {Outcome: delivered},
		`{"Queued":true}`:               {Outcome: delivered},
		`{"ok":true,"queued":false}`:    {Outcome: delivered},
		`{"queued":true,"timing":"no"}`: {Outcome: queued},
		`{"queued":true,"queued_durable":true,"context_reset":true}`:                    {Outcome: queued, QueuedDurable: true, ContextReset: true},
		`{"permission_mode":"plan","router_isolated":"yes","timing":{"ready":4}}`:       {Outcome: delivered, PermissionMode: "plan", Timing: map[string]float64{"ready": 4}},
		`{"permission_mode":3,"session":{"router_isolated":true},"timing":{"turn":""}}`: {Outcome: delivered, RouterIsolated: true},
		`{"router_isolated":true}`: {Outcome: delivered, RouterIsolated: true},
	} {
		if got, err := sendAnswered(t, agentexec.SendRequest{}, answer); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %+v, %v, want %+v", answer, got, err, want)
		}
	}
}

func sendAnswered(t *testing.T, req agentexec.SendRequest, answer string) (agentexec.SendAnswer, error) {
	t.Helper()
	conn := newFakeConn()
	conn.handler = func(_ context.Context, _ string, _, out any) error {
		if answer == "" { // a reply without a result leaves out as it was
			return nil
		}
		return json.Unmarshal([]byte(answer), out)
	}
	return New(conn, Capabilities{}).Send(t.Context(), testBinding(), req)
}

// A caller that reads strictly gets the error of a field it reads, in the words of the decoder, and of no other field.
func TestSendAnswerReadStrictly(t *testing.T) {
	const queued = "json: cannot unmarshal string into Go struct field .queued of type bool"
	for _, c := range []struct {
		reading agentexec.AnswerReading
		answer  string
		err     string
	}{
		{agentexec.ReadCompaction, ``, ""},
		{agentexec.ReadCompaction, `{"ok":"yes","queued":true}`, ""},
		{agentexec.ReadCompaction, `{"queued":"yes"}`, queued},
		{agentexec.ReadCompaction, `{"permission_mode":1}`, "json: cannot unmarshal number into Go struct field .permission_mode of type string"},
		{agentexec.ReadAcknowledged, `{"permission_mode":1,"ok":true}`, ""},
		{agentexec.ReadAcknowledged, `{"queued":"yes"}`, queued},
		{agentexec.ReadAcknowledged, `{"ok":"yes"}`, "json: cannot unmarshal string into Go struct field .ok of type bool"},
		{agentexec.ReadLoosely, `{"ok":"yes","queued":"yes","permission_mode":1}`, ""},
	} {
		_, err := sendAnswered(t, agentexec.SendRequest{Reading: c.reading}, c.answer)
		if err == nil && c.err != "" || err != nil && err.Error() != c.err {
			t.Errorf("%d, %s: %v, want %q", c.reading, c.answer, err, c.err)
		}
	}
	if got, err := sendAnswered(t, agentexec.SendRequest{Reading: agentexec.ReadCompaction}, `{"queued":true,"permission_mode":1}`); err == nil || !got.Queued() {
		t.Errorf("what could be read is lost with the error: %+v, %v", got, err)
	}
}

// A send's error is the one the connection returned, the same value, and the message is asked for once, also of a
// connection that did not declare it. A message sent again because it was not seen says so by its method.
func TestSendKeepsTheError(t *testing.T) {
	for _, want := range []error{
		&rpc.Error{Code: "busy", Message: "not now", Data: json.RawMessage(`{"retry":true}`)},
		&rpc.Error{Code: CodeUnsupported}, &rpc.Error{Code: CodeRuntimeAway},
		rpc.ErrDropped, rpc.ErrClosed, io.EOF, context.DeadlineExceeded,
	} {
		conn := newFakeConn()
		conn.handler = func(context.Context, string, any, any) error { return want }
		got, err := New(conn, Capabilities{}).Send(t.Context(), testBinding(), agentexec.SendRequest{Unseen: true})
		if err != want || !reflect.DeepEqual(got, agentexec.SendAnswer{}) {
			t.Errorf("got %+v, %v, want the error %v itself", got, err, want)
		}
		if calls := conn.snapshot(); len(calls) != 1 || calls[0].method != "session.send_unseen" {
			t.Errorf("%v: calls %+v", want, calls)
		}
	}
}
