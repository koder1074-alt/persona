package db

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestTerminalTodoClearsQueuedPlanTasks(t *testing.T) {
	d, ctx := open(t), t.Context()
	at := time.Now().UTC().Truncate(time.Microsecond)
	operations := []struct {
		name string
		run  func(context.Context, string) error
	}{
		{name: "user done", run: func(ctx context.Context, id string) error {
			done := true
			_, err := d.EditTodo(ctx, id, TodoEdit{Done: &done}, at.Add(time.Minute))
			return err
		}},
		{name: "auto done", run: func(ctx context.Context, id string) error {
			_, closed, err := d.AutoDoneTodo(ctx, id, "finished", at.Add(time.Minute), at, nil)
			if err == nil && !closed {
				return fmt.Errorf("todo was not closed")
			}
			return err
		}},
		{name: "cancelled", run: func(ctx context.Context, id string) error {
			_, err := d.CancelTodo(ctx, id, "cancelled by owner", nil, at.Add(time.Minute))
			return err
		}},
		{name: "concern reported", run: func(ctx context.Context, id string) error {
			if _, err := d.pool.Exec(ctx, `UPDATE todos SET kind = $2 WHERE id = $1`, id, KindConcern); err != nil {
				return err
			}
			_, _, err := d.ReportConcern(ctx, TodoDecisionRow{
				ID: "report_" + id, TodoID: id, Question: "Still blocked?", Choice: "Done",
				Source: DecisionReported, CreatedAt: at.Add(time.Minute),
			}, "reported complete")
			return err
		}},
		{name: "merged", run: func(ctx context.Context, id string) error {
			target := id + "_target"
			if err := d.CreateTodo(ctx, TodoRow{ID: target, Title: "merge target", CreatedAt: at, UpdatedAt: at}); err != nil {
				return err
			}
			return d.Transaction(ctx, func(tx pgx.Tx) error {
				_, err := CloseMergedTodoTx(ctx, tx, id, target, at.Add(time.Minute), testTodoState)
				return err
			})
		}},
		{name: "deleted", run: func(ctx context.Context, id string) error {
			return d.DeleteTodo(ctx, id)
		}},
	}

	for _, op := range operations {
		t.Run(op.name, func(t *testing.T) {
			for _, sibling := range []bool{false, true} {
				name := "only"
				if sibling {
					name = "sibling"
				}
				t.Run(name, func(t *testing.T) {
					suffix := fmt.Sprintf("%d_%t", time.Now().UnixNano(), sibling)
					todoID := "todo_terminal_" + suffix
					planID := "plan_terminal_" + suffix
					if err := d.CreateTodo(ctx, TodoRow{ID: todoID, Title: "queued", Origin: "conv1", PlanID: planID, CreatedAt: at, UpdatedAt: at}); err != nil {
						t.Fatal(err)
					}
					tasks := []map[string]any{{
						"title": "target", "todo_id": todoID,
						"queue": map[string]any{"key": "todo_blockers"},
					}}
					if sibling {
						tasks = append(tasks, map[string]any{
							"title": "sibling", "todo_id": todoID + "_sibling",
							"queue": map[string]any{"key": "workspace_occupied"},
						})
					}
					raw, err := json.Marshal(tasks)
					if err != nil {
						t.Fatal(err)
					}
					if err := d.CreateTaskPlan(ctx, TaskPlanRow{ID: planID, Conversation: "conv1", Tasks: raw, State: "started", CreatedAt: at, UpdatedAt: at}); err != nil {
						t.Fatal(err)
					}

					if err := op.run(ctx, todoID); err != nil {
						t.Fatalf("terminal transition: %v", err)
					}

					plan, err := d.TaskPlan(ctx, planID)
					if err != nil {
						t.Fatal(err)
					}
					var stored []struct {
						TodoID string          `json:"todo_id"`
						Queue  json.RawMessage `json:"queue"`
					}
					if err := json.Unmarshal(plan.Tasks, &stored); err != nil {
						t.Fatal(err)
					}
					if len(stored) != len(tasks) || len(stored[0].Queue) != 0 {
						t.Fatalf("target queue survived: %s", plan.Tasks)
					}
					if sibling && len(stored[1].Queue) == 0 {
						t.Fatalf("sibling queue was removed: %s", plan.Tasks)
					}
					var hasQueue *bool
					if err := d.pool.QueryRow(ctx, `SELECT has_queue FROM task_plans WHERE id = $1`, planID).Scan(&hasQueue); err != nil {
						t.Fatal(err)
					}
					if hasQueue == nil || *hasQueue != sibling {
						t.Fatalf("has_queue = %v, want %v; tasks = %s", hasQueue, sibling, plan.Tasks)
					}
					queued, err := d.TaskPlansQueuedForTodo(ctx, todoID)
					if err != nil || len(queued) != 0 {
						t.Fatalf("terminal todo still has a queued plan: %+v, %v", queued, err)
					}
				})
			}
		})
	}
}

func TestDeleteTodoLockOrderMatchesPlanWriters(t *testing.T) {
	for _, mode := range []string{"completion", "claim"} {
		t.Run(mode, func(t *testing.T) {
			d, ctx := open(t), t.Context()
			at := time.Now().UTC().Truncate(time.Microsecond)
			suffix := fmt.Sprintf("%d", time.Now().UnixNano())
			todoID, siblingID := "todo_delete_order_"+suffix, "todo_delete_order_sibling_"+suffix
			planID := "plan_delete_order_" + suffix
			for _, id := range []string{todoID, siblingID} {
				if err := d.CreateTodo(ctx, TodoRow{ID: id, Title: id, Origin: "conv1", PlanID: planID, CreatedAt: at, UpdatedAt: at}); err != nil {
					t.Fatal(err)
				}
			}
			queue := map[string]any{"key": "todo_blockers", "claimed": false}
			tasks := []map[string]any{
				{"title": "target", "todo_id": todoID, "queue": queue},
				{"title": "sibling", "todo_id": siblingID, "queue": map[string]any{"key": "workspace_occupied"}},
			}
			raw, err := json.Marshal(tasks)
			if err != nil {
				t.Fatal(err)
			}
			if err := d.CreateTaskPlan(ctx, TaskPlanRow{ID: planID, Conversation: "conv1", Tasks: raw, State: "started", CreatedAt: at, UpdatedAt: at}); err != nil {
				t.Fatal(err)
			}

			holder, err := d.pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = holder.Rollback(context.Background()) }()
			const editedTitle = "sibling committed before queue cleanup"
			if _, err := holder.Exec(ctx, `UPDATE task_plans
				SET tasks = jsonb_set(tasks, '{1,title}', to_jsonb($2::text)), updated_at = clock_timestamp()
				WHERE id = $1`, planID, editedTitle); err != nil {
				t.Fatal(err)
			}
			var lockedID string
			if err := holder.QueryRow(ctx, `SELECT id FROM task_plans WHERE id = $1 FOR UPDATE`, planID).Scan(&lockedID); err != nil {
				t.Fatal(err)
			}

			deleted := make(chan error, 1)
			go func() { deleted <- d.DeleteTodo(ctx, todoID) }()
			waitForPlanLockWaiters(t, d, ctx, 1)

			opponent := make(chan error, 1)
			if mode == "completion" {
				go func() {
					done := true
					_, err := d.EditTodo(ctx, todoID, TodoEdit{Done: &done}, at.Add(time.Minute))
					opponent <- err
				}()
			} else {
				before, _ := json.Marshal(queue)
				after := json.RawMessage(`{"key":"todo_blockers","claimed":true}`)
				go func() {
					_, err := d.ClaimUnstartedTaskQueue(ctx, planID, 0, todoID, at.Add(-time.Minute), before, after, nil, at.Add(time.Minute), nil)
					opponent <- err
				}()
			}
			waitForPlanLockWaiters(t, d, ctx, 2)
			if err := holder.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			for name, result := range map[string]<-chan error{"delete": deleted, mode: opponent} {
				select {
				case err := <-result:
					var pgErr *pgconn.PgError
					if errors.As(err, &pgErr) && pgErr.Code == "40P01" {
						t.Fatalf("%s deadlocked with delete: %v", name, err)
					}
					if err != nil && !(mode == "completion" && errors.Is(err, ErrTodoNotFound)) {
						t.Fatalf("%s: %v", name, err)
					}
				case <-time.After(15 * time.Second):
					t.Fatalf("%s did not finish after plan lock release", name)
				}
			}

			plan, err := d.TaskPlan(ctx, planID)
			if err != nil {
				t.Fatal(err)
			}
			var stored []struct {
				Title string          `json:"title"`
				Queue json.RawMessage `json:"queue"`
			}
			if err := json.Unmarshal(plan.Tasks, &stored); err != nil {
				t.Fatal(err)
			}
			if len(stored) != 2 || len(stored[0].Queue) != 0 || len(stored[1].Queue) == 0 || stored[1].Title != editedTitle {
				t.Fatalf("target queue or concurrent sibling edit lost: %s", plan.Tasks)
			}
		})
	}
}

func waitForPlanLockWaiters(t *testing.T, d *DB, ctx context.Context, want int) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var got int
		err := d.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND pid <> pg_backend_pid()
			  AND state = 'active' AND wait_event_type = 'Lock'`).Scan(&got)
		if err == nil && got >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d lock waiters; last count=%d err=%v", want, got, err)
		}
		<-ticker.C
	}
}
