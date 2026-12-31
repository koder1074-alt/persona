package agy

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/nwverse/persona/server/internal/node/agentexec/agy/agyinput"
	"github.com/nwverse/persona/server/internal/node/agentexec/agy/panebind"
	"github.com/nwverse/persona/server/internal/proto"
)

// ExitProcess describes one running process inspected for external AGY CLI liveness.
type ExitProcess struct {
	pid       int
	cmd       string
	underSelf bool
}

// NewExitProcess constructs an ExitProcess entry.
func NewExitProcess(pid int, cmd string, underSelf bool) ExitProcess {
	return ExitProcess{pid: pid, cmd: cmd, underSelf: underSelf}
}

// ExitProcessSnapshot summarizes whether any external or ACP AGY CLI process is live.
type ExitProcessSnapshot struct {
	complete bool
	external bool
	acp      bool
}

// NewExitProcessSnapshot constructs an ExitProcessSnapshot value.
func NewExitProcessSnapshot(complete, external, acp bool) ExitProcessSnapshot {
	return ExitProcessSnapshot{complete: complete, external: external, acp: acp}
}

// Complete reports whether the process snapshot completed without error or cancellation.
func (s ExitProcessSnapshot) Complete() bool { return s.complete }

// External reports whether an external non-node AGY process was observed.
func (s ExitProcessSnapshot) External() bool { return s.external }

// ACP reports whether a node-owned AGY ACP process was observed.
func (s ExitProcessSnapshot) ACP() bool { return s.acp }

// ClassifyExitProcesses inspects running processes to detect any AGY CLI that
// could still own work without a Unix presence lock.
func ClassifyExitProcesses(ctx context.Context, procs []ExitProcess, listErr error, isACP func(int) bool) ExitProcessSnapshot {
	if listErr != nil {
		return ExitProcessSnapshot{}
	}
	var found ExitProcessSnapshot
	for _, p := range procs {
		if ctx.Err() != nil {
			return ExitProcessSnapshot{}
		}
		if strings.TrimSuffix(strings.ToLower(p.cmd), ".exe") != "agy" {
			continue
		}
		// The companion's row describes its own worker. An ACP process outside the node still
		// could be driving this conversation through another companion.
		if !p.underSelf || isACP == nil || !isACP(p.pid) {
			return ExitProcessSnapshot{complete: true, external: true}
		}
		found.acp = true
	}
	found.complete = ctx.Err() == nil
	return found
}

// ExitRowSource holds the companion-side private metadata for one listed AGY row.
type ExitRowSource struct {
	native         bool
	acpActive      bool
	acpKnown       bool
	paneBackground []proto.BackgroundTask
}

// NewExitRowSource constructs an ExitRowSource value.
func NewExitRowSource(native, acpActive, acpKnown bool, paneBackground []proto.BackgroundTask) ExitRowSource {
	return ExitRowSource{
		native:         native,
		acpActive:      acpActive,
		acpKnown:       acpKnown,
		paneBackground: paneBackground,
	}
}

// ExitTranscriptCheck carries the transcript read evidence needed before
// marking a working or background-task AGY row offline.
type ExitTranscriptCheck struct {
	readable          bool
	completeRead      bool
	finalSeq          int
	runningBackground int
}

// NewExitTranscriptCheck constructs an ExitTranscriptCheck value.
func NewExitTranscriptCheck(readable, completeRead bool, finalSeq, runningBackground int) ExitTranscriptCheck {
	return ExitTranscriptCheck{
		readable:          readable,
		completeRead:      completeRead,
		finalSeq:          finalSeq,
		runningBackground: runningBackground,
	}
}

// MarkInTerminalRow marks s view-only because an unreachable external AGY CLI
// holds its presence lock (#22517).
func MarkInTerminalRow(s *proto.Session) {
	caps := proto.SessionCapabilities{Read: true}
	if s.Capabilities != nil {
		caps = *s.Capabilities // the runtime's own row may be shared with its list
	}
	caps.Send, caps.Interrupt = false, false
	s.Capabilities, s.ReadOnlyReason = &caps, proto.ReadOnlyAgyTerminal
	agyinput.ClearModelControls(s)
}

// AtRest reports whether the companion lists the row as not running.
func AtRest(status string) bool {
	return status == proto.StatusDone || status == proto.StatusIdle || status == proto.StatusUnknown
}

// FolderGone reports whether dir no longer exists. An empty dir says nothing.
func FolderGone(dir string) bool {
	if dir == "" {
		return false
	}
	_, err := os.Stat(dir)
	return errors.Is(err, fs.ErrNotExist)
}

// ProjectExits marks companion AGY rows whose CLI exited outside Persona as
// StatusOffline and marks rows held by an unreachable external terminal as
// view-only (#21257, #22517, #25468).
func ProjectExits(
	list []proto.Session,
	companion map[string]ExitRowSource,
	root string,
	terminalCapabilities bool,
	isRuntimeAssistant func(sessionID string) bool,
	conversationID func(sessionID string) (string, bool),
	rootKnownFor func(conversation string) string,
	sweepLocks func(paths []string) []panebind.LockState,
	attachTaskLogs func(s *proto.Session, conversation string),
	inKnownPane func(conversation string) bool,
	companionOwnsWrite func(conversation string) bool,
	outsideReachable func(conversation string) bool,
	exitProcesses func() ExitProcessSnapshot,
	checkTranscript func(root, conversation string) ExitTranscriptCheck,
) {
	if len(companion) == 0 || conversationID == nil || rootKnownFor == nil || sweepLocks == nil {
		return
	}
	var rows []int
	var conversations, locks []string
	var inRoot []bool // the conversation is in agy's default directory, the only one whose exits are marked
	for i := range list {
		s := &list[i]
		if s.PaneID != "" || s.Starting || s.Assistant || (isRuntimeAssistant != nil && isRuntimeAssistant(s.SessionID)) {
			continue
		}
		conversation, ok := conversationID(s.SessionID)
		if _, listed := companion[s.SessionID]; !ok || !listed {
			continue
		}
		dir := rootKnownFor(conversation)
		rows = append(rows, i)
		conversations = append(conversations, conversation)
		locks = append(locks, filepath.Join(dir, "presence", conversation+".lock"))
		inRoot = append(inRoot, dir == root)
	}
	if len(rows) == 0 {
		return
	}
	processes := sync.OnceValue(func() ExitProcessSnapshot {
		if exitProcesses == nil {
			return ExitProcessSnapshot{}
		}
		return exitProcesses()
	})
	for k, state := range sweepLocks(locks) {
		s := &list[rows[k]]
		conversation := conversations[k]
		source := companion[s.SessionID]
		if state == panebind.LockHeld {
			if len(s.Background) == 0 && len(source.paneBackground) > 0 {
				NewBackgroundTasks(source.paneBackground, s.BackgroundEnded()).Apply(s)
				if attachTaskLogs != nil {
					attachTaskLogs(s, conversation)
				}
			}
			if !terminalCapabilities {
				continue
			}
			inPane := inKnownPane != nil && inKnownPane(conversation)
			ownsWrite := companionOwnsWrite != nil && companionOwnsWrite(conversation)
			if !inPane && !ownsWrite {
				if outsideReachable != nil && outsideReachable(conversation) {
					agyinput.ClearModelControls(s)
				} else {
					MarkInTerminalRow(s)
				}
			}
			continue
		}
		if !inRoot[k] || !source.native || s.StartedByPersona || source.acpActive ||
			(s.Status != proto.StatusWorking && !AtRest(s.Status)) ||
			proto.HasQueuedInput(s) || s.PendingInteractions > 0 {
			continue
		}
		if state != panebind.LockFree && state != panebind.LockMissing && state != panebind.LockUnprobed {
			continue
		}
		reportedTasks := len(s.Background) > 0 || len(source.paneBackground) > 0
		checkWork := s.Status == proto.StatusWorking || reportedTasks
		if checkWork {
			p := processes()
			if !p.complete || p.external || (p.acp && !source.acpKnown) {
				continue
			}
			if checkTranscript == nil {
				continue
			}
			// The companion prefers the full export. An unfinished foreground turn, a partial export, and
			// an unreadable export each leave the companion's status in place.
			meta := checkTranscript(root, conversation)
			if !meta.readable || !meta.completeRead || (s.Status == proto.StatusWorking &&
				(meta.finalSeq == 0 || (!reportedTasks && meta.runningBackground == 0))) {
				continue
			}
		} else if state != panebind.LockFree &&
			(state != panebind.LockMissing || !HasConversation(root, conversation) || !FolderGone(s.Cwd)) {
			continue
		}
		if companionOwnsWrite != nil && companionOwnsWrite(conversation) {
			continue
		}
		s.Status = proto.StatusOffline
		s.Background = nil // discard stale running entries without inventing outcomes
	}
}
