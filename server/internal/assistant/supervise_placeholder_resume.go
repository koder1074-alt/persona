package assistant

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"github.com/nwverse/persona/server/internal/assistant/models"
	todobook "github.com/nwverse/persona/server/internal/assistant/task/book"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/logicalrow"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/schedulewatch"
	"github.com/nwverse/persona/server/internal/assistant/task/turns"
	"github.com/nwverse/persona/server/internal/assistant/turnread"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// ---- a supervised turn that ended with only a placeholder (#18675) ----
//
// A runtime can end a turn with nothing but a whole-reply stand-in ("No response requested.", "[no content]",
// "(no content)": see transcript.ReplyPlaceholder), typically after a tool call or process was interrupted. On an
// open supervised task this is no answer and no handoff: judged, it left the task unjudged with its Agent idle.
//
// Such a turn is recognised before the receipt and the judgment and taken up on the turn ledger as turns.Placeholder.
// Its Agent is sent at most placeholderResumeMost (2) resume messages per streak of consecutive placeholder turns
// (session.send_once with a deterministic id of the turn, or the guarded resumeAllowed + resumeAndSend path when
// stopped). Transient delivery failures or busy/unsettled siblings defer without consuming the resume budget;
// persistent failures or refused stopped-session resumes converge immediately to exhausted escalation. Once the
// budget is spent (or recovery cannot proceed), the supervisor is woken once with sigInterrupted and the cause.

// placeholderResumeMost is how many automatic resumes one streak of placeholder turns gets before its supervisor is told.
var placeholderResumeMost = 2

// placeholderSendFailMost bounds consecutive transient send failures for one placeholder turn before escalating so a
// persistently unreachable node does not retry silently forever without waking the supervisor.
var placeholderSendFailMost = 2

type placeholderOutcome struct{ kind uint8 }

var (
	placeholderFallthrough = placeholderOutcome{kind: 0}
	placeholderTaken       = placeholderOutcome{kind: 1}
	placeholderDefer       = placeholderOutcome{kind: 2}
)

type placeholderSendResult struct{ kind uint8 }

var (
	placeholderSendOK        = placeholderSendResult{kind: 0}
	placeholderSendTransient = placeholderSendResult{kind: 1}
	placeholderSendRefused   = placeholderSendResult{kind: 2}
)

// placeholderEligibleTodo reports whether task t is in an open supervised state where a placeholder-only turn
// should trigger bounded automatic recovery rather than waiting or falling through to completion judging.
func placeholderEligibleTodo(t Todo) bool {
	v := t.Supervision
	if v == nil || t.DoneAt != nil || t.Cancelled() {
		return false
	}
	if t.Phase == assistantwire.TaskPhaseWaiting {
		return false
	}
	switch v.StateOf(t) {
	case "", todobook.ReviewRework:
	default:
		return false // waiting for review, the owner, user_check, parked, timeout or terminal: do not auto-resume
	}
	if p := v.Progress; p != nil && (p.Kind == upReportDone || p.Kind == upReportBlocked || p.Kind == upReportQuestion) {
		return false // the agent handed over or asked already: its quiet stop is that handoff's
	}
	if len(v.Criteria) > 0 && !slices.ContainsFunc(v.Criteria, func(c db.TodoCriterion) bool { return c.State != "met" }) {
		return false // every criterion has evidence: nothing left to resume
	}
	return true
}

// placeholderTurn reports whether items, the latest closed turn of a supervised task's agent last, ended with only a
// whole-reply runtime placeholder while the task still has work to do and is not in a cut-off / model-error branch.
func placeholderTurn(t Todo, last proto.Session, items []proto.Item, text string) bool {
	if !placeholderEligibleTodo(t) {
		return false
	}
	if strings.TrimSpace(last.TurnError) != "" || last.TurnErrorKind != "" || models.TransientRateLimited(last) {
		return false
	}
	if schedule.CutOff(text) {
		return false
	}
	if schedulewatch.NativeLoopStart(items).NativeLoopID != "" {
		return false // a scheduled check's quiet result has its own streak (turns/loop_noop.go)
	}
	if _, source := taskTurnSource(t, items); source != "" {
		return false // side conversations, peer messages and meetings never trigger task recovery
	}
	reply := turnread.ReplyItem(items)
	if reply.ID == "" || reply.FullSize != 0 || !transcript.ReplyPlaceholder(reply.Text) {
		return false
	}
	if trimmed := strings.TrimSpace(text); trimmed != "" && !transcript.ReplyPlaceholder(trimmed) {
		return false
	}
	return true
}

// nextPlaceholderStreak computes the prospective streak for a new placeholder turn ending at end on row, continuing
// prev when prev is the same session's previous placeholder turn of the same opening of task t.
// placeholderResumeID is the deterministic send-once id for attempt of turn key on machine/session.
func placeholderResumeID(todo, machine, session, key string, attempt int) string {
	sum := sha256.Sum256([]byte(todo + "\x00" + machine + "\x00" + session + "\x00" + key + "\x00" + strconv.Itoa(attempt)))
	return "placeholder-resume:" + hex.EncodeToString(sum[:12])
}

// clearPlaceholderState drops in-memory transient send-failure counts for todo and invalidates any persisted
// placeholder-only streak on its turn ledger. When removeEntry is true (task closed, cancelled, accepted or deleted),
// a turns.Placeholder entry is removed from the ledger; when false (task reopened or starting a new round), a
// turns.Placeholder entry is demoted to turns.Before with its streak cleared so the old turn is neither resumed nor
// counted toward a new streak.
// commitPlaceholderTurn records a placeholder turn and its streak on the turn ledger atomically under b.mu.
// If this exact turn was already taken up concurrently, it returns the existing entry with again=true.
// placeholderTargetState freshly verifies that every non-superseded active agent of task t is settled and returns
// the current row of target (last). Any working, needs_you, starting, queued or unreachable peer/target defers
// recovery without consuming the resume budget.
func (s *Service) placeholderTargetState(ctx context.Context, t Todo, last proto.Session) (target proto.Session, outcome placeholderOutcome) {
	fresh, reached := s.taskAgentsReached(ctx, t)
	if !reached {
		return proto.Session{}, placeholderDefer
	}
	gone := todobook.SupersededAgents(t, fresh)
	expected := 0
	for _, a := range t.Agents {
		if a.Active() && !gone[[2]string{a.MachineID, a.SessionID}] {
			expected++
		}
	}
	active := s.proveStoppedAgents(ctx, t, todobook.CurrentTaskAgents(fresh, gone))
	if expected == 0 || len(active) != expected {
		return proto.Session{}, placeholderDefer
	}
	found := false
	for _, c := range active {
		if c.MachineID == last.MachineID && c.SessionID == last.SessionID {
			target, found = c, true
			if c.Starting || c.State == proto.StateWorking || c.Status == proto.StatusWorking ||
				c.State == proto.StateNeedsYou || c.PendingInteractions > 0 ||
				proto.HasQueuedInput(c) || c.QueuedRelayed > 0 || s.queuedFor(c.SessionID) > 0 || logicalrow.HasPendingInput(&c) {
				return proto.Session{}, placeholderDefer
			}
			continue
		}
		if !s.taskAgentSettledIn(t, active, c) || c.Starting ||
			proto.HasQueuedInput(c) || c.QueuedRelayed > 0 || s.queuedFor(c.SessionID) > 0 || logicalrow.HasPendingInput(&c) {
			return proto.Session{}, placeholderDefer
		}
	}
	if !found {
		return proto.Session{}, placeholderFallthrough
	}
	return target, placeholderTaken
}

// placeholderTurnEnded handles a placeholder-only turn of supervised task t (placeholderTurn already returned true).
// It resumes the agent up to placeholderResumeMost times per consecutive streak, or wakes the supervisor once with
// sigInterrupted when the budget is spent or recovery cannot proceed.
func (s *Service) placeholderTurnEnded(ctx context.Context, t Todo, last proto.Session, items []proto.Item, end turns.TurnClose, since time.Time) placeholderOutcome {
	if s.reporterStopped(ctx, t.Origin) {
		return placeholderFallthrough // /stop silenced reporting for this conversation: do not auto-resume
	}

	cur, streak, taken, loaded := s.tasks.turns.CheckPlaceholder(ctx, t.ID, t.ReopenedAt, last, items, end)
	if !loaded {
		return placeholderFallthrough
	}
	if taken {
		if cur.State != turns.Placeholder || cur.Placeholder == nil {
			return placeholderTaken // taken up before as another state: that handling stands
		}
		if cur.Placeholder.Exhausted {
			s.placeholderStall(ctx, t, cur, cur.Placeholder.Unresumable)
		}
		return placeholderTaken // already resumed or escalated for this exact turn
	}

	if streak.Exhausted || streak.Resumes >= placeholderResumeMost {
		streak.Exhausted = true
		project := func(end turns.TurnClose, state string) { s.projectReviewTurn(ctx, t, last, end, state) }
		saved, again := s.tasks.turns.CommitPlaceholder(ctx, t.ID, last, items, end, since, streak, project)
		if again && (saved.State != turns.Placeholder || saved.Placeholder == nil) {
			return placeholderTaken
		}
		s.placeholderStall(ctx, t, saved, false)
		return placeholderTaken
	}

	// Re-check task lifecycle and sibling/target readiness before sending anything.
	current, ok := s.todoNow(t.ID)
	if !ok || !placeholderEligibleTodo(current) {
		return placeholderFallthrough
	}
	if current.ReopenedAt != nil && (t.ReopenedAt == nil || !current.ReopenedAt.Equal(*t.ReopenedAt)) {
		return placeholderDefer
	}
	if !s.taskWorkCurrent(current.ID, since) {
		return placeholderDefer
	}
	target, state := s.placeholderTargetState(ctx, current, last)
	if state != placeholderTaken {
		return state
	}

	attempt := streak.Resumes + 1
	resumeID := placeholderResumeID(current.ID, target.MachineID, target.SessionID, end.Key, attempt)
	text := prompts.RenderPlaceholderReplyResume(answerLanguage(s.hello(ctx).Locale), attempt, placeholderResumeMost)

	sendResult, err := s.deliverPlaceholderResume(ctx, current, target, resumeID, text)
	switch sendResult {
	case placeholderSendOK:
		streak.Resumes = attempt
		streak.Exhausted = false
		project := func(end turns.TurnClose, state string) { s.projectReviewTurn(ctx, current, target, end, state) }
		s.tasks.turns.CommitPlaceholder(ctx, current.ID, target, items, end, since, streak, project)
		s.logf("task %s: its agent %s/%s ended a turn with only a placeholder: resumed (%d/%d)",
			current.ID, target.MachineID, short(target.SessionID), attempt, placeholderResumeMost)
		return placeholderTaken

	case placeholderSendRefused:
		// Guarded resume or non-retryable target refused recovery: advance the count and converge immediately
		// to exhausted escalation so the task wakes its supervisor once instead of dead-ending.
		streak.Resumes = attempt
		streak.Exhausted = true
		streak.Unresumable = true
		project := func(end turns.TurnClose, state string) { s.projectReviewTurn(ctx, current, target, end, state) }
		saved, again := s.tasks.turns.CommitPlaceholder(ctx, current.ID, target, items, end, since, streak, project)
		s.logf("task %s: placeholder resume refused for %s/%s: %v", current.ID, target.MachineID, short(target.SessionID), err)
		if !again || (saved.State == turns.Placeholder && saved.Placeholder != nil) {
			s.placeholderStall(ctx, current, saved, true)
		}
		return placeholderTaken

	default: // placeholderSendTransient
		// Do not swallow the resume budget on a transient non-sent delivery failure; bound retries so a
		// persistently unreachable node still converges to supervisor escalation.
		fails := s.tasks.turns.CountPlaceholderFailure(current.ID, target.MachineID, target.SessionID, end.Key)
		s.logf("task %s: transient failure resuming placeholder turn of %s/%s (%d/%d): %v",
			current.ID, target.MachineID, short(target.SessionID), fails, placeholderSendFailMost, err)
		if fails < placeholderSendFailMost {
			return placeholderDefer
		}
		streak.Exhausted = true
		streak.Unresumable = true
		project := func(end turns.TurnClose, state string) { s.projectReviewTurn(ctx, current, target, end, state) }
		saved, again := s.tasks.turns.CommitPlaceholder(ctx, current.ID, target, items, end, since, streak, project)
		if !again || (saved.State == turns.Placeholder && saved.Placeholder != nil) {
			s.placeholderStall(ctx, current, saved, true)
		}
		return placeholderTaken
	}
}

// deliverPlaceholderResume sends text to target once (session.send_once when live) or resumes it through the
// guarded resumeAllowed + resumeAndSend path when target is stopped.
func (s *Service) deliverPlaceholderResume(ctx context.Context, t Todo, target proto.Session, resumeID, text string) (placeholderSendResult, error) {
	if stoppedAgent(target) {
		return s.resumeStoppedPlaceholderTarget(ctx, t, target, resumeID, text)
	}
	if target.ReadOnlyReason != "" || (target.SourceKind != "" && (target.Capabilities == nil || !target.Capabilities.Send)) {
		return placeholderSendRefused, errors.New("agent session is read-only")
	}
	if _, err := s.taskDevice(ctx, target.MachineID); err != nil {
		return placeholderSendTransient, err
	}
	s.work.mu.Lock()
	s.work.init()
	s.work.sent[[2]string{target.MachineID, target.SessionID}] = time.Now()
	s.work.mu.Unlock()
	sctx, cancel := context.WithTimeout(ctx, s.workSendWait(target.MachineID, target.SessionID))
	defer cancel()
	params := map[string]any{
		"session_id":     target.SessionID,
		"text":           text,
		"client_msg_id":  resumeID,
		"message_source": autoContinueSource(),
	}
	if err := s.call(sctx, target.MachineID, DeviceSessionSendOnce, params, nil); err != nil {
		if sessionNotFound(err) || errCode(err) == "agent_stopped" || errCode(err) == "read_only" {
			return placeholderSendRefused, err
		}
		return placeholderSendTransient, err
	}
	return placeholderSendOK, nil
}

// resumeStoppedPlaceholderTarget routes a stopped placeholder target through the guarded resume path
// (resumeAllowed + resumeAndSend). Supervision-timeout stops are refused so automatic recovery never overrides
// an explicit timeout stop.
func (s *Service) resumeStoppedPlaceholderTarget(ctx context.Context, t Todo, target proto.Session, resumeID, text string) (placeholderSendResult, error) {
	am, lookupErr := s.taskDevice(ctx, target.MachineID)
	if lookupErr != nil {
		return placeholderSendTransient, lookupErr
	}
	if target.Capabilities != nil && target.Capabilities.StopCause == proto.StopTimeout {
		return placeholderSendRefused, fmt.Errorf("%s stopped on supervision timeout", agentLabel(target))
	}
	self := t.Origin
	if self == "" && t.Supervision != nil {
		self = t.Supervision.Supervisor
	}
	why := cleanWhy("placeholder-only turn recovery")
	if err := s.resumeAllowed(ctx, self, am, target, why, nil, resumeReview{}); err != nil {
		if d, ok := s.device(ctx, am.ID); !ok || !d.Reachable {
			return placeholderSendTransient, err
		}
		return placeholderSendRefused, err
	}
	params := map[string]any{
		"session_id":     target.SessionID,
		"text":           text,
		"client_msg_id":  resumeID,
		"message_source": autoContinueSource(),
	}
	if _, err := s.resumeAndSend(ctx, self, am, target, params, why, text, "", nil); err != nil {
		return placeholderSendRefused, err
	}
	return placeholderSendOK, nil
}

// placeholderStall emits a one-time sigInterrupted signal to the supervisor once the streak's automatic resumes
// are exhausted or recovery could not proceed.
func (s *Service) placeholderStall(ctx context.Context, t Todo, e turns.TaskTurn, unresumable bool) {
	turns := 1
	if e.Placeholder != nil && e.Placeholder.Count > 0 {
		turns = e.Placeholder.Count
	}
	key := "assistant-tasks.placeholder_reply_stall"
	if unresumable {
		key = "assistant-tasks.placeholder_reply_unresumable"
	}
	s.logf("task %s: its agent %s/%s stalled on placeholder-only turns (%d): supervisor told",
		t.ID, e.Machine, short(e.Session), turns)
	s.signal(superviseSignal{
		Todo:    t.ID,
		Kind:    sigInterrupted,
		Machine: e.Machine,
		Session: e.Session,
		Key:     "placeholder@" + e.Key,
		Detail:  i18n.T(s.lang(ctx), key, i18n.Args{"turns": turns}),
	})
}
