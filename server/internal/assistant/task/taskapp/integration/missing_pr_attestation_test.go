package integration_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant"
	"github.com/nwverse/persona/server/internal/assistantwire"
)

func setupMissingPRAttestationTask(t *testing.T, mode string) (*assistant.Service, *staleAcceptHub, string, string) {
	t.Helper()
	s, hub, todoID, sid := setupSupervisedStaleEnv(t, `{"verdict":"done","reason":"verified externally"}`)
	if _, err := runToolOn(t, s, "server", "main0001", "task_scope", map[string]any{
		"todo_id":         todoID,
		"change":          "Set explicit completion mode for code delivery",
		"why":             "Track PR and external deployment verification",
		"done_when":       []string{"Submit PR and verify rollout"},
		"completion_mode": mode,
	}); err != nil {
		t.Fatalf("task_scope(%s): %v", mode, err)
	}
	s.TurnStarted(t.Context(), assistant.SessionRef{MachineID: "box", SessionID: sid})
	runDoneCheck(t, s, todoID)
	return s, hub, todoID, sid
}

func missingPRChecks() []map[string]any {
	return []map[string]any{{"criterion": "Submit PR and verify rollout", "met": true, "evidence": "verified externally"}}
}

func raiseAcceptanceAttestationCard(t *testing.T, s *assistant.Service, todoID, attestLabel string) string {
	t.Helper()
	if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
		"todo_id":         todoID,
		"verdict":         "needs_user",
		"why_owner":       "acceptance",
		"prior_decision":  "none",
		"new_context":     "External rollout completed without a pull request",
		"headline":        "Confirm rollout and close",
		"recommend":       attestLabel,
		"cost_of_waiting": "Task stays open until confirmed",
		"options": []map[string]any{
			{"label": attestLabel, "leads_to": "Confirm delivery and close task", "attests_delivery": true},
			{"label": "暂不结案，继续观察", "leads_to": "Keep task open for further observation"},
		},
	}); err != nil {
		t.Fatalf("task_review needs_user: %v", err)
	}
	got := readStaleTodo(t, s, todoID)
	if got.Supervision == nil || len(got.Supervision.Reviews) == 0 {
		t.Fatalf("expected acceptance review record: %+v", got.Supervision)
	}
	return got.Supervision.Reviews[len(got.Supervision.Reviews)-1].At
}

func pressAcceptanceCard(t *testing.T, s *assistant.Service, todoID, askedAt, option, extHeader string) (int, []byte) {
	t.Helper()
	body, err := json.Marshal(map[string]any{"asked_at": askedAt, "option": option})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/tasks/"+todoID+"/accept", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(assistant.RoleHeader, "full")
	req.Header.Set(assistantwire.PersonHeader, "1")
	if extHeader != "" {
		req.Header.Set(assistant.ExtensionHeader, extHeader)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec.Code, rec.Body.Bytes()
}

func readPersistedOwnerAttestation(t *testing.T, s *assistant.Service, todoID string) *assistantwire.TodoOwnerAttestation {
	t.Helper()
	code, body := resumeHTTPJSON(t, s, http.MethodGet, "/api/v1/todos", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/todos = %d: %s", code, body)
	}
	var resp struct {
		Todos []struct {
			ID          string `json:"id"`
			Supervision *struct {
				Reviews []struct {
					Verdict          string `json:"verdict"`
					VerifiedDelivery *struct {
						OwnerAttestation *assistantwire.TodoOwnerAttestation `json:"owner_attestation"`
					} `json:"verified_delivery"`
				} `json:"reviews"`
			} `json:"supervision"`
		} `json:"todos"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("decode /api/v1/todos: %v", err)
	}
	for _, td := range resp.Todos {
		if td.ID != todoID || td.Supervision == nil {
			continue
		}
		for i := len(td.Supervision.Reviews) - 1; i >= 0; i-- {
			r := td.Supervision.Reviews[i]
			if r.Verdict == "accepted" && r.VerifiedDelivery != nil {
				return r.VerifiedDelivery.OwnerAttestation
			}
		}
	}
	return nil
}

// TestMissingPRVerifiedTaskLiftedByOwnerAttestationCard verifies that a task
// with an explicit PR-requiring completion mode (verified/landed) and zero
// delivery PR links is refused before owner confirmation, then accepted once
// the owner presses an attests_delivery=true acceptance card option, even
// without passing owner_delivery_decision_id.
func TestMissingPRVerifiedTaskLiftedByOwnerAttestationCard(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mode  string
		label string
	}{
		{name: "verified with chinese jiean label", mode: "verified", label: "确认已生效并结案"},
		{name: "landed with custom attests_delivery label", mode: "landed", label: "Confirm external rollout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, todoID, _ := setupMissingPRAttestationTask(t, tc.mode)

			// Without owner attestation, acceptance stays refused for missing PR.
			if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
				"todo_id": todoID, "verdict": "accepted", "note": "Attempt before attestation", "checks": missingPRChecks(),
			}); err == nil || !strings.Contains(err.Error(), "requires a delivery PR") {
				t.Fatalf("expected missing-PR refusal before attestation, got %v", err)
			}

			askedAt := raiseAcceptanceAttestationCard(t, s, todoID, tc.label)
			if code, body := pressAcceptanceCard(t, s, todoID, askedAt, tc.label, ""); code != http.StatusOK {
				t.Fatalf("owner card press failed: %d %s", code, body)
			}

			// Retrying acceptance without owner_delivery_decision_id now succeeds
			// via the snapshot-bound liftingAttestation and records the audit slot.
			if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
				"todo_id": todoID, "verdict": "accepted", "note": "Owner confirmed rollout", "checks": missingPRChecks(),
			}); err != nil {
				t.Fatalf("accepted review after owner attestation failed: %v", err)
			}
			got := readStaleTodo(t, s, todoID)
			if got.DoneAt == nil {
				t.Fatalf("attested task did not close: %+v", got)
			}
			att := readPersistedOwnerAttestation(t, s, todoID)
			if att == nil || att.OptionLabel != tc.label || att.CompletionMode != tc.mode {
				t.Fatalf("unexpected persisted OwnerAttestation: %+v", att)
			}
		})
	}
}

// TestMissingPRAttestationInvalidatedOnSnapshotChange verifies fail-closed
// behavior: if the delivery contract or gate changes after the owner pressed
// the attestation card, the stale snapshot no longer lifts the missing-PR gate.
func TestMissingPRAttestationInvalidatedOnSnapshotChange(t *testing.T) {
	t.Run("completion mode change invalidates attestation", func(t *testing.T) {
		s, _, todoID, _ := setupMissingPRAttestationTask(t, "landed")
		askedAt := raiseAcceptanceAttestationCard(t, s, todoID, "确认已生效并结案")
		if code, body := pressAcceptanceCard(t, s, todoID, askedAt, "确认已生效并结案", ""); code != http.StatusOK {
			t.Fatalf("owner card press failed: %d %s", code, body)
		}
		if _, err := runToolOn(t, s, "server", "main0001", "task_scope", map[string]any{
			"todo_id":         todoID,
			"change":          "Tighten milestone to verified",
			"why":             "Now requires live verification",
			"completion_mode": "verified",
		}); err != nil {
			t.Fatalf("task_scope(verified): %v", err)
		}
		if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
			"todo_id": todoID, "verdict": "accepted", "note": "Retry after mode drift", "checks": missingPRChecks(),
		}); err == nil || !strings.Contains(err.Error(), "requires a delivery PR") {
			t.Fatalf("mode change must invalidate missing-PR attestation, got %v", err)
		}
		if got := readStaleTodo(t, s, todoID); got.DoneAt != nil {
			t.Fatal("stale attestation closed task after completion_mode changed")
		}
	})

	t.Run("delivery gate tightening invalidates attestation", func(t *testing.T) {
		s, _, todoID, _ := setupMissingPRAttestationTask(t, "landed")
		askedAt := raiseAcceptanceAttestationCard(t, s, todoID, "确认已生效并结案")
		if code, body := pressAcceptanceCard(t, s, todoID, askedAt, "确认已生效并结案", ""); code != http.StatusOK {
			t.Fatalf("owner card press failed: %d %s", code, body)
		}
		if code, body := resumeHTTPJSON(t, s, http.MethodPut, "/api/v1/assistant", map[string]any{
			"machine_id":    "server",
			"main":          "main0001",
			"done_delay_ms": 1,
			"delivery_gate": "live",
		}); code != http.StatusOK {
			t.Fatalf("tighten delivery_gate = %d: %s", code, body)
		}
		if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
			"todo_id": todoID, "verdict": "accepted", "note": "Retry after gate tightened", "checks": missingPRChecks(),
		}); err == nil || !strings.Contains(err.Error(), "requires a delivery PR") {
			t.Fatalf("gate tightening must invalidate missing-PR attestation, got %v", err)
		}
		if got := readStaleTodo(t, s, todoID); got.DoneAt != nil {
			t.Fatal("stale attestation closed task after delivery_gate tightened")
		}
	})
}

// TestMissingPRAttestationInvalidatedAfterReopen verifies that a pre-reopen
// owner attestation cannot be reused to close a reopened task without a PR.
func TestMissingPRAttestationInvalidatedAfterReopen(t *testing.T) {
	s, _, todoID, sid := setupMissingPRAttestationTask(t, "verified")
	askedAt := raiseAcceptanceAttestationCard(t, s, todoID, "确认已生效并结案")
	if code, body := pressAcceptanceCard(t, s, todoID, askedAt, "确认已生效并结案", ""); code != http.StatusOK {
		t.Fatalf("owner card press failed: %d %s", code, body)
	}
	if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
		"todo_id": todoID, "verdict": "accepted", "note": "Initial close", "checks": missingPRChecks(),
	}); err != nil {
		t.Fatalf("initial attested close failed: %v", err)
	}

	// Wait for the wall clock to advance past AttestedAt without a fixed sleep.
	att := readPersistedOwnerAttestation(t, s, todoID)
	if att == nil {
		t.Fatal("expected initial persisted OwnerAttestation")
	}
	for !time.Now().UTC().After(att.AttestedAt) {
		runtime.Gosched()
	}
	if code, body := resumeHTTPJSON(t, s, http.MethodPatch, "/api/v1/todos/"+todoID, map[string]any{"done": false}); code != http.StatusOK {
		t.Fatalf("reopen todo = %d: %s", code, body)
	}
	s.TurnStarted(t.Context(), assistant.SessionRef{MachineID: "box", SessionID: sid})
	runDoneCheck(t, s, todoID)

	if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
		"todo_id": todoID, "verdict": "accepted", "note": "Reuse old attestation", "checks": missingPRChecks(),
	}); err == nil || !strings.Contains(err.Error(), "requires a delivery PR") {
		t.Fatalf("pre-reopen attestation must stay invalid after reopen, got %v", err)
	}
	if got := readStaleTodo(t, s, todoID); got.DoneAt != nil {
		t.Fatal("pre-reopen attestation closed reopened task")
	}
}

// TestMissingPRNonAttestationAndExtensionCardStayHard verifies that selecting a
// non-attestation option or answering via an untrusted extension header does
// not record a lifting attestation.
func TestMissingPRNonAttestationAndExtensionCardStayHard(t *testing.T) {
	t.Run("non-attestation option stays hard", func(t *testing.T) {
		s, _, todoID, _ := setupMissingPRAttestationTask(t, "verified")
		askedAt := raiseAcceptanceAttestationCard(t, s, todoID, "确认已生效并结案")
		if code, body := pressAcceptanceCard(t, s, todoID, askedAt, "暂不结案，继续观察", ""); code != http.StatusOK {
			t.Fatalf("owner card press failed: %d %s", code, body)
		}
		if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
			"todo_id": todoID, "verdict": "accepted", "note": "Close after defer option", "checks": missingPRChecks(),
		}); err == nil || !strings.Contains(err.Error(), "requires a delivery PR") {
			t.Fatalf("non-attestation option must keep missing-PR gate hard, got %v", err)
		}
	})

	t.Run("extension header press is not high-trust", func(t *testing.T) {
		s, _, todoID, _ := setupMissingPRAttestationTask(t, "verified")
		askedAt := raiseAcceptanceAttestationCard(t, s, todoID, "确认已生效并结案")
		if code, body := pressAcceptanceCard(t, s, todoID, askedAt, "确认已生效并结案", "ext-test"); code != http.StatusOK {
			t.Fatalf("extension card press failed: %d %s", code, body)
		}
		if _, err := runToolOn(t, s, "server", "main0001", "task_review", map[string]any{
			"todo_id": todoID, "verdict": "accepted", "note": "Close after extension press", "checks": missingPRChecks(),
		}); err == nil || !strings.Contains(err.Error(), "requires a delivery PR") {
			t.Fatalf("extension-origin press must not lift missing-PR gate, got %v", err)
		}
	})
}
