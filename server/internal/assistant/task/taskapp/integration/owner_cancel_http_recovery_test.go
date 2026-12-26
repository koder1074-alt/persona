package integration_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistant/task/lifecycleapi"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/proto"
)

// recoveryTestStore wraps dispositionTestStore with an atomic in-memory RecoverTodoCancellation
// implementation so direct App/HTTP owner-cancellation recovery, rollback, restart, split
// supervision, and -race concurrency can be verified end-to-end without requiring PostgreSQL.
type recoveryTestStore struct {
	*dispositionTestStore
	failCommit error
}

func newRecoveryTestStore() *recoveryTestStore {
	return &recoveryTestStore{dispositionTestStore: newDispositionTestStore()}
}

func (s *recoveryTestStore) DeleteTodo(_ context.Context, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.todos[id]; !ok {
		return db.ErrTodoNotFound
	}
	delete(s.todos, id)
	delete(s.sups, id)
	return nil
}

func (s *recoveryTestStore) RecoverTodoCancellation(
	ctx context.Context,
	id, reason string,
	version *int64,
	at time.Time,
	remove bool,
	verify func(db.TodoRow, *db.TodoSupervisionRow, []db.TodoDecisionRow, json.RawMessage, []db.TodoSupervisionRow) (db.TodoDecisionRow, map[string][]int, error),
) (*db.TodoRow, []db.TodoSupervisionRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	cur, ok := s.todos[id]
	if !ok {
		return nil, nil, db.ErrTodoNotFound
	}
	if err := db.CheckExpectedVersion(version, cur.StateRevision); err != nil {
		return nil, nil, err
	}
	if cur.Kind == db.KindConcern {
		if cur.DoneAt == nil {
			return nil, nil, db.ErrConcernUnreported
		}
		return nil, nil, db.ErrTodoStateConflict
	}
	if cur.DoneAt != nil && cur.StartError == "" && cur.DoneBy != db.DoneByCancelled {
		return nil, nil, db.ErrTodoStateConflict
	}
	var childSup *db.TodoSupervisionRow
	if sup, ok := s.sups[id]; ok {
		cp := sup
		childSup = &cp
	}
	var activeDecisions []db.TodoDecisionRow
	superseded := map[string]bool{}
	for _, d := range s.decisions {
		if d.TodoID == id && d.SupersedesID != "" {
			superseded[d.SupersedesID] = true
		}
	}
	for _, d := range s.decisions {
		if d.TodoID == id && d.SupersededBy == "" && !superseded[d.ID] {
			activeDecisions = append(activeDecisions, d)
		}
	}
	var askRaw json.RawMessage
	if raw, ok := s.Raw("assistant.acceptance"); ok {
		var asks map[string]json.RawMessage
		if json.Unmarshal(raw, &asks) == nil {
			askRaw = asks[id]
		}
	}
	var sources []db.TodoSupervisionRow
	for _, sup := range s.sups {
		if len(sup.InvestigationFindings) == 0 {
			continue
		}
		var inv testInvestigationRecord
		if json.Unmarshal(sup.InvestigationFindings, &inv) != nil {
			continue
		}
		matched := false
		for _, item := range inv.Items {
			if fu, _ := item.Disposition["follow_up_todo_id"].(string); fu == id {
				matched = true
				break
			}
			if rawIDs, ok := item.Disposition["follow_up_todo_ids"].([]any); ok {
				for _, v := range rawIDs {
					if str, _ := v.(string); str == id {
						matched = true
						break
					}
				}
			}
		}
		if matched {
			sources = append(sources, sup)
		}
	}
	slices.SortFunc(sources, func(a, b db.TodoSupervisionRow) int { return strings.Compare(a.TodoID, b.TodoID) })
	decision, items, err := verify(cur, childSup, activeDecisions, askRaw, sources)
	if err != nil {
		return nil, nil, err
	}
	if len(sources) == 0 || len(items) != len(sources) || decision.TodoID != id || decision.ID == "" {
		return nil, nil, db.ErrTodoStateConflict
	}
	if s.failCommit != nil {
		return nil, nil, s.failCommit
	}
	updated := make([]db.TodoSupervisionRow, 0, len(sources))
	for _, src := range sources {
		patched, err := lifecycleapi.PatchSourceSupervisionForOwnerCancel(src, items[src.TodoID], id, decision, at, remove)
		if err != nil {
			return nil, nil, err
		}
		updated = append(updated, patched)
	}
	// Atomic apply in memory (equivalent to single SQL transaction commit).
	for _, src := range updated {
		s.sups[src.TodoID] = src
	}
	if remove {
		delete(s.todos, id)
		delete(s.sups, id)
		return &cur, updated, nil
	}
	if cur.DoneBy != db.DoneByCancelled {
		cur.ProjectCancelled(reason, at.UTC())
		s.todos[id] = cur
	}
	return &cur, updated, nil
}

func seedRecoveryAcceptanceAsk(t *testing.T, put func(context.Context, string, any) error, todoID string, askedAt, answeredAt time.Time, question, choice string) {
	t.Helper()
	askID := "todo:decision@" + askedAt.UTC().Format(time.RFC3339Nano)
	if err := put(t.Context(), "assistant.acceptance", map[string]any{
		todoID: map[string]any{
			"conclusion":    true,
			"outcome":       "decide",
			"asked_at":      askedAt.UTC(),
			"accepted_at":   answeredAt.UTC(),
			"reason":        question,
			"recommend":     "Continue",
			"chosen":        choice,
			"option_taken":  true,
			"text_delivery": "recorded_for_supervisor",
			"answer_receipt": map[string]any{
				"decision_asked_at": askedAt.UTC(),
				"choice":            choice,
				"answer":            choice,
				"source_message":    askID,
				"delivery":          "none",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}
}

func ownerHTTPReq(method, target, body string, ownDevice bool) *http.Request {
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	req.Header.Set(assistantwire.RoleHeader, "full")
	if ownDevice {
		req.Header.Set(assistantwire.PersonHeader, "1")
	}
	return req
}

func seedInMemoryRecoveryFixture(t *testing.T, parentClosed bool, childSupervisor string) (*assistant.Service, *recoveryTestStore, db.TodoDecisionRow, time.Time) {
	t.Helper()
	store := newRecoveryTestStore()
	hub := &readonlyFollowupHub{
		cleanupTestHub: &cleanupTestHub{workspaceStartHub: newWorkspaceStartHub("/example/home", "/code/app")},
		items:          map[string][]proto.Item{},
	}
	hub.setSessions("server",
		proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/home/server/.persona/assistant"},
		proto.Session{SessionID: "conv_other", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/home/server/.persona/assistant"},
	)
	if err := store.PutSetting(t.Context(), "assistant", map[string]any{
		"machine_id": "server", "main": "conv1", "tasks_kernel": true,
	}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	const nextAction = "Inspect the synthetic retry logs"
	parentRow := db.TodoRow{
		ID: "todo_parent", Title: "Investigate retries", Origin: "conv1",
		ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now,
	}
	state := "pending_review"
	if parentClosed {
		doneAt := now.Add(time.Second)
		parentRow.DoneAt = &doneAt
		parentRow.DoneBy = db.DoneByReview
		state = "accepted"
	}
	if err := store.CreateTodo(t.Context(), parentRow); err != nil {
		t.Fatal(err)
	}
	invRaw, _ := json.Marshal(testInvestigationRecord{
		Version: 1, Confirmed: 1, Round: 0, ReportedAt: now,
		Items: []testFindingRecord{{
			ID: "logs", Summary: "Retry logs missing", Next: nextAction, Source: "audit#1",
			Disposition: map[string]any{"id": "logs", "follow_up_todo_id": "todo_child"},
			ReportedAt:  now,
		}},
	})
	if err := store.PutTodoSupervision(t.Context(), db.TodoSupervisionRow{
		TodoID: "todo_parent", Supervisor: "conv1", State: state,
		DoneWhen: []string{}, Reviews: json.RawMessage(`[]`),
		InvestigationFindings: invRaw, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.CreateTodo(t.Context(), db.TodoRow{
		ID: "todo_child", Title: nextAction, Origin: childSupervisor, PartOf: "todo_parent",
		ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.PutTodoSupervision(t.Context(), db.TodoSupervisionRow{
		TodoID: "todo_child", Supervisor: childSupervisor, State: "needs_user",
		DoneWhen: []string{nextAction}, Reviews: json.RawMessage(`[{"verdict":"needs_user"}]`), UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	askedAt := now.Add(2 * time.Second)
	answeredAt := askedAt.Add(time.Second)
	askID := "todo:decision@" + askedAt.UTC().Format(time.RFC3339Nano)
	d := db.TodoDecisionRow{
		ID: "dec_stop", TodoID: "todo_child", Question: "Continue this follow-up?",
		Choice: "Stop work", Source: db.DecisionCard,
		SourceMessage: askID, AskID: askID, CreatedAt: answeredAt,
	}
	if _, err := store.InsertTodoDecision(t.Context(), d); err != nil {
		t.Fatal(err)
	}
	seedRecoveryAcceptanceAsk(t, store.PutSetting, "todo_child", askedAt, answeredAt, d.Question, d.Choice)
	s := newService(assistant.Options{Hub: hub, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
	return s, store, d, askedAt
}

func readMemInvestigation(t *testing.T, store *recoveryTestStore, parentID string) testInvestigationRecord {
	t.Helper()
	store.mu.Lock()
	sup := store.sups[parentID]
	store.mu.Unlock()
	var inv testInvestigationRecord
	if err := json.Unmarshal(sup.InvestigationFindings, &inv); err != nil {
		t.Fatalf("unmarshal %s findings: %v", parentID, err)
	}
	return inv
}

func TestDirectHTTPOwnerCancelRecoveryEndpoints(t *testing.T) {
	t.Run("post_cancel_requires_explicit_decision_and_owner_device", func(t *testing.T) {
		s, store, d, _ := seedInMemoryRecoveryFixture(t, false, "conv1")

		// Without owner_cancel_decision_id: MUST stay blocked 409 even though valid card exists.
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodPost, "/api/v1/todos/todo_child/cancel", `{"reason":"stop"}`, true))
		if rec.Code != http.StatusConflict {
			t.Fatalf("cancel without decision_id = %d %s, want 409", rec.Code, rec.Body.String())
		}

		// Non-owner device (missing PersonHeader) with decision_id: MUST fail 403.
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodPost, "/api/v1/todos/todo_child/cancel", `{"owner_cancel_decision_id":"`+d.ID+`"}`, false))
		if rec.Code != http.StatusForbidden {
			t.Fatalf("cancel from non-owner device = %d %s, want 403", rec.Code, rec.Body.String())
		}

		// Owner full device with exact decision_id: succeeds as cancelled and audits source.
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodPost, "/api/v1/tasks/todo_child/cancel", `{"reason":"Owner stopped","owner_cancel_decision_id":"`+d.ID+`"}`, true))
		if rec.Code != http.StatusOK {
			t.Fatalf("cancel with explicit decision_id = %d %s, want 200", rec.Code, rec.Body.String())
		}
		store.mu.Lock()
		child := store.todos["todo_child"]
		store.mu.Unlock()
		if child.DoneAt == nil || child.DoneBy != db.DoneByCancelled {
			t.Fatalf("child not cancelled: %+v", child)
		}
		inv := readMemInvestigation(t, store, "todo_parent")
		if inv.Items[0].OwnerAbandonments["todo_child"].ID != d.ID || inv.Items[0].Disposition["follow_up_todo_id"] != "todo_child" {
			t.Fatalf("source audit missing or disposition mutated: %+v", inv)
		}
	})

	t.Run("patch_done_true_records_cancellation_and_preserves_close_guard", func(t *testing.T) {
		s, store, d, _ := seedInMemoryRecoveryFixture(t, false, "conv1")

		// Seed an active external wait so require_close_guard blocks without force.
		store.mu.Lock()
		c := store.todos["todo_child"]
		c.WaitingKind, c.WaitingOn = db.WaitingKindExternal, "ci run pending"
		store.todos["todo_child"] = c
		store.mu.Unlock()
		s = newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})

		// require_close_guard without force -> 409 todo_close_blocked, zero mutations.
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodPatch, "/api/v1/todos/todo_child", `{"done":true,"require_close_guard":true,"owner_cancel_decision_id":"`+d.ID+`"}`, true))
		if rec.Code != http.StatusConflict || !strings.Contains(rec.Body.String(), `"todo_close_blocked"`) {
			t.Fatalf("guarded PATCH without force = %d %s, want 409 todo_close_blocked", rec.Code, rec.Body.String())
		}
		if inv := readMemInvestigation(t, store, "todo_parent"); len(inv.Items[0].OwnerAbandonments) != 0 {
			t.Fatalf("blocked PATCH mutated parent: %+v", inv)
		}

		// With force + force_reason -> succeeds as DoneByCancelled (NOT completed!).
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodPatch, "/api/v1/todos/todo_child", `{"done":true,"require_close_guard":true,"force":true,"force_reason":"Owner abandoned","owner_cancel_decision_id":"`+d.ID+`"}`, true))
		if rec.Code != http.StatusOK {
			t.Fatalf("forced PATCH with decision_id = %d %s, want 200", rec.Code, rec.Body.String())
		}
		store.mu.Lock()
		child := store.todos["todo_child"]
		store.mu.Unlock()
		if child.DoneAt == nil || child.DoneBy != db.DoneByCancelled || child.DoneReason != "Owner abandoned" {
			t.Fatalf("PATCH done=true must record DoneByCancelled, got %+v", child)
		}
		inv := readMemInvestigation(t, store, "todo_parent")
		if inv.Items[0].OwnerAbandonments["todo_child"].ID != d.ID || inv.Items[0].Disposition["done"] != nil {
			t.Fatalf("PATCH recovery must audit abandonment without completion: %+v", inv)
		}
	})

	t.Run("delete_atomically_audits_and_survives_restart", func(t *testing.T) {
		for _, viaBody := range []bool{false, true} {
			name := "query_param"
			if viaBody {
				name = "json_body"
			}
			t.Run(name, func(t *testing.T) {
				s, store, d, _ := seedInMemoryRecoveryFixture(t, false, "conv1")
				target, body := "/api/v1/todos/todo_child?owner_cancel_decision_id="+d.ID, ""
				if viaBody {
					target, body = "/api/v1/todos/todo_child", `{"owner_cancel_decision_id":"`+d.ID+`"}`
				}
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, ownerHTTPReq(http.MethodDelete, target, body, true))
				if rec.Code != http.StatusOK {
					t.Fatalf("DELETE with decision_id = %d %s, want 200", rec.Code, rec.Body.String())
				}
				store.mu.Lock()
				_, exists := store.todos["todo_child"]
				store.mu.Unlock()
				if exists {
					t.Fatal("child still exists after DELETE recovery")
				}
				inv := readMemInvestigation(t, store, "todo_parent")
				if inv.Items[0].OwnerAbandonments["todo_child"].ID != d.ID || inv.Items[0].DeletedAbandonments["todo_child"] != d.ID {
					t.Fatalf("parent missing durable deleted abandonment: %+v", inv)
				}
				// Restart service against the same store and close parent.
				restarted := newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
				raw, _ := json.Marshal(map[string]any{"todo_id": "todo_parent", "verdict": "accepted", "note": "Closed after owner abandonment.", "checks": []any{}})
				res := restarted.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "conv1", Arguments: raw})
				if res.IsError {
					t.Fatalf("parent closeout after restart failed: %+v", res)
				}
			})
		}
	})
}

func TestDirectHTTPOwnerCancelRecoveryAfterRealCardAnswer(t *testing.T) {
	for _, tc := range []struct {
		name   string
		method string
		path   func(decisionID string) string
		body   func(decisionID string) string
		remove bool
	}{
		{
			name:   "post_cancel",
			method: http.MethodPost,
			path:   func(string) string { return "/api/v1/todos/todo_child/cancel" },
			body:   func(id string) string { return `{"reason":"Owner stopped","owner_cancel_decision_id":"` + id + `"}` },
		},
		{
			name:   "patch_done_as_cancel",
			method: http.MethodPatch,
			path:   func(string) string { return "/api/v1/todos/todo_child" },
			body:   func(id string) string { return `{"done":true,"owner_cancel_decision_id":"` + id + `"}` },
		},
		{
			name:   "delete",
			method: http.MethodDelete,
			path:   func(id string) string { return "/api/v1/todos/todo_child?owner_cancel_decision_id=" + id },
			body:   func(string) string { return "" },
			remove: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newRecoveryTestStore()
			hub := &readonlyFollowupHub{
				cleanupTestHub: &cleanupTestHub{workspaceStartHub: newWorkspaceStartHub("/example/home", "/code/app")},
				items:          map[string][]proto.Item{},
			}
			hub.setSessions("server",
				proto.Session{SessionID: "conv1", MachineID: "server", Assistant: true, Status: proto.StatusIdle, Cwd: "/home/server/.persona/assistant"},
			)
			if err := store.PutSetting(t.Context(), "assistant", map[string]any{
				"machine_id": "server", "main": "conv1", "tasks_kernel": true,
			}); err != nil {
				t.Fatal(err)
			}
			now := time.Now().UTC().Add(-time.Minute).Truncate(time.Second)
			const nextAction = "Inspect the synthetic retry logs"
			if err := store.CreateTodo(t.Context(), db.TodoRow{
				ID: "todo_parent", Title: "Investigate retries", Origin: "conv1",
				ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			invRaw, _ := json.Marshal(testInvestigationRecord{
				Version: 1, Confirmed: 1, Round: 0, ReportedAt: now,
				Items: []testFindingRecord{{
					ID: "logs", Summary: "Retry logs missing", Next: nextAction, Source: "audit#1",
					Disposition: map[string]any{"id": "logs", "follow_up_todo_id": "todo_child"},
					ReportedAt:  now,
				}},
			})
			if err := store.PutTodoSupervision(t.Context(), db.TodoSupervisionRow{
				TodoID: "todo_parent", Supervisor: "conv1", State: "pending_review",
				DoneWhen: []string{}, Reviews: json.RawMessage(`[]`),
				InvestigationFindings: invRaw, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.CreateTodo(t.Context(), db.TodoRow{
				ID: "todo_child", Title: nextAction, Origin: "conv1", PartOf: "todo_parent",
				ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			if err := store.PutTodoSupervision(t.Context(), db.TodoSupervisionRow{
				TodoID: "todo_child", Supervisor: "conv1", State: "needs_user",
				DoneWhen: []string{nextAction}, Reviews: json.RawMessage(`[{"verdict":"needs_user"}]`), UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			askedAt := now.Add(2 * time.Second)
			if err := store.PutSetting(t.Context(), "assistant.acceptance", map[string]any{
				"todo_child": map[string]any{
					"conclusion": true,
					"outcome":    "decide",
					"asked_at":   askedAt,
					"reason":     "Continue this follow-up?",
					"recommend":  "Continue",
					"options": []map[string]any{
						{"label": "Continue", "leads_to": "Keep working"},
						{"label": "Stop work", "leads_to": "Cancel this follow-up"},
					},
				},
			}); err != nil {
				t.Fatal(err)
			}

			s := newService(assistant.Options{Hub: hub, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
			askID := "todo:decision@" + askedAt.UTC().Format(time.RFC3339Nano)
			ansRec := httptest.NewRecorder()
			s.ServeHTTP(ansRec, ownerHTTPReq(http.MethodPost, "/api/v1/todos/todo_child/asks/"+askID+"/answer", `{"option":"Stop work"}`, true))
			if ansRec.Code != http.StatusOK {
				t.Fatalf("real card answer route failed: %d %s", ansRec.Code, ansRec.Body.String())
			}

			// Verify the real answer path persisted a settled text_delivery marker in assistant.acceptance.
			rawAcc, ok := store.Raw("assistant.acceptance")
			if !ok {
				t.Fatal("assistant.acceptance missing after real card answer")
			}
			var asks map[string]struct {
				Chosen       string `json:"chosen"`
				TextDelivery string `json:"text_delivery"`
			}
			if err := json.Unmarshal(rawAcc, &asks); err != nil {
				t.Fatal(err)
			}
			if asks["todo_child"].Chosen != "Stop work" || asks["todo_child"].TextDelivery == "" {
				t.Fatalf("expected real card answer to settle chosen + non-empty text_delivery, got %+v", asks["todo_child"])
			}

			// Read the real recorded decision ID through GET /decisions.
			decRec := httptest.NewRecorder()
			s.ServeHTTP(decRec, ownerHTTPReq(http.MethodGet, "/api/v1/todos/todo_child/decisions", "", true))
			if decRec.Code != http.StatusOK {
				t.Fatalf("GET decisions = %d %s", decRec.Code, decRec.Body.String())
			}
			var decResp struct {
				Decisions []db.TodoDecisionRow `json:"decisions"`
			}
			if err := json.Unmarshal(decRec.Body.Bytes(), &decResp); err != nil || len(decResp.Decisions) != 1 {
				t.Fatalf("unexpected decisions response: err=%v body=%s", err, decRec.Body.String())
			}
			decisionID := decResp.Decisions[0].ID

			// Execute direct recovery through POST /cancel, PATCH {done: true}, or DELETE.
			rec := httptest.NewRecorder()
			s.ServeHTTP(rec, ownerHTTPReq(tc.method, tc.path(decisionID), tc.body(decisionID), true))
			if rec.Code != http.StatusOK {
				t.Fatalf("%s after real card answer = %d %s, want 200", tc.name, rec.Code, rec.Body.String())
			}
			inv := readMemInvestigation(t, store, "todo_parent")
			if inv.Items[0].OwnerAbandonments["todo_child"].ID != decisionID {
				t.Fatalf("%s: parent missing abandonment audit for %s: %+v", tc.name, decisionID, inv)
			}
			if tc.remove {
				if inv.Items[0].DeletedAbandonments["todo_child"] != decisionID {
					t.Fatalf("%s: parent missing deleted abandonment audit: %+v", tc.name, inv)
				}
			} else {
				store.mu.Lock()
				child := store.todos["todo_child"]
				store.mu.Unlock()
				if child.DoneAt == nil || child.DoneBy != db.DoneByCancelled {
					t.Fatalf("%s: child not cancelled: %+v", tc.name, child)
				}
			}
		})
	}
}

func TestDirectHTTPOwnerCancelRecoveryFailClosedAndRollback(t *testing.T) {
	t.Run("rejects_stale_round_and_forged_and_reopened_without_mutation", func(t *testing.T) {
		for _, mode := range []string{"older_ask_round", "newer_owner_decision", "agent_source", "reopened", "version_conflict"} {
			t.Run(mode, func(t *testing.T) {
				s, store, d, askedAt := seedInMemoryRecoveryFixture(t, false, "conv1")
				body := `{"owner_cancel_decision_id":"` + d.ID + `"}`
				switch mode {
				case "older_ask_round":
					seedRecoveryAcceptanceAsk(t, store.PutSetting, "todo_child", askedAt.Add(time.Minute), askedAt.Add(2*time.Minute), d.Question, d.Choice)
				case "newer_owner_decision":
					if _, err := store.InsertTodoDecision(t.Context(), db.TodoDecisionRow{
						ID: "dec_continue", TodoID: "todo_child", Question: d.Question,
						Choice: "Continue", Source: db.DecisionManual, CreatedAt: d.CreatedAt.Add(time.Second),
					}); err != nil {
						t.Fatal(err)
					}
				case "agent_source":
					store.mu.Lock()
					store.decisions[0].Source = db.DecisionAgent
					store.mu.Unlock()
				case "reopened":
					store.mu.Lock()
					reopen := d.CreatedAt.Add(time.Second)
					c := store.todos["todo_child"]
					c.ReopenedAt = &reopen
					store.todos["todo_child"] = c
					store.mu.Unlock()
				case "version_conflict":
					body = `{"owner_cancel_decision_id":"` + d.ID + `","expected_version":99}`
				}
				s = newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})
				rec := httptest.NewRecorder()
				s.ServeHTTP(rec, ownerHTTPReq(http.MethodPost, "/api/v1/todos/todo_child/cancel", body, true))
				if rec.Code != http.StatusConflict {
					t.Fatalf("%s: status=%d %s, want 409", mode, rec.Code, rec.Body.String())
				}
				if inv := readMemInvestigation(t, store, "todo_parent"); len(inv.Items[0].OwnerAbandonments) != 0 {
					t.Fatalf("%s: rejected recovery mutated parent: %+v", mode, inv)
				}
			})
		}
	})

	t.Run("atomic_rollback_on_commit_error_leaves_zero_partial_audits", func(t *testing.T) {
		s, store, d, _ := seedInMemoryRecoveryFixture(t, false, "conv1")
		store.failCommit = errors.New("injected commit failure")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodDelete, "/api/v1/todos/todo_child?owner_cancel_decision_id="+d.ID, "", true))
		if rec.Code == http.StatusOK {
			t.Fatalf("expected error on injected commit failure, got 200")
		}
		store.mu.Lock()
		_, exists := store.todos["todo_child"]
		store.mu.Unlock()
		if !exists {
			t.Fatal("child deleted despite commit failure")
		}
		if inv := readMemInvestigation(t, store, "todo_parent"); len(inv.Items[0].OwnerAbandonments) != 0 || len(inv.Items[0].DeletedAbandonments) != 0 {
			t.Fatalf("parent mutated despite rollback: %+v", inv)
		}
	})

	t.Run("delete_recovery_still_protects_outward_investigation_handoff", func(t *testing.T) {
		s, store, d, _ := seedInMemoryRecoveryFixture(t, false, "conv1")
		now := time.Now().UTC().Truncate(time.Second)
		// Give todo_child its own open investigation finding bound to todo_grandchild.
		if err := store.CreateTodo(t.Context(), db.TodoRow{
			ID: "todo_grandchild", Title: "Grandchild work", Origin: "conv1", PartOf: "todo_child",
			ItemType: db.ItemTypeTask, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		childInv, _ := json.Marshal(testInvestigationRecord{
			Version: 1, Confirmed: 1, ReportedAt: now,
			Items: []testFindingRecord{{
				ID: "gc", Summary: "Open grandchild finding", Next: "Grandchild work", Source: "audit#2",
				Disposition: map[string]any{"id": "gc", "follow_up_todo_id": "todo_grandchild"},
				ReportedAt:  now,
			}},
		})
		store.mu.Lock()
		sup := store.sups["todo_child"]
		sup.InvestigationFindings = childInv
		store.sups["todo_child"] = sup
		store.mu.Unlock()
		s = newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }, Logf: func(string, ...any) {}})

		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodDelete, "/api/v1/todos/todo_child?owner_cancel_decision_id="+d.ID, "", true))
		if rec.Code != http.StatusConflict {
			t.Fatalf("DELETE child with open grandchild finding = %d %s, want 409", rec.Code, rec.Body.String())
		}
		if inv := readMemInvestigation(t, store, "todo_parent"); len(inv.Items[0].OwnerAbandonments) != 0 || len(inv.Items[0].DeletedAbandonments) != 0 {
			t.Fatalf("parent mutated despite outward handoff refusal: %+v", inv)
		}
	})
}

func TestSplitSupervisionOpenSourceBoundaryAndOwnerRecovery(t *testing.T) {
	// Parent is OPEN under conv1; follow-up was transferred to conv_other (live distinct supervisor).
	s, store, d, _ := seedInMemoryRecoveryFixture(t, false, "conv_other")

	// 1) Child supervisor conv_other MUST NOT review parent's findings.
	findingsArgs, _ := json.Marshal(map[string]any{
		"todo_id": "todo_parent", "verdict": "findings",
		"findings_review": map[string]any{"version": 1, "dispositions": []any{}},
	})
	if res := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "conv_other", Arguments: findingsArgs}); !res.IsError {
		t.Fatalf("child supervisor unexpectedly reviewed parent findings: %+v", res)
	}

	// 2) Child supervisor conv_other MUST NOT unilaterally audit an OPEN source via task_review.
	cancelArgs, _ := json.Marshal(map[string]any{
		"todo_id": "todo_child", "verdict": "cancelled",
		"owner_cancel_decision_id": d.ID, "note": "Owner stopped follow-up.",
	})
	if res := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "conv_other", Arguments: cancelArgs}); !res.IsError {
		t.Fatalf("child supervisor unexpectedly mutated open source without source supervision: %+v", res)
	}

	// 3) Owner directly recovers from their own full device with explicit owner_cancel_decision_id.
	// Parent stays OPEN under conv1 with original disposition intact; only the follow-up's audit is recorded.
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, ownerHTTPReq(http.MethodDelete, "/api/v1/todos/todo_child?owner_cancel_decision_id="+d.ID, "", true))
	if rec.Code != http.StatusOK {
		t.Fatalf("owner direct DELETE recovery across split supervision = %d %s, want 200", rec.Code, rec.Body.String())
	}
	store.mu.Lock()
	parentRow := store.todos["todo_parent"]
	parentSup := store.sups["todo_parent"]
	store.mu.Unlock()
	if parentRow.DoneAt != nil || parentSup.Supervisor != "conv1" {
		t.Fatalf("owner recovery altered open source ownership or closed it: row=%+v sup=%+v", parentRow, parentSup)
	}
	inv := readMemInvestigation(t, store, "todo_parent")
	if inv.Items[0].OwnerAbandonments["todo_child"].ID != d.ID || inv.Items[0].DeletedAbandonments["todo_child"] != d.ID ||
		inv.Items[0].Disposition["follow_up_todo_id"] != "todo_child" || inv.Items[0].Disposition["done"] != nil {
		t.Fatalf("unexpected source finding state after split-supervision owner recovery: %+v", inv)
	}

	// 4) Original source supervisor conv1 retains authority and can now close out parent cleanly.
	closeArgs, _ := json.Marshal(map[string]any{"todo_id": "todo_parent", "verdict": "accepted", "note": "Owner abandoned follow-up.", "checks": []any{}})
	if res := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "server", SessionID: "conv1", Arguments: closeArgs}); res.IsError {
		t.Fatalf("source supervisor conv1 could not close parent after owner recovery: %+v", res)
	}
}

func TestDirectHTTPOwnerCancelRecoveryConcurrentRace(t *testing.T) {
	s, store, d, _ := seedInMemoryRecoveryFixture(t, false, "conv1")
	var wg sync.WaitGroup
	var deleteOK int
	var mu sync.Mutex

	for i := range 12 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			rec := httptest.NewRecorder()
			switch idx % 4 {
			case 0:
				s.ServeHTTP(rec, ownerHTTPReq(http.MethodPost, "/api/v1/todos/todo_child/cancel", `{"owner_cancel_decision_id":"`+d.ID+`"}`, true))
			case 1:
				s.ServeHTTP(rec, ownerHTTPReq(http.MethodPatch, "/api/v1/todos/todo_child", `{"done":true,"owner_cancel_decision_id":"`+d.ID+`"}`, true))
			case 2:
				s.ServeHTTP(rec, ownerHTTPReq(http.MethodDelete, "/api/v1/todos/todo_child?owner_cancel_decision_id="+d.ID, "", true))
				if rec.Code == http.StatusOK {
					mu.Lock()
					deleteOK++
					mu.Unlock()
				}
			case 3:
				s.ServeHTTP(rec, ownerHTTPReq(http.MethodPost, "/api/v1/todos/todo_child/cancel", `{"owner_cancel_decision_id":"dec_forged"}`, true))
				if rec.Code == http.StatusOK {
					t.Errorf("forged decision unexpectedly succeeded")
				}
			}
		}(i)
	}
	wg.Wait()

	if deleteOK != 1 {
		t.Fatalf("expected exactly 1 winning DELETE, got %d", deleteOK)
	}
	inv := readMemInvestigation(t, store, "todo_parent")
	if inv.Items[0].OwnerAbandonments["todo_child"].ID != d.ID || inv.Items[0].DeletedAbandonments["todo_child"] != d.ID {
		t.Fatalf("concurrent race left inconsistent parent audit: %+v", inv)
	}
}

// TestDirectHTTPOwnerCancelRecoveryPostgresAtomicMultiParentAndRestart verifies the real
// PostgreSQL RecoverTodoCancellation transaction across multi-parent open/closed split
// supervision, direct cancel/patch/delete, restart persistence, and atomic rollback.
func TestDirectHTTPOwnerCancelRecoveryPostgresAtomicMultiParentAndRestart(t *testing.T) {
	t.Run("multi_parent_delete_atomic_and_survives_restart", func(t *testing.T) {
		database, store := openTerminalTestDB(t)
		now := time.Now().UTC().Truncate(time.Second)
		seedInvestigationParentAndFollowUps(t, database, store, "todo_p1", "f1", []string{"todo_shared"}, false, now)
		seedInvestigationParentAndFollowUps(t, database, store, "todo_p2", "f2", []string{"todo_shared"}, true, now)
		// Transfer child supervision to a different supervisor to cover split supervision too.
		if err := database.PutTodoSupervision(t.Context(), db.TodoSupervisionRow{
			TodoID: "todo_shared", Supervisor: "other-lead", State: "needs_user",
			DoneWhen: []string{"Inspect the failing webhook retry logs"}, Reviews: json.RawMessage(`[{"verdict":"needs_user"}]`), UpdatedAt: now.Add(time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		askedAt := now.Add(2 * time.Second)
		d := insertOwnerCancelDecision(t, database, "todo_shared", "dec_shared", askedAt)
		seedRecoveryAcceptanceAsk(t, store.PutSetting, "todo_shared", askedAt, d.CreatedAt, d.Question, d.Choice)

		s := newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }})

		// Direct DELETE without decision_id fails 409.
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodDelete, "/api/v1/todos/todo_shared", "", true))
		if rec.Code != http.StatusConflict {
			t.Fatalf("DELETE without decision_id = %d %s, want 409", rec.Code, rec.Body.String())
		}

		// Direct DELETE with explicit owner_cancel_decision_id from owner full device succeeds atomically.
		rec = httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodDelete, "/api/v1/todos/todo_shared?owner_cancel_decision_id="+d.ID, "", true))
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE with explicit decision_id = %d %s, want 200", rec.Code, rec.Body.String())
		}
		if _, err := database.GetTodo(t.Context(), "todo_shared"); !errors.Is(err, db.ErrTodoNotFound) {
			t.Fatalf("todo_shared still exists after atomic DELETE: %v", err)
		}
		for _, pid := range []string{"todo_p1", "todo_p2"} {
			inv := readPersistedInvestigation(t, database, pid)
			if inv.Items[0].OwnerAbandonments["todo_shared"].ID != d.ID || inv.Items[0].DeletedAbandonments["todo_shared"] != d.ID {
				t.Fatalf("%s missing durable atomic abandonment: %+v", pid, inv)
			}
		}

		// Restart service and verify open parent closes out and both parents delete cleanly.
		restarted := newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }})
		if res := reviewTaskTool(t, restarted, map[string]any{
			"todo_id": "todo_p1", "verdict": "accepted", "note": "Closed after owner abandonment.", "checks": []any{},
		}); res.IsError {
			t.Fatalf("p1 closeout after restart failed: %+v", res)
		}
		for _, pid := range []string{"todo_p1", "todo_p2"} {
			if rec := deleteTodoHTTP(restarted, pid); rec.Code != http.StatusOK {
				t.Fatalf("DELETE %s after restart = %d %s, want 200", pid, rec.Code, rec.Body.String())
			}
		}
	})

	t.Run("patch_done_true_cancels_atomically_and_rejects_second_parent_predating_decision", func(t *testing.T) {
		database, store := openTerminalTestDB(t)
		now := time.Now().UTC().Truncate(time.Second)
		seedInvestigationParentAndFollowUps(t, database, store, "todo_p1", "f1", []string{"todo_shared"}, false, now)
		// p2 finding reported AFTER the owner decision -> entire transaction must fail closed with zero mutations on p1!
		seedInvestigationParentAndFollowUps(t, database, store, "todo_p2", "f2", []string{"todo_shared"}, false, now.Add(10*time.Second))
		askedAt := now.Add(2 * time.Second)
		d := insertOwnerCancelDecision(t, database, "todo_shared", "dec_early", askedAt)
		seedRecoveryAcceptanceAsk(t, store.PutSetting, "todo_shared", askedAt, d.CreatedAt, d.Question, d.Choice)

		s := newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }})
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, ownerHTTPReq(http.MethodPatch, "/api/v1/todos/todo_shared", `{"done":true,"owner_cancel_decision_id":"`+d.ID+`"}`, true))
		if rec.Code != http.StatusConflict {
			t.Fatalf("PATCH with decision predating p2 = %d %s, want 409", rec.Code, rec.Body.String())
		}
		if inv1 := readPersistedInvestigation(t, database, "todo_p1"); len(inv1.Items[0].OwnerAbandonments) != 0 {
			t.Fatalf("p1 mutated despite p2 rejection: %+v", inv1)
		}
		if row, err := database.GetTodo(t.Context(), "todo_shared"); err != nil || row.DoneAt != nil {
			t.Fatalf("todo_shared closed despite rejection: %+v %v", row, err)
		}
	})
}
