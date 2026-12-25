package autonomy

import (
	"encoding/json"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/settings"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestWatchSourceCardWithRunIfIsOwnerOnlyUnderAutonomousMode(t *testing.T) {
	trustedMain := EvaluateCaller(NewCallerContext(settings.OrchestrationAutonomous, "srv", "main-1").WithRoles(true, false, false, false))
	noPrivacy := func() bool { return false }
	riskFn := func(cmd string) string {
		r, _ := ClassifyParkWatchCommand(cmd)
		return r
	}
	for _, tc := range []struct {
		name     string
		input    string
		reason   string
		allowing bool
	}{
		{name: "create without run_if", input: `{"action":"create","watch":{"title":"Release","on_match":"wake"}}`, allowing: true},
		{name: "create with null run_if", input: `{"action":"create","watch":{"title":"Release","run_if":null}}`, allowing: true},
		{name: "create with low-risk run_if still requires owner", input: `{"action":"create","watch":{"title":"Release","run_if":{"command":"test -e /tmp/oncall","timeout_s":30,"on_error":"skip"}}}`, reason: "watch_run_if_owner_only"},
		{name: "resume with run_if requires owner", input: `{"action":"resume","watch":{"id":"watch_1","status":"paused","run_if":{"command":"test -e /tmp/oncall"}}}`, reason: "watch_run_if_owner_only"},
		{name: "smuggled top-level run_if fails closed", input: `{"action":"create","watch":{"title":"Release"},"run_if":{"command":"test -e /tmp/oncall"}}`, reason: "unparseable_watch_payload"},
		{name: "repeated run_if key fails closed", input: `{"action":"create","watch":{"run_if":{"command":"true"},"RUN_IF":null}}`, reason: "unparseable_watch_payload"},
		{name: "non-object run_if fails closed", input: `{"action":"create","watch":{"run_if":"true"}}`, reason: "unparseable_watch_payload"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ix := proto.Interaction{
				Kind:          proto.IxPermission,
				ToolName:      "watch_source",
				ToolInput:     json.RawMessage(tc.input),
				DecisionClass: proto.DecisionDirection,
			}
			dec := EvaluatePreparedCard(trustedMain, ix, noPrivacy, riskFn)
			if dec.Allowed() != tc.allowing {
				t.Fatalf("allowed = %v (%s), want %v", dec.Allowed(), dec.Reason(), tc.allowing)
			}
			if tc.allowing && dec.ActionKind() != assistantwire.AutonomousActionWatchSource {
				t.Fatalf("kind = %q", dec.ActionKind())
			}
			if !tc.allowing && dec.Reason() != tc.reason {
				t.Fatalf("reason = %q, want %q", dec.Reason(), tc.reason)
			}
		})
	}
}
