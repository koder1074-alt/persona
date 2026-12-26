package assistant

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/nwverse/persona/server/internal/assistant/channelroute"
	"github.com/nwverse/persona/server/internal/assistant/larkxdm"
	"github.com/nwverse/persona/server/internal/assistant/meetingbook"
	"github.com/nwverse/persona/server/internal/assistant/meetingtools"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/meetingsessionwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/prompts"
)

// Guest conversations (docs/assistant/assistant.md ("Guest conversations"), #5195): a conversation an extension opens to answer someone else
// for the user (the Feishu extension's auto replies) with POST /api/v1/assistant/conversations guest.tools. It runs in
// its own directory (guestDir: no CLAUDE.md, memory or skills of the assistant's), on the node with no built-in tools
// and only Persona's MCP server (node/assistant_guest.go), and here it is listed and may call only the connector tools
// it was given: none of the assistant's own (agents, mail, the knowledge base, conversations…), the phone's, Cua's or
// ego's. It gets no live snapshot either. Which conversations are guests, with their tools, is kept in the resident
// meeting-session service's guest book (settings key assistant.guests); a node's call it cannot tell about (the store
// unreadable) is refused. A group guest (bot_group, bot_guest.go) is a third kind the hub starts itself: one per chat
// and thread, listing the reply tool and the connector tools the owner named.

const guestsKey = "assistant.guests"

// guestDir is where guest conversations run, next to the assistant's directory, spelled as assistantRel is.
var guestDir = compat.StateDir + "/guest"

// maxGuestTools bounds guest.tools.
const maxGuestTools = 8

// GuestSpec is a guest conversation's guest: the connector tools it may use.
type GuestSpec struct {
	Tools []string `json:"tools"`
}

// The historical guest kind literals. They are the frozen meetingsessionwire.GuestKind values and stay named here so
// the root's callers and tests read the domain words; the resident service owns the closed vocabulary.
const (
	// guestKindBotHandoff is a proxy reply's guest (bot_handoff.go): one hub-owned tool, kept for guestKeep like any guest.
	guestKindBotHandoff = string(meetingsessionwire.GuestKindBotHandoff)
	// guestKindBotGroup is a non-owner's @bot the group access policy let through (bot_guest.go): the reply tool plus the
	// read-only connector tools the owner listed, kept for guestKeep like any guest.
	guestKindBotGroup = string(meetingsessionwire.GuestKindBotGroup)
)

// guestBook keeps only the larkx private-DM component in the root. The guest/room ledger itself lives in the one
// resident meetingsessionapp.Service (assistant.guests), reached through Service.meetingSession; there is no second
// map or lock here.
type guestBook struct {
	dm larkxdm.Service
}

// newGuestSessionID is the id the manager registers before asking the node to start. Claude Code lists the
// conversation's tools while it starts, which can be before assistant.send answers, so a node-generated id would leave
// its first list empty.
func newGuestSessionID() string {
	id := randomHex(16)
	return fmt.Sprintf("%s-%s-%s-%s-%s", id[:8], id[8:12], id[12:16], id[16:20], id[20:])
}

func (s *Service) guestBook() meetingbook.Port {
	return meetingbook.NewPort(s.meetingSession, s.defaultRoomTools)
}

// defaultRoomTools is the tool list a new meeting room starts with: the recording module's meeting tools plus the
// host's extra work tools; none of the meeting tools when the module is absent. The meetingbook.Port callback uses the
// same expression so the module's room registration and the root's stay equivalent.
func (s *Service) defaultRoomTools() []string {
	return append(s.meetingRoomToolNames(), meetingtools.WorkToolNames()...)
}

func (s *Service) guestSet(ctx context.Context, machine, id string, tools []string) error {
	return s.guestBook().GuestSet(ctx, machine, id, tools)
}
func (s *Service) guestSetRoom(ctx context.Context, machine, id, recording string, tools ...string) error {
	return s.guestBook().GuestSetRoom(ctx, machine, id, recording, tools...)
}
func (s *Service) guestSetHandoff(ctx context.Context, machine, id, handoff string, tools []string) error {
	return s.guestBook().GuestSetHandoff(ctx, machine, id, handoff, tools)
}
func (s *Service) guestSetGroup(ctx context.Context, machine, id, group string, tools []string) error {
	return s.guestBook().GuestSetGroup(ctx, machine, id, group, tools)
}
func (s *Service) guestAdoptRuntime(ctx context.Context, machine, placeholderID, runtimeID string) error {
	return s.guestBook().GuestAdoptRuntime(ctx, machine, placeholderID, runtimeID)
}
func (s *Service) guestEffectiveSession(ctx context.Context, machine, session string) string {
	return s.guestBook().EffectiveGuestSession(ctx, machine, session)
}
func (s *Service) guestDrop(ctx context.Context, id string) error {
	return s.guestBook().GuestDrop(ctx, id)
}
func (s *Service) roomOf(ctx context.Context, machine, session string) (string, bool, error) {
	return s.guestBook().RoomOf(ctx, machine, session)
}
func (s *Service) isRoom(session string) bool { return s.guestBook().IsRoom(session) }
func (s *Service) guestOf(ctx context.Context, machine, session string) ([]string, bool, error) {
	return s.guestBook().GuestOf(ctx, machine, session)
}
func (s *Service) guestKindOf(ctx context.Context, machine, session string) (string, bool) {
	kind, ok := s.guestBook().GuestKindOf(ctx, machine, session)
	return string(kind), ok
}

// isGuest is guestOf's answer alone, for what the node enforces for a guest by itself (no snapshot, the launcher and
// model it started on): a conversation that cannot be told about counts as an ordinary one, so the user's own
// conversations keep their snapshot and picks while the store is unreadable. Tools are refused instead
// (sessionMCPTools, guestRefuses).
func (s *Service) isGuest(ctx context.Context, machine, session string) bool {
	_, guest, err := s.guestOf(ctx, machine, session)
	if err != nil {
		s.logf("assistant: %v", err)
	}
	return guest
}

// checkGuest validates guest.tools: one to maxGuestTools names, each a connector's tool (an extension's), none of the
// assistant's own, the phone's, Cua's or ego's.
func (s *Service) checkGuest(ctx context.Context, g *GuestSpec) error {
	if g == nil {
		return nil
	}
	return larkxdm.ValidateGuestTools(g.Tools, maxGuestTools, func(name string) bool {
		return s.ext != nil && s.ext.ConnectorTool(name) && !s.isOwnTool(ctx, name)
	})
}

func (s *Service) visitorOfNonGuest(ctx context.Context, machine, id string) string {
	if s.isGuest(ctx, machine, id) {
		return ""
	}
	return s.visitor(ctx, machine, id)
}
func (s *Service) isConfirmedVisitor(ctx context.Context, machine, id string) bool {
	root := s.visitorOfNonGuest(ctx, machine, id)
	return root != "" && root != larkxdm.Unsure
}

func (s *Service) nodeSupportsVisitor(machine string) bool {
	nodes, ok := s.logicalHistory().PhysicalDevices().(nodeAnnouncer)
	return !ok || !s.devs.Has(machine) || nodes.NodeAnnounced(machine, nodeproto.VisitorIsolation)
}

// guestPrepare makes a guest conversation's directory on machine and says where it is. A node that does not know
// guest conversations refuses: nothing starts there. workspace marks a scoped research guest that has read tools.
func (s *Service) guestPrepare(ctx context.Context, machine string, workspace bool) (string, error) {
	hello := s.hello(ctx)
	md := prompts.RenderAssistantGuestClaudeMD(prompts.AssistantGuestClaudeMD{Owner: strings.TrimSpace(hello.Owner), Assistant: hello.AssistantName, Language: answerLanguage(hello.Locale), Workspace: workspace})
	var prep struct {
		Cwd string `json:"cwd"`
	}
	if err := s.call(ctx, machine, DeviceAssistantGuestPrepare, map[string]any{"dir": guestDir, "claude_md": md}, &prep); err != nil {
		if strings.Contains(err.Error(), "unknown method") {
			return "", badRequest(i18n.Err("assistant-start.guest_node_too_old"), s.lang(ctx))
		}
		return "", err
	}
	if prep.Cwd == "" {
		return "", errors.New("the node prepared no guest directory")
	}
	return prep.Cwd, nil
}

func (s *Service) handoffOf(ctx context.Context, machine, session string) (string, bool, error) {
	return s.guestBook().GuestTargetOf(ctx, machine, session, meetingsessionwire.GuestKindBotHandoff)
}

func larkxComponent(s *Service) *larkxdm.Service {
	s.guests.dm.Bind(larkxDMHost{s: s}, larkxdm.WithWorkspaceHost(larkxDMHost{s: s}), larkxdm.WithThreadBinder(larkxDMHost{s: s}))
	s.guests.dm.SetUnrestrictedPolicy(larkxdm.SettingsPolicy(s.savedSettings, func(v Settings) *bool { return v.LarkxGuestFullSessionUnrestricted }))
	return &s.guests.dm
}

func (s *Service) groupGuestOf(ctx context.Context, machine, session string) (string, bool, error) {
	return s.guestBook().GuestTargetOf(ctx, machine, session, meetingsessionwire.GuestKindBotGroup)
}

// larkxDMHost is the root-side adapter the larkxdm component needs from Service. It stays in the root package
// because it reaches private Service wiring (store, Start, appCall, device call, guest book).
type larkxDMHost struct{ s *Service }

func (h larkxDMHost) Store() larkxdm.Store                 { return h.s.store() }
func (h larkxDMHost) MachineID(ctx context.Context) string { return h.s.settings(ctx).MachineID }
func (h larkxDMHost) KnowledgeDir() string                 { return h.s.knowledge.Dir() }
func (h larkxDMHost) Owner(ctx context.Context) string     { return h.s.owner(ctx) }
func (h larkxDMHost) Locale(ctx context.Context) string    { return h.s.hello(ctx).Locale }
func (h larkxDMHost) Lang(ctx context.Context) i18n.Lang   { return h.s.lang(ctx) }
func (h larkxDMHost) Logf(f string, a ...any)              { h.s.logf(f, a...) }
func (h larkxDMHost) SendOnce(ctx context.Context, machine string, params map[string]any) error {
	return h.s.sendOnce(ctx, machine, params)
}
func (h larkxDMHost) AppCall(ctx context.Context, app, method string, p, out any) error {
	return h.s.appCall(ctx, app, method, p, out)
}

func (h larkxDMHost) SessionReusable(ctx context.Context, machine, session string) bool {
	s, eff := h.s, h.s.guestEffectiveSession(ctx, machine, session)
	arch, ok, _ := s.archivedRow(ctx, machine, eff)
	_, deleted, _ := s.deletedConversation(ctx, machine, eff)
	sess, p, err := s.sessionState(ctx, machine, eff)
	return larkxdm.SessionReusableCheck(s.isArchived(session) || eff != session && s.isArchived(eff), ok && arch.Archived, deleted, err != nil, p == sessionPresenceMissing, p == sessionPresencePresent, sess.Archived, sess.IsDeleted())
}
func (h larkxDMHost) MemoryContents(ctx context.Context, names []string) (map[string]string, error) {
	return larkxdm.DecodeMemoryList(func(out any) error { return h.s.memory(ctx, map[string]any{"op": "list", "names": names}, out) })
}
func (h larkxDMHost) StartGuest(ctx context.Context, machine, id, key, prompt string, tools []string, purpose string, fullSession, unrestricted bool) (string, error) {
	s, run := h.s, func(p StartParams) (string, error) { sess, err := h.s.Start(ctx, p); return sess.SessionID, err }
	return larkxdm.RunStartGuest(fullSession, tools,
		func() (string, error) {
			visitor, dmVisitor := larkxdm.FullStartVisitor(unrestricted, id)
			return run(StartParams{Text: prompt, MachineID: machine, NewSessionID: id, Origin: OriginChannel, OriginRef: "larkx", Visitor: visitor, Purpose: purpose, DMVisitor: dmVisitor})
		},
		func(t []string) error { return larkxdm.RegisterGuest(ctx, s.meetingSession(), machine, id, key, t) },
		func(t []string) (string, error) {
			return run(StartParams{Text: prompt, MachineID: machine, GuestTools: t, GuestLarkxDM: key, NewSessionID: id, Origin: OriginChannel, OriginRef: "larkx", Purpose: purpose})
		},
		func() { _ = s.guestDrop(context.WithoutCancel(ctx), id) }, machine, key, id, larkxdm.GuestLookup(ctx, s.meetingSession()))
}
func (h larkxDMHost) KnowsSession(ctx context.Context, key, requestSession, session string) bool {
	return larkxdm.KnowsGuestSession(key, requestSession, session, larkxdm.GuestLookup(ctx, h.s.meetingSession()))
}
func (h larkxDMHost) Audit(ctx context.Context, a, reason string, turn assistantwire.LarkxDMGuestTurn, session string) {
	_ = h.s.appCall(ctx, AppPlugins, assistantwire.PluginsLarkxDMAudit, larkxdm.AuditPayload(a, reason, turn, session), nil)
}
func (h larkxDMHost) SendAnswer(ctx context.Context, chatID, requestID, text, class string) error {
	return h.s.appCall(ctx, AppChannels, ChannelsSend, larkxdm.SendPayload(chatID, requestID, text, class), nil)
}
func (h larkxDMHost) BindFullSessionThread(ctx context.Context, chat, root, machine, session string) bool {
	s := h.s
	if !larkxComponent(s).HasFullSession(ctx, session) {
		return false
	}
	v, ok := s.pluginChannel(ctx, larkxdm.Channel)
	if !ok {
		return false
	}
	route := guestThreadRoute{s, v, channelroute.GuestThreadMessage(chat, root)}
	return larkxdm.BindGuardedThread(ctx, h, route.inspect, route.commit, chat, root, machine, session)
}

// guestThreadRoute inspects and commits the larkx anchor route under the channel lock.
type guestThreadRoute struct {
	s       *Service
	view    channel.View
	message channel.Message
}

func (r guestThreadRoute) inspect(_, _ string) larkxdm.GuestThreadSnapshot {
	s := r.s
	s.chans.mu.Lock()
	defer s.chans.mu.Unlock()
	s.loadChannelsLocked(context.Background())
	if !s.chans.loaded {
		return larkxdm.GuestThreadSnapshot{}
	}
	p := s.chans.prefsForUpdate(larkxdm.Channel)
	k, ttl := channelroute.For(r.view, p.ThreadMode).Keys(r.message), channelroute.ThreadIdleTTL(p.ThreadIdleHours)
	return channelroute.NewGuestThreadSnapshot(
		true, k.Primary(), s.chans.bindings.Generation(larkxdm.Channel),
		channelroute.GuestOccupants(p.ThreadTopics, k, s.chans.clock().UTC(), ttl),
	)
}

func (r guestThreadRoute) commit(snapshot larkxdm.GuestThreadSnapshot, machine, session string) bool {
	s, id := r.s, larkxdm.Channel
	s.chans.mu.Lock()
	defer s.chans.mu.Unlock()
	s.loadChannelsLocked(context.Background())
	if !s.chans.loaded || s.chans.bindings.Generation(id) != snapshot.Generation() {
		return false
	}
	p := s.chans.prefsForUpdate(id)
	k, ttl := channelroute.For(r.view, p.ThreadMode).Keys(r.message), channelroute.ThreadIdleTTL(p.ThreadIdleHours)
	current := channelroute.GuestOccupants(p.ThreadTopics, k, s.chans.clock().UTC(), ttl)
	if channelroute.GuestOwnershipChanged(snapshot.Owners(), current) {
		return false
	}
	for _, o := range current {
		if o.Known() && s.chans.topicQueued(id, o.TopicID()) {
			return false
		}
	}
	b, err := s.resolveThreadBindingLocked(context.Background(), id, r.message, r.view, s.saveChannelsLocked)
	if err != nil || !b.isThread() {
		return false
	}
	prefs, ok := s.chans.refreshedThreadPrefs(b, machine, session)
	return ok && s.saveChannelsLocked(id, prefs) == nil
}
func (h larkxDMHost) caller() *outsideCaller {
	key, kind := larkxdm.DecisionCaller()
	return &outsideCaller{key: key, kind: kind}
}
func (h larkxDMHost) RaiseDecision(ctx context.Context, req assistantwire.OutsideDecisionRequest) (string, error) {
	d, _, err := h.s.raiseOutsideDecision(ctx, h.caller(), req)
	return d.ID, err
}
func (h larkxDMHost) WithdrawDecision(ctx context.Context, id string) error {
	_, err := h.s.withdrawOutsideDecision(ctx, h.caller(), id)
	return err
}
func (h larkxDMHost) ReviewModel(ctx context.Context, system, question, answer string) (string, string, error) {
	return larkxdm.RunReviewModel(question, answer, func(u string, out any) error {
		return h.s.models().PurposeModel("inbox.triage").JSONMaxNoThinking(ctx, system, u, 300, out)
	})
}

// StopGuestSession stops a revoked research guest; a retired/missing session is success, a transport failure is retried.
func (h larkxDMHost) StopGuestSession(ctx context.Context, machine, session string) bool {
	return larkxdm.StopRevokedGuest(ctx, machine, session, func(c context.Context) error {
		return h.s.call(c, machine, deviceSessionStop, map[string]any{"session_id": session}, nil)
	}, retirementPaneMissing, h.s.logf)
}

var (
	_ larkxdm.Host          = larkxDMHost{}
	_ larkxdm.WorkspaceHost = larkxDMHost{}
)
