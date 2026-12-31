package book

import (
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/parkwatch"
	"github.com/nwverse/persona/server/internal/assistant/repository"
	"github.com/nwverse/persona/server/internal/assistant/task/stages"
	"github.com/nwverse/persona/server/internal/assistant/task/taskapp"
	"github.com/nwverse/persona/server/internal/assistant/turnread"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// Bound PRs and GitHub issues have an existing provider observation path.
func RuntimeWaitSource(t Todo, w *assistantwire.TaskWaitState) string {
	ref, _ := taskapp.RuntimeWaitPR(w.Target.Ref)
	for _, u := range PolledPRs(t) {
		if repository.SamePR(u, ref) {
			return u
		}
	}
	return GithubIssueURL(w.Target.Ref)
}

func (t Todo) HasTaskRuntime() bool { return t.Phase != "" || t.WaitState != nil }

func (t Todo) WaitReportedInTurn(items []proto.Item) bool {
	_, last := turnread.SplitLastTurn(items)
	reply := turnread.ReplyItem(last)
	return taskapp.WaitReportedInTurn(t.Phase, t.WaitState, t.RuntimeAt, last, turnread.ReplyText(reply.Text, reply.FullSize > 0), reply.FullSize)
}

// ReportedDeploymentWait binds a report to the single unambiguous local-hub Persona commit it names.
func ReportedDeploymentWait(text string) *ParkDeployment {
	if commit, ok := parkwatch.DeploymentCommit(text, CloseoutOwnPRWork.MatchString(text), CloseoutSource.MatchString(text)); ok {
		return &ParkDeployment{Environment: "local_hub", Repository: "nwverse/persona", Commit: commit}
	}
	return nil
}

func RuntimeDeploymentWait(w *assistantwire.TaskWaitState) *ParkDeployment {
	if w == nil || w.WaitingOn != assistantwire.WaitExternal {
		return nil
	}
	d := ReportedDeploymentWait(w.Reason)
	if d == nil || !strings.EqualFold(w.Target.Ref, d.Commit) {
		return nil
	}
	return d
}

const ReportedBlockRecheck = time.Hour

func NewTaskRuntimeBlock(t Todo, a SessionRef, w *assistantwire.TaskWaitState, pr, reason string, now time.Time) (*stages.TaskRuntimeBlock, bool) {
	b := &stages.TaskRuntimeBlock{Agent: a, Reason: textfmt.Clip(textfmt.OneLine(reason), 200), Since: now.UTC(), Due: now.Add(ReportedBlockRecheck).UTC()}
	if w == nil {
		return b, true
	}
	b.Target, b.Reason = w.Target.Ref, textfmt.Clip(textfmt.OneLine(w.Reason), 200)
	if !w.Until.IsZero() {
		b.Due = w.Until
		return b, false
	}
	if w.WaitingOn == assistantwire.WaitUser {
		b.Due = time.Time{}
		return b, true
	}
	if RuntimeDeploymentWait(w) != nil {
		b.Due = time.Time{}
		return b, false // The existing serving-commit observer supplies the event.
	}
	ref, checksTab := taskapp.RuntimeWaitPR(w.Target.Ref)
	if w.WaitingOn == assistantwire.WaitExternal && (RuntimeWaitSource(t, w) != "" || repository.SamePR(pr, ref)) {
		if !checksTab {
			b.Due = time.Time{}
		}
		return b, false
	}
	b.Recheck = true
	if w.WaitingOn == assistantwire.WaitExternal {
		b.Due = now.Add(stages.UnobservedWait).UTC()
	}
	return b, true // A named check or lock alone is still not a subscription.
}

func (t Todo) CurrentRuntimeBlock() *stages.TaskRuntimeBlock {
	b := t.RuntimeBlock
	// Structured progress waits predate blocked-report receipts. Reconstruct the
	// same stable deadline signal for their one current Agent, including after
	// restart, without inventing a provider subscription or rewriting history.
	if b == nil && t.Phase == assistantwire.TaskPhaseWaiting && t.WaitState != nil &&
		t.WaitState.WaitingOn == assistantwire.WaitExternal && !t.RuntimeAt.IsZero() {
		var agent SessionRef
		for _, a := range t.Agents {
			if a.ReleasedAt != nil || a.DismissedAt != nil {
				continue
			}
			linked := TaskRepositoryAgentLinkedAt(t, a.MachineID, a.SessionID)
			if linked.IsZero() || linked.After(t.RuntimeAt) {
				continue
			}
			if agent.SessionID != "" {
				return nil
			}
			agent = SessionRef{MachineID: a.MachineID, SessionID: a.SessionID}
		}
		if agent.SessionID != "" {
			b, _ = NewTaskRuntimeBlock(t, agent, t.WaitState, "", t.WaitState.Reason, t.RuntimeAt)
			source := RuntimeWaitSource(t, t.WaitState)
			b.Recheck = !CiPRURL.MatchString(source) && GithubIssueURL(source) == ""
			if t.WaitState.Until.IsZero() && b.Recheck {
				b.Due = t.RuntimeAt.Add(stages.UnobservedWait)
			}
		}
	}
	if b == nil || t.DoneAt != nil || t.RuntimeObservedWait || t.ReopenedAt != nil && b.Since.Before(*t.ReopenedAt) {
		return nil
	}
	if linked := TaskRepositoryAgentLinkedAt(t, b.Agent.MachineID, b.Agent.SessionID); linked.IsZero() || linked.After(b.Since) {
		return nil
	}
	if b.Target != "" && (t.Phase != assistantwire.TaskPhaseWaiting || t.WaitState == nil || t.WaitState.Target.Ref != b.Target) {
		return nil
	}
	return b
}

func (t Todo) StoppedRuntimeBlock(agents []proto.Session) *stages.TaskRuntimeBlock {
	b := t.CurrentRuntimeBlock()
	if b != nil {
		for _, c := range CurrentTaskAgents(agents, SupersededAgents(t, agents)) {
			if c.MachineID == b.Agent.MachineID && c.SessionID == b.Agent.SessionID && c.State != proto.StateWorking &&
				!c.Starting && !c.AwaitsReply && !proto.HasQueuedInput(c) && TaskAgentSettledIn(t, agents, c) {
				return b
			}
		}
	}
	return nil
}
