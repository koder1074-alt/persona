package placement

import (
	"testing"

	"github.com/nwverse/persona/server/internal/assistant/loadadmit"
)

func TestProactiveSpillRequiresOptInAndMovableTask(t *testing.T) {
	base := NewProactiveSpillDecision(loadadmit.SpillProactive, "", false, false, 2)
	base.bestSlots = 6
	if !ProactiveAllowed(base) || !ShouldTakeCandidate(base) {
		t.Fatal("portable task with a four-slot advantage should move before refusal")
	}
	for _, mode := range []string{"", loadadmit.SpillOff, loadadmit.SpillOnRefusal} {
		d := base
		d.mode = mode
		if ProactiveAllowed(d) || ShouldTakeCandidate(d) {
			t.Fatalf("mode %q entered the proactive path", mode)
		}
	}
	for _, policy := range []string{MachinePolicyFixed, " fixed "} {
		d := base
		d.policy = policy
		if ProactiveAllowed(d) || ShouldTakeCandidate(d) {
			t.Fatalf("fixed policy %q moved proactively", policy)
		}
	}
	for _, tc := range []struct {
		name string
		edit func(*ProactiveSpillDecision)
	}{
		{"local workspace", func(d *ProactiveSpillDecision) { d.localBound = true }},
		{"dedicated source", func(d *ProactiveSpillDecision) { d.sourceDedicated = true }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := base
			tc.edit(&d)
			if ProactiveAllowed(d) || ShouldTakeCandidate(d) {
				t.Fatal("immovable or isolated task entered proactive placement")
			}
		})
	}
}

func TestProactiveSpillCandidateGap(t *testing.T) {
	for _, tc := range []struct {
		name         string
		target, best int
		wantTake     bool
	}{
		{"clear winner", 2, 4, true},
		{"exact gap", 3, 5, true},
		{"one slot advantage", 3, 4, false},
		{"busier candidate", 5, 4, false},
		{"candidate full", 0, 0, false},
		{"source slots unknown", -1, 6, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := NewProactiveSpillDecision(loadadmit.SpillProactive, "", false, false, tc.target)
			d.bestSlots = tc.best
			if !ProactiveAllowed(d) {
				t.Fatal("portable task must allow the comparison")
			}
			if got := ShouldTakeCandidate(d); got != tc.wantTake {
				t.Fatalf("ShouldTakeCandidate = %v, want %v", got, tc.wantTake)
			}
		})
	}
}

type proactiveCandidate struct {
	id    string
	slots int
}

func TestSelectProactiveSkipsIncompatibleCandidates(t *testing.T) {
	candidates := []proactiveCandidate{{id: "blocked", slots: 8}, {id: "usable", slots: 6}, {id: "later", slots: 9}}
	decision := NewProactiveSpillDecision(loadadmit.SpillProactive, "", false, false, 1)
	got, ok := SelectProactive(candidates, decision,
		func(c proactiveCandidate) *CandidateScore {
			score := CandidateScore{}.WithFreeSlots(c.slots)
			return &score
		},
		func(c proactiveCandidate) bool { return c.id == "usable" },
	)
	if !ok || got.id != "usable" {
		t.Fatalf("SelectProactive = %+v, %v, want usable,true", got, ok)
	}
}
