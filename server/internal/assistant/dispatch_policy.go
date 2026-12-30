package assistant

import (
	"cmp"
	"context"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/channelpace"
	"github.com/nwverse/persona/server/internal/assistant/conversationhistory"
	dc "github.com/nwverse/persona/server/internal/assistant/dispatch/dispatchcontrol"
	"github.com/nwverse/persona/server/internal/assistant/models"
	"github.com/nwverse/persona/server/internal/assistant/task/briefs"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// A dispatch policy is an optional organization rule for who may hand out work. It is off by default: with no
// stored policy, or one past its expiry, every conversation behaves as without the feature. The owner sets it with
// the assistant settings (GET/PUT /api/v1/assistant); an installed extension granted the assistant.dispatch_policy
// hub scope may also write one through GET/PUT /api/v1/assistant/dispatch-policy, and a policy written that way must
// expire within an hour so a stopped or uninstalled extension leaves nothing enforced.

// classLimit is what the policy in force says about the conversation's class.
func (s *Service) classLimit(ctx context.Context, machine, self string) dc.Limit {
	policy := s.settings(ctx).DispatchPolicy.InForce(time.Now().UTC())
	if policy.Empty() {
		return dc.Limit{}
	}
	return policy.Limits(s.dispatchConversationClass(ctx, machine, self))
}

// dispatchConversationClass names the class of sid on machine. The checks run most specific first: a conversation a
// scheduled task runs in can itself be made the main or a leader conversation later, and the stored lists can still
// contain an old main id. A task's own conversation keeps its class even when the schedule cannot be read or its task
// was deleted mid-run, because the origin book records conversationhistory.OriginTask when the run's conversation starts: the schedule
// book alone would fail open in those windows.
func (s *Service) dispatchConversationClass(ctx context.Context, machine, sid string) string {
	if sid == "" {
		return dc.ClassOther
	}
	cfg := s.settings(ctx)
	if s.devs != nil {
		machine = s.devs.Canonical(machine) // isTaskConversation compares machine ids as the task book keeps them
	}
	return dc.ConversationClass(dc.NewClassInput(
		sid, cfg.Main, s.supervisionRoleOf(ctx, sid).IsLeader(),
		s.isBackgroundSession(ctx, sid), s.isTaskConversation(ctx, machine, sid),
		s.originIsTaskOn(machine, sid),
	))
}

// originIsTaskOn says the origin book records sid as a conversation a scheduled task started on machine. The book is
// written before the run's first turn (startConversation → originSet), so it also covers the window before the run
// session is adopted and a turn still running after its task was deleted.
func (s *Service) originIsTaskOn(machine, sid string) bool {
	o := s.origins().Cached(sid)
	return o.Is(conversationhistory.OriginTask) && o.Names(machine)
}

// dispatchToolGuard refuses a model's tool call that the active policy denies this conversation class. It only sees
// the model's entry point (Service.Tool): the hub's own runTool calls never reach it.
func (s *Service) dispatchToolGuard(ctx context.Context, machine, self, tool string) error {
	action := map[string]string{
		"task_plan":        dc.ActionTaskPlan,
		"agent_start":      dc.ActionAgentStart,
		"conversation_new": dc.ActionStartConversation,
	}[tool]
	if action == "" {
		return nil
	}
	limit := s.classLimit(ctx, machine, self)
	if !limit.Denies(action) {
		return nil
	}
	return s.dispatchRefusal(ctx, limit, "refused_dispatch", i18n.Args{"action": action})
}

// toolCallerMachine is the machine the model's tool call came from, stored on the context in Service.Tool. The
// conversation tools only receive the conversation id, so they take the machine from here. "" when a call did not
// come through Tool (the hub's own calls): those paths are not guarded by the policy anyway.
func toolCallerMachine(ctx context.Context) string {
	c, ok := ctx.Value(toolCallerKey{}).(toolCaller)
	if !ok {
		return ""
	}
	return c.machine
}

// dispatchNewConversationGuard refuses conversation_new from a class the policy limits.
func (s *Service) dispatchNewConversationGuard(ctx context.Context, self string) error {
	return s.dispatchToolGuard(ctx, toolCallerMachine(ctx), self, "conversation_new")
}

// dispatchScheduleGuard refuses cancel_followup / delete_routine from a class the policy limits. It does not depend
// on the exact denied actions: a limited conversation must not be able to change the schedule that gives it its
// class, regardless of which actions its rule names.
func (s *Service) dispatchScheduleGuard(ctx context.Context, machine, self string) error {
	limit := s.classLimit(ctx, machine, self)
	if !limit.Any() {
		return nil
	}
	return s.dispatchRefusal(ctx, limit, "refused_schedule", nil)
}

// dispatchSendGuard refuses conversation_send to the main or a leader conversation when the policy limits the
// caller's class, keeping the owner-words exception for a relay to the main conversation.
func (s *Service) dispatchSendGuard(ctx context.Context, self, targetMachine, targetSession, text string) error {
	targetClass := s.dispatchConversationClass(ctx, targetMachine, targetSession)
	return s.dispatchRelayGuard(ctx, toolCallerMachine(ctx), self, targetClass, text)
}

// dispatchRelayGuard refuses a conversation_send to the main or a leader conversation when the policy denies the
// caller's class that action. A send to any other conversation is not limited here. The owner's own words still get
// through to the main conversation: either the current turn started with one of their messages, or the sent text
// starts with their words verbatim. When the transcript cannot be read to confirm that, the send stays refused.
func (s *Service) dispatchRelayGuard(ctx context.Context, machine, self, targetClass, text string) error {
	var action string
	switch targetClass {
	case dc.ClassMain:
		action = dc.ActionSendToMain
	case dc.ClassLeader:
		action = dc.ActionSendToLeader
	default:
		return nil
	}
	limit := s.classLimit(ctx, machine, self)
	if !limit.Denies(action) {
		return nil
	}
	if targetClass == dc.ClassMain {
		allowed, err := s.ownerWordsRelay(ctx, machine, self, text)
		if err != nil {
			return s.dispatchRefusal(ctx, limit, "refused_unreadable", nil)
		}
		if allowed {
			return nil
		}
	}
	key := "refused_send_leader"
	if targetClass == dc.ClassMain {
		key = "refused_send_main"
	}
	return s.dispatchRefusal(ctx, limit, key, nil)
}

// dispatchRefusal builds the localized refusal line and appends the rule's own note when it has one.
func (s *Service) dispatchRefusal(ctx context.Context, limit dc.Limit, key string, args i18n.Args) error {
	return dc.Refusal(s.lang(ctx), key, args, limit.Note())
}

// ownerWordsRelay delegates the owner-words relay decision to dispatchcontrol.
func (s *Service) ownerWordsRelay(ctx context.Context, machine, self, text string) (bool, error) {
	machine = cmp.Or(machine, toolCallerMachine(ctx), s.settings(ctx).MachineID)
	readMachine, readSession := machine, self
	source, err := s.quoteTranscriptSource(ctx, machine, self)
	if err != nil {
		return false, err
	}
	readMachine, readSession = source.machine, source.session
	return dc.OwnerWordsRelay(ctx, readMachine, readSession, text, s.call, s.logf, func(it proto.Item) string { return dc.OwnerMessageText(it, channelpace.ClipContext) }, briefs.OriginTurns)
}

func (s *Service) initialDispatch(ctx context.Context, t *PlanTask, params map[string]any, caller models.StartPick) func(string, string, string, string) {
	task := dc.NewInitialTask(t.planID, t.planIndex, t.TodoID, t.TaskType, caller.Tier, caller.Model, caller.Launcher, caller.Effort, t.Channel, t.Runtime, t.Pool, t.RolePipeline != nil, t.StartOpID, t.run)
	route := dc.InitialRouteCommit(s.ReworkProfile, func(role, _, launcher, model, effort string) {
		t.Tier, t.Launcher, t.Model, t.Effort = role, launcher, model, effort
		params["tier"], params["launcher"], params["model"], params["effort"] = role, launcher, model, effort
	})
	deps := dc.NewInitialDeps(s.ext, s.store(), func(c context.Context, id string) (dc.InitialPlan, error) {
		p, err := s.loadPlan(c, id)
		if err != nil {
			return dc.InitialPlan{}, err
		}
		tasks := make([]dc.SavedPlanTask, len(p.Tasks))
		for i, r := range p.Tasks {
			tasks[i] = dc.NewSavedPlanTask(r.TodoID, r.TaskType)
		}
		return dc.NewInitialPlan(p.State, p.ID, tasks), nil
	}, s.readTodoRun, s.getDispatchMode, s.ReworkProfile, s.workEvent, func(k string) { t.dispatchActionKey = k }, dc.InitialPermit, route)
	return dc.StartInitial(ctx, task, deps)
}
