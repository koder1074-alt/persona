package externalsources

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/routinecheck"
	w "github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestWatchSourceCreateWithRunIfAlwaysAsksTheOwner(t *testing.T) {
	store := newWatchFakeStore()
	h := newWatchHost(t, store)
	h.ownerTexts = []string{"Watch this Lark chat for alerts and run my check script"}
	h.fleetOK = true

	args := `{"action":"create","title":"Oncall gate","external_ref":{"provider":"lark","container":{"kind":"chat","id":"oc_ops"}},"keywords":["alert"],"exclude_bots":true,"match_body_only":true,"delay_seconds":30,"run_if":{"command":"test -e /tmp/oncall"},"on_match":"wake","user_requested":true}`
	res := runWatchTool(t, h, args)
	if res.IsError {
		t.Fatalf("create failed: %+v", res)
	}
	if len(store.created) != 0 || h.ownerAsked != 0 || len(h.fleetAudits) != 0 {
		t.Fatalf("run_if watch skipped owner card: created=%d ownerAsked=%d fleetAudits=%v", len(store.created), h.ownerAsked, h.fleetAudits)
	}
	if len(h.cards) != 1 {
		t.Fatalf("cards=%d, want 1", len(h.cards))
	}
	card := h.cards[0]
	if card.Kind != proto.IxPermission || card.ToolName != WatchTool {
		t.Fatalf("unexpected card: %+v", card)
	}
	for _, want := range []string{
		"test -e /tmp/oncall",
		"on_error=skip",
		"fail-closed",
		"Exclude bot/app senders.",
		"Match keywords and mentions in message body only",
		"Wait 30s after arrival",
	} {
		if !strings.Contains(card.Summary, want) {
			t.Errorf("card summary lacks %q:\n%s", want, card.Summary)
		}
	}

	// Verify on_error="run" explicitly discloses fail-open behavior on the approval card.
	argsFailOpen := `{"action":"create","title":"Oncall gate fail-open","external_ref":{"provider":"lark","container":{"kind":"chat","id":"oc_ops"}},"run_if":{"command":"test -e /tmp/oncall","on_error":"run"},"on_match":"wake","user_requested":true}`
	resFailOpen := runWatchTool(t, h, argsFailOpen)
	if resFailOpen.IsError {
		t.Fatalf("create fail-open failed: %+v", resFailOpen)
	}
	if len(h.cards) != 2 {
		t.Fatalf("cards=%d, want 2", len(h.cards))
	}
	for _, want := range []string{"test -e /tmp/oncall", "on_error=run", "fail-open", "only exit 1 skips silently"} {
		if !strings.Contains(h.cards[1].Summary, want) {
			t.Errorf("fail-open card summary lacks %q:\n%s", want, h.cards[1].Summary)
		}
	}
	var shown struct {
		Action string               `json:"action"`
		Watch  w.ExternalWatchInput `json:"watch"`
	}
	if err := json.Unmarshal(card.ToolInput, &shown); err != nil {
		t.Fatalf("unmarshal card input: %v", err)
	}
	if shown.Action != "create" || shown.Watch.RunIf == nil || shown.Watch.RunIf.Command != "test -e /tmp/oncall" ||
		shown.Watch.RunIf.Timeout != 30 || shown.Watch.RunIf.OnError != w.ExternalWatchRunIfErrorSkip ||
		!shown.Watch.PreFilter.ExcludeBots || !shown.Watch.PreFilter.MatchBodyOnly || shown.Watch.DelaySeconds != 30 {
		t.Fatalf("card watch payload = %+v", shown.Watch)
	}
}

func TestWatchSourceResumeWithRunIfAlwaysAsksTheOwnerAndPauseDeleteStayCardless(t *testing.T) {
	store := newWatchFakeStore()
	watch := w.ExternalWatch{
		ID: "watch_gate_1",
		ExternalWatchInput: w.ExternalWatchInput{
			Title:       "Oncall gate",
			ExternalRef: w.ExternalRef{Provider: "lark", Container: w.ExternalRefNode{Kind: "chat", ID: "oc_ops"}},
			OnMatch:     w.ExternalWatchActionWake,
			RunIf:       &w.ExternalWatchRunIf{Command: "test -e /tmp/oncall", Timeout: 30, OnError: w.ExternalWatchRunIfErrorSkip},
		},
		Status: w.ExternalWatchPaused,
	}
	store.watches[watch.ID] = watch
	h := newWatchHost(t, store)
	h.ownerTexts = []string{"Resume Oncall gate watch"}
	h.fleetOK = true

	// Resume MUST open a confirmation card even with user_requested=true and internal_fleet_autonomy enabled.
	res := runWatchTool(t, h, `{"action":"resume","watch_id":"watch_gate_1","user_requested":true}`)
	if res.IsError {
		t.Fatalf("resume failed: %+v", res)
	}
	if len(store.resumed) != 0 || h.ownerAsked != 0 || len(h.fleetAudits) != 0 || len(h.cards) != 1 {
		t.Fatalf("resume with run_if skipped owner card: resumed=%v ownerAsked=%d fleetAudits=%v cards=%d", store.resumed, h.ownerAsked, h.fleetAudits, len(h.cards))
	}
	if !strings.Contains(h.cards[0].Summary, "test -e /tmp/oncall") {
		t.Fatalf("resume card summary missing run_if command:\n%s", h.cards[0].Summary)
	}

	// Pause and delete remain cardless.
	if res := runWatchTool(t, h, `{"action":"pause","watch_id":"watch_gate_1"}`); res.IsError {
		t.Fatalf("pause failed: %+v", res)
	}
	if res := runWatchTool(t, h, `{"action":"delete","watch_id":"watch_gate_1"}`); res.IsError {
		t.Fatalf("delete failed: %+v", res)
	}
	if len(h.cards) != 1 {
		t.Fatalf("pause/delete opened extra cards: %d", len(h.cards))
	}
}

func TestWatchSourceRejectsForbiddenRunIfAndMisplacedArguments(t *testing.T) {
	store := newWatchFakeStore()
	h := newWatchHost(t, store)
	for _, tc := range []struct {
		args string
		want string
	}{
		{`{"action":"create","external_ref":{"provider":"lark"},"on_match":"wake","run_if":{"command":"rm -rf /tmp/demo"}}`, "forbidden run_if"},
		{`{"action":"create","external_ref":{"provider":"lark"},"on_match":"wake","run_if":{"command":"cat ~/.persona/hub.json"}}`, "forbidden run_if"},
		{`{"action":"create","external_ref":{"provider":"lark"},"on_match":"wake","run_if":{"command":"sudo true"}}`, "forbidden run_if"},
		{`{"action":"pause","watch_id":"watch_1","run_if":{"command":"true"}}`, "run_if can only be set when creating a rule"},
		{`{"action":"resume","watch_id":"watch_1","run_if":{"command":"true"}}`, "run_if can only be set when creating a rule"},
		{`{"action":"delete","watch_id":"watch_1","run_if":{"command":"true"}}`, "run_if can only be set when creating a rule"},
		{`{"action":"list","run_if":{"command":"true"}}`, "list accepts only an optional status filter"},
		{`{"action":"list","exclude_bots":true}`, "list accepts only an optional status filter"},
		{`{"action":"list","match_body_only":true}`, "list accepts only an optional status filter"},
		{`{"action":"list","delay_seconds":10}`, "list accepts only an optional status filter"},
	} {
		res := runWatchTool(t, h, tc.args)
		if !res.IsError || !strings.Contains(res.Content[0].Text, tc.want) {
			t.Errorf("args %s => %+v, want error containing %q", tc.args, res, tc.want)
		}
	}
	if len(h.cards) != 0 || len(store.created) != 0 {
		t.Fatalf("rejected calls opened cards (%d) or created rules (%d)", len(h.cards), len(store.created))
	}
}

func TestWatchRESTResumeWithRunIfRequiresOwnerDevice(t *testing.T) {
	store := newWatchFakeStore()
	now := time.Now().UTC()
	store.watches["watch_run_if"] = w.ExternalWatch{
		ID: "watch_run_if",
		ExternalWatchInput: w.ExternalWatchInput{
			Title:       "Guarded",
			ExternalRef: w.ExternalRef{Provider: "lark"},
			OnMatch:     w.ExternalWatchActionWake,
			RunIf:       &w.ExternalWatchRunIf{Command: "test -e /tmp/oncall", Timeout: 30, OnError: w.ExternalWatchRunIfErrorSkip},
		},
		Status:    w.ExternalWatchPaused,
		CreatedAt: now,
		UpdatedAt: now,
	}
	store.watches["watch_plain"] = w.ExternalWatch{
		ID: "watch_plain",
		ExternalWatchInput: w.ExternalWatchInput{
			Title:       "Plain",
			ExternalRef: w.ExternalRef{Provider: "lark"},
			OnMatch:     w.ExternalWatchActionNotify,
		},
		Status:    w.ExternalWatchPaused,
		CreatedAt: now,
		UpdatedAt: now,
	}
	h := newWatchHost(t, store)
	routes := externalWatchRoutes{service: New(h)}

	doResume := func(id string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, w.ExternalWatchesPath+"/"+id+"/resume", nil)
		req.SetPathValue("id", id)
		for key, val := range headers {
			req.Header.Set(key, val)
		}
		rec := httptest.NewRecorder()
		routes.resume(rec, req, store)
		return rec
	}

	// Non-device (master token / missing PersonHeader) and extension token are refused with 403 routine_check_needs_device.
	for name, hdrs := range map[string]map[string]string{
		"master token":    {w.RoleHeader: "full"},
		"extension token": {w.RoleHeader: "full", w.PersonHeader: "1", w.ExtensionHeader: "ext-foo"},
	} {
		rec := doResume("watch_run_if", hdrs)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), routinecheck.CodeNeedsDevice) {
			t.Fatalf("%s resume watch_run_if = %d %s, want 403 %s", name, rec.Code, rec.Body.String(), routinecheck.CodeNeedsDevice)
		}
		if store.watches["watch_run_if"].Status != w.ExternalWatchPaused {
			t.Fatalf("%s mutated watch_run_if status: %s", name, store.watches["watch_run_if"].Status)
		}
	}

	// Owner's signed-in full device succeeds.
	rec := doResume("watch_run_if", map[string]string{w.RoleHeader: "full", w.PersonHeader: "1"})
	if rec.Code != http.StatusOK {
		t.Fatalf("owner device resume watch_run_if = %d %s", rec.Code, rec.Body.String())
	}
	if store.watches["watch_run_if"].Status != w.ExternalWatchActive {
		t.Fatalf("watch_run_if status = %s, want active", store.watches["watch_run_if"].Status)
	}

	// Backward compatibility: resuming a plain watch without run_if still succeeds without PersonHeader.
	rec = doResume("watch_plain", map[string]string{w.RoleHeader: "full"})
	if rec.Code != http.StatusOK {
		t.Fatalf("plain watch resume = %d %s", rec.Code, rec.Body.String())
	}
}
