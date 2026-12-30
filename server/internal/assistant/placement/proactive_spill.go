package placement

import (
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/loadadmit"
)

// ProactiveSpillDecision contains the source and best eligible candidate's current dynamic headroom.
type ProactiveSpillDecision struct {
	mode            string
	policy          string
	localBound      bool
	sourceDedicated bool
	targetSlots     int
	bestSlots       int
}

// NewProactiveSpillDecision builds a source-side proactive placement decision.
func NewProactiveSpillDecision(mode, policy string, localBound, sourceDedicated bool, targetSlots int) ProactiveSpillDecision {
	return ProactiveSpillDecision{mode: mode, policy: policy, localBound: localBound, sourceDedicated: sourceDedicated, targetSlots: targetSlots}
}

// ProactiveAllowed reports whether this task may use the pre-refusal comparison at all. Candidate
// constraints are evaluated separately for every machine. on_refusal keeps its refusal-only path.
func ProactiveAllowed(d ProactiveSpillDecision) bool {
	if strings.ToLower(strings.TrimSpace(d.mode)) != loadadmit.SpillProactive || d.sourceDedicated {
		return false
	}
	return loadadmit.Movable(d.policy, d.localBound)
}

// ShouldTakeCandidate applies the existing pure gap rule to a fully compatible candidate. A candidate
// with no free slot cannot be selected proactively; refusal fallback keeps its separate behavior.
func ShouldTakeCandidate(d ProactiveSpillDecision) bool {
	if !ProactiveAllowed(d) || d.targetSlots < 0 {
		return false
	}
	return loadadmit.ShouldSpill(loadadmit.SpillProactive, false, d.targetSlots, d.bestSlots, true)
}

// SelectProactive returns the first ranked candidate with a sufficient slot advantage accepted by accept.
// Ranking order is supplied by the caller; accept performs compatibility and the final atomic capacity claim.
func SelectProactive[T any](candidates []T, d ProactiveSpillDecision, scoreOf func(T) *CandidateScore, accept func(T) bool) (T, bool) {
	var zero T
	if !ProactiveAllowed(d) {
		return zero, false
	}
	for _, candidate := range candidates {
		d.bestSlots = scoreOf(candidate).FreeSlots()
		if !ShouldTakeCandidate(d) || accept != nil && !accept(candidate) {
			continue
		}
		return candidate, true
	}
	return zero, false
}
