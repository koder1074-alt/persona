package models

import (
	"cmp"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

// A conversation keeps the agent it started on: Claude Code can't resume a Codex thread, nor Codex a Claude transcript
// (node/assistant_agent.go assistantResumeLauncher). A launcher of the other kind picked for a message in an existing
// conversation is refused here, saying so, instead of the node quietly running the message on the conversation's own
// launcher while the app shows the pick (#4662). The Main chat setting, which nobody picked for this message, still
// gives way on the node.

// LauncherOtherKind refuses a pick of another agent kind; the app gets 409 launcher_other_kind with the kinds.
type LauncherOtherKind struct {
	conversationAgent, launcher, launcherAgent string
}

func (e *LauncherOtherKind) Message() error {
	return i18n.Err("assistant-start.launcher_other_kind", i18n.Args{
		"launcher": e.launcher, "launcher_agent": harnessName(e.launcherAgent), "conversation_agent": harnessName(e.conversationAgent),
	})
}

func (e *LauncherOtherKind) Error() string { return e.Message().Error() }

// RpcError is the refusal as the hub passes it on (apierr.Call: 409, data flattened into the body).
func (e *LauncherOtherKind) RpcError(l i18n.Lang) *rpc.Error {
	data, _ := json.Marshal(map[string]string{
		"conversation_agent": e.conversationAgent, "launcher": e.launcher, "launcher_agent": e.launcherAgent, "delivered": "none",
	})
	return &rpc.Error{Code: assistantwire.CodeLauncherOtherKind, Message: i18n.Localize(e.Message(), l), Data: data}
}

// AssistantKind is the conversation kind an agent name stands for, or "" when unknown,
// as the node tells a conversation's kind.
func AssistantKind(agent string) string {
	switch agent {
	case "claude", "codex", "agy", "pi", "opencode", "omp", "dsh", "grok", "gemini", "qwen", "kimi", "droid", "cursor", "traex", "kiro":
		return agent
	}
	return ""
}

// OtherKindPick refuses launcher, picked for a message to conversation sid on machine, when it runs the other agent
// kind. Anything unknown (a conversation the machine doesn't list or a launcher list that didn't come) lets
// the message go as before: nothing is refused on a guess.
func (s *Component) OtherKindPick(ctx context.Context, machine, sid, launcher string) error {
	c, known := s.host.Session(ctx, machine, sid)
	conv := AssistantKind(c.Agent)
	if !known {
		return nil
	}
	if conv == "" {
		if c.SourceKind == proto.SourceRuntime {
			return s.host.LogicalAdapterPick(ctx, machine, c, launcher)
		}
		return nil
	}
	machine = s.host.LogicalExecutionMachine(ctx, machine, sid)
	var picked string
	if proto.IsExternalLauncher(launcher) {
		agent, err := s.externalLauncherAgent(ctx, machine, launcher)
		if err != nil {
			return err
		}
		picked = AssistantKind(agent)
	} else {
		picked = AssistantKind(s.LauncherAgent(ctx, machine, launcher))
	}
	if picked == "" {
		// A runtime must attest its connection even when its display kind is
		// unknown. Native aliases still retain the no-guessing behavior.
		return s.host.LogicalAdapterPick(ctx, machine, c, launcher)
	}
	if picked == conv {
		return s.host.LogicalAdapterPick(ctx, machine, c, launcher)
	}
	return &LauncherOtherKind{conversationAgent: conv, launcher: launcher, launcherAgent: picked}
}

// LauncherAgent is the agent launcher name runs on machine: plain claude, a managed launcher's type, or the machine's
// picker entry; "" when it can't tell.
func (c *Component) LauncherAgent(ctx context.Context, machine, name string) string {
	if memo := TaskViewMemoFrom(ctx); memo != nil {
		return memo.agents.read(taskViewLauncherKey{machine, name}, func() string {
			return c.readLauncherAgent(ctx, machine, name)
		})
	}
	return c.readLauncherAgent(ctx, machine, name)
}

func (c *Component) readLauncherAgent(ctx context.Context, machine, name string) string {
	if proto.IsExternalLauncher(name) {
		agent, _ := c.externalLauncherAgent(ctx, machine, name)
		return agent
	}
	if AssistantKind(name) != "" {
		return name
	}
	if m, managed := c.ManagedOn(ctx, machine, name); managed {
		return m.AgentType()
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	picker, err := c.PickerLaunchers(cctx, machine)
	if err != nil {
		return ""
	}
	for _, l := range picker {
		if l.Name == name {
			return cmp.Or(l.AgentType, l.Agent)
		}
	}
	return ""
}

// HonorsPreassignedSessionID reports whether a headless assistant start on machine is guaranteed to run on native
// Claude Code CLI, the only execution path that honors new_session_id for ordinary conversation_new starts
// (node/assistant.go). Runtime-backed Claude launchers, Codex, unknown, external, orchestrator, or non-native-Claude
// fallback starts return false so the caller uses baseline correlation instead of binding an unused minted ID.
func (c *Component) HonorsPreassignedSessionID(ctx context.Context, machine, launcher string, requireLauncher bool) bool {
	launcherFromProvider := func(provider string) string {
		if name, ok := strings.CutPrefix(strings.TrimSpace(provider), "launcher."); ok {
			return strings.TrimSpace(name)
		}
		return ""
	}
	var (
		rawListing    MachineLauncherListing
		picker        []assistantwire.ConfiguredLauncher
		pickerChecked bool
		pickerKnown   bool
	)
	loadPicker := func() bool {
		if !pickerChecked {
			pickerChecked = true
			cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
			defer cancel()
			res, err := c.machineLauncherListing(cctx, machine, "")
			if err == nil && res.Launchers != nil && !res.Partial && !res.HostRuntime {
				list, _ := c.MachineLaunchersFrom(cctx, machine, res, true)
				rawListing, picker, pickerKnown = res, c.pickerLaunchersFrom(cctx, machine, list), true
			}
		}
		return pickerKnown
	}
	nativeClaude := func(candidate string) bool {
		if candidate == "" || proto.IsExternalLauncher(candidate) {
			return false
		}
		if !loadPicker() {
			return false
		}
		for _, env := range rawListing.Launchers {
			if env.Name == candidate && RuntimeSource(env.Source) {
				return false
			}
		}
		if c.LauncherAgent(ctx, machine, candidate) != "claude" {
			return false
		}
		if m, managed := c.ManagedOn(ctx, machine, candidate); managed {
			if m.Kind == proto.KindFallback {
				return false
			}
			if m.Kind == "api" {
				return MessagesAPI(m.API)
			}
			return m.AgentType() == "claude"
		}
		for _, l := range picker {
			if l.Name == candidate {
				return !RuntimeSource(l.Source)
			}
		}
		return false
	}
	name := strings.TrimSpace(launcher)
	if name == "" {
		p, err := c.ModelPurposeDef(ctx, "assistant")
		if err != nil {
			return false
		}
		if machine != "" {
			p.MachineID = machine
		}
		first, record, err := c.resolveModelRecord(ctx, "assistant", nil)
		if err != nil || !first.Orchestrator.Empty() {
			return false
		}
		b, _, _, err := c.purposeBinding(ctx, "assistant", p, true, false, "")
		if err != nil || !b.Orchestrator.Empty() {
			return false
		}
		if !requireLauncher {
			for _, fb := range c.launcherFallbackChain(ctx, p, record) {
				if !nativeClaude(launcherFromProvider(fb.Provider)) {
					return false
				}
			}
		}
		if strings.TrimSpace(b.Provider) != "" {
			name = launcherFromProvider(b.Provider)
			if name == "" {
				return false
			}
		}
	}
	if name == "" {
		d, ok := c.host.Device(ctx, machine)
		if !ok || d.Engine != "claude" {
			return false
		}
		name = "claude"
	}
	if !nativeClaude(name) {
		return false
	}
	if requireLauncher {
		return true
	}
	_, fallbacks := c.LauncherRecovery(ctx, machine, name)
	for _, fb := range fallbacks {
		if !nativeClaude(fb) {
			return false
		}
	}
	return true
}

// LauncherRuntimeSource reports the runtime source of launcher name on machine when it is a
// runtime-sourced connection (RuntimeSource), or "" for native, managed, external, or unknown launchers.
func (c *Component) LauncherRuntimeSource(ctx context.Context, machine, name string) string {
	if name == "" || proto.IsExternalLauncher(name) {
		return ""
	}
	if _, managed := c.ManagedOn(ctx, machine, name); managed {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	picker, err := c.PickerLaunchers(cctx, machine)
	if err != nil {
		return ""
	}
	for _, l := range picker {
		if l.Name == name {
			if RuntimeSource(l.Source) {
				return l.Source
			}
			return ""
		}
	}
	return ""
}

type visitorStartKey struct{}

// WithVisitorStart notes for VisitorStartLauncher which setting of the owner's a visitor's start is under: the launcher of
// visitors' conversations (PurposeLarkxGuest) or of the Agents those start (PurposeLarkxGuestAgent).
func WithVisitorStart(ctx context.Context, purpose string) context.Context {
	return context.WithValue(ctx, visitorStartKey{}, purpose)
}

// visitorsLauncher says whether launcher is one the owner's setting of purpose, which visitors' starts are under, runs on
// machine: its first one or a fallback, of its own or of the setting it follows while it is empty.
func (c *Component) visitorsLauncher(ctx context.Context, purpose, machine, launcher string) bool {
	if !visitorsPurpose(purpose) {
		return false
	}
	p, err := c.ModelPurposeDef(ctx, purpose)
	if err != nil {
		return false
	}
	p.MachineID = machine
	ctx = c.withVisitorsHidden(ctx, purpose)
	is := func(provider string) bool { return provider == LauncherProvider(launcher) }
	first, record, err := c.resolveModelRecord(ctx, purpose, nil)
	if err != nil {
		return false
	}
	if is(first.Provider) || slices.ContainsFunc(c.launcherFallbackChain(ctx, p, record), func(b assistantwire.PurposeFallbackBinding) bool { return is(b.Provider) }) {
		return true
	}
	now, _, _, err := c.purposeBinding(ctx, purpose, p, true, false, "") // what stands for its first one: a pool's, a composite's
	return err == nil && is(now.Provider)
}

// visitorsPurpose: purpose is a setting that visitors' starts alone are under.
func visitorsPurpose(purpose string) bool {
	return purpose == PurposeLarkxGuest || purpose == PurposeLarkxGuestAgent
}

// withVisitorsHidden has a setting of visitors' (visitorsPurpose) find the launchers it names, hidden ones too: hiding takes
// one out of the pickers, not out of a setting. For any other purpose ctx is as it was.
func (c *Component) withVisitorsHidden(ctx context.Context, purpose string) context.Context {
	if hidden, err := c.hiddenNames(ctx); visitorsPurpose(purpose) && err == nil && len(hidden) > 0 {
		return WithUnhidden(ctx, hidden...)
	}
	return ctx
}

// hiddenNames are the launchers the owner hid, whatever ctx lets through (WithUnhidden).
func (c *Component) hiddenNames(ctx context.Context) (list []string, err error) {
	if st := c.host.Store(); st != nil {
		_, err = MemoSetting(ctx, st, LaunchersHiddenKey, &list)
	}
	return list, err
}

type scheduledDefaultKey struct{}

// WithScheduledDefault notes that the start is a scheduled task's that names no launcher, model, effort or tier of its own:
// it runs on what the owner's setting of purpose (TaskDefaultPurpose) says.
func WithScheduledDefault(ctx context.Context, purpose string) context.Context {
	return context.WithValue(ctx, scheduledDefaultKey{}, purpose)
}

// scheduledDefault says whether launcher is the one of the setting WithScheduledDefault noted, and not a substitute.
func (c *Component) scheduledDefault(ctx context.Context, launcher string) bool {
	purpose, _ := ctx.Value(scheduledDefaultKey{}).(string)
	if purpose == "" {
		return false
	}
	b, err := c.ResolveModel(ctx, purpose)
	return err == nil && b.Provider == LauncherProvider(launcher)
}

// UnreadLauncher is the agent VisitorStartLauncher answers for a launcher that only the computer's list tells what it is,
// while that list cannot be read. The start may be asked again.
const UnreadLauncher = "unread"

// VisitorStartLauncher resolves the route and the node capabilities needed to keep a visitor start. For a runtime that
// takes the id it is given it answers that runtime as the agent. A launcher the owner hid is refused, whoever names it,
// unless the setting the start is under (WithVisitorStart, WithScheduledDefault) runs on it.
func (c *Component) VisitorStartLauncher(ctx context.Context, machine, name, engine string, old, piStart, binding bool, announced func(capability string) bool) (string, string, bool) {
	purpose, _ := ctx.Value(visitorStartKey{}).(string)
	shown := cmp.Or(name, "claude")
	if hidden, err := c.hiddenNames(ctx); err != nil || slices.Contains(hidden, shown) && !c.visitorsLauncher(ctx, purpose, machine, shown) && !c.scheduledDefault(ctx, shown) {
		return "", engine, true
	}
	ctx = WithUnhidden(ctx, name) // what follows is told by what the launcher is, which hiding it does not change
	if name == "pi" || name == "pi-web" {
		if piStart && !old {
			picker, known, err := c.PickerLaunchersKnown(ctx, machine, "")
			if err == nil && known {
				for _, l := range picker {
					if l.Name == name && !l.RemoteAgent && cmp.Or(l.AgentType, l.Agent) == "pi" &&
						(name == "pi" && MachineSource(l.Source) || name == "pi-web" && l.Source == "pi-files" && l.Assistant) {
						return "pi", engine, true
					}
				}
			}
		}
		return "", engine, true
	}
	agent := c.LauncherAgent(ctx, machine, name)
	if agent != "agy" {
		source := c.LauncherRuntimeSource(ctx, machine, name)
		if capability := proto.VisitorRuntimeCapability(source); capability != "" {
			return source, engine, old || !announced(capability)
		}
		if proto.RuntimeTakesSessionID(agent) {
			// Only that agent's own runtime takes the id. This is another one of it (a user's own server), or what it is
			// cannot be told.
			if _, known, err := c.PickerLaunchersKnown(ctx, machine, ""); err != nil || !known {
				return UnreadLauncher, engine, true
			}
			return "", engine, true
		}
		return agent, engine, old || name == ClaudeDesktopLauncher || proto.IsExternalLauncher(name) || source != ""
	}
	if !old && binding && !proto.IsExternalLauncher(name) {
		list, _, known, err := c.MachineLaunchersOn(ctx, machine, "")
		if err == nil && known {
			for _, l := range list {
				if l.Name == name {
					return agent, engine, l.Agent != "agy" || !l.BuiltinCompanion || !l.Assistant || !l.GuestIsolation || l.RemoteAgent
				}
			}
		}
	}
	return agent, engine, true
}
