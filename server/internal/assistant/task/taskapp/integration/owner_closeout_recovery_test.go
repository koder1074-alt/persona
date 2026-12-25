package integration_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/db"
)

func TestClosedSourceAcceptsCurrentFollowUpSupervisorAudit(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		parentClosed          bool
		childAlreadyCancelled bool
	}{
		{name: "closed_source_accepted", parentClosed: true},
		{name: "open_source_rejected"},
		{name: "closed_source_backfills_missing_audit_after_cancel", parentClosed: true, childAlreadyCancelled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, store := openTerminalTestDB(t)
			now := time.Now().UTC().Truncate(time.Second)
			seedInvestigationParentAndFollowUps(t, database, store, "todo_parent", "finding_synthetic", []string{"todo_child"}, tc.parentClosed, now)
			if err := database.PutTodoSupervision(t.Context(), db.TodoSupervisionRow{
				TodoID: "todo_child", Supervisor: "follow-up-lead", State: "pending_review",
				DoneWhen: []string{"Inspect the synthetic evidence"}, Reviews: json.RawMessage(`[]`), UpdatedAt: now,
			}); err != nil {
				t.Fatal(err)
			}
			d := insertOwnerCancelDecision(t, database, "todo_child", "dec_synthetic", now.Add(time.Second))
			if tc.childAlreadyCancelled {
				if _, err := database.CancelTodo(t.Context(), "todo_child", "Synthetic direct cancellation.", nil, now.Add(2*time.Second)); err != nil {
					t.Fatal(err)
				}
			}
			s := newService(assistant.Options{Hub: inboxHub{}, Store: func() assistant.Store { return store }})
			raw, _ := json.Marshal(map[string]any{
				"todo_id": "todo_child", "verdict": "cancelled", "owner_cancel_decision_id": d.ID, "note": "Synthetic owner cancellation.",
			})
			res := s.Tool(t.Context(), assistant.ToolCall{Name: "task_review", MachineID: "test-machine", SessionID: "follow-up-lead", Arguments: raw})
			if res.IsError && tc.parentClosed {
				t.Fatalf("current follow-up supervisor could not audit a closed source: %+v", res)
			}
			if !res.IsError && !tc.parentClosed {
				t.Fatal("open source allowed cross-session abandonment without source supervision")
			}
			if got := readPersistedInvestigation(t, database, "todo_parent").Items[0].OwnerAbandonments["todo_child"].ID; tc.parentClosed && got != d.ID {
				t.Fatalf("recorded decision = %q, want %q", got, d.ID)
			}
			if tc.childAlreadyCancelled && tc.parentClosed {
				if rec := deleteTodoHTTP(s, "todo_child"); rec.Code != 200 {
					t.Fatalf("DELETE after backfilled abandonment = %d %s, want 200", rec.Code, rec.Body.String())
				}
			}
		})
	}
}
