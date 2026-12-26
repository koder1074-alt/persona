package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"

	"github.com/nwverse/persona/server/internal/assistant/healthtell"
	"github.com/nwverse/persona/server/internal/assistant/kernel/assembly"
	"github.com/nwverse/persona/server/internal/assistant/outboundonce"
	"github.com/nwverse/persona/server/internal/assistant/sceneuse"
	"github.com/nwverse/persona/server/internal/assistant/schedule"
	"github.com/nwverse/persona/server/internal/assistant/trackdispatch"
	"github.com/nwverse/persona/server/internal/assistant/views"
	"github.com/nwverse/persona/server/internal/assistant/workouts"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/healthhost"
	"path"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/privacy"
	"github.com/nwverse/persona/server/internal/assistant/spacework"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/identity"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// healthTell constructs Tell Health lazily, including for services built as test literals.
func (s *Service) healthTell() *healthtell.Component {
	if c := s.healthTells.Load(); c != nil {
		return c
	}
	s.healthTells.CompareAndSwap(nil, assembly.NewHealthTell(s, s, s, assembly.HealthTellPorts{
		AnswerOnly: func(r *http.Request) bool { return r.Header.Get(RoleHeader) == roleAnswer },
		ClaudeHealthStart: func(ctx context.Context, machine string) bool {
			return trackdispatch.IsClaudeHealthStart(ctx, s.models(), machine, s.spaceConversationDispatch(ctx, SpaceHealth))
		},
		HealthDisabled: func() bool { return !s.healthOn() },
		MachineID:      func(ctx context.Context) string { return s.settings(ctx).MachineID },
		NoteReportTurn: s.noteReportTurn,
		SendText: func(ctx context.Context, ref SessionRef, text, clientMsgID string) error {
			params, err := s.SendParams(ctx, SendParams{MachineID: ref.MachineID, SessionID: ref.SessionID,
				Params: map[string]any{"session_id": ref.SessionID, "text": text, "client_msg_id": clientMsgID}})
			if err != nil {
				return err
			}
			return s.sendOnce(ctx, ref.MachineID, params)
		},
		SendUnknown: sendUnknown,
		StartUserSignedIn: func(ctx context.Context, p StartParams) (proto.Session, error) {
			return s.startUserWith(ctx, p, s.startSignedIn)
		},
		TrainingChatOpen: s.healthTrainingChatOpen,
		UserSpoke:        s.UserSpoke,
	}))
	return s.healthTells.Load()
}

// workouts makes the stateless workout-upload component on each use; its ports read the current Health layer and
// schedule.
func (s *Service) workouts() *workouts.Component {
	return assembly.NewWorkouts(s, s, assembly.WorkoutsPorts{
		HealthWorkoutReceived: s.healthWorkoutReceived,
		HealthWorkoutReport:   s.healthTell().WorkoutReport,
		HealthClaimed:         s.healthClaimed,
		HealthWorkoutsBlocked: func(ctx context.Context) bool { return healthhost.WorkoutsBlocked(s.healthProjection(ctx, false)) },
		HealthExtensions:      func() any { return healthhost.NewClaimedWorkouts(s.ext) },
		LockedSchedule:        func(ctx context.Context) (*schedule.Schedule, error) { return s.schedule().LockedSchedule(ctx) },
		SaveLocked:            func(sc *schedule.Schedule, tasks []schedule.Task) error { return s.schedule().SaveLocked(sc, tasks) },
	})
}

// healthBridge builds the CLAIMED plugin's host-action bridge on demand; it owns no Service field.
func (s *Service) healthBridge() *healthtell.Bridge {
	return healthtell.NewBridge(s.healthTell(), s.workouts(), func(ctx context.Context) assistantwire.HealthStateResult {
		hello := s.hello(ctx)
		return assistantwire.HealthStateResult{Enabled: s.healthOn(), Claimed: s.healthClaimed(ctx), Standby: hello.Assistant.Standby, Quiet: hello.QuietPush, Timezone: s.settings(ctx).Timezone}
	})
}

// HealthBridgeForTest exposes the CLAIMED plugin host-action bridge to external integration tests.
func (s *Service) HealthBridgeForTest() *healthtell.Bridge { return s.healthBridge() }

func (s *Service) healthTrainingChatOpen(ctx context.Context, machine, session string, ongoing bool) bool {
	if s.conversationAvailable(ctx, machine, session) != nil {
		return false
	}
	if ongoing {
		row, ok := s.session(ctx, machine, session)
		target := cmp.Or(string(row.ExecutionMachineID()), machine)
		_, installed := s.device(ctx, target)
		archived, err := s.archiveSnapshot(ctx)
		return ok && installed && err == nil && archived[session] == nil &&
			row.Assistant && row.Space == SpaceHealth && !row.Archived && !row.IsDeleted()
	}
	_, ok := s.schedule().TaskSourceCwd(ctx, schedule.Task{Space: SpaceHealth, MachineID: machine, SessionID: session})
	return ok
}

// The health space (docs/assistant/health.md, #2691): conversations about health run in a directory of their own so
// their instructions, memory, and default privacy categories stay scoped to the space.

// SpaceHealth is the health space's name (Session.Space, StartParams.Space, ?space=).
const SpaceHealth = identity.SpaceHealth

// healthRel is this manager's health space directory on a machine, relative to its home (node assistant.prepare):
// health for the built-in manager, health-<id> for another (identity.HealthDirName), in the state directory, spelled as
// assistantRel is.
func (s *Service) healthRel() string { return path.Join(compat.StateDir, identity.HealthDirName(s.id)) }

// healthCwd is this manager's health space directory on d, or "" while d has not reported its home.
func (s *Service) healthCwd(d Device) string {
	return identity.StateDirOn(d.Home, d.DataDir, identity.HealthDirName(s.id))
}

// spaceCwd is the directory of space ("" the assistant's own) on d: the health space's, or a track's whose template is
// space (spaceTrack, #13472); "" for a space that has none here, so nothing starts in the assistant's directory in
// its stead.
func (s *Service) spaceCwd(ctx context.Context, d Device, space string) string {
	switch space {
	case "":
		return s.assistantCwd(d)
	case SpaceHealth:
		return s.healthCwd(d)
	}
	if e, ok := s.spaceTrack(ctx, space); ok {
		return identity.StateDirOn(d.Home, d.DataDir, e.DirName)
	}
	return ""
}

// healthPrompt is what the health space's CLAUDE.md for machine here is rendered from (prompts/assistant/health_claude_md.md).
func (s *Service) healthPrompt(ctx context.Context, here string) prompts.AssistantHealthClaudeMD {
	hello := s.hello(ctx)
	d := prompts.AssistantHealthClaudeMD{AutoCompact: s.automaticCompactPolicy(ctx), Owner: strings.TrimSpace(hello.Owner), Assistant: hello.AssistantName, Notes: s.notes(ctx), Language: answerLanguage(hello.Locale)}
	if name := identity.HealthDirName(s.id); name != identity.SpaceHealth {
		d.HealthDir = name // another manager's own space (the built-in's is the template's default)
	}
	devices := s.devices(ctx)
	if i := slices.IndexFunc(devices, func(d Device) bool { return d.ID == here }); i >= 0 {
		if cwd := s.assistantCwd(devices[i]); cwd != "" {
			d.StateDir = path.Dir(cwd)
		}
	}
	return d
}

// spaceOf/runSpace are the state-independent space helpers in spacework, kept as root aliases for the call sites.
func spaceOf(c proto.Session) string  { return spacework.SpaceOf(c) }
func runSpace(c proto.Session) string { return spacework.RunSpace(c) }

// What leaves a conversation (docs/assistant/health.md "Outbound", #3194, "Using information by scene", #13246): the
// user may share their health with anyone they like (a doctor, a coach, family), so nothing is refused for being
// sensitive. What must not happen is it leaving without them knowing: a push or a channel says only that there is
// news, and a hand-off is confirmed on the phone each time. A text on its way out is judged by its own categories
// and its track's default categories (exitPolicy), never by what its conversation said before; a track sensitive by
// default (the health space) asks no model and keeps every switch on.

// selfPolicy is the policy of the space conversation self runs in (the assistant's own, all off, for one that cannot
// be told: as before, the tools that reach other conversations then reach the assistant's only).
func (s *Service) selfPolicy(ctx context.Context, self string) sceneuse.TrackPolicy {
	space, _ := s.selfSpace(ctx, self)
	return s.trackPolicy(ctx, space)
}

// todoPolicy applies source privacy; isolated tasks follow their durable execution.
func (s *Service) todoPolicy(ctx context.Context, t Todo) sceneuse.TrackPolicy {
	space, known := s.todoSourceSpace(ctx, t)
	if _, isolated := taskConversationBinding(t); isolated && !known {
		return sceneuse.StrictPolicy()
	}
	return s.trackPolicy(ctx, space)
}

// todoSourceSpace uses the durable execution for isolated tasks, including older rows with a main or empty origin.
func (s *Service) todoSourceSpace(ctx context.Context, t Todo) (string, bool) {
	if binding, isolated := taskConversationBinding(t); isolated {
		if binding.SessionID == "" {
			return "", false
		}
		return s.conversationSpace(ctx, binding.SessionID)
	}
	return s.selfSpace(ctx, t.Origin)
}

// ixSpace is the space interaction ix belongs to: its directory's (a directory inside a space counts,
// identity.SpaceAt: this only hides, so a `cd` that left the hook in a subfolder must not show the card, #2368), else
// its conversation's space. spaceOf, which classifies, stays exact.
func (s *Service) ixSpace(ctx context.Context, ix proto.Interaction) string {
	if ix.Cwd != "" {
		return identity.SpaceAt(ix.Cwd)
	}
	if ix.SessionID != "" && ix.MachineID == s.settings(ctx).MachineID {
		space, _ := s.selfSpace(ctx, ix.SessionID)
		return space
	}
	return ""
}

// ixPolicy is the policy of the space interaction ix belongs to (ixSpace).
func (s *Service) ixPolicy(ctx context.Context, ix proto.Interaction) sceneuse.TrackPolicy {
	return s.trackPolicy(ctx, s.ixSpace(ctx, ix))
}

// spaceNotice is what a push or a channel says for a conversation of the health space: that there is news, not the
// news.
func spaceNotice(l i18n.Lang) (title, body string) {
	return i18n.T(l, "assistant-health.notice_title"), i18n.T(l, "assistant-health.notice_body")
}

// redactedNotice is what a push or a channel says for something redacted from track space: the health space's notice
// for a track whose default categories carry health (as it always said there), else only that there is news, not
// even which track.
func (s *Service) redactedNotice(ctx context.Context, l i18n.Lang, space string) (title, body string) {
	if floor, _ := s.trackFloor(ctx, space); slices.Contains(floor, categoryHealth) {
		return spaceNotice(l)
	}
	return i18n.T(l, "assistant-health.sensitive_notice_title"), i18n.T(l, "assistant-health.sensitive_notice_body")
}

// sessionSpacePolicyBlocked reports whether session sid lives in an isolated/redacting track on
// settings.MachineID, MainMachineID, hintMachine, or any known device.
func (s *Service) sessionSpacePolicyBlocked(ctx context.Context, hintMachine, sid string, toMain ...bool) bool {
	if sid == "" {
		return false
	}
	if s.selfPolicy(ctx, sid).BlocksTaskTransfer(toMain...) {
		return true
	}
	seen := map[string]bool{}
	checkMachine := func(mid string) bool {
		mid = s.canonical(mid)
		if mid == "" || seen[mid] {
			return false
		}
		seen[mid] = true
		c, ok := s.session(ctx, mid, sid)
		return ok && s.trackPolicy(ctx, runSpace(c)).BlocksTaskTransfer(toMain...)
	}
	cfg := s.settings(ctx)
	if checkMachine(hintMachine) || checkMachine(cfg.MachineID) || checkMachine(cfg.mainRouteMachine()) || checkMachine(s.conversationMachine(ctx, sid, "")) {
		return true
	}
	return slices.ContainsFunc(s.devices(ctx), func(d Device) bool { return checkMachine(d.ID) })
}

// todoPolicyBlocked reports whether task t originates from, links to, or is supervised by an
// isolated/redacting track (by live session space across machines, linked spaces, or noted
// conversation space; store errors fail closed).
func (s *Service) todoPolicyBlocked(ctx context.Context, hintMachine string, t Todo, toMain ...bool) bool {
	if s.todoPolicy(ctx, t).BlocksTaskTransfer(toMain...) {
		return true
	}
	for _, sp := range t.Spaces {
		for _, slug := range []string{sp.Space, identity.SpaceAt(sp.Space)} {
			if s.trackPolicy(ctx, slug).BlocksTaskTransfer(toMain...) {
				return true
			}
		}
	}
	ids := []string{t.Origin}
	if t.Supervision != nil && t.Supervision.Supervisor != t.Origin {
		ids = append(ids, t.Supervision.Supervisor)
	}
	ids = slices.DeleteFunc(ids, func(id string) bool { return id == "" })
	for _, id := range ids {
		if s.sessionSpacePolicyBlocked(ctx, hintMachine, id, toMain...) {
			return true
		}
	}
	if len(ids) == 0 {
		return false
	}
	noted, err := s.readNotedSpaces(ctx, ids)
	return err != nil || slices.ContainsFunc(ids, func(id string) bool {
		return s.trackPolicy(ctx, noted[id]).BlocksTaskTransfer(toMain...)
	})
}
func liveAssistant(row proto.Session, manager string) bool {
	return outboundonce.LiveAssistant(row, manager)
}

func (s *Service) callerPorts(ctx context.Context, machine, self string) outboundonce.CallerPorts {
	cfg := s.settings(ctx)
	home := cmp.Or(s.directionMachine(ctx, cfg, self), cfg.MachineID)
	if s.isMain(ctx, self) {
		home = cfg.mainRouteMachine()
	}
	return outboundonce.NewCallerPorts(s.id, home, machine, self, isOutwardReader(ctx), s.canonical,
		func(h, sid string) bool { return s.outwardReader(ctx, h, sid) },
		func(h, sid string) (proto.Session, bool) { return s.session(ctx, h, sid) },
		func(h, sid string) bool {
			_, g, err := s.guestOf(ctx, h, sid)
			return err != nil || g || s.meetingHooks().JustMeNow(h, sid)
		})
}

// internalAgentSendSafe enforces the shared hard safety preconditions required before ANY agent_send or
// agent_interrupt follow-up may bypass confirmOutbound:
//   - caller is a live supervisor (main or leader) bound to its home machine
//   - neither caller nor target is an outward reader, guest, private ("Just me") turn, different manager,
//     deleted/hidden, or an external non-Persona runtime
//   - caller and target share the same non-isolated, non-redacting space (checked via live session, selfPolicy,
//     noted conversation spaces, and any open task's todoPolicy)
func (s *Service) internalAgentSendSafe(ctx context.Context, machine, self string, target Device, agent proto.Session) (proto.Session, bool) {
	return outboundonce.CheckInternalAgentSend(outboundonce.NewAgentSendPorts(
		s.callerPorts(ctx, machine, self), s.supervises(ctx, self), target.ID, agent.SessionID,
		func(id string) bool { d, ok := s.device(ctx, id); return ok && d.Kind != "hub" },
		func(sp string) bool { p := s.trackPolicy(ctx, sp); return p.ConfirmsOutbound() || p.Redacts() },
		func() bool { p := s.selfPolicy(ctx, self); return p.ConfirmsOutbound() || p.Redacts() },
		func(ids []string) (map[string]string, error) { return s.readNotedSpaces(ctx, ids) },
		func(home, m, sid string) bool {
			if s.ensureTodosLoaded(ctx) != nil {
				return true
			}
			task, open := s.openTodoOfAgent(m, sid)
			return open && s.todoPolicyBlocked(ctx, home, task)
		},
	))
}

// ownedAgentFollowUp relies on the active task and live source, not the proposed message or a caller snapshot.
func (s *Service) ownedAgentFollowUp(ctx context.Context, machine, self string, target Device, agent proto.Session) bool {
	liveTarget, ok := s.internalAgentSendSafe(ctx, machine, self, target, agent)
	if !ok {
		return false
	}
	targetID := s.canonical(target.ID)
	task, open := s.openTodoOfAgent(targetID, liveTarget.SessionID)
	if !open && target.ID != targetID {
		task, open = s.openTodoOfAgent(target.ID, liveTarget.SessionID)
	}
	if !open || task.Origin == "" {
		return false
	}
	return cmp.Or(supervisorOf(task), task.Origin) == self
}

// sameOwnerInternalAgentSend reports whether an agent_send from (machine, self) to (target, agent)
// stays strictly inside the owner's own managed workspace on a non-isolated, non-redacting track.
func (s *Service) sameOwnerInternalAgentSend(ctx context.Context, machine, self string, target Device, agent proto.Session) bool {
	live, ok := s.internalAgentSendSafe(ctx, machine, self, target, agent)
	return ok && !outboundonce.IndependentDesktop(live)
}

// custodyBoundaryInside says whether handing outbound text from conversation (callerMachine, self) to target stays
// inside the caller's custody privacy boundary: caller must not be in a private ("Just me") turn, guest, or outward
// reader; target must be a custody descendant of caller (or a newly launched descendant when newDescendant is set)
// and must not belong to an isolated/redacting space or another manager.
// Only conversation_send from a known unrestricted Space to the live main conversation may go up instead.
// Non-tool callers omit the tool and can only use the descendant path.
func (s *Service) custodyBoundaryInside(ctx context.Context, callerMachine, self, targetMachine, targetSession string, newDescendant bool, tool ...string) bool {
	if self == "" || isOutwardReader(ctx) {
		return false
	}
	cfg := s.settings(ctx)
	upwardMainRelay := !newDescendant && len(tool) == 1 && tool[0] == "conversation_send" && targetSession != "" && targetSession == cfg.Main
	home := s.canonical(callerMachine)
	if upwardMainRelay {
		home = s.canonical(s.directionMachine(ctx, cfg, self))
	} else if home == "" {
		home = s.canonical(cfg.MachineID)
	}
	if home != "" {
		if s.outwardReader(ctx, home, self) || s.meetingHooks().JustMeNow(home, self) {
			return false
		}
		if _, guest, err := s.guestOf(ctx, home, self); err != nil || guest {
			return false
		}
	}
	if newDescendant {
		return true
	}
	if targetMachine == "" || targetSession == "" {
		return false
	}
	targetID := s.canonical(targetMachine)
	if upwardMainRelay {
		if home == "" || targetID == "" || targetID != s.canonical(cfg.mainRouteMachine()) {
			return false
		}
	} else {
		targetID = cmp.Or(targetID, targetMachine)
		if !s.custodyIsDescendant(ctx, "", self, targetID, targetSession) {
			return false
		}
	}
	if _, guest, err := s.guestOf(ctx, targetID, targetSession); err != nil || guest || s.meetingHooks().JustMeNow(targetID, targetSession) {
		return false
	}
	liveTarget, ok := s.session(ctx, targetID, targetSession)
	if upwardMainRelay {
		// Both live and recorded destinations must be in the main space, excluding even read-only restrictions.
		if !ok || !liveAssistant(liveTarget, s.id) || runSpace(liveTarget) != "" || s.outwardReader(ctx, targetID, targetSession) {
			return false
		}
		selfSpace, known := s.selfSpace(ctx, self)
		pol := s.trackPolicy(ctx, selfSpace)
		if !known || selfSpace == "" || pol.ConfirmsOutbound() || pol.Redacts() || pol.DeniesMainRead() {
			return false
		}
		src, found := s.session(ctx, home, self)
		if !found || !liveAssistant(src, s.id) || runSpace(src) != selfSpace {
			return false
		}
		noted, err := s.readNotedSpaces(ctx, []string{self, targetSession})
		if err != nil || noted[targetSession] != "" || noted[self] != "" && noted[self] != selfSpace {
			return false
		}
	} else {
		if ok {
			pol := s.trackPolicy(ctx, runSpace(liveTarget))
			if liveTarget.Manager != "" && liveTarget.Manager != s.id || pol.ConfirmsOutbound() || pol.Redacts() {
				return false
			}
		}
		noted, err := s.readNotedSpaces(ctx, []string{targetSession})
		if err != nil {
			return false
		}
		if pol := s.trackPolicy(ctx, noted[targetSession]); pol.ConfirmsOutbound() || pol.Redacts() {
			return false
		}
	}
	if s.ensureTodosLoaded(ctx) != nil {
		return !upwardMainRelay
	}
	if upwardMainRelay {
		if srcTask, open := s.openTodoOfAgent(home, self); open && s.todoPolicyBlocked(ctx, home, srcTask, true) {
			return false
		}
	}
	task, open := s.openTodoOfAgent(targetID, targetSession)
	return !open || !s.todoPolicyBlocked(ctx, home, task, upwardMainRelay)
}

// confirmOutbound asks the phone before conversation self hands text (said as summary) to somewhere outside its
// privacy boundary (privacy.Decide): true when allowed, at once when privacy.Decide allows it. outcome is how the card
// ended (proto.Resolution.Outcome; "" when none was asked): a refusal is the user's decline only when it is
// proto.OutcomeDeclined, and nobody answering otherwise (expired, withdrawn, cleared, answered for the user), which
// the tool must not report as a decline (outboundNotDone).
func (s *Service) confirmOutbound(ctx context.Context, machine, self, tool, text, summary string, input json.RawMessage) (allowed bool, outcome string, err error) {
	return s.confirmOutboundTo(ctx, machine, self, "", "", false, tool, text, summary, input)
}

// confirmOutboundTo is confirmOutbound with an optional destination (an existing target session, or a new custody
// descendant being launched when newDescendant is true). Handing work to one's own custody descendant stays inside the
// boundary; a source space whose default categories require confirmation (such as health) still confirms every time.
func (s *Service) confirmOutboundTo(ctx context.Context, machine, self, targetMachine, targetSession string, newDescendant bool, tool, text, summary string, input json.RawMessage) (allowed bool, outcome string, err error) {
	return s.confirmOutboundHandoff(ctx, machine, self, targetMachine, targetSession, newDescendant, nil, tool, text, summary, input)
}

// targetSpaceAllowed reports whether a verified caller in callerSpace may target targetSpace internally.
func (s *Service) targetSpaceAllowed(ctx context.Context, callerSpace, targetSpace string) bool {
	tp := s.trackPolicy(ctx, targetSpace)
	return outboundonce.TargetSpaceAllowed(callerSpace, s.trackPolicy(ctx, callerSpace).DeniesMainRead(), targetSpace, tp.ConfirmsOutbound(), tp.Redacts(), tp.DeniesMainRead())
}

// planTargetsInternal verifies every planned task targets an owned non-hub machine and allowed non-isolated space.
func (s *Service) planTargetsInternal(ctx context.Context, home, space string, tasks []PlanTask) bool {
	allowDir := func(d Device, dir string) bool {
		return s.targetSpaceAllowed(ctx, space, s.spaceSlugAt(ctx, d, proto.ExpandHome(dir, d.Home)))
	}
	return outboundonce.CheckPlanTargets(len(tasks), func(i int) outboundonce.PlanTarget {
		t, sp, ex := tasks[i], "", ""
		if t.spaceWorkspace() {
			sp = t.Workspace.Space
		} else if t.Workspace != nil && t.Workspace.Mode == workspaceExisting {
			ex = t.Workspace.Existing
		}
		return outboundonce.NewPlanTarget(t.Machine, sp, t.spaceWorkspace(), taskRunDir(t), ex, t.ReuseTodo)
	}, outboundonce.NewPlanTargetPorts(
		func(m string) bool { d, ok := s.machineByName(ctx, m); return ok && d.Kind != "hub" },
		func(sp string) bool { return s.targetSpaceAllowed(ctx, space, sp) },
		func(m, dir string) bool {
			if m != "" {
				d, ok := s.machineByName(ctx, m)
				return ok && allowDir(d, dir)
			}
			return allowDir(Device{}, dir) && !slices.ContainsFunc(s.devices(ctx), func(d Device) bool { return !allowDir(d, dir) })
		},
		func(id string) bool {
			td, ok, err := s.todo(ctx, id)
			return err != nil || ok && s.todoPolicyBlocked(ctx, home, td, true)
		},
	))
}

// internalTodoCallerSafe verifies that conversation self is a live same-manager non-isolated caller.
func (s *Service) internalTodoCallerSafe(ctx context.Context, machine, self, space string, known bool) (string, bool) {
	return outboundonce.VerifyTodoCaller(outboundonce.NewTodoCallerPorts(
		s.callerPorts(ctx, machine, self), space, known,
		func(home string) bool { return s.sessionSpacePolicyBlocked(ctx, home, self, true) },
		func(sp string) bool { return s.trackPolicy(ctx, sp).BlocksTaskTransfer(true) },
		func(ids []string) (map[string]string, error) { return s.readNotedSpaces(ctx, ids) },
		func(sp string) bool { return s.trackPolicy(ctx, sp).BlocksTaskTransfer(true) },
	))
}

// internalTodoOwned verifies that taskID exists, is non-isolated under this manager, and is owned or supervised by self.
func (s *Service) internalTodoOwned(ctx context.Context, home, self, taskID string) bool {
	t, found, err := s.todo(ctx, taskID)
	var snap outboundonce.TodoTargetSnapshot
	if taskID != "" && err == nil && found {
		agents := make([][2]string, len(t.Agents))
		for i, ag := range t.Agents {
			agents[i] = [2]string{ag.MachineID, ag.SessionID}
		}
		snap = outboundonce.NewTodoTargetSnapshot(true, s.todoPolicyBlocked(ctx, home, t, true), t.Origin, supervisorOf(t), t.DirectionID, t.ConversationID, s.governsSpaceTask(ctx, self, t), agents)
	}
	return outboundonce.VerifyTodoOwned(outboundonce.NewTodoOwnedPorts(
		s.id, home, self, true, snap, s.canonical,
		func(id string) bool { d, ok := s.device(ctx, id); return ok && d.Kind != "hub" },
		func(m, sid string) (proto.Session, bool) { return s.session(ctx, m, sid) },
		func(h, sid string, tm bool) bool { return s.sessionSpacePolicyBlocked(ctx, h, sid, tm) },
		func(ids []string) (map[string]string, error) { return s.readNotedSpaces(ctx, ids) },
		func(sp string, tm bool) bool { return s.trackPolicy(ctx, sp).BlocksTaskTransfer(tm) },
	))
}

// outboundVerdict classifies the call boundary through outboundonce.BoundaryInside and preserves matched categories.
func (s *Service) outboundVerdict(ctx context.Context, machine, self, targetMachine, targetSession string, newDescendant bool, tool, text, space string, known bool, input json.RawMessage) outboundonce.PrivacyOutcome {
	boundary := privacy.BoundaryOutside()
	in := outboundonce.NewBoundaryInput(machine, self, targetMachine, targetSession, newDescendant, tool, space, known, input)
	if outboundonce.BoundaryInside(in, outboundonce.NewBoundaryPorts(
		func() (string, bool) { return s.internalTodoCallerSafe(ctx, machine, self, space, known) },
		func(home, id string) bool { return s.internalTodoOwned(ctx, home, self, id) },
		func(id string) bool { d, ok := s.device(ctx, s.canonical(id)); return ok && d.Kind != "hub" },
		func() bool {
			return s.sameOwnerInternalAgentSend(ctx, machine, self, Device{ID: targetMachine}, proto.Session{SessionID: targetSession})
		},
		func() bool {
			return s.custodyBoundaryInside(ctx, machine, self, targetMachine, targetSession, newDescendant, tool)
		},
	)) {
		boundary = privacy.BoundaryInside()
	}
	verdict, info := s.privacyDecide(ctx, text, self, space, boundary)
	unverifiedMainRelay := !known && tool == "conversation_send" && s.isMain(ctx, targetSession)
	return outboundonce.NewPrivacyOutcome(verdict.Allows() && !unverifiedMainRelay, info.Categories, info.Known)
}

// A new desktop assignment needs the owner's decision even for ordinary text. Use the same
// card, exact-proposal cache and live source checks when privacy also requires confirmation.
func (s *Service) confirmOutboundHandoff(ctx context.Context, machine, self, targetMachine, targetSession string, newDescendant bool, desktop *proto.Session, tool, text, summary string, input json.RawMessage) (allowed bool, outcome string, err error) {
	ownerOK, _ := ctx.Value(ownerConfirmedKey{}).(bool)
	req := outboundonce.NewHandoffRequest(machine, self, targetMachine, targetSession, newDescendant, desktop, tool, text, summary, input, ownerOK, cardSecretForm)
	return s.outbound.ConfirmHandoff(ctx, req, outboundonce.NewHandoffPorts(
		func() (string, bool) { return s.selfSpace(ctx, self) },
		func(sp string) bool { return s.trackPolicy(ctx, sp).ConfirmsOutbound() },
		func(sp string) ([]string, bool) { return s.trackFloor(ctx, sp) },
		func() string { return s.directionMachine(ctx, s.settings(ctx), self) },
		func(m, sid string) (proto.Session, bool) { return s.session(ctx, m, sid) },
		func(tm, ts string) string {
			return outboundonce.ResolveTargetLabel(tm, ts, s.canonical, func(m, sid string) (proto.Session, bool) { return s.session(ctx, m, sid) }, func(m string) string { d, _ := s.device(ctx, m); return d.Name })
		},
		func(nt, sp string, kn bool) outboundonce.PrivacyOutcome {
			return s.outboundVerdict(ctx, machine, self, targetMachine, targetSession, newDescendant, tool, nt, sp, kn, input)
		},
		func() i18n.Lang { return s.lang(ctx) },
		func() string { return "ix_" + randomHex(6) },
		func(ix proto.Interaction) (proto.Resolution, error) { return s.ask(withCard(ctx, cardSecretForm), ix) },
		validInternalAnswer,
		s.logf,
	))
}

// outboundNotDone is what a tool tells the model when confirmOutbound did not let it go (outcome: how its card ended):
// declined only when the user themselves declined it on a device; otherwise nobody answered it (it expired, was
// withdrawn or cleared, or someone else answered for the user), which is never told as the user declining.
// nothing says what did not happen ("nothing was sent to that agent").
func outboundNotDone(outcome, declined, nothing string) string {
	if outcome == proto.OutcomeDeclined {
		return declined
	}
	return prompts.RenderOutboundUnanswered(prompts.OutboundUnanswered{Outcome: outcome, Nothing: nothing})
}

// ownerConfirmedKey marks a tool call carrying words the owner confirmed on the phone just before (an Inbox
// suggestion's instruction): confirmOutbound does not ask about them again by what they say.
type ownerConfirmedKey struct{}

// ownerConfirmed is ctx for a tool call whose words the owner just confirmed.
func ownerConfirmed(ctx context.Context) context.Context {
	return context.WithValue(ctx, ownerConfirmedKey{}, true)
}

func (s *Service) Claimed(ctx context.Context) bool { return s.healthClaimed(ctx) }
func (s *Service) ClaimSpaceKnown(ctx context.Context, m, n string) (string, bool) {
	return s.callerSpaceKnown(ctx, m, n, false)
}
func (s *Service) ClaimGuest(ctx context.Context, m, n string) (bool, error) {
	_, g, e := s.guestOf(ctx, m, n)
	return g, e
}
func (s *Service) ClaimVisitor(ctx context.Context, m, n string) string { return s.visitor(ctx, m, n) }
func (s *Service) ClaimViewStore() views.ViewStore                      { st, _ := s.store().(views.ViewStore); return st }
func (s *Service) ClaimToolSource() any                                 { return s.ext }
func (s *Service) ClaimConversationEvent(ctx context.Context, c string, ev assistantwire.AssistantViewEvent) {
	s.conversationEvent(ctx, c, ev)
}
func (s *Service) ClaimCardShown(ctx context.Context, card assistantwire.StrengthCard) {
	s.healthCardShown(ctx, card)
}
