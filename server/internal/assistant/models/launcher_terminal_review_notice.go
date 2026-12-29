package models

import (
	"context"
	"fmt"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/platform"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
)

const (
	terminalReviewNoticeCooldown = 24 * time.Hour
	terminalReviewNoticeSource   = "launcher_terminal_review"
)

// claimTerminalReviewNotice atomically reserves at most one reminder for an unresolved review. The health lock is held.
// A repeated failure in the same occurrence never notifies again; after recovery, the cooldown still bounds reminders.
func claimTerminalReviewNotice(r *LauncherHealth, now time.Time) bool {
	if r.TerminalReviewNoticeActive {
		r.terminalReviewNotify = false
		return false
	}
	if !r.TerminalReviewNotifiedAt.IsZero() && now.Sub(r.TerminalReviewNotifiedAt) < terminalReviewNoticeCooldown {
		r.TerminalReviewNoticeActive = true
		r.terminalReviewNotify = false
		return false
	}
	r.TerminalReviewNotifiedAt = now
	r.TerminalReviewNoticeActive = true
	r.terminalReviewNotify = true
	return true
}

// finishTerminalReviewNotice closes the unresolved occurrence when a result proves it is over or superseded. The last
// notification timestamp remains stored for the cooldown and for stable notification IDs.
func finishTerminalReviewNotice(r *LauncherHealth) {
	r.TerminalReviewNoticeActive = false
}

func (c *Component) notifyTerminalReview(ctx context.Context, r LauncherHealth) {
	if c.host == nil || !r.terminalReviewNotify {
		return
	}
	machine := r.Machine
	if d, ok := c.host.Device(ctx, machine); ok && d.Name != "" {
		machine = d.Name
	}
	lang := c.host.Lang(ctx)
	args := i18n.Args{"machine": i18n.Verbatim(machine), "launcher": i18n.Verbatim(r.Launcher)}
	c.host.Push(withCard(ctx, platform.CardSourceTerminalReview), assistantwire.Notification{
		ID:         fmt.Sprintf("launcher_terminal_review:%s:%d", r.Machine, r.TerminalReviewNotifiedAt.Unix()),
		Kind:       assistantwire.NotifyPush,
		Level:      assistantwire.LevelP1,
		GateClass:  assistantwire.PushGateSubscribed,
		RelatedKey: "launcher_terminal_review:" + r.Machine + ":" + r.Launcher,
		DeviceID:   r.Machine,
		Subtitle:   machine,
		Title:      i18n.T(lang, "assistant-model_pick.terminal_review_notice_title", args),
		Body:       i18n.T(lang, "assistant-model_pick.terminal_review_notice_body", args),
	})
}
