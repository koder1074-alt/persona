package cardpolicy_test

// Rapid independent-oracle tests for GateClass and SourceGateClass in
// gate_class.go (Refs #40625). The oracle encodes the documented precedence:
// a server-stamped valid override wins; ledger categories 1..6 are decision
// cards; ask_user source/decide kind/input ask_user tool are decision cards;
// category 7 and done/health_water kinds are subscribed; P0 and reply are
// urgent; everything else is silent. The source table is a hand-written
// literal oracle independent of CategoryTable and CardPolicy helper code.

import (
	"fmt"
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/cardpolicy"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"pgregory.net/rapid"
)

type rapidGateTruth struct {
	cat  int
	gate assistantwire.PushGateClass
}

func rapidGateTruthTable() map[string]rapidGateTruth {
	table := map[string]rapidGateTruth{}
	add := func(cat int, gate assistantwire.PushGateClass, sources ...string) {
		for _, src := range sources {
			if _, dup := table[src]; dup {
				panic("duplicate gate truth row: " + src)
			}
			table[src] = rapidGateTruth{cat: cat, gate: gate}
		}
	}
	add(6, assistantwire.PushGateDecision,
		"secret_form", "agent_secret_form", "health_tell_failed", "settings_in_person", "owner_in_person")
	add(2, assistantwire.PushGateDecision,
		"decision_owner_knows", "ask_escalated_owner_knows", "settings_owner_knows", "owner_knows", "owner_turn_question")
	add(3, assistantwire.PushGateDecision,
		"outbound_write", "plan_outward", "decision_outward", "ask_escalated_outward", "settings_outward")
	add(4, assistantwire.PushGateDecision,
		"plan_money", "settings_money", "owner_money", "spending_cap")
	add(5, assistantwire.PushGateDecision,
		"plan_irreversible", "decision_irreversible", "ask_escalated_irreversible", "settings_irreversible", "owner_irreversible")
	add(1, assistantwire.PushGateDecision,
		"leader_needs_user", "decision", "decision_direction", "ask_escalated", "ask_escalated_direction",
		"settings_direction", "owner_direction")
	add(7, assistantwire.PushGateSubscribed,
		"todo_remind", "health_water", "page_alert", "external_watch", "minutes_ready", "weekly_review",
		"terminal_cooldown", "launcher_terminal_review", "external_receipt", "day_recap", "brief_fallback", "node_update_failed",
		"agent_done", "agent_cards_to_owner", "notify_scheduled", "notify_owner_asked", "stale_todo_owner",
		"owner_accepted", "kb_outage", "lark_undelivered", "health_claim")
	add(0, assistantwire.PushGateSilent,
		"confirm_outbound", "plan_waiting", "agent_plan", "task_failed", "agent_permission", "agent_question",
		"agent_reply", "relay_refusal", "ask_held", "manager_question", "tool_permission",
		"tier1_fallback_tainted", "settings_change", "repository_add", "subscription_save", "device_control",
		"extension_approval", "park_watch_approval", "notify_user", "urgent_call", "decision_deadline",
		"schedule_failed", "schedule_skipped", "schedule_streak", "schedule_recovered", "schedule_limit_retry",
		"memory_merge", "capture_sorted", "kb_history", "untagged")
	// ask_user is category 0 but its source gate is a decision.
	add(0, assistantwire.PushGateDecision, "ask_user")
	return table
}

func rapidGateClassOracle(source string, category int, override assistantwire.PushGateClass, overrideValid bool,
	kind, level, toolName string) (assistantwire.PushGateClass, string) {
	switch {
	case overrideValid:
		return override, "override"
	case category >= 1 && category <= 6:
		return assistantwire.PushGateDecision, "category_decision"
	case source == "ask_user" || kind == assistantwire.NotifyDecide:
		return assistantwire.PushGateDecision, "source_or_decide_decision"
	case kind == assistantwire.NotifyInput && toolName == "ask_user":
		return assistantwire.PushGateDecision, "input_ask_user_decision"
	case category == 7 || kind == assistantwire.NotifyDone || kind == assistantwire.NotifyHealthWater:
		return assistantwire.PushGateSubscribed, "subscribed"
	case level == assistantwire.LevelP0 || kind == assistantwire.NotifyReply:
		return assistantwire.PushGateUrgent, "urgent"
	default:
		return assistantwire.PushGateSilent, "silent"
	}
}

func TestRapidGateClassPrecedenceTruthTable(t *testing.T) {
	truth := rapidGateTruthTable()
	if len(truth) != 83 {
		t.Fatalf("independent gate truth table has %d rows, want 83", len(truth))
	}
	if len(cardpolicy.CategoryTable) != len(truth) {
		t.Fatalf("CategoryTable has %d rows, independent oracle %d", len(cardpolicy.CategoryTable), len(truth))
	}
	for source, want := range truth {
		if got := cardpolicy.CategoryOf(source); got != want.cat {
			t.Fatalf("CategoryOf(%q) = %d, independent literal %d", source, got, want.cat)
		}
		if got := cardpolicy.SourceGateClass(source); got != want.gate {
			t.Fatalf("SourceGateClass(%q) = %q, independent literal %q", source, got, want.gate)
		}
		got, _ := rapidGateClassOracle(source, want.cat, "", false, "", "", "")
		if got != want.gate {
			t.Fatalf("oracle disagrees for %q: %q vs %q", source, got, want.gate)
		}
	}
	for source := range cardpolicy.CategoryTable {
		if _, ok := truth[source]; !ok {
			t.Fatalf("production CategoryTable row %q missing from independent truth table", source)
		}
	}
	// Mutated or unknown source names must drop to category 0 and silent.
	for _, source := range []string{
		"weekly_review_x", "WEEKLY_REVIEW", "weekly_review ", "agent_permission2", "ask_user_mutated",
		"", "unknown_source", "decision_irreversiblee",
	} {
		if got := cardpolicy.CategoryOf(source); got != 0 {
			t.Fatalf("mutated source %q category = %d, want 0", source, got)
		}
		if got, _ := rapidGateClassOracle(source, 0, "", false, "", "", ""); got != assistantwire.PushGateSilent {
			t.Fatalf("oracle for unknown source %q = %q, want silent", source, got)
		}
		if got := cardpolicy.SourceGateClass(source); got != assistantwire.PushGateSilent {
			t.Fatalf("SourceGateClass(%q) = %q, want silent", source, got)
		}
	}

	required := []string{
		"override", "category_decision", "source_or_decide_decision", "input_ask_user_decision",
		"subscribed", "urgent", "silent",
	}
	check := func(hits map[string]int, source string, category int, override assistantwire.PushGateClass, overrideValid bool,
		kind, level, toolName string) {
		t.Helper()
		got := cardpolicy.GateClass(source, category, override, overrideValid, kind, level, toolName)
		want, branch := rapidGateClassOracle(source, category, override, overrideValid, kind, level, toolName)
		if got == want {
			hits[branch]++
		} else {
			t.Fatalf("GateClass(%q, %d, %q, %v, %q, %q, %q) = %q, oracle %q (%s)",
				source, category, override, overrideValid, kind, level, toolName, got, want, branch)
		}
	}
	witnessHits := map[string]int{}
	// Deterministic witnesses cover every precedence branch, including the
	// override even when it contradicts the derived class.
	witness := []struct {
		source        string
		category      int
		override      assistantwire.PushGateClass
		overrideValid bool
		kind, level   string
		tool          string
	}{
		{"untagged", 0, assistantwire.PushGateUrgent, true, assistantwire.NotifyPush, assistantwire.LevelP1, ""},
		{"untagged", 0, assistantwire.PushGateSilent, true, assistantwire.NotifyDecide, assistantwire.LevelP0, ""},
		{"unknown", 1, "", false, assistantwire.NotifyPush, assistantwire.LevelP1, ""},
		{"unknown", 6, "", false, assistantwire.NotifyPush, assistantwire.LevelP1, ""},
		{"ask_user", 0, "", false, assistantwire.NotifyPush, assistantwire.LevelP1, ""},
		{"manager_question", 0, "", false, assistantwire.NotifyDecide, assistantwire.LevelP1, ""},
		{"tool_permission", 0, "", false, assistantwire.NotifyInput, assistantwire.LevelP1, "ask_user"},
		{"todo_remind", 7, "", false, assistantwire.NotifyPush, assistantwire.LevelP1, ""},
		{"agent_done", 0, "", false, assistantwire.NotifyDone, assistantwire.LevelP1, ""},
		{"health_water", 0, "", false, assistantwire.NotifyHealthWater, assistantwire.LevelP1, ""},
		{"notify_user", 0, "", false, assistantwire.NotifyPush, assistantwire.LevelP0, ""},
		{"agent_reply", 0, "", false, assistantwire.NotifyReply, assistantwire.LevelP1, ""},
		{"notify_user", 0, "", false, assistantwire.NotifyPush, assistantwire.LevelP1, ""},
		{"notify_user", 0, "future_gate", true, assistantwire.NotifyPush, assistantwire.LevelP1, ""},
	}
	for _, w := range witness {
		check(witnessHits, w.source, w.category, w.override, w.overrideValid, w.kind, w.level, w.tool)
	}
	// Exhaustive cross-product over small representative pools.
	kinds := []string{assistantwire.NotifyPush, assistantwire.NotifyDone, assistantwire.NotifyInput,
		assistantwire.NotifyReply, assistantwire.NotifyDecide, assistantwire.NotifyHealthWater, "", "unknown_kind"}
	levels := []string{"", assistantwire.LevelP0, assistantwire.LevelP1, assistantwire.LevelP2}
	tools := []string{"", "ask_user", "Bash"}
	sources := []string{"ask_user", "notify_user", "weekly_review", "tool_permission", "", "unknown"}
	cats := []int{-1, 0, 1, 3, 6, 7, 8}
	overrides := []assistantwire.PushGateClass{"", assistantwire.PushGateDecision, assistantwire.PushGateSubscribed,
		assistantwire.PushGateUrgent, assistantwire.PushGateSilent, "future_gate"}
	for _, source := range sources {
		for _, cat := range cats {
			for _, kind := range kinds {
				for _, level := range levels {
					for _, tool := range tools {
						check(witnessHits, source, cat, "", false, kind, level, tool)
					}
				}
			}
		}
	}
	for _, override := range overrides {
		for _, source := range sources {
			for _, cat := range []int{0, 1, 7} {
				for _, kind := range []string{assistantwire.NotifyPush, assistantwire.NotifyDecide} {
					check(witnessHits, source, cat, override, true, kind, assistantwire.LevelP0, "ask_user")
					check(witnessHits, source, cat, override, false, kind, assistantwire.LevelP0, "ask_user")
				}
			}
		}
	}
	rapidRequireWitnessHits(t, witnessHits, required)

	genHits := map[string]int{}
	pick := func(rt *rapid.T, label string, list []string) string {
		return list[rapid.IntRange(0, len(list)-1).Draw(rt, label)]
	}
	rapid.Check(t, func(rt *rapid.T) {
		samples := rapid.IntRange(40, 80).Draw(rt, "samples")
		for i := 0; i < samples; i++ {
			prefix := fmt.Sprintf("s%d_", i)
			source := pick(rt, prefix+"source", sources)
			cat := cats[rapid.IntRange(0, len(cats)-1).Draw(rt, prefix+"cat")]
			override := overrides[rapid.IntRange(0, len(overrides)-1).Draw(rt, prefix+"override")]
			overrideValid := rapid.Bool().Draw(rt, prefix+"override_valid")
			check(genHits, source, cat, override, overrideValid,
				pick(rt, prefix+"kind", kinds), pick(rt, prefix+"level", levels), pick(rt, prefix+"tool", tools))
		}
	})
	rapidRequireBranchHits(t, genHits, required)
}
