package runtime

import (
	"time"

	"github.com/nwverse/persona/server/internal/cronrule"
	"github.com/nwverse/persona/server/internal/proto"
)

func AllStoppedSince(c proto.Session, now time.Time) (time.Time, bool) {
	background := c.BackgroundWorking || c.BackgroundWaiting || BackgroundRunning(c)
	if c.State != proto.StateIdle && c.State != proto.StateUnread && !(c.State == proto.StateWorking && background) ||
		c.Status != proto.StatusIdle && c.Status != proto.StatusDone || c.Starting ||
		c.PendingInteractions > 0 || c.AwaitsReply || proto.HasQueuedInput(c) || c.Loop != nil ||
		c.TurnErrorResumes {
		return time.Time{}, false
	}
	since, waiting := AllStoppedBackground(c, now)
	if waiting {
		return time.Time{}, false
	}
	advance := func(at time.Time) {
		if at.After(since) {
			since = at
		}
	}
	advance(c.StateSince)
	if c.ActivityAt != nil {
		advance(*c.ActivityAt)
	}
	if w := c.Work; w != nil {
		if w.InteractionID != "" || !w.WakeAt.IsZero() && w.WakeAt.After(now) {
			return time.Time{}, false
		}
		advance(w.TurnAt)
		if !w.WakeAt.IsZero() {
			advance(w.WakeAt) // a missed wake must also be overdue for the full interval
		}
	}
	return since, !since.IsZero() && !since.After(now)
}

// Background labels alone do not prove progress. Use observed activity where it
// exists, otherwise the start time. Without either, the parent's known stop bounds
// the age: its background work started before it stopped. A monitor with a future
// expiry or a declared future schedule wake (one-shot timer or recurring cron) is
// a timed wake; a missed cron wake behaves like a missed Work.WakeAt and must be
// overdue for the full quiet interval. Activity timestamps also rearm deduplication.
func AllStoppedBackground(c proto.Session, now time.Time) (latest time.Time, waiting bool) {
	latest = c.UpdatedAt
	advance := func(at time.Time) {
		if at.After(latest) {
			latest = at
		}
	}
	advance(c.StateSince)
	if c.Work != nil {
		advance(c.Work.TurnAt)
	}
	if c.ActivityAt != nil {
		advance(*c.ActivityAt)
	}
	for b := range c.BlockingBackground() {
		advance(b.StartedAt)
	}
	for _, a := range c.Subagents {
		if a.Running {
			advance(a.StartedAt)
			advance(a.UpdatedAt)
		}
	}
	for _, w := range c.Workflows {
		if w.Running || w.Status == proto.WorkflowRunning {
			at := w.StartedAt
			if w.UpdatedAt.After(at) {
				at = w.UpdatedAt
			}
			for _, a := range w.Agents {
				if a.StartedAt.After(at) {
					at = a.StartedAt
				}
				if a.UpdatedAt.After(at) {
					at = a.UpdatedAt
				}
			}
			advance(at)
		}
	}
	if w := c.Work; w != nil && (w.InteractionID != "" || !w.WakeAt.IsZero() && w.WakeAt.After(now)) {
		return latest, true
	}
	base := latest
	var missedWake time.Time
	for b := range c.BlockingBackground() {
		if b.Kind != proto.BackgroundTaskKindMonitor {
			continue
		}
		wake, recurring := cronrule.MonitorWake(b.Description, b.StartedAt, b.ExpiresAt, base, now.Location())
		if wake.After(now) {
			return latest, true
		}
		if recurring && wake.After(missedWake) {
			missedWake = wake
		}
	}
	advance(missedWake)
	return latest, false
}
