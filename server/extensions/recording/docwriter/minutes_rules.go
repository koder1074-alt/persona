package docwriter

import "time"

// The rules of the host's recordingwire/rules.go that decide when minutes are made and when a meeting's audio has
// served. The extension cannot import that package, so they are repeated here, and
// server/internal/modules/all/recording_minutes_rules_test.go holds both to the same answers.
const (
	minutesHubWait     = 45 * time.Minute // MinutesHubWait
	minutesMinCalendar = 5 * 60           // MinutesMinCalendar, seconds
)

// GetsMinutes: m gets minutes without being asked about it again (recordingwire.GetsMinutes). A recording that only
// overlaps a calendar item counts as a meeting from five minutes on.
func GetsMinutes(m *Meta) bool {
	if m.Kind == KindDay {
		return false
	}
	return m.Kind == KindMeeting || m.MinutesAsked || m.Meeting != nil && m.Duration >= minutesMinCalendar
}

// MinutesHeld: the minutes of st wait for its final transcript (recordingwire.TranscriptionHolds).
func MinutesHeld(st *RecordingState, now time.Time) bool {
	t := st.Transcription
	return t.hub() && !t.done() && !t.CompleteAt.IsZero() && now.Before(t.CompleteAt.Add(minutesHubWait))
}

// AudioDue: the final pass of st ended and no more minutes come of its transcript (they are written, they failed, or
// it gets none), so the hub's audio is to go. Never before the pass ended.
func AudioDue(st *RecordingState) bool {
	m, t := st.Meta, st.Transcription
	if !t.hub() || !t.done() || !t.AudioGoneAt.IsZero() || m.Trimmed() {
		return false
	}
	return !m.Complete || !GetsMinutes(m) || m.Chars == 0 || m.MinutesState == minutesFailed ||
		m.MinutesState == minutesReady && m.MinutesRev >= m.Revision
}
