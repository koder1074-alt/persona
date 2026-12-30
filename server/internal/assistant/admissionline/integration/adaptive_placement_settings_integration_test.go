package integration_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/admissionline"
	"github.com/nwverse/persona/server/internal/assistant/settings/permissions"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func TestAdmissionAdaptivePlacementHTTPAndSettingsToolContract(t *testing.T) {
	ctx := context.Background()
	svc, hub, _, _ := newDiskService(t, permissions.OrchestrationGuided, nil)

	doHTTP := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(assistant.RoleHeader, "full")
		svc.ServeHTTP(rec, req)
		return rec
	}

	// 1. HTTP PUT rejects unknown fields, negative values, and preferred < min.
	for _, bad := range []string{
		`{"expected_revision":0,"settings":{"adaptive_placement":{"enabeld":true}}}`,
		`{"expected_revision":0,"settings":{"adaptive_placement":{"enabled":true,"heavy_min_total_bytes":-1}}}`,
		`{"expected_revision":0,"settings":{"adaptive_placement":{"enabled":true,"heavy_preferred_total_bytes":-1}}}`,
		`{"expected_revision":0,"settings":{"adaptive_placement":{"enabled":true,"heavy_min_headroom_bytes":-1}}}`,
		`{"expected_revision":0,"settings":{"adaptive_placement":{"enabled":true,"heavy_min_total_bytes":34359738368,"heavy_preferred_total_bytes":17179869184}}}`,
	} {
		if rec := doHTTP(http.MethodPut, "/api/v1/assistant/admission", bad); rec.Code != http.StatusBadRequest {
			t.Fatalf("HTTP PUT %s = %d %s, want 400", bad, rec.Code, rec.Body.String())
		}
	}

	// 2. HTTP PUT keeps legacy unknown outer fields compatible and persists zero-config adaptive_placement.
	zeroGood := `{"expected_revision":0,"settings":{"legacy_outer_compat":true,"adaptive_placement":{"enabled":true}}}`
	if putRec := doHTTP(http.MethodPut, "/api/v1/assistant/admission", zeroGood); putRec.Code != http.StatusOK {
		t.Fatalf("HTTP PUT zero-config valid = %d %s, want 200", putRec.Code, putRec.Body.String())
	}
	getZero := doHTTP(http.MethodGet, "/api/v1/assistant/admission", "")
	if getZero.Code != http.StatusOK {
		t.Fatalf("HTTP GET zero-config = %d %s, want 200", getZero.Code, getZero.Body.String())
	}
	var viewZero assistantwire.AdmissionView
	if err := json.Unmarshal(getZero.Body.Bytes(), &viewZero); err != nil {
		t.Fatal(err)
	}
	if viewZero.Revision != 1 || viewZero.Settings.AdaptivePlacement == nil || !viewZero.Settings.AdaptivePlacement.Enabled ||
		viewZero.Settings.AdaptivePlacement.HeavyMinTotalBytes != 0 ||
		viewZero.Settings.AdaptivePlacement.HeavyPreferredTotalBytes != 0 ||
		viewZero.Settings.AdaptivePlacement.HeavyMinHeadroomBytes != 0 {
		t.Fatalf("saved zero-config view = rev %d, adaptive_placement=%+v", viewZero.Revision, viewZero.Settings.AdaptivePlacement)
	}

	// 3. HTTP PUT also persists explicit optional overrides cleanly.
	good := `{"expected_revision":1,"settings":{"legacy_outer_compat":true,"adaptive_placement":{"enabled":true,"heavy_min_total_bytes":25769803776,"heavy_preferred_total_bytes":51539607552,"heavy_min_headroom_bytes":8589934592}}}`
	if putRec := doHTTP(http.MethodPut, "/api/v1/assistant/admission", good); putRec.Code != http.StatusOK {
		t.Fatalf("HTTP PUT valid = %d %s, want 200", putRec.Code, putRec.Body.String())
	}
	getRec := doHTTP(http.MethodGet, "/api/v1/assistant/admission", "")
	if getRec.Code != http.StatusOK {
		t.Fatalf("HTTP GET = %d %s, want 200", getRec.Code, getRec.Body.String())
	}
	var view assistantwire.AdmissionView
	if err := json.Unmarshal(getRec.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	ap := view.Settings.AdaptivePlacement
	if view.Revision != 2 || ap == nil || !ap.Enabled || ap.HeavyMinTotalBytes != 24*memGiB || ap.HeavyPreferredTotalBytes != 48*memGiB || ap.HeavyMinHeadroomBytes != 8*memGiB {
		t.Fatalf("saved admission view = rev %d, adaptive_placement=%+v", view.Revision, ap)
	}

	// 4. persona_settings tool rejects unknown field inside adaptive_placement before raising a card.
	badTool := svc.Tool(ctx, assistant.ToolCall{
		Name:      "persona_settings",
		MachineID: "busy",
		SessionID: "main-sess",
		Arguments: json.RawMessage(`{"action":"set","key":"assistant.admission","value":{"adaptive_placement":{"min_total":24}}}`),
	})
	if !badTool.IsError || !strings.Contains(resultText(badTool), "adaptive_placement") {
		t.Fatalf("persona_settings unknown field = %+v, want adaptive_placement error", badTool)
	}

	// 5. persona_settings list query finds assistant.admission via its adaptive_placement documentation.
	listRes := svc.Tool(ctx, assistant.ToolCall{
		Name:      "persona_settings",
		MachineID: "busy",
		SessionID: "main-sess",
		Arguments: json.RawMessage(`{"action":"list","query":"adaptive_placement"}`),
	})
	if listRes.IsError || !strings.Contains(resultText(listRes), "assistant.admission") {
		t.Fatalf("persona_settings list query adaptive_placement did not match assistant.admission: err=%v text=%q", listRes.IsError, resultText(listRes))
	}

	// 6. persona_settings proposal toggling ONLY adaptive_placement.enabled renders an explicit card diff with "auto".
	svc2, hub2, _, _ := newDiskService(t, permissions.OrchestrationGuided, nil)
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan proto.ToolResult, 1)
	go func() {
		done <- svc2.Tool(callCtx, assistant.ToolCall{
			Name:      "persona_settings",
			MachineID: "busy",
			SessionID: "main-sess",
			Arguments: json.RawMessage(`{"action":"set","key":"assistant.admission","value":{"legacy_outer_ok":1,"adaptive_placement":{"enabled":true}}}`),
		})
	}()
	select {
	case card := <-hub2.cards:
		cancel()
		<-done
		if strings.Contains(card.Summary, "No line changes its value") {
			t.Fatalf("approval card collapsed enabled-only adaptive_placement proposal:\n%s", card.Summary)
		}
		for _, want := range []string{"Adaptive workload placement", "off", "on", "auto"} {
			if !strings.Contains(card.Summary, want) {
				t.Fatalf("approval card summary missing %q:\n%s", want, card.Summary)
			}
		}
		if strings.Contains(card.Summary, "6.0 GiB") {
			t.Fatalf("zero-config adaptive_placement card must not hardcode 6.0 GiB:\n%s", card.Summary)
		}
	case <-time.After(3 * time.Second):
		cancel()
		<-done
		t.Fatal("timed out waiting for adaptive_placement approval card")
	}
	_ = hub
}

func TestProactiveSpillAdmissionHTTPConfiguration(t *testing.T) {
	svc, _, _, _ := newDiskService(t, permissions.OrchestrationAutonomous, nil)
	doHTTP := func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set(assistant.RoleHeader, "full")
		svc.ServeHTTP(rec, req)
		return rec
	}
	path := "/api/v1/assistant/admission"
	bad := doHTTP(http.MethodPut, path, `{"expected_revision":0,"settings":{"dynamic_slots":"on","spill":"sometimes"}}`)
	if bad.Code != http.StatusBadRequest || !strings.Contains(bad.Body.String(), "spill must be off, on_refusal or proactive") {
		t.Fatalf("invalid spill = %d %s, want 400 with explicit mode error", bad.Code, bad.Body.String())
	}
	put := doHTTP(http.MethodPut, path, `{"expected_revision":0,"settings":{"enabled":true,"dynamic_slots":"on","spill":"proactive"}}`)
	if put.Code != http.StatusOK {
		t.Fatalf("proactive spill PUT = %d %s, want 200", put.Code, put.Body.String())
	}
	get := doHTTP(http.MethodGet, path, "")
	if get.Code != http.StatusOK {
		t.Fatalf("admission GET = %d %s", get.Code, get.Body.String())
	}
	var view assistantwire.AdmissionView
	if err := json.Unmarshal(get.Body.Bytes(), &view); err != nil {
		t.Fatal(err)
	}
	if view.Settings.Spill != admissionline.SpillProactive || view.Settings.DynamicSlots != admissionline.DynamicSlotsOn {
		t.Fatalf("saved dynamic placement = %+v, want on/proactive", view.Settings)
	}
}
