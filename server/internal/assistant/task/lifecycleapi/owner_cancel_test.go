package lifecycleapi_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/task/lifecycleapi"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
)

func setOwnerDeviceHeaders(r *http.Request) {
	r.Header.Set(assistantwire.RoleHeader, "full")
	r.Header.Set(assistantwire.PersonHeader, "1")
}

func TestOwnPersonFullDeviceGate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		role   string
		person string
		ext    string
		want   bool
	}{
		{name: "owner_full_device", role: "full", person: "1", want: true},
		{name: "missing_headers", want: false},
		{name: "full_without_person_master_token", role: "full", want: false},
		{name: "full_person_zero", role: "full", person: "0", want: false},
		{name: "full_with_extension_header", role: "full", person: "1", ext: "ext-a", want: false},
		{name: "extension_role", role: "extension", person: "1", ext: "ext-a", want: false},
		{name: "readonly_role", role: "readonly", person: "1", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/api/v1/todos/t1/cancel", nil)
			if tc.role != "" {
				req.Header.Set(assistantwire.RoleHeader, tc.role)
			}
			if tc.person != "" {
				req.Header.Set(assistantwire.PersonHeader, tc.person)
			}
			if tc.ext != "" {
				req.Header.Set(assistantwire.ExtensionHeader, tc.ext)
			}
			if got := lifecycleapi.OwnPersonFullDevice(req); got != tc.want {
				t.Fatalf("OwnPersonFullDevice = %v, want %v", got, tc.want)
			}
		})
	}
}

type captureCancelHost struct {
	mu            sync.Mutex
	calls         int
	gotDecisionID string
	err           error
}

func (h *captureCancelHost) TodosReadable(_ context.Context, _ http.ResponseWriter) bool { return true }

func (h *captureCancelHost) CancelAndReply(ctx context.Context, w http.ResponseWriter, _ *http.Request, _, _ string, _ *int64) error {
	h.mu.Lock()
	h.calls++
	h.gotDecisionID = lifecycleapi.OwnerCancelDecision(ctx)
	err := h.err
	h.mu.Unlock()
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(map[string]any{"ok": true})
}

func TestServeCancelOwnerCancelDecisionIdentityAndErrors(t *testing.T) {
	t.Run("non_owner_device_rejected_403", func(t *testing.T) {
		for _, hdrs := range []map[string]string{
			{},
			{assistantwire.RoleHeader: "full"},
			{assistantwire.RoleHeader: "full", assistantwire.PersonHeader: "1", assistantwire.ExtensionHeader: "ext-1"},
		} {
			h := &captureCancelHost{}
			req := httptest.NewRequest(http.MethodPost, "/api/v1/todos/t1/cancel", strings.NewReader(`{"owner_cancel_decision_id":"dec_1"}`))
			for k, v := range hdrs {
				req.Header.Set(k, v)
			}
			req.SetPathValue("id", "t1")
			rec := httptest.NewRecorder()
			lifecycleapi.ServeCancel(h)(rec, req)
			if rec.Code != http.StatusForbidden || h.calls != 0 {
				t.Fatalf("hdrs=%v: status=%d calls=%d, want 403/0", hdrs, rec.Code, h.calls)
			}
		}
	})

	t.Run("owner_device_passes_decision_id_and_maps_conflict", func(t *testing.T) {
		h := &captureCancelHost{}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/todos/t1/cancel", strings.NewReader(`{"owner_cancel_decision_id":"  dec_1  "}`))
		setOwnerDeviceHeaders(req)
		req.SetPathValue("id", "t1")
		rec := httptest.NewRecorder()
		lifecycleapi.ServeCancel(h)(rec, req)
		if rec.Code != http.StatusOK || h.gotDecisionID != "dec_1" {
			t.Fatalf("status=%d decision=%q, want 200/dec_1", rec.Code, h.gotDecisionID)
		}

		h.err = taskapp.ErrOwnerCancelRecovery
		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/todos/t1/cancel", strings.NewReader(`{"owner_cancel_decision_id":"dec_bad"}`))
		setOwnerDeviceHeaders(req2)
		req2.SetPathValue("id", "t1")
		rec2 := httptest.NewRecorder()
		lifecycleapi.ServeCancel(h)(rec2, req2)
		if rec2.Code != http.StatusConflict || !strings.Contains(rec2.Body.String(), `"state_conflict"`) {
			t.Fatalf("status=%d body=%s, want 409 state_conflict", rec2.Code, rec2.Body.String())
		}
	})
}

func TestParsePatchOwnerCancelValidation(t *testing.T) {
	t.Run("non_owner_device_403", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/todos/t1", strings.NewReader(`{"done":true,"owner_cancel_decision_id":"dec_1"}`))
		req.Header.Set(assistantwire.RoleHeader, "full")
		rec := httptest.NewRecorder()
		_, _, _, _, _, _, _, _, ok := lifecycleapi.ParsePatchRequest(rec, req, true, false, "", "")
		if ok || rec.Code != http.StatusForbidden {
			t.Fatalf("ok=%v code=%d, want false/403", ok, rec.Code)
		}
	})

	t.Run("requires_done_true", func(t *testing.T) {
		for _, body := range []string{
			`{"owner_cancel_decision_id":"dec_1"}`,
			`{"done":false,"owner_cancel_decision_id":"dec_1"}`,
		} {
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/todos/t1", strings.NewReader(body))
			setOwnerDeviceHeaders(req)
			rec := httptest.NewRecorder()
			_, _, _, _, _, _, _, _, ok := lifecycleapi.ParsePatchRequest(rec, req, true, false, "", "")
			if ok || rec.Code != http.StatusBadRequest {
				t.Fatalf("body=%s: ok=%v code=%d, want false/400", body, ok, rec.Code)
			}
		}
	})

	t.Run("rejects_mixed_unrelated_edits", func(t *testing.T) {
		for _, body := range []string{
			`{"done":true,"owner_cancel_decision_id":"dec_1","title":"Changed"}`,
			`{"done":true,"owner_cancel_decision_id":"dec_1","notes":"Changed"}`,
			`{"done":true,"owner_cancel_decision_id":"dec_1","priority":"high"}`,
			`{"done":true,"owner_cancel_decision_id":"dec_1","project":"proj"}`,
			`{"done":true,"owner_cancel_decision_id":"dec_1","part_of":"p1"}`,
			`{"done":true,"owner_cancel_decision_id":"dec_1","owner_requested":true}`,
		} {
			req := httptest.NewRequest(http.MethodPatch, "/api/v1/todos/t1", strings.NewReader(body))
			setOwnerDeviceHeaders(req)
			rec := httptest.NewRecorder()
			_, _, _, _, _, _, _, _, ok := lifecycleapi.ParsePatchRequest(rec, req, true, false, "", "")
			if ok || rec.Code != http.StatusBadRequest {
				t.Fatalf("body=%s: ok=%v code=%d, want false/400", body, ok, rec.Code)
			}
		}
	})

	t.Run("accepts_done_true_with_version_and_close_guard_fields", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodPatch, "/api/v1/todos/t1", strings.NewReader(`{"done":true,"expected_version":4,"require_close_guard":true,"force":true,"force_reason":"stop now","owner_cancel_decision_id":" dec_1 "}`))
		setOwnerDeviceHeaders(req)
		rec := httptest.NewRecorder()
		edit, _, _, _, force, forceReason, decID, reqGuard, ok := lifecycleapi.ParsePatchRequest(rec, req, true, false, "", "")
		if !ok || edit.Done == nil || !*edit.Done || edit.ExpectedVersion == nil || *edit.ExpectedVersion != 4 || !force || forceReason != "stop now" || decID != "dec_1" || !reqGuard {
			t.Fatalf("unexpected parse result: ok=%v edit=%+v force=%v reason=%q dec=%q guard=%v", ok, edit, force, forceReason, decID, reqGuard)
		}
	})
}

func TestServeDeleteOwnerCancelContract(t *testing.T) {
	t.Run("query_and_body_parsing_and_identity", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			target   string
			body     string
			ownerDev bool
			wantCode int
			wantDec  string
			wantVer  *int64
		}{
			{name: "query_owner_device", target: "/api/v1/todos/t1?owner_cancel_decision_id=dec_1&expected_version=2", ownerDev: true, wantCode: 200, wantDec: "dec_1", wantVer: ptrInt64(2)},
			{name: "body_owner_device", target: "/api/v1/todos/t1", body: `{"owner_cancel_decision_id":"dec_2","expected_version":5}`, ownerDev: true, wantCode: 200, wantDec: "dec_2", wantVer: ptrInt64(5)},
			{name: "matching_query_and_body", target: "/api/v1/todos/t1?owner_cancel_decision_id=dec_1&expected_version=2", body: `{"owner_cancel_decision_id":"dec_1","expected_version":2}`, ownerDev: true, wantCode: 200, wantDec: "dec_1", wantVer: ptrInt64(2)},
			{name: "conflicting_decision_id", target: "/api/v1/todos/t1?owner_cancel_decision_id=dec_1", body: `{"owner_cancel_decision_id":"dec_2"}`, ownerDev: true, wantCode: 400},
			{name: "conflicting_expected_version", target: "/api/v1/todos/t1?owner_cancel_decision_id=dec_1&expected_version=1", body: `{"expected_version":2}`, ownerDev: true, wantCode: 400},
			{name: "expected_version_without_decision", target: "/api/v1/todos/t1?expected_version=2", ownerDev: true, wantCode: 400},
			{name: "negative_expected_version", target: "/api/v1/todos/t1?owner_cancel_decision_id=dec_1&expected_version=-1", ownerDev: true, wantCode: 400},
			{name: "non_owner_device_403", target: "/api/v1/todos/t1?owner_cancel_decision_id=dec_1", ownerDev: false, wantCode: 403},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var gotDec string
				var gotVer *int64
				h := lifecycleapi.ServeDelete(
					func(context.Context, http.ResponseWriter) bool { return true },
					func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ string) error {
						gotDec = lifecycleapi.OwnerCancelDecision(ctx)
						gotVer = lifecycleapi.OwnerCancelExpectedVersion(ctx)
						w.WriteHeader(http.StatusOK)
						return nil
					},
					func(error) bool { return false },
					func(error) bool { return false },
					func(context.Context, string, error) {},
				)
				req := httptest.NewRequest(http.MethodDelete, tc.target, strings.NewReader(tc.body))
				if tc.ownerDev {
					setOwnerDeviceHeaders(req)
				} else {
					req.Header.Set(assistantwire.RoleHeader, "full")
				}
				req.SetPathValue("id", "t1")
				rec := httptest.NewRecorder()
				h(rec, req)
				if rec.Code != tc.wantCode {
					t.Fatalf("status=%d body=%s, want %d", rec.Code, rec.Body.String(), tc.wantCode)
				}
				if tc.wantCode == 200 {
					if gotDec != tc.wantDec || (tc.wantVer == nil) != (gotVer == nil) || (tc.wantVer != nil && *gotVer != *tc.wantVer) {
						t.Fatalf("got dec=%q ver=%v, want %q/%v", gotDec, gotVer, tc.wantDec, tc.wantVer)
					}
				}
			})
		}
	})

	t.Run("maps_state_and_version_conflicts", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			err  error
			code string
		}{
			{name: "owner_cancel_invalid", err: taskapp.ErrOwnerCancelRecovery, code: "state_conflict"},
			{name: "version_conflict", err: db.NewTodoVersionConflict(1, 3), code: "version_conflict"},
		} {
			h := lifecycleapi.ServeDelete(
				func(context.Context, http.ResponseWriter) bool { return true },
				func(context.Context, http.ResponseWriter, *http.Request, string) error { return tc.err },
				func(error) bool { return false },
				func(error) bool { return false },
				func(context.Context, string, error) {},
			)
			req := httptest.NewRequest(http.MethodDelete, "/api/v1/todos/t1?owner_cancel_decision_id=dec_1", nil)
			setOwnerDeviceHeaders(req)
			req.SetPathValue("id", "t1")
			rec := httptest.NewRecorder()
			h(rec, req)
			if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("%s: status=%d body=%s, want 409 %s", tc.name, rec.Code, rec.Body.String(), tc.code)
			}
		}
	})
}

func TestExecuteAndPatchOwnerCancelRecovery(t *testing.T) {
	t.Run("db_backed_store_without_atomic_interface_fails_closed", func(t *testing.T) {
		_, _, err := lifecycleapi.ExecuteOwnerCancelRecovery(context.Background(), struct{}{}, true, "todo_child", "", nil, time.Now(), false, "dec_1", "todo:decision@", time.RFC3339Nano, nil)
		if err == nil || !strings.Contains(err.Error(), "atomic owner-cancellation recovery") {
			t.Fatalf("expected fail-closed error, got %v", err)
		}
	})

	t.Run("patch_preserves_unknown_fields_and_siblings_and_advances_updated_at", func(t *testing.T) {
		now := time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)
		futureUpdated := now.Add(5 * time.Second)
		srcRaw, _ := json.Marshal(map[string]any{
			"version":   1,
			"confirmed": 1,
			"extra_top": "keep-me",
			"items": []map[string]any{{
				"id":        "f1",
				"extra_row": "keep-item",
				"disposition": map[string]any{
					"id":                 "f1",
					"follow_up_todo_ids": []string{"todo_sibling", "todo_child"},
				},
				"owner_abandoned_follow_ups": map[string]any{
					"todo_sibling": map[string]any{"id": "dec_sib", "todo_id": "todo_sibling", "choice": "Stop"},
				},
				"deleted_abandoned_follow_ups": map[string]any{
					"todo_sibling": "dec_sib",
					"todo_child":   "dec_old",
				},
			}},
		})
		src := db.TodoSupervisionRow{TodoID: "todo_parent", InvestigationFindings: srcRaw, UpdatedAt: futureUpdated}
		dec := db.TodoDecisionRow{ID: "dec_child", TodoID: "todo_child", Choice: "Stop work", CreatedAt: now}

		// Cancel mode clears child from deleted_abandoned_follow_ups while preserving sibling and advancing UpdatedAt.
		cancelled, err := lifecycleapi.PatchSourceSupervisionForOwnerCancel(src, []int{0}, "todo_child", dec, now, false)
		if err != nil {
			t.Fatal(err)
		}
		if !cancelled.UpdatedAt.After(futureUpdated) {
			t.Fatalf("UpdatedAt did not strictly advance: got %v, prev %v", cancelled.UpdatedAt, futureUpdated)
		}
		var doc map[string]any
		if err := json.Unmarshal(cancelled.InvestigationFindings, &doc); err != nil {
			t.Fatal(err)
		}
		if doc["extra_top"] != "keep-me" {
			t.Fatalf("lost extra top-level field: %+v", doc)
		}
		item := doc["items"].([]any)[0].(map[string]any)
		if item["extra_row"] != "keep-item" {
			t.Fatalf("lost extra item field: %+v", item)
		}
		delMap := item["deleted_abandoned_follow_ups"].(map[string]any)
		if delMap["todo_sibling"] != "dec_sib" || delMap["todo_child"] != nil {
			t.Fatalf("unexpected deleted map after cancel patch: %+v", delMap)
		}

		// Delete mode sets deleted_abandoned_follow_ups[todo_child] = dec.ID while preserving sibling.
		deleted, err := lifecycleapi.PatchSourceSupervisionForOwnerCancel(cancelled, []int{0}, "todo_child", dec, now, true)
		if err != nil {
			t.Fatal(err)
		}
		if !deleted.UpdatedAt.After(cancelled.UpdatedAt) {
			t.Fatalf("UpdatedAt did not advance on delete patch: got %v, prev %v", deleted.UpdatedAt, cancelled.UpdatedAt)
		}
		var doc2 map[string]any
		if err := json.Unmarshal(deleted.InvestigationFindings, &doc2); err != nil {
			t.Fatal(err)
		}
		delMap2 := doc2["items"].([]any)[0].(map[string]any)["deleted_abandoned_follow_ups"].(map[string]any)
		if delMap2["todo_sibling"] != "dec_sib" || delMap2["todo_child"] != "dec_child" {
			t.Fatalf("unexpected deleted map after delete patch: %+v", delMap2)
		}
	})

	t.Run("concurrent_http_serve_cancel_and_delete_race", func(t *testing.T) {
		h := &captureCancelHost{}
		cancelHandler := lifecycleapi.ServeCancel(h)
		deleteHandler := lifecycleapi.ServeDelete(
			func(context.Context, http.ResponseWriter) bool { return true },
			func(ctx context.Context, w http.ResponseWriter, _ *http.Request, _ string) error {
				if lifecycleapi.OwnerCancelDecision(ctx) == "dec_bad" {
					return errors.Join(taskapp.ErrOwnerCancelRecovery)
				}
				w.WriteHeader(http.StatusOK)
				return nil
			},
			func(error) bool { return false },
			func(error) bool { return false },
			func(context.Context, string, error) {},
		)
		var wg sync.WaitGroup
		for i := range 16 {
			wg.Add(2)
			go func() {
				defer wg.Done()
				req := httptest.NewRequest(http.MethodPost, "/api/v1/todos/t1/cancel", strings.NewReader(`{"owner_cancel_decision_id":"dec_1"}`))
				setOwnerDeviceHeaders(req)
				req.SetPathValue("id", "t1")
				rec := httptest.NewRecorder()
				cancelHandler(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("cancel status=%d", rec.Code)
				}
			}()
			go func(idx int) {
				defer wg.Done()
				dec := "dec_1"
				want := http.StatusOK
				if idx%2 == 1 {
					dec = "dec_bad"
					want = http.StatusConflict
				}
				req := httptest.NewRequest(http.MethodDelete, "/api/v1/todos/t1?owner_cancel_decision_id="+dec, nil)
				setOwnerDeviceHeaders(req)
				req.SetPathValue("id", "t1")
				rec := httptest.NewRecorder()
				deleteHandler(rec, req)
				if rec.Code != want {
					t.Errorf("delete idx=%d status=%d want=%d", idx, rec.Code, want)
				}
			}(i)
		}
		wg.Wait()
	})
}

func ptrInt64(v int64) *int64 { return &v }
