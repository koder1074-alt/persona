package keptwatch

import (
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/proto"
)

// CompleteSessions returns a usable baseline only when the node supplied a complete list successfully.
func CompleteSessions(sessions []proto.Session, complete bool, err error) ([]proto.Session, bool) {
	if err != nil || !complete {
		return nil, false
	}
	return sessions, true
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

// FailedStart applies uncertain old-node recovery and reports whether the caller must retain the opening.
func FailedStart(book *relayfold.HandoverBook, id, startID string, complete bool, completed func(string) bool, uncertain bool, observe func() ([]proto.Session, bool)) (retain bool) {
	if startID != "" || !uncertain || !complete || !book.KeepLegacyUncertain(id) {
		return false
	}
	if observed, ok := observe(); ok {
		book.RecoverLegacyUncertainStart(id, observed, true, completed)
	}
	return true
}

// ResolveLegacyOpening associates a sender only when it is not a separately completed start.
func ResolveLegacyOpening(book *relayfold.HandoverBook, asker, target, actual string, completed func(string) bool) {
	if asker == "" {
		asker = book.LegacyUncertainAsker(target, actual)
	}
	book.ResolveOpening(asker, actual, completed)
}
