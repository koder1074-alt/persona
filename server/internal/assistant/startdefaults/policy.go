package startdefaults

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/settingshape"
)

// Roles are the task roles a rule can name.
func Roles() []string { return []string{"worker", "leader"} }

// Owner is the author of a policy the owner wrote.
const Owner = "owner"

// Policy says what a task Agent starts with beyond what its caller named, by the kind of work. Its expiry is optional for
// the owner's own write; one an extension writes must expire within MaxExpiry. An expired policy is no policy.
type Policy struct{ v policyRow }

type policyRow struct {
	Rules     []rule     `json:"rules"`
	ExpiresAt *time.Time `json:"expires_at,omitempty"`
	// By is who wrote it: the extension's id, or "owner"; set by the manager from the request, never from its body.
	By string `json:"by,omitempty"`
}

// rule is one match and what a matching task starts with; the first rule that fits wins, except for the
// goal, which the first fitting rule naming one decides (Policy.Fit).
//
// The wire name of the match is applies_when; when is its pre-convergence alias (#11719). Both names are accepted on
// every decode — a stored policy, PUT /api/v1/assistant/start-defaults and the nested start_defaults of PUT
// /api/v1/assistant alike — and a body naming both is refused, never merged. Reads answer with both names carrying
// the same match, so a client of either generation round-trips the policy unchanged.
type rule struct {
	When match `json:"applies_when"`
	Then then  `json:"then"`
}

// UnmarshalJSON accepts when and applies_when (rule) with strict field checking of its own: the
// decoder's DisallowUnknownFields does not reach inside a custom unmarshaler. Presence is read from the raw bytes,
// so an explicit null counts as present and cannot slip past the conflict check the way a decoded nil pointer would.
func (r *rule) UnmarshalJSON(data []byte) error {
	var raw struct {
		When        json.RawMessage `json:"when"`
		AppliesWhen json.RawMessage `json:"applies_when"`
		Then        then            `json:"then"`
	}
	if err := StrictJSON(data, &raw); err != nil {
		return err
	}
	*r = rule{Then: raw.Then}
	switch hasWhen, hasApplies := len(raw.When) > 0, len(raw.AppliesWhen) > 0; {
	case hasWhen && hasApplies:
		if RawJSONNull(raw.When) != RawJSONNull(raw.AppliesWhen) {
			return i18n.ErrEnglish("assistant-start_defaults.alias_match_conflict")
		}
		var w, aw match
		if err := StrictJSON(raw.When, &w); err != nil {
			return err
		}
		if err := StrictJSON(raw.AppliesWhen, &aw); err != nil {
			return err
		}
		if !reflect.DeepEqual(w, aw) {
			return i18n.ErrEnglish("assistant-start_defaults.alias_match_conflict")
		}
		r.When = aw
	case hasApplies:
		if err := StrictJSON(raw.AppliesWhen, &r.When); err != nil {
			return err
		}
	case hasWhen:
		if err := StrictJSON(raw.When, &r.When); err != nil {
			return err
		}
	}
	return nil
}

// MarshalJSON answers both names (rule), the match under each.
func (r rule) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		When        match `json:"when"`
		AppliesWhen match `json:"applies_when"`
		Then        then  `json:"then"`
	}{r.When, r.When, r.Then})
}

// match selects tasks; every set field has to fit and an empty one matches anything.
type match struct {
	Supervisor []string `json:"supervisor,omitempty"`
	Role       string   `json:"role,omitempty"`
	Readonly   *bool    `json:"readonly,omitempty"`
	Directions []string `json:"directions,omitempty"`
	Projects   []string `json:"projects,omitempty"`
	TaskTypes  []string `json:"task_types,omitempty"`
}

// UnmarshalJSON validates the match strictly and normalizes supervisor to its distinct classes, first-seen order
// kept: the classes are a set, so a duplicate carries no meaning, and accepting rather than rejecting a repeated
// class while storing it once keeps every accepted policy's dual-name read inside the write body limit.
func (m *match) UnmarshalJSON(data []byte) error {
	type plain match
	var raw plain
	if err := StrictJSON(data, &raw); err != nil {
		return err
	}
	*m = match(raw)
	m.Supervisor = DistinctStrings(m.Supervisor)
	return nil
}

// then is what a matching task starts with; every field is opt-in.
//
// The candidate list's wire name is candidates; presets is its pre-convergence alias (#11719), accepted and answered
// the same way as when / applies_when (rule).
type then struct {
	Presets   []preset `json:"candidates,omitempty"`
	Effort    string   `json:"effort,omitempty"`
	Ultracode *bool    `json:"ultracode,omitempty"`
	AgyMode   string   `json:"agy_mode,omitempty"`
	Goal      string   `json:"goal,omitempty"`
	PlanFirst bool     `json:"plan_first,omitempty"`
}

// UnmarshalJSON accepts presets and candidates (then), strictly, and refuses a body naming both with
// different lists. Presence is read from the raw bytes (rule), so an explicit null cannot bypass it.
func (t *then) UnmarshalJSON(data []byte) error {
	var raw struct {
		Presets    json.RawMessage `json:"presets"`
		Candidates json.RawMessage `json:"candidates"`
		Effort     string          `json:"effort,omitempty"`
		Ultracode  *bool           `json:"ultracode,omitempty"`
		AgyMode    string          `json:"agy_mode,omitempty"`
		Goal       string          `json:"goal,omitempty"`
		PlanFirst  bool            `json:"plan_first,omitempty"`
	}
	if err := StrictJSON(data, &raw); err != nil {
		return err
	}
	*t = then{Effort: raw.Effort, Ultracode: raw.Ultracode, AgyMode: raw.AgyMode, Goal: raw.Goal, PlanFirst: raw.PlanFirst}
	switch hasPresets, hasCandidates := len(raw.Presets) > 0, len(raw.Candidates) > 0; {
	case hasPresets && hasCandidates:
		if RawJSONNull(raw.Presets) != RawJSONNull(raw.Candidates) {
			return i18n.ErrEnglish("assistant-start_defaults.alias_candidates_conflict")
		}
		var p, c []preset
		if err := StrictJSON(raw.Presets, &p); err != nil {
			return err
		}
		if err := StrictJSON(raw.Candidates, &c); err != nil {
			return err
		}
		if !reflect.DeepEqual(p, c) {
			return i18n.ErrEnglish("assistant-start_defaults.alias_candidates_conflict")
		}
		t.Presets = c
	case hasCandidates:
		if err := StrictJSON(raw.Candidates, &t.Presets); err != nil {
			return err
		}
	case hasPresets:
		if err := StrictJSON(raw.Presets, &t.Presets); err != nil {
			return err
		}
	}
	// Compare aliases before canonicalizing, so padded and unpadded aliases still disagree. Once one list is chosen,
	// store the same name validation and selection already use; unbounded outer whitespace cannot double on a read.
	for i := range t.Presets {
		t.Presets[i].Name = strings.TrimSpace(t.Presets[i].Name)
	}
	return nil
}

// MarshalJSON answers both names (then), the same candidate list under each.
func (t then) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Presets    []preset `json:"presets,omitempty"`
		Candidates []preset `json:"candidates,omitempty"`
		Effort     string   `json:"effort,omitempty"`
		Ultracode  *bool    `json:"ultracode,omitempty"`
		AgyMode    string   `json:"agy_mode,omitempty"`
		Goal       string   `json:"goal,omitempty"`
		PlanFirst  bool     `json:"plan_first,omitempty"`
	}{t.Presets, t.Presets, t.Effort, t.Ultracode, t.AgyMode, t.Goal, t.PlanFirst})
}

// preset is an Agent preset to try: Priority orders the usable ones (larger wins, 0 when omitted) and
// Weight is its share within that priority's group (0 counts as 1).
type preset struct {
	Name     string `json:"name"`
	Priority int    `json:"priority,omitempty"`
	Weight   int    `json:"weight,omitempty"`
}

// Check refuses a malformed policy. classes are the conversation classes a rule may name as the supervisor's;
// allowNoExpiry is true for the owner's own write.
func (p Policy) Check(classes []string, allowNoExpiry bool, now time.Time) error {
	if len(p.v.Rules) == 0 {
		return errors.New("start_defaults.rules must name at least one rule")
	}
	if len(p.v.Rules) > MaxRules {
		return fmt.Errorf("start_defaults.rules has %d entries; at most %d", len(p.v.Rules), MaxRules)
	}
	for i, r := range p.v.Rules {
		at := fmt.Sprintf("start_defaults.rules[%d]", i)
		hasThen := len(r.Then.Presets) > 0 || r.Then.Effort != "" || r.Then.Ultracode != nil || r.Then.AgyMode != "" || r.Then.Goal != "" || r.Then.PlanFirst
		if err := ValidateRuleFields(at, hasThen, r.When.Supervisor, classes, r.When.Role, Roles(),
			r.When.Directions, r.When.Projects, r.When.TaskTypes, r.Then.Effort, r.Then.AgyMode, r.Then.Goal, len(r.Then.Presets)); err != nil {
			return err
		}
		for j, pr := range r.Then.Presets {
			if err := ValidatePreset(at, j, pr.Name, pr.Weight, pr.Priority); err != nil {
				return err
			}
		}
	}
	return ValidateExpiry(p.v.ExpiresAt, allowNoExpiry, now)
}

func (p Policy) MarshalJSON() ([]byte, error)     { return json.Marshal(p.v) }
func (p *Policy) UnmarshalJSON(data []byte) error { return json.Unmarshal(data, &p.v) }

// ReadPolicy reads the policy of a request that names one, refusing a member it does not know: a misspelt one must not
// silently do nothing. false when raw is absent or null. A stored policy skips such a member instead.
func ReadPolicy(raw json.RawMessage) (Policy, bool, error) {
	var p Policy
	if len(raw) == 0 || RawJSONNull(raw) {
		return p, false, nil
	}
	err := StrictJSON(raw, &p.v)
	return p, err == nil, err
}

// NoPolicy is what a reader is told when none is in force: an empty rule list.
func NoPolicy() Policy { return Policy{v: policyRow{Rules: []rule{}}} }

// Empty reports whether p has no rule. Writing an empty policy clears the stored one.
func (p Policy) Empty() bool { return len(p.v.Rules) == 0 }

// Author is who wrote the policy: the extension's id, or "owner".
func (p Policy) Author() string { return p.v.By }

// WrittenBy records the author. The manager takes it from the request, never from its body.
func (p Policy) WrittenBy(author string) Policy {
	p.v.By = author
	return p
}

// Start is what the policy gives one task.
type Start struct {
	author string
	index  int
	rule   rule
	goal   string
}

// Fit returns what the first rule that fits these facts gives a task; false when none does. The goal is decided on its
// own: by the first fitting rule that names one, which need not be that rule, so a later goal "off" still turns the
// Codex default off for a task an earlier rule silent on the goal fits (GoalSource).
func (p Policy) Fit(supervisor, role string, readonly bool, direction, project, taskType string) (Start, bool) {
	var start Start
	fits := false
	for i, r := range p.v.Rules {
		if !Matches(r.When.Supervisor, r.When.Role, r.When.Readonly, r.When.Directions, r.When.Projects, r.When.TaskTypes, supervisor, role, readonly, direction, project, taskType) {
			continue
		}
		if !fits {
			fits, start = true, Start{author: p.v.By, index: i, rule: r}
		}
		if r.Then.Goal != "" {
			start.goal = r.Then.Goal
			break
		}
	}
	return start, fits
}

func (s Start) Author() string { return s.author }

// Rule is the fitting rule's place in the policy, and AppliesWhen its match as the policy shows it.
func (s Start) Rule() int        { return s.index }
func (s Start) AppliesWhen() any { return s.rule.When }

func (s Start) Goal() string     { return s.goal }
func (s Start) Effort() string   { return s.rule.Then.Effort }
func (s Start) Ultracode() *bool { return s.rule.Then.Ultracode }
func (s Start) AgyMode() string  { return s.rule.Then.AgyMode }
func (s Start) PlanFirst() bool  { return s.rule.Then.PlanFirst }

// Presets gives each candidate in the rule's order.
func (s Start) Presets(each func(name string, priority, weight int)) {
	for _, p := range s.rule.Then.Presets {
		each(strings.TrimSpace(p.Name), p.Priority, p.Weight)
	}
}

// Settings is the stored policy: a segment of the flat assistant profile.
type Settings struct{ v stored }

// stored is the persisted shape. It stays unnamed (an alias), so a decode error names only the member.
type stored = struct {
	StartDefaults *Policy `json:"start_defaults,omitempty"`
}

var _ settingshape.Segment = (*Settings)(nil)

func (s Settings) MarshalJSON() ([]byte, error)     { return json.Marshal(s.v) }
func (s *Settings) UnmarshalJSON(data []byte) error { return json.Unmarshal(data, &s.v) }
func (*Settings) SegmentKeys() []string             { return settingshape.Keys[stored]() }

// InForce is the policy in force at now, NoPolicy when there is none.
func (s Settings) InForce(now time.Time) Policy {
	p := s.v.StartDefaults
	if p == nil || p.Empty() || p.v.ExpiresAt != nil && !p.v.ExpiresAt.After(now) {
		return NoPolicy()
	}
	return *p
}

// Check refuses a settings request with a malformed policy. An empty one asks to clear it.
func (s Settings) Check(classes []string, now time.Time) error {
	if s.v.StartDefaults == nil || s.v.StartDefaults.Empty() {
		return nil
	}
	return s.v.StartDefaults.Check(classes, true, now)
}

// Save stores p; an empty one clears the stored policy.
func (s *Settings) Save(p Policy) {
	s.v.StartDefaults = nil
	if !p.Empty() {
		s.v.StartDefaults = &p
	}
}

// Apply saves the policy a settings request carries, as the owner's.
func (s *Settings) Apply(patch Settings) {
	if patch.v.StartDefaults != nil {
		s.Save(patch.v.StartDefaults.WrittenBy(Owner))
	}
}

// Hide leaves the policy out of a view.
func (s *Settings) Hide() { s.v.StartDefaults = nil }
