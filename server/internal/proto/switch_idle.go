package proto

import "slices"

// IndependentRuntimeTurn discounts only foreground work for Hub updates.
// A missing launch record alone says nothing about who owns the process.
// Never change the displayed status or relax the general idle predicate.
func IndependentRuntimeTurn(s Session) bool {
	if s.SourceKind != SourceRuntime || s.SourceInstanceID == "" || s.Capabilities == nil ||
		!s.Capabilities.IndependentTurn || s.StartedByPersona || s.Assistant || s.PendingInteractions != 0 ||
		s.Status != StatusWorking || (s.State != "" && s.State != StateWorking) {
		return false
	}
	s.Status, s.State = StatusIdle, StateIdle
	return !BlocksPlannedSwitch(s)
}

// BlocksHubSwitch leaves independently running turns to the mandatory
// runtime.check_idle probe. Other users of BlocksPlannedSwitch still see work.
func BlocksHubSwitch(s Session) bool {
	return BlocksPlannedSwitch(s) && !IndependentRuntimeTurn(s)
}

// InterruptedSettled reports whether an interrupted session has explicit node proof that no agent remains.
func InterruptedSettled(s Session) bool {
	return s.Status == StatusInterrupted && (s.State == StateOffline || s.RestartGone())
}

// BlocksPlannedSwitch uses the raw status. State can be absent before the
// manager derives it. Any supplied state must also be conclusively quiet.
func BlocksPlannedSwitch(s Session) bool {
	switch s.Status {
	case StatusIdle, StatusDone, StatusOffline:
	case StatusInterrupted:
		// The manager derives unknown from an interrupted row without an
		// explicit offline state. A fresh node check must agree with it unless
		// the node explicitly proved no agent remains after the restart.
		if !InterruptedSettled(s) {
			return true
		}
	default:
		return true
	}
	switch s.State {
	case "", StateIdle, StateUnread, StateOffline:
	case StateUnknown:
		// Manager decoration projects a restart-interrupted row (StatusInterrupted
		// with empty node state) to StateUnknown for legacy client compatibility.
		// Allow it only when the node explicitly attested RestartGone.
		if !InterruptedSettled(s) {
			return true
		}
	default:
		return true
	}
	if c := s.Compaction; c != nil && c.State != CompactionDone && c.State != CompactionFailed {
		return true
	}
	return s.SessionID == "" || s.Starting || s.BlocksSteer() || s.BackgroundWorking || s.BackgroundWaiting ||
		len(s.Background) != 0 || HasQueuedInput(s) || slices.ContainsFunc(s.Workflows, workflowBlocksSwitch) ||
		slices.ContainsFunc(s.Subagents, func(a Subagent) bool { return a.Running })
}

// A workflow may outlive the foreground turn without a separate Background
// entry. Its summary and its individual agents must agree that it ended.
func workflowBlocksSwitch(w Workflow) bool {
	switch w.Status {
	case WorkflowCompleted, WorkflowFailed, WorkflowKilled:
	default:
		return true
	}
	return w.Running || w.AgentsRunning != 0 ||
		slices.ContainsFunc(w.PhaseStats, func(p WorkflowPhaseStats) bool { return p.Running != 0 }) ||
		slices.ContainsFunc(w.Agents, func(a WorkflowAgent) bool {
			return a.Running || a.Status == WorkflowAgentRunning || !a.Status.Valid()
		})
}
