package assistant

import (
	"cmp"
	"encoding/json"
	"io"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/node/agentexec"
	"github.com/nwverse/persona/server/internal/node/agentexec/modelswitch"
	"github.com/nwverse/persona/server/internal/node/assistant/tuisubmit"
	"github.com/nwverse/persona/server/internal/node/assistant/turnend"
	"github.com/nwverse/persona/server/internal/node/mcpcatalog"
	"github.com/nwverse/persona/server/internal/node/nodekit"
	"github.com/nwverse/persona/server/internal/node/resident"
	"github.com/nwverse/persona/server/internal/node/runtimeextras"
	"github.com/nwverse/persona/server/internal/node/sessionexec/assistant"
	"github.com/nwverse/persona/server/internal/node/sessionexec/record"
	"github.com/nwverse/persona/server/internal/node/steerrest"
	"github.com/nwverse/persona/server/internal/node/subagentlife"
	"github.com/nwverse/persona/server/internal/osproc"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

type Process struct {
	// start is what it was started with, fixed for the process. What can change since is a field of its own below, and
	// start leaves it out.
	start   agentexec.ProcessStart
	opening *record.OpeningRecord // the opening record it was started on, nil for none

	cacheProxy    WarmProxy
	runner        *Runner
	runnerAdopted atomic.Bool // hot takeover (keeper adoption / runner restore), not a fresh spawn (#41396)
	id            string
	cx            *CodexConn
	cmd           *exec.Cmd
	stdin         io.WriteCloser
	exitCh        chan struct{}
	cleaned       chan struct{} // closes after exited, once its runner is done with its files (nodeassistant.ReportExit)
	// exitDone closes once the exit-watcher goroutine finishes post-exit notifications (recordAssistantExitError,
	// emitDelta, notifySessions), after exited has already closed.
	exitDone chan struct{}
	// reaped is set as soon as Wait returns, before the process group is swept and exited closes: the system may give
	// its pid to another process from then on, so it no longer names this conversation (attributable).
	reaped      atomic.Bool
	outlived    atomic.Bool // Outlived
	mcpStartup  mcpcatalog.ClaudeStartup
	startNotice mcpcatalog.TurnNotice
	// categories is the (PERSONA_CATEGORIES value, known) state its commands start with (categories_env.go): from the immutable
	// categoriesFile once its hook said so (categoriesLive), else fixed at its start. Under mu, with categoriesLive.
	categories     agentexec.CategoriesState
	categoriesLive bool
	// guestLaunchDone: the one-shot pre-start launcher.env bootstrap for a local Claude guest has completed.
	guestLaunchDone atomic.Bool
	// origin is set before the process can make its first model tool call, including while Codex still has a proc-* id.
	from string
	// stderrDone closes when its stderr ends (watchAssistantStderr has read all of it): what a failed start printed
	// is complete only then. nil for Codex.
	stderrDone chan struct{}
	stdoutDone *nodekit.DoneOnce // closes when the Claude stdout reader reaches EOF; nil for an adopted runner's
	// ready closes at its first JSON line on stdout (claude): it started. nil for Codex.
	ready        chan struct{}
	readyOnce    sync.Once
	shellReadyAt time.Time // guarded by mu; shell init completed, before invoking the launcher
	stopReason   string    // guarded by mu; a node-initiated startup/control failure
	unreadErr    error     // guarded by mu; stdout scanner error that forced StopUnreadAssistant

	wmu    sync.Mutex   // one writer on stdin at a time (messages and control requests)
	reqSeq atomic.Int64 // control request ids

	settingsMu sync.Mutex                                // serializes settings until their control responses arrive
	controls   map[string]chan agentexec.ControlResponse // guarded by mu

	mu          sync.Mutex
	mode        string // permission mode / effort level acknowledged by Claude (modes.go)
	effort      string
	model       modelswitch.Execution
	fingerprint string
	// turnRecovery belongs to the turn currently answering on this process. A newer request may cancel the
	// conversation-map entry, but must not rewrite this older turn's retry budget before its result arrives.
	turnRecovery    *Recovery
	catalogDigest   string // startup snapshot, protected by mu
	toolLists       ListedTools
	busy            bool
	turnInterrupted bool      // user-initiated Codex turn/interrupt for the active turn; cleared on turn start/completion
	interruptedAt   time.Time // latest result proving a turn was interrupted; matches the steer issued time (#33624)
	// finalMessage: message_delta reported end_turn. The process may still be busy until result, but a message
	// arriving in that gap is after the answer, not an interjection.
	finalMessage        bool
	lastActive          time.Time
	parentTextAt        time.Time       // last nonempty parent text, including a delta still waiting for flushPartial
	partial             strings.Builder // text of the assistant message being generated
	codexLiveItemID     string          // Codex agentMessage item id for live delta handoff
	codexLivePhase      string          // Codex agentMessage phase ("commentary", "final_answer", or "")
	codexStreaming      bool            // true while a Codex agentMessage is mid-stream before item/completed
	codexStartedTools   map[string]bool // non-message item ids currently in flight in the active turn
	codexPriorTools     map[string]bool // non-message item ids already in flight when the live message completed
	codexCompletedItems map[string]bool // Codex agentMessage item ids already completed in the active turn
	lastDelta           time.Time
	deltaSent           string // the partial text last sent (textAdded, textUnsent)
	deltaSentItemID     string // the Codex item id associated with deltaSent ("" for non-Codex/cleared)
	deltaArmed          bool   // a trailing send of the partial text is on its way (flushPartial)

	tasks           []string               // running background tasks and monitors (descriptions), from background_tasks_changed / task lifecycle
	taskDetails     []proto.BackgroundTask // live metadata (id, kind, description, startedAt) parallel to tasks
	taskTracker     subagentlife.Tracker   // reconciles background_tasks_changed with task_started/updated/notification
	tasksObserved   bool                   // an explicit background list was received; nil alone is not empty evidence
	tasksRevision   uint64                 // changes to background evidence, including invalidation
	tasksCleaning   int                    // outstanding Codex clean requests
	tasksSyncDone   chan struct{}
	tasksSyncAgain  bool
	taskStopPending atomic.Bool

	context       int // tokens in the conversation's context at its last request (claude), or after a compaction
	compactIdleAt int
	compacting    bool // an idle compaction is running (compactIdle)
	compacted     bool // compactIdle ran in this process: it is let go when idle again
	manual        bool // an explicit /compact (manual or idle-aware delivery): its end is reported
	requested     bool // its first request was logged

	compactLang     i18n.Lang
	compactCanceled bool // Claude reported a local cancellation before the command's result
	// compactionStartedAt is the StartedAt generation of the compaction this process is running (stamped from the
	// session record when compactAssistantProc/compactIdle start it). The stream completion readers clear the
	// compaction flags before they finalize the Running record, so sweepCompactions uses this generation to tell
	// that completion window apart from a replacement process that never ran the compaction (#21590 review P2).
	compactionStartedAt time.Time

	// release: the main conversation's release policy as the reaper last read it from its record (assistant_reap.go).
	release           ReleaseWindow
	releaseCompaction bool // the compaction before releasing the process reports its end
	// tui: started as interactive Claude Code through `personad assistant-tui` (assistant_tui.go). tuiNote: why it
	// runs claude -p although interactive was asked for (the bridge fell back, or a recent fallback holds new starts
	// off); "" when it runs as asked.
	tuiNote string
	// promptSuggestions: headless Claude was started with --prompt-suggestions (native_suggestion.go).
	promptSuggestions bool
	// lastTurnBackground records whether the latest turn was a background/automated delivery (supervision, wake,
	// routine, relay), suppressing native prompt suggestions for it. Guarded by mu.
	lastTurnBackground bool
	stderrTail         []string // its last assistantStderrTail stderr lines (watchAssistantStderr)
	claudeVersion      string   // the Claude Code its system/init named (claude_code_version), "" before it

	replyModel string
	// repliedAt: when replyModel last answered (assistant_recovery.go: a transient "model does not exist" on it).
	repliedAt time.Time

	// usageChecked: how far the transcript was checked for an impossible usage at the end of its turns
	// (assistant_usage.go); 0: from the start.
	usageChecked int64

	// Cleared with this process or its context. A successful result can race the write receipt.
	supervisionDecisions assistant.SupervisionDelivery

	turnError     string // the latest turn failed on the model service, as Codex's app-server said it (#2571)
	turnErrorKind string // proto.TurnErrorTransient, User or UsageLimit
	// firstTurnDir: a new conversation on a local launcher owes a record there after its first turn; firstTurnNote is the
	// turn error when it is not there. "" once looked at.
	firstTurnDir, firstTurnNote string

	// written: the user's messages written to Claude, in order, until its command_lifecycle says it started, cancelled
	// or finished them; the ones it said it queued are the conversation's queue (assistant_queue.go, #4342).
	written []agentexec.ProcessInput
	waiting []string // ids of the ones an interactive Claude Code's bridge has not started typing (inputWaiting)
	// lifecycle: it printed a command_lifecycle line, so it says what became of every message (Claude Code 2.1.322
	// says queued within a millisecond of the write, measured); until it says it, a message may still be on its way in
	// (workingLocked). turns: which turn it runs, as its reader sees its lines (the reports of turnStarted).
	lifecycle bool
	turns     runtimeextras.TurnState
	work      turnend.Work // what the running turn has done, for the line about one that ends with no reply; its reader's alone

	// owner routes via the stable Resident Router: one shared per resident process, rebound on reconnect, or private per proc standalone (#4259); zero in synthetic tests.
	owner resident.Owner[Connection]
	// stopped: stop() was called, so its exit waiter sweeps stragglers from its process group before it closes exited.
	stopFlag atomic.Bool
	watched  atomic.Bool // WatchedOn was called
	atEnd    []func()    // CleanUp lets go of these, in order; set before anything watches p

	// retire: a message that needs every tool (or carries a same-role supervision-policy text revision) went into
	// this process while it worked; it is let go once it settled (assistant_round.go roundSettled), so the next
	// message starts fresh. settleArmed: that look is on its way (settleSoon). retiring mirrors retire for lock-free
	// checks in Process.Read.
	retire, settleArmed bool
	retiring            atomic.Bool
	// awaited: a message that needs every tool waits for this round's process to end its turn (assistant_round.go
	// awaitRoundTurn); a Stop meanwhile ends the process at once and lets that message go in once it exited
	// (the interrupt path), and awaitStopped says so to the wait.
	awaited, awaitStopped bool
	// lastOut: the last output or turn send, as nanoseconds since born on the monotonic clock (printed, quiet).
	// reading: the line reader is on a line now, so the lines behind it are not read yet (Process.Read).
	lastOut atomic.Int64
	reading atomic.Int32
	// initSeen: it printed its system/init. Claude Code prints one as each turn starts (measured on 2.1.322): the first
	// starts the turn of the message that started the process, already busy, and every later one starts a turn the
	// node may not have asked for (Process.Read).
	initSeen bool
	// staleLooked: when its turn was last checked against runtime state (assistant_stale_turn.go).
	staleLooked time.Time
	// staleProbing: an asynchronous Codex stale-turn probe is currently in flight (assistant_stale_turn.go).
	staleProbing bool
}

// NewProcess is a process with what it was started with; execution and opening are what it was started to run, and r where one
// taken over from an earlier node stands: the zero value for one that starts.
func NewProcess(s agentexec.ProcessStart, r agentexec.ProcessRun, execution modelswitch.Execution, opening *record.OpeningRecord) *Process {
	p := &Process{start: ownStart(s), id: string(s.ID), cmd: s.Cmd, stdin: s.Stdin, exitCh: make(chan struct{}), lastActive: s.LastActive, from: s.Origin,
		mode: s.Mode, effort: s.Effort, model: execution, opening: opening, fingerprint: s.Fingerprint, catalogDigest: s.CatalogDigest, compactIdleAt: s.CompactIdleAt,
		categories: agentexec.CategoriesState{Value: s.Categories, Known: s.CategoriesKnown}, tuiNote: s.TUINote, promptSuggestions: s.PromptSuggestions,
		busy: r.Busy, turnInterrupted: r.Interrupted, finalMessage: r.FinalMessage, context: r.Context, parentTextAt: r.ParentTextAt,
		tasks: slices.Clone(r.Tasks), tasksObserved: r.TasksObserved,
		initSeen: r.InitSeen, lifecycle: r.Lifecycle, categoriesLive: r.CategoriesLive, claudeVersion: r.ClaudeVersion, replyModel: r.ReplyModel}
	p.partial.WriteString(r.Partial)
	p.start.ID, p.start.Cmd, p.start.Stdin, p.start.LastActive, p.start.Origin = "", nil, nil, time.Time{}, ""
	p.start.Mode, p.start.Effort, p.start.Fingerprint, p.start.CatalogDigest, p.start.CompactIdleAt = "", "", "", "", 0
	p.start.Categories, p.start.CategoriesKnown, p.start.TUINote = "", false, ""
	return p
}

// ID is the conversation p runs. It changes once, when Codex names the thread of a new one, under n.mu and p.mu.
func (p *Process) ID() string { return p.id }

// Named gives p the conversation Codex named (n.mu held).
func (p *Process) Named(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.id = id
}

// Origin is where p's conversation comes from; a warm spare takes it with the conversation (takenFor).
func (p *Process) Origin() string { return p.from }

// Codex is the app-server connection of a Codex or TRAE process, nil for Claude Code.
func (p *Process) Codex() *CodexConn { return p.cx }

// Exited closes once p ended and its group was swept.
func (p *Process) Exited() <-chan struct{} { return p.exitCh }

// WaitedFor: Wait returned, so the system may give p's pid to another process.
func (p *Process) WaitedFor() { p.reaped.Store(true) }

// Ran: p was started, so its exit is worth waiting for.
func (p *Process) Ran() bool {
	return p.exitCh != nil && (p.runner != nil || p.cmd != nil && p.cmd.Process != nil)
}

// kill ends p's process group at once, or has its runner do it.
func (p *Process) kill() {
	if p.runner != nil {
		_ = p.runner.Signal(true)
		return
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = osproc.StopGroup(p.cmd.Process.Pid, true)
	}
}

// Cleaned closes after Exited, once p's runner is done with its files.
func (p *Process) Cleaned() <-chan struct{} { return p.cleaned }

// HoldIdle keeps p from starting anything until release, if nothing runs on it, its background tasks included.
func (p *Process) HoldIdle() (release func(), idle bool) {
	p.mu.Lock()
	if p.workingLocked() {
		return p.mu.Unlock, false
	}
	if p.cx == nil || !p.Alive() {
		return p.mu.Unlock, true
	}
	p.cx.mu.Lock()
	return func() { p.cx.mu.Unlock(); p.mu.Unlock() }, p.tasksEmptyLocked() && p.cx.turnID == ""
}

// Stopped: the node asked p to end.
func (p *Process) Stopped() bool { return p.stopFlag.Load() }

// Retiring: p is let go once it settled.
func (p *Process) Retiring() bool { return p.retiring.Load() }

// StoppingTasks: a Stop still ends p's background tasks.
func (p *Process) StoppingTasks() bool { return p.taskStopPending.Load() }

// Adopted: p was taken over from the node process before this one (#41396).
func (p *Process) Adopted() bool { return p.runnerAdopted.Load() }

func (p *Process) TakenOver() { p.runnerAdopted.Store(true) }

// LastOut is when p last printed or was written to, in nanoseconds since its start.
func (p *Process) LastOut() int64 { return p.lastOut.Load() }

// PID is p's process id, 0 before it has one.
func (p *Process) PID() int {
	if p.cmd == nil || p.cmd.Process == nil {
		return 0
	}
	return p.cmd.Process.Pid
}

// Ended closes Exited at once, and cleaned once p's runner is done with its files, after p is no longer counted among
// the live ones.
func (p *Process) Ended() {
	ReportExit(p.exitCh, p.cleaned, p.runner.CleanupDone(), p.Gone)
}

// MadeFor: fingerprint is what p's execution was fingerprinted as, at its start or at the last live switch.
func (p *Process) MadeFor(fingerprint string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.fingerprint == fingerprint
}

// ConfigDir is the CLI profile p's model runs in.
func (p *Process) ConfigDir() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model.ConfigDir
}

// RunningModel is the model p was last told to run.
func (p *Process) RunningModel() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model.Model
}

// WithoutResumeTools: p runs a turn resumed with its tools off.
func (p *Process) WithoutResumeTools() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model.TurnResumeToolsDisabled
}

// PrintsInstead: p runs claude -p though interactive was asked for.
func (p *Process) PrintsInstead() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.start.TUI && p.tuiNote != ""
}

// Profile is the session profile p's model has.
func (p *Process) Profile() assistantwire.SessionProfile { return p.model.SessionProfile }

// FirstLine closes when p printed its first line; nil for Codex.
func (p *Process) FirstLine() <-chan struct{} { return p.ready }

// KeepsWarm has pool keep p's prompt cache warm while p answers through a proxy; stamp is the policy it started under.
func (p *Process) KeepsWarm(pool *WarmPool, stamp string) {
	if p.cacheProxy != nil {
		pool.Put(p.id, p.cacheProxy, p.start.Launcher, p.Runs(), stamp)
	}
}

// ReplyBegan tells p's cache proxy which reply its request got.
func (p *Process) ReplyBegan(message string) {
	if p.cacheProxy != nil {
		p.cacheProxy.Confirm(message)
	}
}

// connect gives a Codex or TRAE process its app-server connection, before anyone else has the process: it keeps the first.
func (p *Process) connect(c *CodexConn) {
	if p.cx == nil {
		p.cx = c
	}
}

// Turning: a turn runs on p.
func (p *Process) Turning() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.busy
}

// WorkSeen notes a reply line of the running turn, for what is said about one that ends without a reply.
func (p *Process) WorkSeen(line []byte) { p.work.Message(line, time.Now()) }

// RunnerProc is the runner that hosts p, nil for a direct child.
func (p *Process) RunnerProc() *Runner { return p.runner }

// StopsTasks: a Stop is about to end p's background tasks, so no list read meanwhile counts.
func (p *Process) StopsTasks() { p.taskStopPending.Store(true) }

// OwesFirstTurn has p's first turn checked for the transcript a local launcher should write.
func (p *Process) OwesFirstTurn(dir, note string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.firstTurnDir, p.firstTurnNote = dir, note
}

// HoldSettings keeps other setting changes off p until release.
func (p *Process) HoldSettings() (release func()) {
	p.settingsMu.Lock()
	return p.settingsMu.Unlock
}

// TryHoldSettings is holdSettings that gives up when a change is under way.
func (p *Process) TryHoldSettings() (release func(), held bool) {
	if !p.settingsMu.TryLock() {
		return nil, false
	}
	return p.settingsMu.Unlock, true
}

// CloseInput ends p's input.
func (p *Process) CloseInput() { _ = p.stdin.Close() }

// Hosted: a runner has p, not this process.
func (p *Process) Hosted() bool { return p.runner != nil }

// RetireRunner has the next process of the conversation wait for p's runner.
func (p *Process) RetireRunner() {
	if p.runner != nil {
		p.runner.BeginRetire()
	}
}

// WaitStderr waits until all p printed on stderr was read, at most for within.
func (p *Process) WaitStderr(within time.Duration) {
	if p.stderrDone == nil {
		return
	}
	select {
	case <-p.stderrDone:
	case <-time.After(within):
	}
}

// TakeGuestLaunch is true once: the pre-start launcher environment of a guest's process is given out one time.
func (p *Process) TakeGuestLaunch() bool { return p.guestLaunchDone.CompareAndSwap(false, true) }

// AwaitsGuestLauncher: p is a guest's that has not started yet and is still to be given that environment, by the launcher
// it was started with. nil awaits none.
func (p *Process) AwaitsGuestLauncher() (launcher string, awaits bool) {
	if p == nil || !p.start.Guest || p.start.Agent != "claude" || !p.Attributable() || p.HasStarted() || p.guestLaunchDone.Load() {
		return "", false
	}
	return p.start.Launcher, p.start.Launcher != "" && p.start.Launcher != "claude"
}

// ExitHandled: whoever watched p's exit told everyone.
func (p *Process) ExitHandled() {
	if p.exitDone != nil {
		close(p.exitDone)
	}
}

// StartedWith is what p was started with and cannot change. What can (its id and origin, the mode, effort and model, …)
// is empty here, and so are its command and its input: ask p for them (Command, Write).
func (p *Process) StartedWith() agentexec.ProcessStart { return ownStart(p.start) }

// ownStart is s with a list of its own of the directories it may write to.
func ownStart(s agentexec.ProcessStart) agentexec.ProcessStart {
	s.WritePolicy.WritableRoots = slices.Clone(s.WritePolicy.WritableRoots)
	return s
}

// Command is a copy of the command line p was started with, without its OS process; nil for none.
func (p *Process) Command() *exec.Cmd {
	if p.cmd == nil {
		return nil
	}
	return &exec.Cmd{Path: p.cmd.Path, Args: slices.Clone(p.cmd.Args), Env: slices.Clone(p.cmd.Env), Dir: p.cmd.Dir}
}

// WatchedOn says which runner hosts it (nil: none) and that goroutines are about to watch it: they close what is made
// here, so a process nobody watches has none of it to wait for. An adopted one's stdout has no end of its own.
// Only the first call counts: from then on others read what it set.
func (p *Process) WatchedOn(runner *Runner, cache WarmProxy, adopted bool) {
	if !p.watched.CompareAndSwap(false, true) {
		return
	}
	p.runner, p.cacheProxy = runner, cache
	p.cleaned, p.exitDone, p.stderrDone = make(chan struct{}), make(chan struct{}), make(chan struct{})
	if p.start.Agent != "claude" {
		return
	}
	p.ready = make(chan struct{})
	p.runnerAdopted.Store(adopted) // not a fresh spawn (#41396)
	if !adopted {
		p.stdoutDone = nodekit.NewDoneOnce()
	}
}

func (p *Process) Write(line []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	_, err := p.stdin.Write(append(line, '\n'))
	return err
}

// Started marks the process as having started: its first JSON line came out (a round's: its init, Process.Read).
func (p *Process) Started() {
	if p.ready != nil {
		p.readyOnce.Do(func() { close(p.ready) })
	}
}

// HasStarted says started was called (or there is nothing to wait for).
func (p *Process) HasStarted() bool {
	if p.ready == nil {
		return true
	}
	select {
	case <-p.ready:
		return true
	default:
		return false
	}
}

func (p *Process) Alive() bool {
	select {
	case <-p.exitCh:
		return false
	default:
		return true
	}
}

// Outlived: another process had p's conversation after p, though none may have it now. What p says late is not the
// conversation's any more, and what it finds there is not p's.
func (p *Process) Outlived() bool { return p.outlived.Load() }

// Attributable: the process still runs as this conversation, so its pid may name it. Not once Wait has returned
// (reaped), even while its group is still being swept and exited is still open.
func (p *Process) Attributable() bool { return !p.reaped.Load() && p.Alive() }

func (p *Process) beginTurnLocked(clientID string, execution modelswitch.Execution, recovery *Recovery, fromRecovery bool) bool {
	wasBusy := p.busy
	if p.runner != nil && !wasBusy {
		p.runner.TurnBegan(clientID)
	}
	p.busy = true
	p.turnInterrupted = false
	p.turnError, p.turnErrorKind = "", ""
	p.lastActive = time.Now()
	p.model.NewModelChoice = execution.NewModelChoice
	if recovery != nil || !wasBusy {
		p.turnRecovery = recovery
		p.model.PersistedModel = execution.PersistedModel
		p.model.FromRecovery = fromRecovery
	}
	return wasBusy
}

// agentexec.ReplacementNeed decides under p's lock and its connection's: the differences, the work and the inventory are of one moment.
func (p *Process) ReplacementNeed(execution modelswitch.Execution, ask agentexec.ReplacementAsk) agentexec.ReplacementNeed {
	p.mu.Lock()
	defer p.mu.Unlock()
	need := agentexec.ReplacementNeed{KeepSettings: ask.KeepSettings}
	var turnRunning bool
	if p.cx != nil {
		p.cx.mu.Lock()
		turnRunning, need.PendingAsks = p.cx.turnID != "", len(p.cx.asks) > 0
		p.cx.mu.Unlock()
	}
	need.OriginChanged = ask.RoutineChanged || modelswitch.AssistantOriginToolPolicy(p.from) != modelswitch.AssistantOriginToolPolicy(ask.Origin) ||
		modelswitch.AssistantOriginToolPolicy(p.model.Origin) != modelswitch.AssistantOriginToolPolicy(ask.Origin)
	need.SupervisionSwitch = (execution.Supervision || p.model.Supervision) && (p.start.Launcher != ask.Launcher || !modelswitch.SameTurn(p.model, execution))
	need.VisitorChanged = p.start.Visitor != ask.Visitor || p.model.Visitor != ask.Visitor || p.model.IsRouter() != ask.Router
	policyChanged := p.model.SupervisionInstructions != execution.SupervisionInstructions
	need.SameRoleRevision = prompts.SameRolePolicyRevision(p.model.SupervisionInstructions, execution.SupervisionInstructions, p.model.SupervisionRole, execution.SupervisionRole)
	need.RoleChanged = policyChanged && !need.SameRoleRevision && !(execution.SupervisionRole != assistantwire.SupervisionRoleNone && FirstRegistrationBaseline(p.model.SupervisionRole, p.model.SupervisionInstructions))
	need.StyleWas = p.model.StyleInstructions
	// Protect active compaction, turns, background tasks, and subagents from replacement (#21579).
	need.Foreground, need.Compacting = p.foregroundLocked()
	need.Active = p.busy || len(p.tasks) > 0 || ask.RunningSubagent || p.compacting || p.manual || p.releaseCompaction
	if need.OriginChanged || need.VisitorChanged || ask.CategoriesStale || ask.WritePolicyStale || proto.IsExternalLauncher(p.start.Launcher) || proto.IsExternalLauncher(ask.Launcher) {
		need.Active = p.workingLocked() || ask.RunningSubagent
	}
	if ask.OtherTools {
		need.Active = p.workingLocked() || ask.RunningSubagent || ask.Joins
	}
	if need.RoleChanged && p.cx != nil && !p.busy && !p.compacting && !p.manual && !turnRunning && !need.PendingAsks && !slices.ContainsFunc(p.written, p.holdsLocked) && !(ask.OtherTools && ask.Joins) {
		// Codex background terminals never wake the conversation, which is reported idle once its turn ends: refusing a role
		// change for them, or for settings kept (#38984) only for them (stale before the refresh above too), deadlocks it for
		// good (HTTP 409, no Stop). It restarts and cleans the terminals left, a long one the user left running too; the new
		// process takes the mode and effort this send asked for, as an unblocked send's does (Codex has no fixed effort). An
		// edit queued meanwhile keeps the refusal, as before: the restart would not apply it.
		need.Active = need.Active && len(p.tasks) == 0
		need.KeepSettings = need.KeepSettings && (ask.EditHeldElsewhere || p.releaseCompaction || len(p.controls) > 0)
		need.SettingsAsked = !need.KeepSettings
	}
	need.Active = need.Active || need.KeepSettings && (ask.ExecutionChanged || p.needsRestartForLocked(ask.Want)) || ask.McpSchemaStale && (p.workingLocked() || p.releaseCompaction) || need.RoleChanged && (need.PendingAsks || turnRunning)
	need.CleanCodexTasks = p.cx != nil && len(p.tasks) > 0
	need.TasksRevision, need.TasksEmpty = p.tasksRevision, p.tasksEmptyLocked()
	return need
}

func (p *Process) Working() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.workingLocked()
}

// Replaceable: a new process in p's place would cut nothing p does.
func (p *Process) Replaceable() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.workingLocked() && !p.releaseCompaction
}

// TasksNone: p reported that no background task runs; revision is the evidence it is said on.
func (p *Process) TasksNone() (revision uint64, none bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.tasksRevision, p.tasksEmptyLocked()
}

// RunsOn is what a message that goes into p as it is runs on. A mode only a new process takes is dropped: noted as
// applied, it would never get that process. The opening stays the one p started on: a refresh after a compaction waits
// for the process that replaces it.
func (p *Process) RunsOn(mode string) (string, modelswitch.Execution, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	execution := p.model
	if p.needsRestartForLocked(mode) {
		mode = ""
	}
	return p.start.Launcher, execution, mode
}

// DeliversSupervision records whose message goes into p, for busy/cancel and recovery protection; it never changes the
// conversation's persisted model or effort. While p works a supervision message does not make the work the manager's.
func (p *Process) DeliversSupervision(supervision bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !supervision || !p.workingLocked() {
		p.model.Supervision = supervision
	}
}

// InterruptSeen is when p last proved a turn of its was interrupted, and whether it is busy.
func (p *Process) InterruptSeen() (busy bool, at time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.busy, p.interruptedAt
}

func (p *Process) TurnResumeState() (alive, toolsDisabled, occupied bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.Alive(), p.model.TurnResumeToolsDisabled, p.workingLocked() || p.stopReason != "" || p.turnError != ""
}

// Row reads p's row at one moment. A registered replacement is still starting until its recovery message is sent
// (recovering). A round's process works until it settled (assistant_round.go): the manager keeps supervision messages for
// it queued meanwhile.
func (p *Process) Row(recovering bool, settle time.Duration) agentexec.ProcessRow {
	p.mu.Lock()
	defer p.mu.Unlock()
	r := agentexec.ProcessRow{Busy: p.busy || recovering || p.start.Round && !p.settledLocked(settle), Updated: p.lastActive, ParentTextAt: p.parentTextAt,
		TurnError: agentexec.TurnFailure{Text: p.turnError, Kind: agentexec.TurnFailureKind(p.turnErrorKind)}, Interactive: p.start.TUI && p.tuiNote == "",
		Withdrawable: tuisubmit.Withdrawable(p.ownerInputsLocked(), p.waiting), Tasks: p.backgroundTaskDetailsLocked(), Model: p.model.Model}
	r.ChecksQueue = p.start.Agent == "claude" && !r.Interactive
	if r.Busy {
		queued := p.queuedLocked()
		_, internalAt := VisibleQueueIndexes(queued)
		r.Queued = VisibleQueueTexts(queued)
		r.QueuedInternal = len(internalAt)
	}
	return r
}

// beginTurn makes p work on the input that goes in next. background marks the turn as automated/injected in the same
// lock the turn starts under.
func (p *Process) beginTurn(clientID string, execution modelswitch.Execution, recovery *Recovery, fromRecovery, background bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastTurnBackground = background
	p.beginTurnLocked(clientID, execution, recovery, fromRecovery)
	p.Printed()
}

// beginClaudeTurn is beginTurn for a Claude process; it says whether a turn ran already.
func (p *Process) beginClaudeTurn(clientID string, execution modelswitch.Execution, recovery *Recovery, fromRecovery bool) (wasBusy bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	wasBusy = p.beginTurnLocked(clientID, execution, recovery, fromRecovery)
	p.Printed()         // Claude's idle record and transcript can still describe the previous turn.
	p.compacted = false // a new turn: compact again when it is idle and long
	p.partial.Reset()
	p.resetCodexLiveLocked()
	return wasBusy
}

// turnNotDelivered: Codex did not take the input beginTurn was for, so p works only if a turn of its own runs.
func (p *Process) turnNotDelivered() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.busy = p.cx.Turn() != ""
}

// TakenFor gives a warm spare the origin of the conversation that takes it: no model turn ran as a spare, and every
// later MCP call carries the conversation's.
func (p *Process) TakenFor(origin string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.from = origin
}

// retireOnceSettled has p let go once it settled (roundSettled): a message went in on what p no longer should run on.
func (p *Process) retireOnceSettled() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.retire = true
	p.retiring.Store(true)
}

func (p *Process) finishTurnLocked() {
	p.busy = false
	if p.runner != nil {
		p.runner.TurnEnded()
	}
}

// DeltaEvery limits session.delta sends to the hub. Each send carries the whole reply so far.
const DeltaEvery = 80 * time.Millisecond

// TextAdded records parent text even when the live stream is throttled: text is what to send now, wait when to send the
// rest if no send is armed yet. active: the text counts as activity by itself, as Codex's does.
func (p *Process) TextAdded(delta string, active bool) (text string, wait time.Duration) {
	text, _, wait = p.TextAddedWithItem(delta, active)
	return text, wait
}

// TextAddedWithItem is TextAdded returning the associated Codex item ID atomically under p.mu.
func (p *Process) TextAddedWithItem(delta string, active bool) (text, itemID string, wait time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if active {
		defer func() { p.lastActive = time.Now() }()
	}
	if delta == "" {
		return "", "", 0
	}
	p.partial.WriteString(delta)
	p.parentTextAt = time.Now()
	if wait := DeltaEvery - p.parentTextAt.Sub(p.lastDelta); wait > 0 {
		if p.deltaArmed {
			return "", "", 0
		}
		p.deltaArmed = true
		return "", "", wait
	}
	text = p.partial.String()
	itemID = p.codexLiveItemID
	p.lastDelta, p.deltaSent, p.deltaSentItemID = p.parentTextAt, text, itemID
	return text, itemID, 0
}

// TextUnsent is the armed send's text, "" for none: the reply as it is now, unless it was sent already or cleared.
func (p *Process) TextUnsent() string {
	text, _ := p.TextUnsentWithItem()
	return text
}

// TextUnsentWithItem is TextUnsent returning the associated Codex item ID atomically under p.mu.
func (p *Process) TextUnsentWithItem() (string, string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deltaArmed = false
	text := p.partial.String()
	itemID := p.codexLiveItemID
	if text == "" || (text == p.deltaSent && itemID == p.deltaSentItemID) {
		return "", ""
	}
	p.lastDelta, p.deltaSent, p.deltaSentItemID = time.Now(), text, itemID
	return text, itemID
}

// WholeText is the text of the message that just ended, noted as sent.
func (p *Process) WholeText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deltaSent = p.partial.String()
	return p.deltaSent
}

func (p *Process) ShellReady() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.shellReadyAt = time.Now()
}

// Active notes that p's conversation is at work, whatever its line said.
func (p *Process) Active() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.lastActive = time.Now()
}

// InitRead takes a system/init in. resumed: it starts a turn the node did not ask for, and p is busy from here.
func (p *Process) InitRead(version string) (toolsDisabled, resumed bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if version != "" {
		p.claudeVersion = version
	}
	resumed = p.initSeen && !p.busy && !p.compacting
	p.initSeen = true
	if resumed {
		p.busy, p.lastActive = true, time.Now()
	}
	return p.model.TurnResumeToolsDisabled, resumed
}

// CompactedTo ends the compaction p ran, whose context is tokens now; report: someone waits for its end.
func (p *Process) CompactedTo(tokens int) (report bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.context = tokens
	report = p.manual || p.releaseCompaction
	p.manual, p.releaseCompaction = false, false
	return report
}

// CompactionCanceled: Claude Code reported a local cancellation of the compaction asked for.
func (p *Process) CompactionCanceled() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.compactCanceled = p.manual || p.releaseCompaction
}

// MessageStarted takes a message_start in, whose request read tokens and was answered by model. own: not a subagent's.
func (p *Process) MessageStarted(tokens int, model string, own bool) agentexec.StartedMessage {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := agentexec.StartedMessage{Had: p.partial.Len() > 0, Resumed: !p.busy,
		Background: p.start.Round || p.model.SupervisionRole == assistantwire.SupervisionRoleBackground}
	p.partial.Reset()
	p.turnError, p.turnErrorKind = "", ""
	p.busy = true
	p.turns.Began() // a message taken in now joins this turn, whoever started it
	p.work.Stopped("")
	p.finalMessage = false
	p.lastActive = time.Now()
	if own && (tokens == 0 || transcript.PlausibleContext(tokens, 0)) {
		// a subagent's requests are its own context (they do not get here; the check stays for an empty
		// parent id); a gateway's impossible number is none (assistant_usage.go), and the zeros it reports on
		// the other replies of a turn say nothing either: the last real one stands
		if tokens > 0 {
			p.context = tokens
		}
		if model != "" {
			p.replyModel, p.repliedAt = model, time.Now()
		}
		m.Plausible, m.First, p.requested = true, !p.requested, true
	}
	return m
}

// MessageStops notes why the model stopped.
func (p *Process) MessageStops(reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.finalMessage = reason == "end_turn"
	p.work.Stopped(reason)
	p.lastActive = time.Now()
}

// ResultRead takes a result line in: the turn is over unless a recovery goes on with it.
func (p *Process) ResultRead(r agentexec.TurnResult, line []byte, usage map[string]assistant.ModelUsage) (end agentexec.EndedTurn, turn runtimeextras.TurnReport) {
	p.mu.Lock()
	defer p.mu.Unlock()
	end = agentexec.EndedTurn{Compaction: p.manual || p.releaseCompaction, CompactLang: string(p.compactLang), CompactCanceled: p.compactCanceled,
		ReportsTurns: p.lifecycle, Context: p.context}
	p.interruptedAt = steerrest.ObserveInterrupt(p.interruptedAt, r.Result, r.InterruptAt, time.Now()) // transcript time beats read time (#33624 R2-Q3)
	p.manual, p.releaseCompaction = false, false
	p.compactLang, p.compactCanceled = "", false
	end.Window = ReportedWindow(usage, p.replyModel)
	end.WindowChanged = p.followWindowLocked(end.Window)
	end.IdleAt = p.compactIdleAt
	p.compacting = false
	if !r.Recovering {
		p.finishTurnLocked()
		turn = p.turns.Ended(p.id)
		p.finalMessage = false
		if text, kind := p.startNotice.Wrap(r.Failure.Text, string(r.Failure.Kind)); text != "" {
			p.turnError, p.turnErrorKind = text, kind
		}
		if r.Lost != "" {
			p.turnError, p.turnErrorKind = r.Lost, proto.TurnErrorUser
		}
	}
	if p.supervisionDecisions.Active() {
		p.supervisionDecisions.Finish(!r.Recovering && r.Succeeded && p.turnError == "" && !steerrest.InterruptedResult(r.Result))
	}
	end.Unanswered = p.work.End(line, r.Recovering || end.Compaction || p.turnError != "", len(p.tasks) > 0, cmp.Or(p.start.Launcher, "claude"), p.model.Model, p.replyModel, time.Now())
	p.lastActive = time.Now()
	p.partial.Reset()
	p.resetCodexLiveLocked()
	return end, turn
}

func (p *Process) resetCodexLiveLocked() {
	p.codexLiveItemID, p.codexLivePhase, p.codexStreaming = "", "", false
	p.deltaSentItemID = ""
	p.codexStartedTools = nil
	p.codexPriorTools = nil
	p.codexCompletedItems = nil
}

// CodexLiveItemID returns the Codex agentMessage item id associated with the current live preview, or "".
func (p *Process) CodexLiveItemID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.codexLiveItemID
}

// HasShownText: some text of p's went out as the conversation's live text, or is about to.
func (p *Process) HasShownText() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deltaSent != ""
}

// NeedsRestartFor: the process can't switch to mode, a new one has to start in it. Claude refuses
// set_permission_mode bypassPermissions unless it was started in that mode (Persona doesn't pass
// --dangerously-skip-permissions), so switching there resumes the conversation in a fresh process.
func (p *Process) NeedsRestartFor(mode string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.needsRestartForLocked(mode)
}

// needsRestartForLocked is needsRestartFor with p.mu held.
func (p *Process) needsRestartForLocked(mode string) bool {
	if p.start.Agent == "codex" && mode != "" {
		return p.start.CodexRoutine != CodexRoutineScope(p.model, mode)
	}
	if p.start.Agent == "claude" && p.start.TUI && p.tuiNote == "" {
		// Interactive Claude Code takes its permission mode as a start flag only (assistant_tui.go).
		return mode != "" && nodekit.ComparableMode(mode) != nodekit.ComparableMode(p.mode)
	}
	return p.start.Agent == "claude" && mode == proto.ModeBypass && !p.start.CanBypass
}

// effortNeedsRestartLocked: an interactive process takes its effort as a start flag only, so another one needs a new
// process (assistant_tui.go). p.mu is held.
func (p *Process) effortNeedsRestartLocked(effort string) bool {
	return p.start.Agent == "claude" && p.start.TUI && p.tuiNote == "" && effort != "" && effort != p.effort
}

func (p *Process) NoAskStale() bool {
	return NoAskStale(p.start.Agent, p.start.Cwd, p.start.NoAskSkills, p.start.NoAsk)
}

func (p *Process) CacheWarmTripped() bool {
	return p != nil && p.cacheProxy != nil && p.cacheProxy.Tripped()
}

// Rewound: the turns p's text, decisions and error were about are gone.
func (p *Process) Rewound() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.partial.Reset()
	p.resetCodexLiveLocked()
	p.supervisionDecisions.Reset()
	p.turnError, p.turnErrorKind, p.turnInterrupted = "", "", false
}

// followWindowLocked sets the idle threshold from the window the agent reports for the conversation's model.
func (p *Process) followWindowLocked(reported int) bool {
	idle, changed := FollowWindow(p.start.DeclaredWindow, p.compactIdleAt, reported)
	if !changed {
		return false
	}
	p.compactIdleAt = idle
	return true
}

// Only a settled, continuing supervisor can reuse its previous decision prefix.
func (p *Process) SupervisionInput(text string, supervised bool, commit func()) (string, func()) {
	p.mu.Lock()
	previous, written := p.supervisionDecisions.Begin(supervised && !p.start.Round && !p.workingLocked() &&
		!p.releaseCompaction && !p.turnInterrupted && p.turnError == "")
	p.mu.Unlock()
	if written == nil {
		return text, commit
	}
	text, next := prompts.SupervisionDecisionDelta(text, previous)
	return text, func() {
		commit()
		p.mu.Lock()
		written(next)
		p.mu.Unlock()
	}
}

// SupervisionForgotten: p's context no longer holds the decisions told to it.
func (p *Process) SupervisionForgotten() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.supervisionDecisions.Reset()
}

// routineOrEmpty keeps a routine id only for a routine-sourced process; other roles carry none.
func routineOrEmpty(role, routine string) string {
	if role == "routine" {
		return routine
	}
	return ""
}

func (p *Process) Identity() agentexec.ProcessIdentity {
	p.mu.Lock()
	defer p.mu.Unlock()
	return agentexec.ProcessIdentity{
		ID:             agentexec.SessionID(p.ID()),
		Launcher:       p.StartedWith().Launcher,
		Agent:          p.StartedWith().Agent,
		Cwd:            p.StartedWith().Cwd,
		Origin:         p.Origin(),
		Alive:          p.Alive(),
		PID:            p.PID(),
		PIDStart:       p.StartedWith().PIDStart,
		Direct:         p.StartedWith().Direct,
		ToolSet:        p.StartedWith().ToolSet,
		DeclaredWindow: p.StartedWith().DeclaredWindow,
		ConfigDir:      p.model.ConfigDir,
		ModelRoutine:   routineOrEmpty(p.model.Source.Role, p.model.Source.Routine),
	}
}

// MidTurn says whether a message to p now comes in the middle of a turn: it is Claude on the CLI, busy answering. Such
// a message always carries nodeassistant.InterjectNote, whatever the background setting: without it the model went on
// with its tool calls for minutes and never said a word to the user who asked what was going on (#4883). Called before
// the message marks it busy. A model recovery's resend is not such a message, though it finds p busy: that busy is the
// recovery's hold on the failed turn the resend continues, and admitAssistant asks neither midTurn nor interjects for it (#10178).
func (p *Process) MidTurn() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return MidTurn(p.start.Agent, p.busy, p.finalMessage)
}

// Interjects says whether a message to p now goes in as an interjection that moves foreground work to the background:
// it comes mid-turn, and its init said a Claude Code that takes background_tasks. Called before the message marks it
// busy; never for a model recovery's resend, which the user did not send (midTurn).
func (p *Process) Interjects() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return Interjects(p.start.Agent, p.claudeVersion, p.busy, p.finalMessage)
}

// RewindState is the Claude Code version p reported and whether messages wait in its queue; ok is false for another CLI's.
func (p *Process) RewindState() (version string, queued, ok bool) {
	if p.start.Agent != "claude" {
		return "", false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.claudeVersion, len(p.queuedLocked()) > 0, true
}

// NativeCodex is p's connection to Codex's own app-server. nil for every other CLI: TRAE speaks the protocol too, but has
// neither its queue nor its thread tools.
func (p *Process) NativeCodex() *CodexConn {
	if p == nil || p.start.Agent != "codex" {
		return nil
	}
	return p.cx
}

// ProvesHooks: a hook that runs below p is Claude Code's own and the owner's conversation's. nil proves none.
func (p *Process) ProvesHooks() bool {
	return p != nil && p.start.Agent == "claude" && !p.start.Guest && p.Origin() != "inbox" && p.Attributable()
}

// RewindThread is the connection a rewind of p's thread goes over, and whether no turn runs and nothing waits; ok is false
// for another CLI's process.
func (p *Process) RewindThread() (c *CodexConn, idle, ok bool) {
	if p.start.Agent != "codex" {
		return nil, false, false
	}
	busy := p.WorkingOrQueued()
	return p.cx, p.cx != nil && !busy && p.cx.Turn() == "", true
}

func (p *Process) WorkingOrQueued() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.workingLocked() || len(p.queuedLocked()) > 0
}

// Occupied: p works or a control request of the node's waits for its answer.
func (p *Process) Occupied() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.workingLocked() || len(p.controls) > 0
}

// HeldInputs are the messages written to p that it may still hold (holdsLocked), in order.
func (p *Process) HeldInputs() []agentexec.ProcessInput {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(p.written), func(w agentexec.ProcessInput) bool { return !p.holdsLocked(w) })
}

// Execution modes an assistant execution report names for a native Claude process.
const (
	executionModeInteractive = "interactive"
	ExecutionModePrint       = "print"
)

// Interactive: p runs interactive Claude Code, not claude -p in its place.
func (p *Process) Interactive() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.start.TUI && p.tuiNote == ""
}

func (p *Process) EffortNeedsRestart(effort string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.effortNeedsRestartLocked(effort)
}

// PrintsBecause notes why p runs claude -p although interactive was asked for.
func (p *Process) PrintsBecause(reason string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.tuiNote = reason
}

// ExecutionMode is how p runs for its execution report: "" when interactive was not asked for (or for Codex),
// "interactive", or "print" with why.
func (p *Process) ExecutionMode() (mode, note string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	switch {
	case p.start.Agent != "claude" || !p.model.Interactive && !p.start.TUI:
		return "", ""
	case p.start.TUI && p.tuiNote == "":
		return executionModeInteractive, ""
	case p.tuiNote != "":
		return ExecutionModePrint, p.tuiNote
	}
	return ExecutionModePrint, "this conversation runs in print mode (a guest, a supervision round or plan mode)"
}

func (p *Process) LastState() agentexec.LastState {
	p.mu.Lock()
	defer p.mu.Unlock()
	return agentexec.LastState{Busy: p.busy, Interrupted: p.turnInterrupted, TurnErr: agentexec.TurnFailure{Text: p.turnError, Kind: agentexec.TurnFailureKind(p.turnErrorKind)},
		StopReason: p.stopReason, Unread: p.unreadErr, Stderr: append([]string(nil), p.stderrTail...)}
}

// usageCheckedTo is how far p's transcript was checked for an impossible usage.
func (p *Process) usageCheckedTo() int64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.usageChecked
}

func (p *Process) usageCheckedUpTo(end int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.usageChecked = end
}

// CodexEffortTimeout bounds thread/settings/update: a settings change answers at once, and the phone waits for it.
const CodexEffortTimeout = 15 * time.Second

func (p *Process) RunsExternalModel(launcher, model string) bool {
	if p == nil || !p.Alive() || !proto.IsExternalLauncher(launcher) || p.start.Launcher != launcher {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.model.Model == model && p.model.External != nil
}

// PinnedExternal keeps catalog refreshes from restarting an existing process.
// An explicit change of model, effort, launcher, runtime or resolved role policy still gets its normal restart.
func (p *Process) PinnedExternal(launcher string, execution modelswitch.Execution) modelswitch.Execution {
	if p == nil || !p.Alive() || p.start.Launcher != launcher || execution.External == nil {
		return execution
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	old := p.model
	if old.External == nil || old.ConfigDir != execution.ConfigDir || old.Origin != execution.Origin ||
		old.External.Scope != execution.External.Scope || old.External.SessionID != execution.External.SessionID ||
		old.External.AdapterID != execution.External.AdapterID || old.External.TargetID != execution.External.TargetID {
		return execution
	}
	// Compare every effective fingerprint field, including new manager policy fields. Only the directory revision may
	// differ; per-request metadata and CLI's two accepted spellings are not a process policy change.
	oldPolicy, nextPolicy := old, execution
	oldPolicy.External, nextPolicy.External = nil, nil
	oldRaw, _ := json.Marshal(oldPolicy)
	nextRaw, _ := json.Marshal(nextPolicy)
	if string(oldRaw) != string(nextRaw) {
		return execution
	}
	binding := *old.External
	execution.External = &binding
	return execution
}
