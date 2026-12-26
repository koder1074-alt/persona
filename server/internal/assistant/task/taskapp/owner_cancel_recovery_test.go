package taskapp_test

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/db"
)

func testDirectCancelFixture(t *testing.T) (db.TodoRow, *db.TodoSupervisionRow, []db.TodoDecisionRow, json.RawMessage, []db.TodoSupervisionRow, time.Time) {
	t.Helper()
	base := time.Date(2026, 12, 26, 2, 0, 0, 0, time.UTC)
	askedAt := base.Add(10 * time.Second).Add(123456 * time.Microsecond)
	decAt := askedAt.Add(5 * time.Second)
	askID := "todo:decision@" + askedAt.UTC().Format(time.RFC3339Nano)

	cur := db.TodoRow{
		ID:            "todo_child",
		Title:         "Inspect webhook retries",
		Origin:        "conv_child",
		ItemType:      db.ItemTypeTask,
		StateRevision: 3,
		CreatedAt:     base,
		UpdatedAt:     base.Add(time.Second),
	}
	childSup := &db.TodoSupervisionRow{
		TodoID:     cur.ID,
		Supervisor: "conv_child",
		State:      "needs_user",
		Reviews:    json.RawMessage(`[{"verdict":"needs_user"}]`),
		UpdatedAt:  askedAt,
	}
	decisions := []db.TodoDecisionRow{{
		ID:            "dec_stop",
		TodoID:        cur.ID,
		Question:      "Continue this follow-up?",
		Choice:        "Stop work",
		Source:        db.DecisionCard,
		SourceMessage: askID,
		AskID:         askID,
		CreatedAt:     decAt,
	}}
	askRaw, err := json.Marshal(map[string]any{
		"conclusion":  true,
		"outcome":     "decide",
		"asked_at":    askedAt,
		"accepted_at": decAt,
		"reason":      "Continue this follow-up?",
		"recommend":   "Continue",
		"chosen":      "Stop work",
		"answer_receipt": map[string]any{
			"decision_asked_at": askedAt,
			"choice":            "Stop work",
			"source_message":    askID,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	invRaw, err := json.Marshal(map[string]any{
		"version":   1,
		"confirmed": 1,
		"items": []map[string]any{{
			"id":          "finding_1",
			"summary":     "Missing retry audit",
			"next":        "Inspect webhook retries",
			"source":      "audit#1",
			"reported_at": base.Add(2 * time.Second),
			"disposition": map[string]any{
				"id":                "finding_1",
				"follow_up_todo_id": cur.ID,
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	sources := []db.TodoSupervisionRow{{
		TodoID:                "todo_parent",
		Supervisor:            "conv_parent",
		State:                 "pending_review",
		InvestigationFindings: invRaw,
		UpdatedAt:             base.Add(3 * time.Second),
	}}
	return cur, childSup, decisions, askRaw, sources, askedAt
}

func TestVerifyDirectOwnerCancelRecoveryHappyPaths(t *testing.T) {
	t.Run("agentless_exact_round", func(t *testing.T) {
		cur, childSup, decisions, askRaw, sources, _ := testDirectCancelFixture(t)
		d, items, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, "dec_stop", "todo:decision@", time.RFC3339Nano)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if d.ID != "dec_stop" || len(items) != 1 || len(items["todo_parent"]) != 1 || items["todo_parent"][0] != 0 {
			t.Fatalf("unexpected result: d=%+v items=%+v", d, items)
		}
	})

	t.Run("settled_card_text_delivery_variants", func(t *testing.T) {
		for _, tc := range []struct {
			name         string
			textDelivery string
			delivery     string
		}{
			{name: "delivered_to_agent", textDelivery: "agent", delivery: "sent"},
			{name: "recorded_for_supervisor", textDelivery: "recorded_for_supervisor", delivery: "none"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cur, childSup, decisions, _, sources, askedAt := testDirectCancelFixture(t)
				askID := "todo:decision@" + askedAt.UTC().Format(time.RFC3339Nano)
				askRaw, _ := json.Marshal(map[string]any{
					"conclusion":    true,
					"outcome":       "decide",
					"asked_at":      askedAt,
					"accepted_at":   decisions[0].CreatedAt,
					"reason":        decisions[0].Question,
					"recommend":     "Continue",
					"chosen":        "Stop work",
					"option_taken":  true,
					"text_delivery": tc.textDelivery,
					"answer_receipt": map[string]any{
						"decision_asked_at": askedAt,
						"choice":            "Stop work",
						"answer":            "Stop work",
						"source_message":    askID,
						"delivery":          tc.delivery,
					},
				})
				d, items, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, "dec_stop", "todo:decision@", time.RFC3339Nano)
				if err != nil {
					t.Fatalf("settled %s card answer rejected: %v", tc.textDelivery, err)
				}
				if d.ID != "dec_stop" || len(items["todo_parent"]) != 1 {
					t.Fatalf("unexpected result: d=%+v items=%+v", d, items)
				}
			})
		}
	})

	t.Run("rfc3339_offset_and_fractional_equivalence", func(t *testing.T) {
		cur, childSup, decisions, askRaw, sources, askedAt := testDirectCancelFixture(t)
		loc := time.FixedZone("UTC+8", 8*3600)
		offsetReceipt := "todo:decision@" + askedAt.In(loc).Format(time.RFC3339Nano)
		decisions[0].SourceMessage = offsetReceipt
		askRaw, _ = json.Marshal(map[string]any{
			"conclusion":  true,
			"outcome":     "decide",
			"asked_at":    askedAt.In(loc),
			"accepted_at": decisions[0].CreatedAt,
			"reason":      decisions[0].Question,
			"recommend":   "Stop work",
		})
		d, items, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, "dec_stop", "todo:decision@", time.RFC3339Nano)
		if err != nil {
			t.Fatalf("equivalent RFC3339 receipt rejected: %v", err)
		}
		if d.ID != "dec_stop" || len(items["todo_parent"]) != 1 {
			t.Fatalf("unexpected result: d=%+v items=%+v", d, items)
		}
	})

	t.Run("multi_parent_and_multi_item_and_agent_backed_card", func(t *testing.T) {
		cur, childSup, decisions, askRaw, sources, askedAt := testDirectCancelFixture(t)
		decisions[0].SourceMachine = "host-1"
		decisions[0].SourceSession = "sess-1"
		p2Raw, _ := json.Marshal(map[string]any{
			"version":   1,
			"confirmed": 1,
			"items": []map[string]any{
				{
					"id":          "other",
					"summary":     "Unrelated",
					"next":        "Other work",
					"reported_at": askedAt.Add(-time.Second),
					"disposition": map[string]any{"id": "other", "follow_up_todo_id": "todo_other"},
				},
				{
					"id":          "split_a",
					"summary":     "Split A",
					"next":        "Inspect A",
					"reported_at": askedAt.Add(-time.Second),
					"disposition": map[string]any{"id": "split_a", "follow_up_todo_ids": []string{"todo_other", cur.ID}},
				},
				{
					"id":          "split_b",
					"summary":     "Split B",
					"next":        "Inspect B",
					"reported_at": askedAt.Add(-time.Second),
					"disposition": map[string]any{"id": "split_b", "follow_up_todo_id": cur.ID},
				},
			},
		})
		sources = append(sources, db.TodoSupervisionRow{
			TodoID:                "todo_parent_2",
			Supervisor:            "conv_parent_2",
			InvestigationFindings: p2Raw,
		})
		d, items, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, "dec_stop", "todo:decision@", time.RFC3339Nano)
		if err != nil {
			t.Fatalf("multi-parent recovery failed: %v", err)
		}
		if d.ID != "dec_stop" || len(items) != 2 || len(items["todo_parent_2"]) != 2 || items["todo_parent_2"][0] != 1 || items["todo_parent_2"][1] != 2 {
			t.Fatalf("unexpected item mapping: %+v", items)
		}
	})

	t.Run("already_cancelled_backfill_and_matching_replay", func(t *testing.T) {
		cur, childSup, decisions, askRaw, sources, _ := testDirectCancelFixture(t)
		doneAt := decisions[0].CreatedAt.Add(time.Second)
		cur.DoneAt = &doneAt
		cur.DoneBy = db.DoneByCancelled
		if _, _, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, "dec_stop", "todo:decision@", time.RFC3339Nano); err != nil {
			t.Fatalf("backfill after prior cancel failed: %v", err)
		}
		// Matching active abandonment snapshot also allows idempotent replay / delete.
		invRaw, _ := json.Marshal(map[string]any{
			"version": 1, "confirmed": 1,
			"items": []map[string]any{{
				"id":          "finding_1",
				"reported_at": cur.CreatedAt.Add(time.Second),
				"disposition": map[string]any{"id": "finding_1", "follow_up_todo_id": cur.ID},
				"owner_abandoned_follow_ups": map[string]any{
					cur.ID: decisions[0],
				},
			}},
		})
		sources[0].InvestigationFindings = invRaw
		if _, _, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, "dec_stop", "todo:decision@", time.RFC3339Nano); err != nil {
			t.Fatalf("idempotent matching replay failed: %v", err)
		}
	})
}

func TestVerifyDirectOwnerCancelRecoveryFailClosed(t *testing.T) {
	cases := []string{
		"empty_decision_id",
		"open_concern",
		"closed_concern",
		"already_completed_review",
		"already_completed_manual",
		"no_sources",
		"empty_ask",
		"unanswered_ask",
		"non_decide_ask",
		"by_default_ask",
		"by_assistant_ask",
		"by_supervisor_ask",
		"superseded_ask",
		"owner_response_ask",
		"text_delivery_without_chosen",
		"handled_agent_reply_ask",
		"legacy_owner_priority_park",
		"reopened_after_ask",
		"reopened_after_decision",
		"agent_decision",
		"manual_decision",
		"manual_inline_answer",
		"thread_decision",
		"partial_agent_provenance",
		"wrong_todo_decision",
		"superseded_decision",
		"older_ask_round_replay",
		"newer_owner_decision_exists",
		"choice_mismatch",
		"question_mismatch",
		"receipt_choice_mismatch",
		"receipt_round_mismatch",
		"decision_before_finding_report",
		"already_cancelled_different_existing_snapshot",
		"self_referential_source",
	}

	for _, tc := range cases {
		t.Run(tc, func(t *testing.T) {
			cur, childSup, decisions, askRaw, sources, askedAt := testDirectCancelFixture(t)
			decID := "dec_stop"
			wantErr := db.ErrTodoStateConflict

			switch tc {
			case "empty_decision_id":
				decID = "   "
			case "open_concern":
				cur.Kind = db.KindConcern
				wantErr = db.ErrConcernUnreported
			case "closed_concern":
				cur.Kind = db.KindConcern
				done := askedAt.Add(time.Minute)
				cur.DoneAt, cur.DoneBy = &done, db.DoneByReported
			case "already_completed_review":
				done := askedAt.Add(time.Minute)
				cur.DoneAt, cur.DoneBy = &done, db.DoneByReview
			case "already_completed_manual":
				done := askedAt.Add(time.Minute)
				cur.DoneAt, cur.DoneBy = &done, ""
			case "no_sources":
				sources = nil
			case "empty_ask":
				askRaw = nil
			case "unanswered_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "reason": decisions[0].Question, "chosen": "Stop work"})
			case "non_decide_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "done", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "reason": decisions[0].Question, "chosen": "Stop work"})
			case "by_default_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "by_default": true, "reason": decisions[0].Question, "chosen": "Stop work"})
			case "by_assistant_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "by_assistant": true, "reason": decisions[0].Question, "chosen": "Stop work"})
			case "by_supervisor_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "by_supervisor": true, "reason": decisions[0].Question, "chosen": "Stop work"})
			case "superseded_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "superseded": true, "reason": decisions[0].Question, "chosen": "Stop work"})
			case "owner_response_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "response": "decide_yourself", "reason": decisions[0].Question, "chosen": "Stop work"})
			case "text_delivery_without_chosen":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "text_delivery": "agent", "reason": decisions[0].Question, "recommend": "Stop work"})
			case "handled_agent_reply_ask":
				askRaw, _ = json.Marshal(map[string]any{"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt, "agent_reply": map[string]any{"handled": true}, "reason": decisions[0].Question, "chosen": "Stop work"})
			case "legacy_owner_priority_park":
				childSup.Reviews = json.RawMessage(`[{"verdict":"parked","waiting_on":"owner_priority"}]`)
			case "reopened_after_ask":
				reopened := askedAt.Add(time.Second)
				cur.ReopenedAt = &reopened
			case "reopened_after_decision":
				reopened := decisions[0].CreatedAt.Add(time.Second)
				cur.ReopenedAt = &reopened
			case "agent_decision":
				decisions[0].Source = db.DecisionAgent
			case "manual_decision":
				decisions[0].Source = db.DecisionManual
				decisions[0].SourceMessage = ""
				decisions[0].AskID = ""
			case "manual_inline_answer":
				decisions[0].Source = db.DecisionManual
				decisions[0].SourceMessage = "inline-answer:chat"
			case "thread_decision":
				decisions[0].Source = db.DecisionThread
			case "partial_agent_provenance":
				decisions[0].SourceSession = "only-session"
			case "wrong_todo_decision":
				decisions[0].TodoID = "todo_other"
			case "superseded_decision":
				decisions[0].SupersededBy = "dec_next"
			case "older_ask_round_replay":
				laterAsk := askedAt.Add(time.Minute)
				askRaw, _ = json.Marshal(map[string]any{
					"conclusion": true, "outcome": "decide", "asked_at": laterAsk,
					"accepted_at": laterAsk.Add(time.Second), "reason": decisions[0].Question, "chosen": "Stop work",
				})
			case "newer_owner_decision_exists":
				decisions = append(decisions, db.TodoDecisionRow{
					ID: "dec_later", TodoID: cur.ID, Question: "Continue?", Choice: "Continue",
					Source: db.DecisionManual, CreatedAt: decisions[0].CreatedAt.Add(time.Second),
				})
			case "choice_mismatch":
				decisions[0].Choice = "Continue"
			case "question_mismatch":
				decisions[0].Question = "Different question?"
			case "receipt_choice_mismatch":
				askRaw, _ = json.Marshal(map[string]any{
					"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt,
					"reason": decisions[0].Question, "chosen": "Stop work",
					"answer_receipt": map[string]any{"decision_asked_at": askedAt, "choice": "Continue"},
				})
			case "receipt_round_mismatch":
				askRaw, _ = json.Marshal(map[string]any{
					"conclusion": true, "outcome": "decide", "asked_at": askedAt, "accepted_at": decisions[0].CreatedAt,
					"reason": decisions[0].Question, "chosen": "Stop work",
					"answer_receipt": map[string]any{"decision_asked_at": askedAt.Add(time.Second), "choice": "Stop work"},
				})
			case "decision_before_finding_report":
				p2Raw, _ := json.Marshal(map[string]any{
					"version": 1, "confirmed": 1,
					"items": []map[string]any{{
						"id":          "finding_2",
						"reported_at": decisions[0].CreatedAt.Add(time.Second),
						"disposition": map[string]any{"id": "finding_2", "follow_up_todo_id": cur.ID},
					}},
				})
				sources = append(sources, db.TodoSupervisionRow{TodoID: "todo_parent_2", InvestigationFindings: p2Raw})
			case "already_cancelled_different_existing_snapshot":
				done := decisions[0].CreatedAt.Add(time.Second)
				cur.DoneAt, cur.DoneBy = &done, db.DoneByCancelled
				other := decisions[0]
				other.ID = "dec_other"
				invRaw, _ := json.Marshal(map[string]any{
					"version": 1, "confirmed": 1,
					"items": []map[string]any{{
						"id":                         "finding_1",
						"reported_at":                cur.CreatedAt.Add(time.Second),
						"disposition":                map[string]any{"id": "finding_1", "follow_up_todo_id": cur.ID},
						"owner_abandoned_follow_ups": map[string]any{cur.ID: other},
					}},
				})
				sources[0].InvestigationFindings = invRaw
			case "self_referential_source":
				sources[0].TodoID = cur.ID
			}

			_, _, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, decID, "todo:decision@", time.RFC3339Nano)
			if !errors.Is(err, wantErr) {
				t.Fatalf("%s: got err=%v, want %v", tc, err, wantErr)
			}
		})
	}
}

func TestVerifyDirectOwnerCancelRecoveryConcurrentRace(t *testing.T) {
	cur, childSup, decisions, askRaw, sources, _ := testDirectCancelFixture(t)
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			id := "dec_stop"
			if idx%2 == 1 {
				id = "dec_forged"
			}
			d, items, err := taskapp.VerifyDirectOwnerCancelRecovery(cur, childSup, decisions, askRaw, sources, id, "todo:decision@", time.RFC3339Nano)
			if idx%2 == 0 {
				if err != nil || d.ID != "dec_stop" || len(items["todo_parent"]) != 1 {
					t.Errorf("valid concurrent verify failed: d=%+v items=%+v err=%v", d, items, err)
				}
			} else if !errors.Is(err, db.ErrTodoStateConflict) {
				t.Errorf("forged concurrent verify returned %v, want state conflict", err)
			}
		}(i)
	}
	wg.Wait()
}
