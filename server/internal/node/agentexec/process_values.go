package agentexec

import (
	"cmp"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/nodeproto"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// MessageID is the id a message goes into Claude Code under.
type MessageID string

// TurnInput is the message an input to a conversation carries, as its send named it: its client_msg_id and its
// relay once_id (either may be empty). The node names it in its report of the turn that runs the input
// (nodeproto.EventSessionTurn), so the manager can give that turn the message's external-data mark.
type TurnInput struct {
	ClientMsgID wireids.ClientMsgID
	OnceID      assistantwire.RelayOnceID
	HeldID      MessageID // set until a held message is written once
}

// MessageID is the id a message goes into Claude Code under, fresh but for a held one's first write: that has its own, by which the
// transcript tells whether it arrived when the node ended before it noted so. The input is what is left to write again.
func (in TurnInput) MessageID(fresh string) (MessageID, TurnInput) {
	id := cmp.Or(in.HeldID, MessageID(fresh))
	in.HeldID = ""
	return id, in
}

// ReplacementAsk is what a send wants its conversation's process to be, with what only the node knows of the process it has.
type ReplacementAsk struct {
	Launcher, Origin, Want                            string // want: the permission mode
	Visitor, Router                                   bool
	RoutineChanged, CategoriesStale, WritePolicyStale bool
	OtherTools, Joins                                 bool // it needs another tool set; it goes in behind a message that joined p
	ExecutionChanged, McpSchemaStale, RunningSubagent bool
	KeepSettings, EditHeldElsewhere                   bool // the settings asked for wait; something besides p's work holds them
}

// ReplacementNeed is how the process differs from what the send wants, and whether it works (active), so that a new one
// would lose something. keepSettings: the settings asked for still wait; settingsAsked: the new process takes them.
type ReplacementNeed struct {
	OriginChanged, VisitorChanged, SupervisionSwitch, SameRoleRevision, RoleChanged bool
	Foreground, Compacting, Active, PendingAsks, KeepSettings, SettingsAsked        bool
	StyleWas                                                                        string
	CleanCodexTasks, TasksEmpty                                                     bool
	TasksRevision                                                                   uint64
}

// ProcessRow is what the session list shows of a process.
type ProcessRow struct {
	Busy                     bool
	Updated, ParentTextAt    time.Time
	TurnError                TurnFailure
	Queued                   []string // queued: typed while it works and not taken yet (assistant_queue.go)
	QueuedInternal           int      // real internal inputs omitted from Queued; never their text
	Withdrawable             []proto.QueuedInput
	Interactive, ChecksQueue bool // interactive Claude Code lists no queue
	Tasks                    []proto.BackgroundTask
	Model                    string
}

// StartedMessage is what a message_start changed. had: live text of the last message was cleared; resumed: the
// conversation was idle; first and plausible: of the request's usage; background: a background supervisor's.
type StartedMessage struct{ Had, Resumed, First, Plausible, Background bool }

// TurnResult is a turn's result line. recovering: a recovery goes on with the turn; failure: the words of a failed one;
// lost: why a new conversation's first turn left no record.
type TurnResult struct {
	Recovering, Succeeded bool
	Result, InterruptAt   string
	Failure               TurnFailure
	Lost                  string
}

// EndedTurn is what a result line ended: the turn, and the compaction that ran.
type EndedTurn struct {
	Compaction, CompactCanceled bool
	CompactLang                 string // of the one who asked for it
	ReportsTurns                bool   // Claude Code says which turn runs each message
	Context                     int
	WindowChanged               bool
	Window, IdleAt              int
	Unanswered                  string // for the log: the turn ended with no reply
}

// ProcessInput is one user message written to claude: its id, what the user wrote and the message's content
// (the live snapshot, any images, the words) to write it again.
type ProcessInput struct {
	DeliveryID wireids.ClientMsgID // Stable across fresh CLI lifecycle IDs.
	HubAt      time.Time           // Original hub receipt, unchanged across process starts and queue rewrites.
	ID         MessageID
	Text       string
	Images     []proto.Image
	Content    MessageContent
	Queued     bool      // Claude Code said it queued it, and has not started it yet
	At         time.Time // when it was written
	// supervision: the message came from the manager as a supervision message (its structured message source, not its
	// words), so the manager can take it back while it has not started (assistantCancelSupervision).
	Supervision bool
	SkillOwner  string // whose skills text picks from (withSkillOwner), "" when it picks none
	BeforeWrite func() error
	// urgent: inserted through the opt-in urgent A2A channel so subsequent normal inputs stay behind it.
	Urgent  bool
	Back    bool      // taken back before it started (stopForRewind)
	Turn    TurnInput // the message it carries, for the report of the turn that runs it (turnStarted)
	MidTurn bool      // written while a turn ran: that turn ends without it, so it can be taken back before it is typed
	// recoverID: the app's original delivery ID for an ordinary TUI input
	RecoverID wireids.ClientMsgID
}

// AskedTurn is what the turn p runs, or just ran, was asked on and answered by, for the rules of its recovery.
type AskedTurn struct {
	ReplyModel     string
	RepliedAt      time.Time
	Busy, Compacts bool // compacts: a compaction runs, whose failure starts no recovery
}

// Settling is what one look at whether p may be let go found. gone: it exited already, or stop: nothing holds it any
// more; wait is how long it still has to be quiet.
type Settling struct {
	Alive, Working, Stop bool
	Wait                 time.Duration
}

// TurnID is the id Codex gave a turn.
type TurnID string

type QuietTurn struct {
	ID  TurnID
	Out int64
}

// LastState is how an exited process left its turn.
type LastState struct {
	Busy, Interrupted bool
	TurnErr           TurnFailure
	StopReason        string
	Unread            error
	Stderr            []string
}

// CategoriesState is the last manager-attested categories state for one assistant conversation.
type CategoriesState struct {
	Value string
	Known bool
}

// CodexModelEfforts is what model/list says about a model's efforts.
type CodexModelEfforts struct {
	Levels []string            // weakest first; empty: it takes none
	Def    string              // what it runs with when the thread sets none
	Tiers  []proto.ServiceTier // native model/list speed choices
}

// Identity is the value-only launch and liveness snapshot of one assistant
// process. It grants no execution right and carries no process or connection.
type ProcessIdentity struct {
	ID             SessionID
	Key            string // provisional index key when found through one
	Launcher       string
	Agent          string // family: "claude" or "codex"
	Cwd            string
	Origin         string
	Alive          bool
	PID            int
	PIDStart       string
	Direct         bool
	ToolSet        string
	DeclaredWindow int
	ConfigDir      string
	ModelRoutine   string
}

// Status separates registration from liveness. Registered means the formal
// session index still names the process: a registered process can already have
// exited, and Alive is what the callers that need a running process check.
type ProcessStatus struct {
	Registered bool
	Alive      bool
	Ready      bool
	Busy       bool
	Agent      string
	Mode       string
	ModeNote   string
}

// PIDRoot is one attributable process root the node runs for the assistant.
type PIDRoot struct {
	PID     int
	Session string    // formal index key for Active entries
	ID      SessionID // the process's own id
	Key     string    // provisional index key for Keys entries
	CXKey   string    // the Codex connection key when present
	Visitor string    // the visitor id a Codex connection reports
	Start   string    // pid start mark
	Cwd     string
}

// CodexMessage is any line from the app-server: a response (id + result / error), a notification (method + params)
// or a request to us (id + method + params).
type CodexMessage struct {
	ID     CodexRequestID        `json:"id"`
	Method string                `json:"method"`
	Params CodexPayload          `json:"params"`
	Result CodexPayload          `json:"result"`
	Error  *nodeproto.CodexError `json:"error"`
}

// CodexAsk is one request of the app-server's own (an approval, a question) the node has not answered yet, as a
// handover carries it.
type CodexAsk struct {
	ID        CodexRequestID `json:"id"`
	Method    string         `json:"method"`
	Params    CodexPayload   `json:"params,omitempty"`
	ExpiresAt time.Time      `json:"expires_at"`
}

// SpareNeed is what a conversation about to start needs of a process kept warm for it. A warm one was started for an
// ordinary conversation, with the built-in tools and memory of one.
type SpareNeed struct {
	Launcher, Cwd string
	Fingerprint   string // of its execution on the process's launcher
	WritePolicy   proto.AssistantWriteBoundary
	SameProfile   bool // Claude Code: the process runs in its configuration directory
	MCPRevision   string
	Categories    CategoriesState
	// ToolSearchRefused: the process's endpoint refused tool search since it started (#10365).
	ToolSearchRefused bool
}

// ControlRequestID names a control request the node sent Claude Code.
type ControlRequestID string

// ControlResponse is Claude Code's answer to one.
type ControlResponse struct {
	RequestID ControlRequestID `json:"request_id"`
	Subtype   string           `json:"subtype"`
	Error     ControlError     `json:"error"`
	Response  ControlPayload   `json:"response"` // what a request answers besides success (cancel_async_message's cancelled)
}
