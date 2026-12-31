package codexhome

import (
	"path/filepath"

	"github.com/nwverse/persona/server/internal/host"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// AgentSnapshot is the live agent record the row projection needs.
type AgentSnapshot struct {
	agent       string
	paneID      string
	tabID       string
	workspaceID string
	agentStatus string
}

// NewAgentSnapshot builds an agent snapshot.
func NewAgentSnapshot(agent, paneID, tabID, workspaceID, agentStatus string) AgentSnapshot {
	return AgentSnapshot{agent: agent, paneID: paneID, tabID: tabID, workspaceID: workspaceID, agentStatus: agentStatus}
}

// OwnerSnapshot is the connected app-server owner and its joined thread facts
// the unavailable-row projection needs.
type OwnerSnapshot struct {
	instanceID string
	status     string
	joined     bool
	parent     string
	turn       string
	title      string
	cwd        string
	model      string
	effort     string

	queueEdit    *bool
	queueSendNow *bool
}

// NewOwnerSnapshot builds an owner/thread snapshot.
func NewOwnerSnapshot(
	instanceID, status, parent, turn, title, cwd, model, effort string,
	joined bool,
	queueEdit, queueSendNow *bool,
) OwnerSnapshot {
	return OwnerSnapshot{
		instanceID: instanceID, status: status, joined: joined, parent: parent, turn: turn,
		title: title, cwd: cwd, model: model, effort: effort,
		queueEdit: queueEdit, queueSendNow: queueSendNow,
	}
}

// RowPorts are the node lookups UnavailableRow needs. The node owns the agent
// registry, app-server owners and queue-control policy.
type RowPorts struct {
	agent func(id string) (AgentSnapshot, bool)
	owner func(id string) (OwnerSnapshot, bool)
	// withdrawn returns the queue messages the node knows were withdrawn for the session.
	withdrawn func(id string) []wireids.ClientMsgID
	// nativeCaps builds the full herdr native-pane capability set.
	nativeCaps func() *proto.SessionCapabilities
}

// NewRowPorts builds the row projection ports.
func NewRowPorts(
	agent func(id string) (AgentSnapshot, bool),
	owner func(id string) (OwnerSnapshot, bool),
	withdrawn func(id string) []wireids.ClientMsgID,
	nativeCaps func() *proto.SessionCapabilities,
) RowPorts {
	return RowPorts{agent: agent, owner: owner, withdrawn: withdrawn, nativeCaps: nativeCaps}
}

// UnavailableRow preserves the identity and last confirmed context of a home
// the scan could not read, while reclassifying its status as unknown. A live
// herdr pane and a connected app-server owner can still keep their controls and
// current facts; history I/O and a live turn stay separate sources.
func UnavailableRow(s proto.Session, p RowPorts) proto.Session {
	row := proto.Session{
		SessionID: s.SessionID, Agent: s.Agent, AgentName: s.AgentName, AgentSurface: s.AgentSurface,
		Title: s.Title, Cwd: s.Cwd, WorkspaceCwd: s.WorkspaceCwd, RepoRoot: s.RepoRoot, Worktree: s.Worktree,
		Branch: s.Branch, Model: s.Model, RequestedModel: s.RequestedModel, PermissionMode: s.PermissionMode,
		Effort: s.Effort, Efforts: s.Efforts, ServiceTier: s.ServiceTier, ServiceTiers: s.ServiceTiers,
		LastText: s.LastText, UpdatedAt: s.UpdatedAt, Rev: s.Rev,
		ContextTokens: s.ContextTokens, ContextWindow: s.ContextWindow,
		StartedByPersona: s.StartedByPersona,
		// A scan gap is not consumption; keep the last confirmed native queue for reloads.
		Queued: s.Queued, QueuedRelayed: s.QueuedRelayed,
		SourceKind: s.SourceKind, SourceInstanceID: s.SourceInstanceID, SourceThreadID: s.SourceThreadID,
		ParentThreadID: s.ParentThreadID, ParentSessionID: s.ParentSessionID, RootSessionID: s.RootSessionID,
		IsSubagent: s.IsSubagent, Status: proto.StatusUnknown, Capabilities: &proto.SessionCapabilities{},
	}
	if cid := s.CreationID(); cid != "" {
		row.SetCreationID(cid)
	}
	if s.AgentIntroduced() {
		row.SetAgentIntroduced(true)
	}
	if withdrawn := p.withdrawn(s.SessionID); len(withdrawn) > 0 {
		row.SetWithdrawnQueuedIDs(withdrawn)
	} else if len(s.WithdrawnQueuedIDs()) > 0 {
		row.SetWithdrawnQueuedIDs(s.WithdrawnQueuedIDs())
	}
	row.SetQueuedInternal(s.QueuedInternal())
	row.SetQueuedInternalUnconfirmed(s.QueuedInternalUnconfirmed())
	// A history gap does not remove a live native pane. Only a healthy row for the
	// same pane can retain its controls; a failed revalidation removes that evidence.
	agent, live := p.agent(s.SessionID)
	if live && agent.agent == "codex" && s.PaneID != "" && s.PaneID == agent.paneID {
		kind := host.ParsePane(agent.paneID).Kind
		if kind == host.Herdr || kind == host.HerdrCore {
			row.PaneID, row.TabID, row.WorkspaceID = agent.paneID, agent.tabID, agent.workspaceID
			row.Host = s.Host
			row.SpaceKind, row.SpaceID, row.SpaceName, row.SpaceIndex = s.SpaceKind, s.SpaceID, s.SpaceName, s.SpaceIndex
			row.SlotID, row.SlotIndex, row.SlotName = s.SlotID, s.SlotIndex, s.SlotName
			row.PaneIndex = s.PaneIndex
			row.Status = s.Status
			if agent.agentStatus != "" {
				row.Status = agent.agentStatus
			}
			row.Capabilities = p.nativeCaps()
		}
	}
	// History I/O and a live turn are separate sources. A unique connected owner
	// still knows the current turn even when its rollout directory cannot be read.
	// Operation authority comes from that owner, never from the cached capabilities.
	if owner, found := p.owner(s.SessionID); found {
		row.SourceKind, row.SourceInstanceID, row.Status, row.Attached = "codex_app_server", owner.instanceID, owner.status, owner.joined
		row.Capabilities = &proto.SessionCapabilities{Read: true,
			Send: owner.parent == "", Attach: owner.parent == "", Approve: owner.joined, Interrupt: owner.turn != "" && owner.parent == ""}
		row.Capabilities.QueueEdit, row.Capabilities.QueueSendNow = owner.queueEdit, owner.queueSendNow
		// A startup dialog can block the revalidated terminal before a turn exists.
		// Keep the owner's controls and only carry the live pane's terminal evidence.
		if row.PaneID != "" && agent.agentStatus == proto.StatusBlocked && owner.parent == "" && owner.turn == "" && owner.status != proto.StatusWorking {
			row.Status, row.Capabilities.Terminal = proto.StatusBlocked, true
		}
		if owner.parent == "" && (!live || agent.agent != "codex" || owner.joined) {
			row.Capabilities.Model = proto.Bool(true)
		}
		if owner.title != "" {
			row.Title = owner.title
		}
		if owner.cwd != "" {
			row.Cwd = owner.cwd
		}
		if owner.model != "" {
			row.Model = owner.model
		}
		if owner.effort != "" {
			row.Effort = owner.effort
		}
		row.ParentThreadID = firstNonEmpty(owner.parent, row.ParentThreadID)
	}
	// Preserve explicit queue denials without restoring cached operation authority.
	// A missing flag enables legacy client defaults; current owner flags take precedence.
	if s.Capabilities != nil {
		if row.Capabilities.QueueEdit == nil && s.Capabilities.QueueEdit != nil && !*s.Capabilities.QueueEdit {
			row.Capabilities.QueueEdit = s.Capabilities.QueueEdit
		}
		if row.Capabilities.QueueSendNow == nil && s.Capabilities.QueueSendNow != nil && !*s.Capabilities.QueueSendNow {
			row.Capabilities.QueueSendNow = s.Capabilities.QueueSendNow
		}
	}
	return row
}

func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// LiveRow is a live pane's row as remembered for a later unreadable list, with the identity the pane does not report
// taken from the thread's previous row (zero when there is none).
func LiveRow(row, prev proto.Session, thread string) proto.Session {
	row.SourceKind = firstNonEmpty(row.SourceKind, prev.SourceKind, "codex_history")
	row.AgentName = firstNonEmpty(row.AgentName, prev.AgentName)
	row.AgentSurface = firstNonEmpty(row.AgentSurface, prev.AgentSurface)
	row.Title = firstNonEmpty(row.Title, prev.Title)
	row.SourceThreadID = firstNonEmpty(row.SourceThreadID, thread)
	return row
}

// RowTitle is the title a row shows: its own, else its directory's name, else the agent's.
func RowTitle(title, cwd string) string {
	if title == "" && cwd != "" {
		return filepath.Base(cwd)
	}
	return firstNonEmpty(title, "Codex")
}
