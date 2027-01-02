package keptwatch

import (
	"context"

	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/sessionauth"
	"github.com/nwverse/persona/server/internal/proto"
)

// WithConversationOpening carries an internal handover ID through start authorization, never the wire params.
func WithConversationOpening(ctx context.Context, id string) context.Context {
	return sessionauth.WithStartOpening(ctx, id)
}

// BindStartedOpening records the returned session ID on a pending opening before
// origin recording or in-flight start release opens an unbound window.
func BindStartedOpening(ctx context.Context, book *relayfold.HandoverBook, actual string) {
	if id := sessionauth.StartOpening(ctx); id != "" && actual != "" {
		book.BindOpening(id, actual, "")
	}
}

// CompleteSessions returns a usable baseline only when the node supplied a complete list successfully.
func CompleteSessions(sessions []proto.Session, complete bool, err error) ([]proto.Session, bool) {
	if err != nil || !complete {
		return nil, false
	}
	return sessions, true
}

// AssistantRows filters observed sessions to live, top-level assistant conversations using isAssistantRow
// (which recognizes both hub-decorated rows and raw node rows in this manager's assistant directories),
// marking accepted rows with Assistant=true for downstream candidate matching.
func AssistantRows(sessions []proto.Session, isAssistantRow func(proto.Session) bool) []proto.Session {
	if len(sessions) == 0 {
		return nil
	}
	out := make([]proto.Session, 0, len(sessions))
	for _, row := range sessions {
		if row.SessionID == "" || row.PaneID != "" || row.Archived || row.LogicalPlaceholder ||
			row.IsDeleted() || row.HiddenByDirectory() || row.IsAgentIntroduced() || row.IsAssistantSubagent() ||
			row.Origin == sessionauth.OriginMeeting || sessionauth.IsMeetingRoomCwd(row.Cwd) {
			continue
		}
		if isAssistantRow != nil {
			if !isAssistantRow(row) {
				continue
			}
			row.Assistant = true
		} else if !row.Assistant {
			continue
		}
		out = append(out, row)
	}
	return out
}

// ObserveIsolatedLegacySessions runs list only when target had no overlapping
// start before, during, or after our own single start attempt.
func ObserveIsolatedLegacySessions(starts *sessionauth.Starts, target string, beforeSeq uint64, beforeIdle bool, list func() ([]proto.Session, bool)) ([]proto.Session, bool) {
	if !beforeIdle {
		return nil, false
	}
	midSeq, midIdle := starts.IdleSeq(target)
	if !midIdle || midSeq != beforeSeq+1 {
		return nil, false
	}
	observed, ok := list()
	afterSeq, afterIdle := starts.IdleSeq(target)
	if !ok || !afterIdle || afterSeq != beforeSeq+1 {
		return nil, false
	}
	return observed, true
}

// BeginOpening prepares an quoted conversation_new attempt. preassigned selects the exact-ID node path; otherwise a
// complete pre-start session list is required before any later legacy recipient inference.
func BeginOpening(book *relayfold.HandoverBook, id string, preassigned bool, sessions []proto.Session, complete bool, newID func() string) (startID string) {
	if id == "" {
		return ""
	}
	if preassigned {
		startID = newID()
		book.BindOpening(id, startID, "")
		return startID
	}
	book.NoteOpeningSessions(id, sessions, complete)
	return ""
}

// FailedStart settles an opening whose start returned no session ID: an uncertain unquoted start without a preassigned
// ID clears older unresolved legacy recovery, an uncertain preassigned start persists as queued/start_uncertain, and an
// uncertain runtime-ID start retains or recovers its baseline. It reports whether the caller must keep the pending entry.
func FailedStart(book *relayfold.HandoverBook, asker, id, startID string, complete bool, completed func(string) bool, uncertain bool, observe func() ([]proto.Session, bool)) (retain bool) {
	if !uncertain {
		return false
	}
	if id == "" && startID == "" {
		book.DropLegacyUncertain(asker)
		return false
	}
	if startID != "" {
		return !book.SettleOpening(id, startID, "", "", true)
	}
	if !book.KeepLegacyUncertain(id) {
		book.DropLegacyUncertain(asker)
		return false
	}
	if complete && book.LegacyUncertain(id) {
		if observed, ok := observe(); ok {
			book.RecoverLegacyUncertainStart(id, observed, true, completed)
		}
	}
	return true
}

// SettledForget completes a started opening and disables forget if persistence failed so Pending retains the handover.
func SettledForget(book *relayfold.HandoverBook, id, startID, actual, title string, forget func()) func() {
	if !book.SettleOpening(id, startID, actual, title, false) {
		return func() {}
	}
	return forget
}

// ResolveLegacyOpening associates a sender only when it is not a separately completed start.
func ResolveLegacyOpening(book *relayfold.HandoverBook, asker, openingID, target, actual string, blocked bool, completed func(string) bool) {
	if blocked {
		return
	}
	if openingID != "" {
		if book.OpeningPending(openingID) {
			book.ResolveOpeningID(openingID, asker, actual, completed)
		}
		return
	}
	if asker == "" {
		asker = book.LegacyUncertainAsker(target, actual)
	}
	book.ResolveOpening(asker, actual, completed)
}

// ResolveSpawnedOpening correlates an early sender with its actual in-flight start before legacy fallback.
func ResolveSpawnedOpening(book *relayfold.HandoverBook, starts *sessionauth.Starts, machine, target, actual string, completed func(string) bool) {
	asker, openingID, blocked := starts.SpawnedOpening(machine, actual)
	ResolveLegacyOpening(book, asker, openingID, target, actual, blocked, completed)
}
