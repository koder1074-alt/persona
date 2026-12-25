package ownercard

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/proto"
)

func TestApprovalKeepsAWatchRunIfWithTheOwner(t *testing.T) {
	for _, tc := range []struct {
		name       string
		input      string
		owners     bool
		unreadable bool
	}{
		{name: "plain create", input: `{"action":"create","watch":{"title":"Alert","on_match":"wake"}}`},
		{name: "null run_if", input: `{"action":"create","watch":{"title":"Alert","run_if":null}}`},
		{name: "create with run_if", input: `{"action":"create","watch":{"title":"Alert","run_if":{"command":"test -e /tmp/oncall","timeout_s":30,"on_error":"skip"}}}`, owners: true},
		{name: "resume with run_if", input: `{"action":"resume","watch":{"id":"watch_1","status":"paused","run_if":{"command":"test -e /tmp/oncall"}}}`, owners: true},
		{name: "empty run_if object fails closed", input: `{"action":"create","watch":{"run_if":{}}}`, owners: true},
		{name: "run_if not object", input: `{"action":"create","watch":{"run_if":"true"}}`, owners: true, unreadable: true},
		{name: "repeated run_if key", input: `{"action":"create","watch":{"run_if":{"command":"true"},"RUN_IF":null}}`, owners: true, unreadable: true},
		{name: "repeated command key inside run_if", input: `{"action":"create","watch":{"run_if":{"command":"true","Command":"false"}}}`, owners: true, unreadable: true},
		{name: "smuggled top-level run_if", input: `{"action":"create","watch":{"title":"Alert"},"run_if":{"command":"true"}}`, owners: true, unreadable: true},
		{name: "no tool input", input: ` `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix := proto.Interaction{
				Kind:          proto.IxPermission,
				ToolName:      "watch_source",
				ToolInput:     json.RawMessage(tc.input),
				DecisionClass: proto.DecisionDirection,
				Summary:       `Create watch "Alert" on Lark.`,
			}
			if got := Approval(ix); (got != "") != tc.owners {
				t.Fatalf("Approval = %q, want owner-only %v", got, tc.owners)
			}
			if reason, unreadable := WatchRunIfOwnerOnly(ix); unreadable != tc.unreadable || (reason != "") != tc.owners {
				t.Fatalf("WatchRunIfOwnerOnly = (%q, %v), want owner-only=%v unreadable=%v", reason, unreadable, tc.owners, tc.unreadable)
			}
		})
	}
}
