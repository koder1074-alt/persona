package startdefaults_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/startdefaults"
)

func policyOf(t *testing.T, raw string) startdefaults.Policy {
	t.Helper()
	p, named, err := startdefaults.ReadPolicy(json.RawMessage(raw))
	if err != nil || !named {
		t.Fatal(named, err)
	}
	return p
}

// The goal is decided by the first fitting rule that names one, whichever rule supplies the rest: an earlier fitting
// rule silent on the goal keeps its effort and presets, and a later goal "off" (or done_when) still applies.
func TestFitTakesTheGoalFromTheFirstFittingRuleThatNamesIt(t *testing.T) {
	p := policyOf(t, `{"by":"owner","rules":[
		{"when":{"readonly":true},"then":{"goal":"done_when"}},
		{"when":{"role":"worker"},"then":{"effort":"max","presets":[{"name":"deep","priority":2,"weight":3}]}},
		{"when":{},"then":{"goal":"off","effort":"low"}}]}`)
	start, ok := p.Fit("", "worker", false, "", "", "")
	if !ok || start.Author() != "owner" || start.Rule() != 1 || start.Effort() != "max" || start.Goal() != startdefaults.GoalOff {
		t.Fatalf("writable worker: %+v %v", start, ok)
	}
	start.Presets(func(name string, priority, weight int) {
		if name != "deep" || priority != 2 || weight != 3 {
			t.Fatalf("preset %s %d %d", name, priority, weight)
		}
	})
	if when, _ := json.Marshal(start.AppliesWhen()); string(when) != `{"role":"worker"}` {
		t.Fatalf("applies_when: %s", when)
	}
	if start, ok := p.Fit("", "worker", true, "", "", ""); !ok || start.Rule() != 0 || start.Goal() != startdefaults.GoalFromDoneWhen || start.Effort() != "" {
		t.Fatalf("read-only worker: %+v %v", start, ok)
	}
	if start, ok := policyOf(t, `{"rules":[{"when":{"role":"leader"},"then":{"effort":"max"}}]}`).Fit("", "worker", false, "", "", ""); ok {
		t.Fatalf("no rule fits: %+v", start)
	}
}

func TestStoredStartDefaults(t *testing.T) {
	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	// A stored policy skips a member it does not know; a request that names one is refused.
	const known, unknown = `{"rules":[{"when":{},"then":{"effort":"max"}}],"expires_at":"2026-07-01T12:00:00Z","by":"kit"`, `,"later":1}`
	var s startdefaults.Settings
	if err := json.Unmarshal([]byte(`{"start_defaults":`+known+unknown+`}`), &s); err != nil {
		t.Fatal(err)
	}
	if _, _, err := startdefaults.ReadPolicy(json.RawMessage(known + unknown)); err == nil {
		t.Fatal("a request with an unknown member was accepted")
	}
	if p := s.InForce(now.Add(-time.Second)); p.Empty() || p.Author() != "kit" || !s.InForce(now).Empty() {
		t.Fatal("the policy holds until its expiry, not at it")
	}
	s.Apply(startdefaults.Settings{}) // a request that does not name the policy
	if s.InForce(time.Time{}).Empty() {
		t.Fatal("a request without the policy cleared it")
	}
	var request startdefaults.Settings
	if err := json.Unmarshal([]byte(`{"start_defaults":{"rules":[{"then":{"plan_first":true}}],"by":"someone"}}`), &request); err != nil {
		t.Fatal(err)
	}
	if s.Apply(request); s.InForce(now).Author() != startdefaults.Owner {
		t.Fatal("the author came from the request body")
	}
	s.Save(startdefaults.NoPolicy())
	if out, _ := json.Marshal(s); string(out) != `{}` {
		t.Fatalf("empty rules did not clear the policy: %s", out)
	}
	if out, _ := json.Marshal(s.InForce(now)); string(out) != `{"rules":[]}` {
		t.Fatalf("no policy reads as %s", out)
	}
}

func TestTaskTypesMatchFitAndStrictPolicyCheck(t *testing.T) {
	p := policyOf(t, `{"rules":[
		{"applies_when":{"task_types":["architecture","complex_plan"]},"then":{"effort":"max"}},
		{"applies_when":{"task_types":["review"],"role":"leader"},"then":{"effort":"high"}},
		{"applies_when":{},"then":{"effort":"low"}}]}`)
	for _, tc := range []struct {
		taskType, role, effort string
		index                  int
	}{
		{"architecture", "worker", "max", 0},
		{"complex_plan", "worker", "max", 0},
		{"review", "leader", "high", 1},
		{"review", "worker", "low", 2},
		{"development", "worker", "low", 2},
		{"unknown", "worker", "low", 2},
		{"", "worker", "low", 2},
	} {
		start, ok := p.Fit("", tc.role, false, "", "", tc.taskType)
		if !ok || start.Effort() != tc.effort || start.Rule() != tc.index {
			t.Errorf("Fit(%q, %q) = effort %q rule %d ok %v, want %q rule %d", tc.taskType, tc.role, start.Effort(), start.Rule(), ok, tc.effort, tc.index)
		}
	}
	for _, raw := range []string{
		`{"rules":[{"applies_when":{"task_types":["deploy"]},"then":{"effort":"max"}}]}`,
		`{"rules":[{"applies_when":{"task_types":["review","review"]},"then":{"effort":"max"}}]}`,
	} {
		if _, _, err := startdefaults.ReadPolicy(json.RawMessage(raw)); err != nil {
			t.Fatalf("decode must leave semantic validation to Check: %v", err)
		}
		if own, nested := accept(t, raw); own == nil || nested == nil {
			t.Errorf("invalid task_types accepted: own=%v nested=%v", own, nested)
		}
	}
	all := `{"rules":[{"applies_when":{"task_types":["architecture","complex_plan","plan","research","development","frontend","review","visual","diagnose","unknown"]},"then":{"effort":"max"}}]}`
	if own, nested := accept(t, all); own != nil || nested != nil {
		t.Fatalf("all legal task types rejected: %v %v", own, nested)
	}
}

var classes = []string{"main", "leader", "background_supervisor", "scheduled", "other"}

// accept reads a policy both ways one arrives, on its own route and inside the settings, and checks it as the owner's.
func accept(t *testing.T, raw string) (own, nested error) {
	t.Helper()
	p, _, own := startdefaults.ReadPolicy(json.RawMessage(raw))
	if own == nil {
		own = p.Check(classes, true, time.Time{})
	}
	var s startdefaults.Settings
	if nested = json.Unmarshal([]byte(`{"start_defaults":`+raw+`}`), &s); nested == nil {
		nested = s.Check(classes, time.Time{})
	}
	return own, nested
}

// A body that names both generations of a field is accepted when they agree (that is what a read answers) and
// refused when they disagree; a misspelt field is still refused everywhere, aliases included.
func TestAliasConflictsAndUnknownFields(t *testing.T) {
	for _, c := range []struct {
		name, policy string
		ok           bool
	}{
		{"both matches agree", `{"rules":[{"when":{"role":"worker"},"applies_when":{"role":"worker"},"then":{"effort":"max"}}]}`, true},
		{"both matches disagree", `{"rules":[{"when":{"role":"worker"},"applies_when":{"role":"leader"},"then":{"effort":"max"}}]}`, false},
		{"both lists agree", `{"rules":[{"when":{},"then":{"presets":[{"name":"deep"}],"candidates":[{"name":"deep"}]}}]}`, true},
		{"both lists disagree", `{"rules":[{"when":{},"then":{"presets":[{"name":"deep"}],"candidates":[{"name":"quick"}]}}]}`, false},
		{"misspelt applies_when", `{"rules":[{"applies_whenx":{},"then":{"effort":"max"}}]}`, false},
		{"misspelt candidates", `{"rules":[{"when":{},"then":{"candidatez":[{"name":"deep"}]}}]}`, false},
		{"unknown match field", `{"rules":[{"applies_when":{"rol":"worker"},"then":{"effort":"max"}}]}`, false},
		// An explicit null is present on the wire and must not slip past the conflict check the way a decoded nil
		// pointer would (#11719 review): a null beside a real value is a disagreement.
		{"null match beside a real match", `{"rules":[{"when":null,"applies_when":{"role":"leader"},"then":{"effort":"max"}}]}`, false},
		{"real match beside a null match", `{"rules":[{"when":{"role":"worker"},"applies_when":null,"then":{"effort":"max"}}]}`, false},
		{"null match beside an empty match", `{"rules":[{"when":null,"applies_when":{},"then":{"effort":"max"}}]}`, false},
		{"empty match beside a null match", `{"rules":[{"when":{},"applies_when":null,"then":{"effort":"max"}}]}`, false},
		{"null match beside null fields", `{"rules":[{"when":null,"applies_when":{"role":null},"then":{"effort":"max"}}]}`, false},
		{"null list beside a real list", `{"rules":[{"when":{},"then":{"presets":null,"candidates":[{"name":"deep"}]}}]}`, false},
		{"real list beside a null list", `{"rules":[{"when":{},"then":{"presets":[{"name":"deep"}],"candidates":null}}]}`, false},
		{"null list beside an empty list", `{"rules":[{"when":{},"then":{"presets":null,"candidates":[],"effort":"max"}}]}`, false},
		{"empty list beside a null list", `{"rules":[{"when":{},"then":{"presets":[],"candidates":null,"effort":"max"}}]}`, false},
		{"padded aliases still disagree", `{"rules":[{"when":{},"then":{"presets":[{"name":" deep "}],"candidates":[{"name":"deep"}]}}]}`, false},
		{"both matches null", `{"rules":[{"when":null,"applies_when":null,"then":{"effort":"max"}}]}`, true},
		{"both lists null", `{"rules":[{"when":{},"then":{"presets":null,"candidates":null,"effort":"max"}}]}`, true},
		{"directions alias conflict", `{"rules":[{"when":{"directions":["d1"]},"applies_when":{"directions":["d2"]},"then":{"effort":"max"}}]}`, false},
		{"directions and projects aliases agree", `{"rules":[{"when":{"directions":["d1"],"projects":["p1"]},"applies_when":{"directions":["d1"],"projects":["p1"]},"then":{"effort":"max"}}]}`, true},
	} {
		if own, nested := accept(t, c.policy); (own == nil) != c.ok || (nested == nil) != c.ok {
			t.Errorf("%s: on its own %v, nested %v", c.name, own, nested)
		}
	}
	// Both aliases with equal values keep their content.
	both := policyOf(t, `{"rules":[{"when":{"role":"worker"},"applies_when":{"role":"worker"},"then":{"effort":"max"}}]}`)
	if _, ok := both.Fit("", "leader", false, "", "", ""); ok {
		t.Error("the rule now matches leaders too")
	}
	if _, ok := both.Fit("", "worker", false, "", "", ""); !ok {
		t.Error("naming both aliases lost the match")
	}
}

// applies_when.supervisor is normalized to its distinct classes, so an accepted policy's dual-name read always fits the
// write limit: a repeated class is stored once, an unknown class is still refused, and the policy round-trips.
func TestSupervisorClassesAreStoredOnce(t *testing.T) {
	for given, stored := range map[string]string{
		`["main","main"]`: `["main"]`,
		`["main"` + strings.Repeat(`,"main"`, 100) + `]`:                       `["main"]`,
		`["main","leader","main","background_supervisor","scheduled","other"]`: `["main","leader","background_supervisor","scheduled","other"]`,
	} {
		raw := `{"rules":[{"applies_when":{"supervisor":` + given + `},"then":{"effort":"max"}}]}`
		if own, nested := accept(t, raw); own != nil || nested != nil {
			t.Fatalf("%.60s was refused: %v, %v", given, own, nested)
		}
		read, err := json.Marshal(policyOf(t, raw))
		if err != nil || strings.Count(string(read), `"supervisor":`+stored) != 2 || len(read) >= startdefaults.BodyLimit {
			t.Fatalf("%.60s reads as %s (%v)", given, read, err)
		}
		if own, nested := accept(t, string(read)); own != nil || nested != nil {
			t.Fatalf("the read of %.60s does not write back: %v, %v", given, own, nested)
		}
	}
	if own, nested := accept(t, `{"rules":[{"applies_when":{"supervisor":["owner"]},"then":{"effort":"max"}}]}`); own == nil || nested == nil {
		t.Fatal("an unknown supervisor class was accepted")
	}
}

// Candidate names are canonical on every decode path. In particular, unbounded outer whitespace cannot be accepted once
// and then duplicated under presets and candidates until the unchanged read no longer fits the write limit.
func TestCandidateNamesAreCanonicalOnEveryDecode(t *testing.T) {
	padded := strings.Repeat(" ", 140*1024) + `deep \n\t`
	for name, raw := range map[string]string{
		"converged": `{"rules":[{"applies_when":{},"then":{"candidates":[{"name":"` + padded + `"}]}}]}`,
		"legacy":    `{"by":"owner","rules":[{"when":{"role":"worker","readonly":false},"then":{"presets":[{"name":"` + padded + `","weight":2}],"ultracode":false}}]}`,
	} {
		if own, nested := accept(t, raw); own != nil || nested != nil {
			t.Fatalf("%s was refused: %v, %v", name, own, nested)
		}
		var saved startdefaults.Settings
		if err := json.Unmarshal([]byte(`{"start_defaults":`+raw+`}`), &saved); err != nil {
			t.Fatal(err)
		}
		for path, p := range map[string]startdefaults.Policy{"on its own": policyOf(t, raw), "stored": saved.InForce(time.Time{})} {
			read, err := json.Marshal(p)
			if err != nil || len(read) >= startdefaults.BodyLimit || strings.Count(string(read), `"name":"deep"`) != 2 {
				t.Fatalf("%s %s reads as %.300s (%v)", name, path, read, err)
			}
			if own, nested := accept(t, string(read)); own != nil || nested != nil {
				t.Fatalf("the read of %s does not write back: %v, %v", name, own, nested)
			}
			for _, want := range []string{`"applies_when":{"role":"worker","readonly":false}`, `"ultracode":false`, `"weight":2`} {
				if name == "legacy" && !strings.Contains(string(read), want) {
					t.Fatalf("legacy fields changed: %s lacks %s", read, want)
				}
			}
		}
	}
}
