package node

import (
	"cmp"
	"os"
	"path/filepath"
	"time"

	"github.com/nwverse/persona/server/internal/modelretry"
	"github.com/nwverse/persona/server/internal/node/agentexec/codex/codexhistory"
	"github.com/nwverse/persona/server/internal/node/sessionexec/transcripttail"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// quickMeta is a cheap summary of a transcript read from its head and tail only.
type quickMeta struct {
	size           int64
	mtime          time.Time
	title          string
	titleManual    bool
	titleSource    string
	outputTokens   int
	codex          bool
	first          string
	promptTitle    string // cached promptTitle(first), computed once when quickMeta is read
	promptTitleSet bool
	activity       time.Time // last real exchange, the tail's or the last before it; zero when unknown, never the first prompt's (#5896)
	queue          []string
	queueInternal  int
	loop           *proto.LoopInfo
	goalTurn       bool // latest Codex turn was a goal continuation (transcript.Meta.GoalTurn)
	toolLoop       toolLoopScan
	goal           *proto.GoalInfo // from backgroundTasks too: a goal is often set at the start of a long transcript
	plan           *proto.PlanInfo // from the same scan (bgPlan): a TodoWrite is often far back in a long turn
	codexPlanAt    time.Time
	bg             []proto.BackgroundTask // from backgroundTasks: the tail alone misses tasks started earlier in a long turn
	bgEnded        []proto.BackgroundTask // recent shell / Monitor outcomes from the same scan
	bgWait         bool                   // bg and loop are not known yet (a big first read is running)
	wf             []proto.Workflow       // workflow runs, as the transcript tells them (bgWorkflows)
	wfScript       map[string]string      // their script files by run id

	agentIntroduced bool // Claude opening isSidechain or Agent Teams teamName/agentName (#19545)
	// cwd: where the session runs. An agent's latest directory (Claude Code writes the shell's directory after each
	// Bash `cd` into every line), but where it started when that latest one is an assistant or health directory; for
	// a session started in an assistant directory or inside a health space, the starting directory (#2368).
	cwd string
	// start: the first directory the transcript's head names, where the session started ("" when the head has none:
	// a first prompt bigger than the head read).
	start         string
	model         string
	serviceTier   string
	serviceTierAt time.Time
	surface       string // the client it runs in (transcript.Meta.Surface)
	lastText      string
	// answer is the latest turn's answer from its first words on (transcript.Meta.TurnAnswer); "" when the tail read
	// held none of its words.
	answer string
	// asks is what lastText asks the user (closeout.AskOf), when no message came in after it (#5096).
	asks string
	// lastTextAt is when the agent last wrote text (botmux's sentinel included: it said something, it is no probe).
	lastTextAt time.Time
	// byOrca: Orca runs the chat (transcript/orca.go); orcaRollout is what its rollout says of that on its first line.
	// quietEnd: its latest turn ended with nothing to say (transcript.Meta.QuietEnd), so lastText, answer and asks are
	// of what stands from before that turn, said at saidAt (zero: nothing known).
	byOrca, orcaRollout, quietEnd bool
	saidAt                        time.Time
	// lastPromptAt is when the latest message to the agent came in: the tail's, else the latest known before it (the
	// session's first when no nearer one is).
	lastPromptAt time.Time
	// doing / doingAt: what the agent's latest tool call does, when no text came after it (transcript.Activity).
	doing        string
	doingAt      time.Time
	doingWords   string // the Agent's own words doing quotes, unclipped for the row's opened part (transcript.ActivityWords)
	tool         string // the name of that call (transcript.Meta.LastTool)
	wake         bool   // the latest turn was a background task waking the agent
	readAt       time.Time
	mode         string
	modeAt       time.Time
	modeFromHead bool
	effort       string
	effortAt     time.Time
	modelAt      time.Time
	version      string
	versionAt    time.Time // when the line that said version was written: a resumed process has written none yet
	ultracode    *bool
	ultracodeAt  time.Time
	speed        transcript.SpeedObservation
	sandbox      string // Codex: the turn's sandbox, which with mode (its approval policy) gives the app's mode back
	// Only the complete scan can distinguish a model change from an effort-only acknowledgment.
	codexModelSwitchAt time.Time
	claudeModelSet     string // the latest /model <id> Claude Code confirmed (transcript.Meta.ClaudeModelSet)
	claudeModelSetAt   time.Time
	// contextTokens / contextWindow: the latest reply's input tokens and, for Codex, the window its rollout records
	// (transcript.Meta; Session.ContextTokens / ContextWindow, #2430). Carried over from the last read when the tail
	// holds no reply (one huge line can fill it).
	contextTokens, contextWindow int
	// contextAt / cacheTTL: when the native request behind contextTokens was sampled, and the Claude cache lifetime the
	// latest reply that wrote to the cache reported (transcript.Meta.ContextAt / CacheTTL; Session.PromptCache, #18249).
	// contextAt is carried over with contextTokens; cacheTTL on its own, when the tail's replies only read the cache.
	contextAt                 time.Time
	contextCompacted          bool
	lastCompactAt             time.Time
	codexContextTotal         int64
	cacheTTL                  proto.PromptCacheTTL
	contextStats              transcript.ContextStats
	contextFullWindow         bool
	contextRestartRecommended bool
	// turnClosed: the tail ends with a turn finished (transcript.Meta.TurnClosed): a Codex rollout's, a Claude
	// transcript's (turn_duration, an interrupt)
	turnClosed        bool
	codexClosedTurnID string
	// claudeTurn: a Claude transcript with a turn started and not finished (transcript.Meta.TurnOpen). A tail that
	// starts and ends no turn leaves both as they stood before it (readQuickMetaSince): a long turn's prompt is soon
	// out of the tail, and a recap written after a finished turn starts none.
	claudeTurn bool
	// contentAt: the newest line in the tail that has a time, when the transcript last said something. Not the file's
	// mtime: Claude Code rewrites its trailing metadata (last-prompt, ai-title, mode…, no timestamps) in place while
	// idle, and that is no sign of work (#5967).
	contentAt time.Time
	// turnOpen: a Codex rollout whose tail is inside a turn: the last turn it starts has not finished, or one turn
	// fills the whole tail (a finished turn's task_complete is within a few KB of the end; real turns write MBs)
	turnOpen bool
	// turnActivityAt: newest timestamped line of the current open Codex turn in the tail (never carried from before/head).
	turnActivityAt time.Time
	// turnErr: the latest turn failed on the model service, as the agent's record says it (transcript.Meta.TurnError…:
	// a Codex rollout's task_complete, #2185; Claude Code's own reply for a failed request, #1710).
	turnErr turnFailure
	// modelFallback comes from the incremental scan as well: the fallback may outlast the quick tail.
	modelFallback *proto.ModelRefusal
	// rewound: the lines session.rewind, or a rewind seen in the terminal, went back over (File.RewoundLines), which
	// Claude writes nothing for; kept from read to read, the tail leaves them out (applyRewound).
	rewound []string
}

// turnFailure is how the latest turn failed on the model service (Session.TurnError…): its text, its kind, a usage
// limit's reset (zero: not known), whether the CLI goes on by itself after it and whether the turn did work first.
type turnFailure struct {
	text, kind, code   string
	line               string
	streak             int
	resetsAt           time.Time
	resumes, afterWork bool
}

// set puts the failure into a session; none clears what the session says of one.
func (f turnFailure) set(s *proto.Session) {
	s.TurnError, s.TurnErrorKind, s.TurnErrorResumes, s.TurnErrorAfterWork = f.text, f.kind, f.resumes, f.afterWork
	s.TurnErrorCode = f.code
	s.TurnErrorResetsAt = nil
	if !f.resetsAt.IsZero() {
		t := f.resetsAt.UTC()
		s.TurnErrorResetsAt = &t
	}
}

// reported is the failure an app-server said of a turn (text, kind) before the rollout read may have it: with what the
// rollout adds (a usage limit's reset, the work) when its read already has the same failure. A read the file changed
// since has none (Node.meta), so what it has is the latest turn's.
func reported(text, kind string, rollout turnFailure) turnFailure {
	f := turnFailure{text: text, kind: kind}
	if rollout.text != "" && rollout.kind == kind {
		f.resetsAt, f.afterWork = rollout.resetsAt, rollout.afterWork
		if rollout.text == text {
			f.code = rollout.code
		}
	}
	if f.code == "" && modelretry.AccountExhausted(text) {
		f.code = proto.TurnErrorUpstreamUnavailable
	}
	return f
}

// quickTail: how much of a transcript's end readQuickMeta reads for its title and last words. One line can fill it:
// Claude Code writes its api-request-blob lines whole (300–500 KB each, 2026-11).
const quickTail = transcripttail.Window

// metaMinInterval: how stale a growing transcript's title / last text / background tasks may get in the list.
const metaMinInterval = 3 * time.Second

// metaNow is meta with what was written since the last read, however recent that read: for a decision a list's read
// of a few seconds ago must not make (metaMinInterval).
func (n *Node) metaNow(path string, st os.FileInfo) quickMeta {
	n.mu.Lock()
	if prev, ok := n.transcriptMetaCache.Metas().Get(path); ok {
		prev.readAt = time.Time{}
		n.transcriptMetaCache.Metas().Put(path, prev)
	}
	n.mu.Unlock()
	return n.meta(path, st)
}

func (n *Node) meta(path string, st os.FileInfo) quickMeta {
	return n.metaWithBG(path, st, true)
}

// metaQuick reads head+tail metadata without starting full-file bgScan work (for offline history and search discovery).
func (n *Node) metaQuick(path string, st os.FileInfo) quickMeta {
	return n.metaWithBG(path, st, false)
}

func (n *Node) metaWithBG(path string, st os.FileInfo, withBG bool) quickMeta {
	n.mu.Lock()
	m, ok := n.transcriptMetaCache.Metas().Get(path)
	n.mu.Unlock()
	if len(m.rewound) == 0 {
		if rw := n.persistedRewindLines(path); len(rw) > 0 {
			m.rewound = rw
			ok = false
		}
	}
	// A working agent's transcript grows all the time and every list rebuild (each herdr event) would re-read its
	// 384 KB tail and scan the new bytes: a dozen busy agents with large transcripts kept a node reading ~20 MB/s.
	// A growing file's meta is re-read at most every metaMinInterval; the list's rev comes from stat, so it stays exact.
	if ok && (m.size == st.Size() && m.mtime.Equal(st.ModTime()) || time.Since(m.readAt) < metaMinInterval) {
		// Retention advances even when the transcript does not. The scan itself stays cached.
		m.bgEnded = recentBackgroundEnded(m.bgEnded)
		m.loop = activeLoop(m.loop, time.Now())
		if withBG && m.bgWait { // the background read may be done now
			m.bg, m.loop, m.goal, m.bgWait = n.backgroundTasks(path)
			m.wf, m.wfScript = n.bgWorkflows(path)
			m.bgEnded = n.bgEnded(path)
			m.ultracode, m.ultracodeAt = n.bgUltracode(path)
			m.plan, m.codexPlanAt = n.bgPlan(path)
			n.mergeModelFallback(path, &m)
			n.mergeNamingMetadata(path, &m)
			n.mu.Lock()
			current := n.transcriptMetaCache.Metas().Value(path)
			m.toolLoop = current.toolLoop
			n.transcriptMetaCache.Metas().Put(path, m)
			n.mu.Unlock()
		}
		if m.size != st.Size() || !m.mtime.Equal(st.ModTime()) {
			// Written since that read: a turn error it saw may be over (a "Continue" ran and ended well within the interval),
			// and a stale one would have it continued again. None for a few seconds is the safe side (#2185). The CLI's word
			// that it resumes by itself stays: it keeps anything from typing into the session, the safe side too, and the
			// writes that make the read stale are its own continuation at the reset or the wakes of the wait (#1710).
			m.turnErr = turnFailure{resumes: m.turnErr.resumes, line: m.turnErr.line, streak: m.turnErr.streak}
		}
		return m
	}
	m = readQuickMetaSince(path, st, m) // m: the last read's, zero when there is none
	if m.start == "" {
		// A first prompt bigger than the head read (an inline image) hides where the session started: the node's own
		// assistant or health project says it (#2368).
		if dir := n.assistantDirOfProject(filepath.Base(filepath.Dir(path))); dir != "" {
			m.cwd = dir
		}
	}
	m.readAt = time.Now()
	if withBG {
		m.bg, m.loop, m.goal, m.bgWait = n.backgroundTasks(path)
		m.wf, m.wfScript = n.bgWorkflows(path)
		m.bgEnded = n.bgEnded(path)
		m.ultracode, m.ultracodeAt = n.bgUltracode(path)
		m.plan, m.codexPlanAt = n.bgPlan(path)
		n.mergeModelFallback(path, &m)
		n.mergeNamingMetadata(path, &m)
	} else {
		if !m.titleManual && st.Size() <= bgSyncLimit {
			n.mergeNamingMetadata(path, &m)
		}
		m.bgWait = true // a subsequent full n.meta call will populate bgScan state
	}
	n.mu.Lock()
	current := n.transcriptMetaCache.Metas().Value(path)
	m.toolLoop = current.toolLoop
	n.transcriptMetaCache.Metas().Put(path, m)
	n.mu.Unlock()
	return m
}

func readQuickMeta(path string, st os.FileInfo) quickMeta {
	return readQuickMetaSince(path, st, quickMeta{})
}

// readQuickMetaSince redirects to transcripttail.ReadQuickMetaSince, supplying
// the node's zst opener, prompt-title helper and Codex context-sample carryover.
func readQuickMetaSince(path string, st os.FileInfo, prev quickMeta) quickMeta {
	got := transcripttail.ReadQuickMetaSince(path, st, prev.toTail(), transcripttail.ReadHooks{
		OpenZst:           codexRolloutReader,
		PromptTitle:       promptTitle,
		CarryCodexContext: codexhistory.CarryContextSample,
	})
	return quickMetaFromTail(got)
}

func (m quickMeta) toTail() transcripttail.QuickMeta {
	return transcripttail.QuickMeta{
		Size:              m.size,
		Mtime:             m.mtime,
		Title:             m.title,
		TitleManual:       m.titleManual,
		TitleSource:       m.titleSource,
		OutputTokens:      m.outputTokens,
		Codex:             m.codex,
		First:             m.first,
		PromptTitle:       m.promptTitle,
		PromptTitleSet:    m.promptTitleSet,
		Activity:          m.activity,
		Queue:             m.queue,
		QueuedInternal:    m.queueInternal,
		GoalTurn:          m.goalTurn,
		AgentIntroduced:   m.agentIntroduced,
		Cwd:               m.cwd,
		Start:             m.start,
		Model:             m.model,
		ServiceTier:       m.serviceTier,
		ServiceTierAt:     m.serviceTierAt,
		Surface:           m.surface,
		LastText:          m.lastText,
		Answer:            m.answer,
		Asks:              m.asks,
		LastTextAt:        m.lastTextAt,
		ByOrca:            m.byOrca,
		OrcaRollout:       m.orcaRollout,
		QuietEnd:          m.quietEnd,
		SaidAt:            m.saidAt,
		LastPromptAt:      m.lastPromptAt,
		Doing:             m.doing,
		DoingAt:           m.doingAt,
		DoingWords:        m.doingWords,
		Tool:              m.tool,
		Wake:              m.wake,
		Mode:              m.mode,
		ModeAt:            m.modeAt,
		ModeFromHead:      m.modeFromHead,
		Effort:            m.effort,
		EffortAt:          m.effortAt,
		ModelAt:           m.modelAt,
		Version:           m.version,
		VersionAt:         m.versionAt,
		Ultracode:         m.ultracode,
		UltracodeAt:       m.ultracodeAt,
		Speed:             m.speed,
		Sandbox:           m.sandbox,
		ClaudeModelSet:    m.claudeModelSet,
		ClaudeModelSetAt:  m.claudeModelSetAt,
		ContextTokens:     m.contextTokens,
		ContextWindow:     m.contextWindow,
		ContextAt:         m.contextAt,
		ContextCompacted:  m.contextCompacted,
		LastCompactAt:     m.lastCompactAt,
		CodexContextTotal: m.codexContextTotal,
		CacheTTL:          m.cacheTTL,
		ContextStats:      m.contextStats,
		ContextFullWindow: m.contextFullWindow,
		TurnClosed:        m.turnClosed,
		CodexClosedTurnID: m.codexClosedTurnID,
		ClaudeTurn:        m.claudeTurn,
		ContentAt:         m.contentAt,
		TurnOpen:          m.turnOpen,
		TurnActivityAt:    m.turnActivityAt,
		TurnErr: transcripttail.TurnFailure{
			Text: m.turnErr.text, Kind: m.turnErr.kind, Code: m.turnErr.code, Line: m.turnErr.line,
			Streak: m.turnErr.streak, ResetsAt: m.turnErr.resetsAt, Resumes: m.turnErr.resumes, AfterWork: m.turnErr.afterWork,
		},
		ModelFallback: m.modelFallback,
		Rewound:       m.rewound,
	}
}

func quickMetaFromTail(t transcripttail.QuickMeta) quickMeta {
	return quickMeta{
		size:              t.Size,
		mtime:             t.Mtime,
		title:             t.Title,
		titleManual:       t.TitleManual,
		titleSource:       t.TitleSource,
		outputTokens:      t.OutputTokens,
		codex:             t.Codex,
		first:             t.First,
		promptTitle:       t.PromptTitle,
		promptTitleSet:    t.PromptTitleSet,
		activity:          t.Activity,
		queue:             t.Queue,
		queueInternal:     t.QueuedInternal,
		goalTurn:          t.GoalTurn,
		agentIntroduced:   t.AgentIntroduced,
		cwd:               t.Cwd,
		start:             t.Start,
		model:             t.Model,
		serviceTier:       t.ServiceTier,
		serviceTierAt:     t.ServiceTierAt,
		surface:           t.Surface,
		lastText:          t.LastText,
		answer:            t.Answer,
		asks:              t.Asks,
		lastTextAt:        t.LastTextAt,
		byOrca:            t.ByOrca,
		orcaRollout:       t.OrcaRollout,
		quietEnd:          t.QuietEnd,
		saidAt:            t.SaidAt,
		lastPromptAt:      t.LastPromptAt,
		doing:             t.Doing,
		doingAt:           t.DoingAt,
		doingWords:        t.DoingWords,
		tool:              t.Tool,
		wake:              t.Wake,
		mode:              t.Mode,
		modeAt:            t.ModeAt,
		modeFromHead:      t.ModeFromHead,
		effort:            t.Effort,
		effortAt:          t.EffortAt,
		modelAt:           t.ModelAt,
		version:           t.Version,
		versionAt:         t.VersionAt,
		ultracode:         t.Ultracode,
		ultracodeAt:       t.UltracodeAt,
		speed:             t.Speed,
		sandbox:           t.Sandbox,
		claudeModelSet:    t.ClaudeModelSet,
		claudeModelSetAt:  t.ClaudeModelSetAt,
		contextTokens:     t.ContextTokens,
		contextWindow:     t.ContextWindow,
		contextAt:         t.ContextAt,
		contextCompacted:  t.ContextCompacted,
		lastCompactAt:     t.LastCompactAt,
		codexContextTotal: t.CodexContextTotal,
		cacheTTL:          t.CacheTTL,
		contextStats:      t.ContextStats,
		contextFullWindow: t.ContextFullWindow,
		turnClosed:        t.TurnClosed,
		codexClosedTurnID: t.CodexClosedTurnID,
		claudeTurn:        t.ClaudeTurn,
		contentAt:         t.ContentAt,
		turnOpen:          t.TurnOpen,
		turnActivityAt:    t.TurnActivityAt,
		turnErr: turnFailure{
			text: t.TurnErr.Text, kind: t.TurnErr.Kind, code: t.TurnErr.Code, line: t.TurnErr.Line,
			streak: t.TurnErr.Streak, resetsAt: t.TurnErr.ResetsAt, resumes: t.TurnErr.Resumes, afterWork: t.TurnErr.AfterWork,
		},
		modelFallback: t.ModelFallback,
		rewound:       t.Rewound,
	}
}

// mergeNamingMetadata reuses the existing incremental scan, including when a cold scan finishes without another
// file append. Never publish a partial tail's automatic provenance before historical manual titles are checked.
func (n *Node) mergeNamingMetadata(path string, m *quickMeta) {
	sc := n.backgroundScan(path)
	if sc == nil {
		return
	}
	sc.mu.Lock()
	defer sc.mu.Unlock()
	if sc.pending || sc.off != m.size {
		if !m.titleManual {
			m.titleSource = ""
		}
		return
	}
	if sc.meta.Speed.Supersedes(m.speed) {
		m.speed = sc.meta.Speed
	}
	if sc.meta.ClaudeModelSetAt.After(m.claudeModelSetAt) { // a long tool result can push it out of the tail
		m.claudeModelSet, m.claudeModelSetAt = sc.meta.ClaudeModelSet, sc.meta.ClaudeModelSetAt
	}
	m.outputTokens = sc.meta.OutputTokens
	m.contextRestartRecommended = sc.meta.ContextRestartRecommended()
	if m.codex && sc.meta.ModelAt.After(m.modelAt) {
		// A long tool result can push the latest turn_context out of the quick tail.
		m.model, m.modelAt = sc.meta.Model, sc.meta.ModelAt
	}
	if m.codex && sc.meta.Model == m.model {
		m.codexModelSwitchAt = sc.meta.CodexModelSwitchAt
	}
	if m.codex && sc.meta.ServiceTierAt.After(m.serviceTierAt) {
		m.serviceTier, m.serviceTierAt = sc.meta.ServiceTier, sc.meta.ServiceTierAt
	}
	if m.codex && sc.meta.EffortAt.After(m.effortAt) {
		// A long tool result can push the latest turn_context out of the quick tail.
		m.effort, m.effortAt = sc.meta.Effort, sc.meta.EffortAt
	}
	if sc.meta.TitleManual {
		m.title, m.titleManual, m.titleSource = sc.meta.Title, true, "manual"
	} else if sc.meta.TitleSource != "" {
		m.title, m.titleManual, m.titleSource = sc.meta.Title, false, sc.meta.TitleSource
	} else if m.codex {
		// Rollouts do not distinguish a manually chosen thread name from an automatic one.
		m.titleSource = ""
	} else if m.titleSource == "" {
		m.titleSource = "prompt"
	}
}

// transcriptHead reads a transcript's head up to its first prompt, for what belongs to the session's start: the first
// prompt, and start, the first directory its lines name (head.Cwd moves with every `cd` they record).
func transcriptHead(f *os.File) (head transcript.Meta, start string, agentIntroduced bool) {
	return transcript.ReadHead(f)
}

func parseTranscriptHeadBytes(b []byte) (head transcript.Meta, start string, agentIntroduced bool) {
	head, start, agentIntroduced, _ = transcript.ParseHeadBytes(b)
	return head, start, agentIntroduced
}

// codexStaleWorking: how long herdr may say a Codex agent works while its rollout says the turn is over. Codex writes
// task_started the moment a turn begins; herdr reads "working" off the screen and can be a moment ahead of it.
const codexStaleWorking = 30 * time.Second

func (n *Node) codexTurnOverIn(id string, now time.Time, pass *listRound) bool {
	// Paginated history can contain only older completed turns while a continuation runs. The live owner's
	// cached observation wins even when this node joined after turn/started and has not observed a turn ID.
	if _, thread, err := n.codexOwner(id); err == nil &&
		(thread.status == proto.StatusWorking || thread.status == proto.StatusBlocked) {
		return false
	}
	p := n.transcriptPathIn(id, pass)
	if p == "" {
		return false
	}
	st, err := pass.files().stat(p)
	if err != nil {
		return false
	}
	return n.meta(p, st).turnClosed && now.Sub(st.ModTime()) > codexStaleWorking
}

// putActivity puts the session's activity on s for the list: what its latest tool call does, since when, and the
// Agent's own words its line quotes, whole (Session.ActivityOriginal, #24758; the manager adds the summary).
func (m quickMeta) putActivity(s *proto.Session) {
	s.Activity, s.ActivityAt = m.doing, nil
	if m.doing != "" && !m.doingAt.IsZero() {
		at := m.doingAt.UTC()
		s.ActivityAt = &at
	}
	s.SetActivityParts(s.ActivitySummary(), m.doingWords)
}

// putQuietEnd puts on a runtime's row at rest that its latest turn ended with nothing to say, and what stands in its
// place: the words from before that turn (the runtime's own, when none are known), and the question they still ask.
func (m quickMeta) putQuietEnd(s *proto.Session) {
	quiet := m.quietEnd && (s.Status == proto.StatusDone || s.Status == proto.StatusIdle)
	s.SetQuietEnd(quiet, m.saidAt)
	if quiet {
		s.LastText = cmp.Or(snippet(m.lastText), s.LastText)
		s.Asks, s.AsksRead = transcripttail.QuietAsks(s, m.asks), true
	}
}

// metaOfRow is meta for a runtime's row s. What a turn that just ended said is read now, not up to metaMinInterval
// later: until then an Orca chat's NO_REPLY would stand as a finished turn nobody has seen.
func (n *Node) metaOfRow(path string, st os.FileInfo, s *proto.Session) quickMeta {
	m := n.meta(path, st)
	if m.byOrca && s.Status == proto.StatusDone && (m.size != st.Size() || !m.mtime.Equal(st.ModTime())) {
		return n.metaNow(path, st)
	}
	return m
}

// lastUsed is when the session was last really used: its last exchange, or the file time for transcripts
// without any (only system lines).
func lastUsed(m quickMeta, st os.FileInfo) time.Time {
	return transcripttail.LastUsed(m.activity, st)
}

// untitled gives sessions without an AI title (headless ones) their first message as title (promptTitle).
func untitled(s *proto.Session, m quickMeta) {
	if s.Title != "" {
		return
	}
	title := m.promptTitle
	if !m.promptTitleSet {
		title = promptTitle(m.first)
	}
	if title != "" {
		s.Title = title
		if m.titleSource == "prompt" {
			s.TitleSource = proto.TitleSourcePrompt
		}
	}
}

// promptTitle is a first message as a row's title: what the user wrote, not the context blocks it starts with (the
// main conversation's, a Feishu /agent request's), or the title of the block it is made of only ("continue the old main
// chat"). Stripped first, clipped after. An agy pane's row falls back to it too (agytitle.go).
func promptTitle(first string) string {
	first = transcript.Title(first)
	if first == "" {
		return ""
	}
	r := []rune(snippet(first))
	if len(r) > 40 {
		r = append(r[:40], '…')
	}
	return string(r)
}
