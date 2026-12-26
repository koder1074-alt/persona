package taskapp

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/db"
)

// ErrOwnerCancelRecovery reports that a direct App/HTTP owner-cancellation recovery request
// failed fail-closed verification of its explicit owner_cancel_decision_id or source bindings.
var ErrOwnerCancelRecovery = fmt.Errorf("%w: owner_cancel_decision_id requires a current owner card decision on this received investigation follow-up", db.ErrTodoStateConflict)

type directCancelAsk struct {
	Conclusion   bool      `json:"conclusion"`
	Outcome      string    `json:"outcome"`
	AskedAt      time.Time `json:"asked_at"`
	AcceptedAt   time.Time `json:"accepted_at"`
	ByDefault    bool      `json:"by_default"`
	ByAssistant  bool      `json:"by_assistant"`
	BySupervisor bool      `json:"by_supervisor"`
	Superseded   bool      `json:"superseded"`
	Reason       string    `json:"reason"`
	Recommend    string    `json:"recommend"`
	Chosen       string    `json:"chosen"`
	Response     string    `json:"response"`
	TextDelivery string    `json:"text_delivery"`
	AgentReply   *struct {
		Handled bool `json:"handled"`
	} `json:"agent_reply"`
	Answer *struct {
		DecisionAskedAt time.Time `json:"decision_asked_at"`
		Choice          string    `json:"choice"`
		Response        string    `json:"response"`
		SourceMessage   string    `json:"source_message"`
	} `json:"answer_receipt"`
}

type directCancelReviewTail struct {
	Verdict   string `json:"verdict"`
	WaitingOn string `json:"waiting_on"`
}

type directCancelSourceDoc struct {
	Items []struct {
		ID          string    `json:"id"`
		ReportedAt  time.Time `json:"reported_at"`
		Disposition struct {
			FollowUp  string   `json:"follow_up_todo_id"`
			FollowUps []string `json:"follow_up_todo_ids"`
		} `json:"disposition"`
		OwnerAbandonments   map[string]db.TodoDecisionRow `json:"owner_abandoned_follow_ups"`
		DeletedAbandonments map[string]string             `json:"deleted_abandoned_follow_ups"`
	} `json:"items"`
}

func hasLegacyOwnerPriorityPark(childSup *db.TodoSupervisionRow) bool {
	if childSup == nil || len(childSup.Reviews) == 0 {
		return false
	}
	var reviews []directCancelReviewTail
	if err := json.Unmarshal(childSup.Reviews, &reviews); err != nil || len(reviews) == 0 {
		return false
	}
	last := reviews[len(reviews)-1]
	return last.Verdict == "parked" && last.WaitingOn == "owner_priority"
}

func parseCardAskInstant(value, prefix, layout string) (time.Time, bool) {
	raw, ok := strings.CutPrefix(value, prefix)
	if !ok || raw == "" {
		return time.Time{}, false
	}
	ts, err := time.Parse(layout, raw)
	if err != nil {
		return time.Time{}, false
	}
	return ts, true
}

// OwnerCancelAskMatches reports whether an in-memory acceptance ask matches a manual owner decision.
func OwnerCancelAskMatches(conclusion bool, outcome string, askedAt, acceptedAt time.Time, byDefault, byAssistant, bySupervisor, superseded bool, chosen, response, textDelivery, recommend, reason string, stale bool, d db.TodoDecisionRow) bool {
	if chosen == "" && response == "" && textDelivery == "" {
		chosen = recommend
	}
	return conclusion && outcome == "decide" && !acceptedAt.IsZero() && !byDefault && !byAssistant && !bySupervisor && !superseded &&
		chosen == d.Choice && reason == d.Question && !d.CreatedAt.Before(askedAt.Truncate(time.Microsecond)) && !stale
}

// VerifyDirectOwnerCancelRecovery validates an explicit owner_cancel_decision_id for direct
// App/HTTP cancel, done-as-cancel, or delete recovery of a received investigation follow-up.
// It is pure and strictly fail-closed:
//   - never infers consent from titles, notes, updated_at, agent messages, or manual entries;
//   - requires a live, non-superseded, latest owner DecisionCard matching the current ask round
//     on the same follow-up after creation, reopen, ask time, and every finding's reported_at;
//   - verifies all source parents and preserves existing matching abandonment snapshots fail-closed.
func VerifyDirectOwnerCancelRecovery(
	cur db.TodoRow,
	childSup *db.TodoSupervisionRow,
	decisions []db.TodoDecisionRow,
	askRaw json.RawMessage,
	sources []db.TodoSupervisionRow,
	decisionID, askPrefix, timeLayout string,
) (db.TodoDecisionRow, map[string][]int, error) {
	decisionID = strings.TrimSpace(decisionID)
	if decisionID == "" {
		return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
	}
	if cur.Kind == db.KindConcern {
		if cur.DoneAt == nil {
			return db.TodoDecisionRow{}, nil, db.ErrConcernUnreported
		}
		return db.TodoDecisionRow{}, nil, db.ErrTodoStateConflict
	}
	if cur.DoneAt != nil && cur.StartError == "" && cur.DoneBy != db.DoneByCancelled {
		return db.TodoDecisionRow{}, nil, db.ErrTodoStateConflict
	}
	if len(sources) == 0 {
		return db.TodoDecisionRow{}, nil, fmt.Errorf("%w: not a received investigation follow-up", ErrOwnerCancelRecovery)
	}
	if len(askRaw) == 0 {
		return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
	}
	var ask directCancelAsk
	if err := json.Unmarshal(askRaw, &ask); err != nil {
		return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
	}
	if !ask.Conclusion || ask.Outcome != "decide" || ask.AskedAt.IsZero() || ask.AcceptedAt.IsZero() ||
		ask.ByDefault || ask.ByAssistant || ask.BySupervisor || ask.Superseded ||
		ask.Response != "" || (ask.AgentReply != nil && ask.AgentReply.Handled) || hasLegacyOwnerPriorityPark(childSup) {
		return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
	}
	if cur.ReopenedAt != nil && ask.AskedAt.Before(*cur.ReopenedAt) {
		return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
	}
	chosen := ask.Chosen
	if chosen == "" && ask.Response == "" && ask.TextDelivery == "" {
		chosen = ask.Recommend
	}
	if strings.TrimSpace(chosen) == "" {
		return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
	}
	if ask.Answer != nil {
		if ask.Answer.Response != "" {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
		if !ask.Answer.DecisionAskedAt.IsZero() && !ask.Answer.DecisionAskedAt.Equal(ask.AskedAt) {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
		if ask.Answer.Choice != "" && ask.Answer.Choice != chosen {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
	}
	var matched db.TodoDecisionRow
	found := false
	for _, d := range decisions {
		d.CreatedAt = d.CreatedAt.UTC()
		if d.ID != decisionID || d.TodoID != cur.ID {
			continue
		}
		if d.SupersededBy != "" || strings.TrimSpace(d.Choice) == "" || d.Source != db.DecisionCard {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
		if !OwnerCancellationCard(d, askPrefix, timeLayout) {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
		askRound, askOK := parseCardAskInstant(d.AskID, askPrefix, timeLayout)
		msgRound, msgOK := parseCardAskInstant(d.SourceMessage, askPrefix, timeLayout)
		if !askOK || !msgOK || !askRound.Equal(msgRound) || !askRound.Equal(ask.AskedAt) {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
		if ask.Answer != nil && ask.Answer.SourceMessage != "" {
			ansRound, ansOK := parseCardAskInstant(ask.Answer.SourceMessage, askPrefix, timeLayout)
			if !ansOK || !ansRound.Equal(ask.AskedAt) {
				return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
			}
		}
		if d.Choice != chosen || d.Question != ask.Reason {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
		if d.CreatedAt.Before(cur.CreatedAt.Truncate(time.Microsecond)) ||
			cur.ReopenedAt != nil && d.CreatedAt.Before(cur.ReopenedAt.Truncate(time.Microsecond)) ||
			d.CreatedAt.Before(ask.AskedAt.Truncate(time.Microsecond)) {
			return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
		}
		matched = d
		found = true
		break
	}
	if !found || LatestOwnerDecisionID(decisions) != matched.ID {
		return db.TodoDecisionRow{}, nil, ErrOwnerCancelRecovery
	}
	items := make(map[string][]int, len(sources))
	for _, src := range sources {
		if src.TodoID == "" || src.TodoID == cur.ID || len(src.InvestigationFindings) == 0 {
			return db.TodoDecisionRow{}, nil, db.ErrTodoSupervisionChanged
		}
		var doc directCancelSourceDoc
		if err := json.Unmarshal(src.InvestigationFindings, &doc); err != nil {
			return db.TodoDecisionRow{}, nil, db.ErrTodoSupervisionChanged
		}
		var indexes []int
		for i, item := range doc.Items {
			if item.Disposition.FollowUp != cur.ID && !slices.Contains(item.Disposition.FollowUps, cur.ID) {
				continue
			}
			if matched.CreatedAt.Before(item.ReportedAt.Truncate(time.Microsecond)) {
				return db.TodoDecisionRow{}, nil, fmt.Errorf("%w: the owner decision predates the received finding", ErrOwnerCancelRecovery)
			}
			if cur.DoneBy == db.DoneByCancelled {
				if existing := item.OwnerAbandonments[cur.ID]; existing.ID != "" {
					if existing.ID != matched.ID || !OwnerAbandonedDecisionActive(existing, decisions, item.ReportedAt, cur.ReopenedAt) {
						return db.TodoDecisionRow{}, nil, fmt.Errorf("%w: the recorded owner cancellation no longer matches this follow-up", ErrOwnerCancelRecovery)
					}
				}
			}
			if delID := item.DeletedAbandonments[cur.ID]; delID != "" && delID != matched.ID {
				return db.TodoDecisionRow{}, nil, fmt.Errorf("%w: the archived owner cancellation no longer matches this follow-up", ErrOwnerCancelRecovery)
			}
			indexes = append(indexes, i)
		}
		if len(indexes) == 0 {
			return db.TodoDecisionRow{}, nil, db.ErrTodoSupervisionChanged
		}
		items[src.TodoID] = indexes
	}
	return matched, items, nil
}
