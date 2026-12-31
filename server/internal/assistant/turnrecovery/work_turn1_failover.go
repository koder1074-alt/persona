package turnrecovery

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/modelretry"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/transcript"
)

// WorkTurn1UpstreamEligible reports whether upstreamClass (from turnerr.ClassifySessionUpstreamError)
// is strictly 503 no_account or 529 overloaded, excluding 429 rate limits and all other classes.
func WorkTurn1UpstreamEligible(upstreamClass string) bool {
	return upstreamClass == "no_account" || upstreamClass == "overloaded"
}

// WorkTurn1HasPendingInput reports whether session c has any queued runtime input or hub-held
// pending undelivered owner input (matching idleclose.HasPendingUndelivered / logicalrow.HasPendingInput).
func WorkTurn1HasPendingInput(c proto.Session) bool {
	if proto.HasQueuedInput(c) || c.QueuedRelayed > 0 {
		return true
	}
	if c.Undelivered == nil {
		return false
	}
	return slices.ContainsFunc(*c.Undelivered, func(m proto.UndeliveredMessage) bool {
		return !m.Reason.Valid() || m.State == proto.UndeliveredWaiting
	})
}

// WorkTurn1SessionPrecheck applies the session-level fail-closed pre-conditions for automatic
// Turn-1 zero-progress work-agent failover. Authoritative transcript verification MUST still run
// afterward because TurnErrorAfterWork only reflects the current failing turn.
func WorkTurn1SessionPrecheck(c proto.Session, upstreamClass, errText string, isReviewer, isMeeting bool) bool {
	if !WorkTurn1UpstreamEligible(upstreamClass) {
		return false
	}
	if c.Assistant || c.IsSubagent || c.Archived || c.TurnErrorAfterWork || isReviewer || isMeeting {
		return false
	}
	if c.Capabilities != nil && (c.Capabilities.StopCause.UserStopped() || !c.Capabilities.StopCause.SupervisorMayResume()) {
		return false
	}
	if c.Status == proto.StatusWorking || c.Status == proto.StatusOffline || c.Starting {
		return false
	}
	if c.Status != proto.StatusDone && c.Status != proto.StatusIdle {
		return false
	}
	if WorkTurn1HasPendingInput(c) || c.PendingInteractions > 0 || c.ReadOnlyReason != "" || c.HiddenByDirectory() || c.IsDeleted() {
		return false
	}
	if len(c.Subagents) > 0 || len(c.Background) > 0 || len(c.Workflows) > 0 || c.Loop != nil {
		return false
	}
	if c.TurnErrorResetsAt != nil || c.TurnErrorResumes {
		return false
	}
	if proto.SilentTurnKind(c.TurnErrorKind) {
		return false
	}
	switch c.TurnErrorKind {
	case proto.TurnErrorUsageLimit, proto.TurnErrorUser, proto.TurnErrorUnrecoverable, proto.TurnErrorStopped:
		return false
	}
	if c.TurnErrorCode != "" && c.TurnErrorCode != proto.TurnErrorUpstreamUnavailable {
		return false
	}
	errText = strings.TrimSpace(cmp.Or(errText, c.TurnError))
	if errText == "" || modelretry.LocalNetworkFailure(errText) || modelretry.PermanentClientError(errText) ||
		proto.UnrecoverableTurnErrorCode(errText) != "" {
		return false
	}
	if lt := strings.TrimSpace(c.LastText); lt != "" && !IsWorkTurn1ErrorEcho(lt, errText) {
		return false
	}
	return true
}

const minWorkTurn1ClipPrefix = 16

func isClippedErrorPrefix(full, clipped string) bool {
	var prefix string
	switch {
	case strings.HasSuffix(clipped, "…"):
		prefix = strings.TrimSpace(strings.TrimSuffix(clipped, "…"))
	case strings.HasSuffix(clipped, "..."):
		prefix = strings.TrimSpace(strings.TrimSuffix(clipped, "..."))
	default:
		return false
	}
	return len(prefix) >= minWorkTurn1ClipPrefix && strings.HasPrefix(full, prefix)
}

// IsWorkTurn1ErrorEcho reports whether text is a CLI/node error echo line rather than substantive
// assistant prose so the 503/529 error text itself does not falsely block Turn-1 failover.
func IsWorkTurn1ErrorEcho(text, sessionTurnError string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return true
	}
	if errTrim := strings.TrimSpace(sessionTurnError); errTrim != "" {
		if trimmed == errTrim || isClippedErrorPrefix(trimmed, errTrim) || isClippedErrorPrefix(errTrim, trimmed) {
			return true
		}
	}
	if assistantwire.CutOff(trimmed) {
		return true
	}
	if len(trimmed) > 512 || strings.Contains(trimmed, "\n\n") {
		return false
	}
	if !modelretry.AccountExhausted(trimmed) && !modelretry.Overloaded(trimmed) {
		return false
	}
	if (strings.HasPrefix(trimmed, `{"type":"error"`) || strings.HasPrefix(trimmed, `{"error":`)) &&
		strings.HasSuffix(trimmed, "}") && json.Valid([]byte(trimmed)) {
		return true
	}
	return false
}

// VerifyWorkTurn1ZeroProgress verifies from an authoritative transcript snapshot that the session
// has NOT moved past Turn 1 and has produced zero tool calls, zero images, and zero substantive
// assistant text output. Fails closed on empty transcripts, missing Turn-1 user turns, hasMore == true,
// unknown item kinds, or user stops. promptClipped is true when the Turn-1 user item was truncated.
func VerifyWorkTurn1ZeroProgress(items []proto.Item, hasMore bool, sessionTurnError, sessionLastText string) (userPrompt string, promptClipped, ok bool) {
	if hasMore || len(items) == 0 {
		return "", false, false
	}
	if lt := strings.TrimSpace(sessionLastText); lt != "" && !IsWorkTurn1ErrorEcho(lt, sessionTurnError) {
		return "", false, false
	}
	userTurns := 0
	for _, it := range items {
		if it.Compact != nil || it.ModelRefusal != nil || it.Wake {
			return "", false, false
		}
		if it.Kind == proto.KindNotice && it.Text == transcript.InterruptedNotice {
			return "", false, false
		}
		switch it.Kind {
		case proto.KindToolUse, proto.KindToolResult, proto.KindImage, proto.KindFold, proto.KindVisualization, proto.KindRecap:
			return "", false, false
		case proto.KindThinking, proto.KindNotice:
			continue
		case proto.KindText:
			switch it.Role {
			case "user":
				if it.ToolUseID != "" {
					return "", false, false
				}
				if it.Withdrawn {
					continue
				}
				userTurns++
				if userTurns > 1 {
					return "", false, false
				}
				if it.FullSize > 0 {
					promptClipped = true
					userPrompt = ""
				} else if t := strings.TrimSpace(it.Text); t != "" {
					userPrompt = t
				}
			case "assistant":
				trimmed := strings.TrimSpace(it.Text)
				if trimmed == "" || it.IsError || IsWorkTurn1ErrorEcho(trimmed, sessionTurnError) {
					continue
				}
				return "", false, false
			default:
				trimmed := strings.TrimSpace(it.Text)
				if trimmed != "" && !it.IsError && !IsWorkTurn1ErrorEcho(trimmed, sessionTurnError) {
					return "", false, false
				}
			}
		default:
			return "", false, false
		}
	}
	if userTurns != 1 {
		return "", false, false
	}
	return userPrompt, promptClipped, true
}

// WorkTurn1ExplicitlyLocked reports whether the session or task explicitly locked its model,
// channel, or runtime, forbidding automatic failover.
func WorkTurn1ExplicitlyLocked(
	resolved *assistantwire.ResolvedLaunchWire,
	rawTier, rawLauncher, rawModel, rawRuntime, rawChannel string,
	defaulted bool,
	pickLauncher, pickModel, pickRuntime, pickChannel string,
	sessPick *proto.ModelPick,
) bool {
	if strings.TrimSpace(pickModel) != "" || strings.TrimSpace(pickLauncher) != "" ||
		strings.TrimSpace(pickRuntime) != "" || strings.TrimSpace(pickChannel) != "" {
		return true
	}
	if sessPick != nil && (strings.TrimSpace(sessPick.Model) != "" || strings.TrimSpace(sessPick.Launcher) != "" ||
		strings.TrimSpace(sessPick.Runtime) != "" || strings.TrimSpace(sessPick.Channel) != "") {
		return true
	}
	if resolved != nil {
		return resolved.Sources.Model == "explicit" || resolved.Sources.Channel == "explicit" || resolved.Sources.Runtime == "explicit"
	}
	if strings.TrimSpace(rawModel) != "" || strings.TrimSpace(rawRuntime) != "" || strings.TrimSpace(rawChannel) != "" {
		return true
	}
	if strings.TrimSpace(rawTier) == "" && !defaulted && strings.TrimSpace(rawLauncher) != "" {
		return true
	}
	return false
}

// WorkTurn1TargetLabel formats a launcher/model pair concisely for failover notices.
func WorkTurn1TargetLabel(launcher, model string) string {
	launcher, model = strings.TrimSpace(launcher), strings.TrimSpace(model)
	switch {
	case launcher != "" && model != "":
		return launcher + "/" + model
	case launcher != "":
		return launcher
	default:
		return model
	}
}

// WorkTurn1SwitchNotice builds the localized UI/supervision notice for a Turn-1 zero-progress failover.
func WorkTurn1SwitchNotice(lang i18n.Lang, fromLauncher, fromModel, toLauncher, toModel, reason string) string {
	reasonKey := "assistant-tasks.turn1_failover_reason_no_account"
	if reason == "overloaded" {
		reasonKey = "assistant-tasks.turn1_failover_reason_overloaded"
	}
	return i18n.T(lang, "assistant-tasks.turn1_failover_switched", i18n.Args{
		"from":   i18n.Verbatim(WorkTurn1TargetLabel(fromLauncher, fromModel)),
		"to":     i18n.Verbatim(WorkTurn1TargetLabel(toLauncher, toModel)),
		"reason": i18n.T(lang, reasonKey),
	})
}

// WorkTurn1FailoverFeedID returns the deterministic deduplication ID for a Turn-1 failover feed notice.
func WorkTurn1FailoverFeedID(conversation, todoID string) string {
	sum := sha256.Sum256([]byte(conversation + "\x00" + todoID + "\x00turn1_failover"))
	return fmt.Sprintf("feed_turn1_failover_%x", sum[:16])
}
