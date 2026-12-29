//go:build !assistant_shard || assistant_task

package assistant

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nwverse/persona/server/internal/assistant/repositorystore"
	"github.com/nwverse/persona/server/internal/db"
)

func TestQueueSweepClearsTerminalTodoBeforeQueueSpecificSkips(t *testing.T) {
	tests := []struct {
		name  string
		queue map[string]any
		end   func(context.Context, *db.DB, string, time.Time) error
	}{
		{
			name: "claimed after completion",
			queue: map[string]any{
				"key": "todo_blockers", "claimed": true,
				"queued_at": "2026-12-29T00:00:00Z", "next_at": "2026-12-29T00:00:00Z",
			},
			end: func(ctx context.Context, database *db.DB, id string, at time.Time) error {
				done := true
				_, err := database.EditTodo(ctx, id, db.TodoEdit{Done: &done}, at.Add(time.Minute))
				return err
			},
		},
		{
			name: "deleted pending placement",
			queue: map[string]any{
				"key": pendingPlacementQueueKey, "claimed": false,
				"queued_at": "2026-12-29T00:00:00Z", "next_at": "2026-12-29T00:00:00Z",
			},
			end: func(ctx context.Context, database *db.DB, id string, _ time.Time) error {
				return database.DeleteTodo(ctx, id)
			},
		},
		{
			name: "cancelled workspace claim",
			queue: map[string]any{
				"key": workspaceQueueKey, "claimed": true,
				"queued_at": "2026-12-29T00:00:00Z", "next_at": "2026-12-29T00:00:00Z",
			},
			end: func(ctx context.Context, database *db.DB, id string, at time.Time) error {
				_, err := database.CancelTodo(ctx, id, "cancelled", nil, at.Add(time.Minute))
				return err
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			database := todoTestDB(t)
			ctx := t.Context()
			at := time.Now().UTC().Truncate(time.Microsecond)
			suffix := fmt.Sprintf("%d", at.UnixNano())
			todoID, planID := "todo_stale_"+suffix, "plan_stale_"+suffix
			if err := database.CreateTodo(ctx, db.TodoRow{ID: todoID, Title: "target", Origin: "conv1", PlanID: planID, CreatedAt: at, UpdatedAt: at}); err != nil {
				t.Fatal(err)
			}
			siblingID := todoID + "_sibling"
			if err := database.CreateTodo(ctx, db.TodoRow{ID: siblingID, Title: "sibling", Origin: "conv1", PlanID: planID, CreatedAt: at, UpdatedAt: at}); err != nil {
				t.Fatal(err)
			}
			tasks := []map[string]any{
				{"title": "target", "todo_id": todoID, "queue": tc.queue},
				{"title": "sibling", "todo_id": siblingID, "queue": map[string]any{"key": "todo_blockers", "claimed": true}},
			}
			raw, err := json.Marshal(tasks)
			if err != nil {
				t.Fatal(err)
			}
			if err := database.CreateTaskPlan(ctx, db.TaskPlanRow{ID: planID, Conversation: "conv1", Tasks: raw, State: "started", CreatedAt: at, UpdatedAt: at}); err != nil {
				t.Fatal(err)
			}
			if err := tc.end(ctx, database, todoID, at); err != nil {
				t.Fatal(err)
			}
			// Recreate the durable shape written by an older manager before the terminal cleanup existed.
			if err := database.Transaction(ctx, func(tx pgx.Tx) error {
				_, err := tx.Exec(ctx, `UPDATE task_plans SET tasks = $2::jsonb, has_queue = true, updated_at = clock_timestamp() WHERE id = $1`, planID, raw)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			s, _, _ := admissionHubOn(t, database)
			s.sweepAdmissionQueue(ctx)

			plan, err := database.TaskPlan(ctx, planID)
			if err != nil {
				t.Fatal(err)
			}
			var stored []struct {
				Queue json.RawMessage `json:"queue"`
			}
			if err := json.Unmarshal(plan.Tasks, &stored); err != nil {
				t.Fatal(err)
			}
			if len(stored) != 2 || len(stored[0].Queue) != 0 || len(stored[1].Queue) == 0 {
				t.Fatalf("target queue must clear and sibling queue remain: %s", plan.Tasks)
			}
			var hasQueue bool
			if err := database.QueryRow(ctx, `SELECT has_queue FROM task_plans WHERE id = $1`, planID).Scan(&hasQueue); err != nil {
				t.Fatal(err)
			}
			if !hasQueue {
				t.Fatalf("sibling queue must keep has_queue true: %s", plan.Tasks)
			}
		})
	}
}

func TestQueueSweepClearsPlacementCooldownWithEndedTodo(t *testing.T) {
	database := todoTestDB(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond)
	todoID, planID := "todo_placement_cooldown", "plan_placement_cooldown"
	if err := database.CreateTodo(ctx, db.TodoRow{ID: todoID, Title: "target", Origin: "conv1", PlanID: planID, CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`[{"title":"target","todo_id":"` + todoID + `","queue":{"key":"pending_placement","claimed":false}}]`)
	if err := database.CreateTaskPlan(ctx, db.TaskPlanRow{ID: planID, Conversation: "conv1", Tasks: raw, State: "started", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	done := true
	if _, err := database.EditTodo(ctx, todoID, db.TodoEdit{Done: &done}, at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if err := database.Transaction(ctx, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE task_plans SET tasks = $2::jsonb, has_queue = true WHERE id = $1`, planID, raw)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	s, _, _ := admissionHubOn(t, database)
	s.placementSched.cooldowns.Mark(todoID, "busy", at, time.Hour)
	if s.placementSched.cooldowns.Len() != 1 {
		t.Fatal("placement cooldown was not seeded")
	}
	s.sweepAdmissionQueue(ctx)
	if got := s.placementSched.cooldowns.Len(); got != 0 {
		t.Fatalf("placement cooldown entries = %d, want 0", got)
	}
}

type failingTodoGroupStore struct {
	*repositorystore.Store
	todoID string
	err    error
}

func (s *failingTodoGroupStore) TodoGroup(ctx context.Context, id string) ([]string, error) {
	if id == s.todoID {
		return nil, s.err
	}
	return s.Store.TodoGroup(ctx, id)
}

func TestQueueSweepKeepsQueueWhenTodoColdReadFails(t *testing.T) {
	database := todoTestDB(t)
	ctx := t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond)
	todoID, planID := "todo_cold_read_error", "plan_cold_read_error"
	if err := database.CreateTodo(ctx, db.TodoRow{ID: todoID, Title: "target", Origin: "conv1", PlanID: planID, CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	raw := []byte(`[{"title":"target","todo_id":"` + todoID + `","queue":{"key":"gateway_quota_wait","claimed":true}}]`)
	if err := database.CreateTaskPlan(ctx, db.TaskPlanRow{ID: planID, Conversation: "conv1", Tasks: raw, State: "started", CreatedAt: at, UpdatedAt: at}); err != nil {
		t.Fatal(err)
	}
	readErr := errors.New("injected cold-read failure")
	store := &failingTodoGroupStore{Store: repositorystore.New(database), todoID: todoID, err: readErr}
	s, _, _ := admissionHubOn(t, database)
	storeFn := func() Store { return store }
	s.storeFn.Store(&storeFn)
	if err := s.ensureTodosLoaded(ctx); err != nil {
		t.Fatal(err)
	}
	s.todos.mu.Lock()
	delete(s.todos.todos, todoID)
	s.todos.mu.Unlock()

	var logs []string
	s.logf = func(format string, args ...any) {
		logs = append(logs, fmt.Sprintf(format, args...))
	}
	s.sweepAdmissionQueue(ctx)

	plan, err := database.TaskPlan(ctx, planID)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(plan.Tasks), `"queue"`) || !strings.Contains(string(plan.Tasks), `"gateway_quota_wait"`) {
		t.Fatalf("queue was removed after an uncertain todo read: %s", plan.Tasks)
	}
	if len(logs) == 0 || !strings.Contains(strings.Join(logs, "\n"), "read todo") {
		t.Fatalf("cold-read error was not logged: %v", logs)
	}
}
