package externalbinding

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/domainkit/outcome"
)

// WatchAction is what happens when an external watch rule matches an event. The zero WatchAction is no action.
type WatchAction struct{ watchAction string }

// WatchActionNotify pushes the matched event directly to the owner with zero model calls.
func WatchActionNotify() WatchAction { return WatchAction{watchAction: "notify"} }

// WatchActionWake wakes the originating or a new conversation with the matched event.
func WatchActionWake() WatchAction { return WatchAction{watchAction: "wake"} }

// ParseWatchAction recognizes an explicit hit action. There is no default action.
func ParseWatchAction(raw string) (out outcome.Of[WatchAction, Fail]) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "notify":
		return out.Ok(WatchActionNotify())
	case "wake":
		return out.Ok(WatchActionWake())
	default:
		return out.Err(wrong("watch.action.invalid", "onMatch"))
	}
}

// Wire is the hit action as the wire carries it. Adapters only.
func (a WatchAction) Wire() string { return a.watchAction }

// WatchStatus is the lifecycle state of a watch rule. The zero WatchStatus is no status.
type WatchStatus struct{ watchStatus string }

// WatchStatusActive is an active rule matching incoming events.
func WatchStatusActive() WatchStatus { return WatchStatus{watchStatus: "active"} }

// WatchStatusPaused is a rule paused by the owner.
func WatchStatusPaused() WatchStatus { return WatchStatus{watchStatus: "paused"} }

// WatchStatusCompleted is a one-shot rule that has already fired once.
func WatchStatusCompleted() WatchStatus { return WatchStatus{watchStatus: "completed"} }

// ParseWatchStatus recognizes a watch status.
func ParseWatchStatus(raw string) (out outcome.Of[WatchStatus, Fail]) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "active":
		return out.Ok(WatchStatusActive())
	case "paused":
		return out.Ok(WatchStatusPaused())
	case "completed":
		return out.Ok(WatchStatusCompleted())
	default:
		return out.Err(wrong("watch.status.invalid", "status"))
	}
}

// Wire is the status as the wire carries it. Adapters only.
func (s WatchStatus) Wire() string { return s.watchStatus }

// WatchTitle is a short plain-language label for a watch rule. The zero WatchTitle is empty.
type WatchTitle struct{ watchTitle string }

// ParseWatchTitle validates an optional short watch title.
func ParseWatchTitle(raw string) (out outcome.Of[WatchTitle, Fail]) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return out.Ok(WatchTitle{})
	}
	if !validText(text, 200) {
		return out.Err(wrong("watch.title.invalid", "title"))
	}
	return out.Ok(WatchTitle{watchTitle: text})
}

// Wire is the title as the wire carries it. Adapters only.
func (t WatchTitle) Wire() string { return t.watchTitle }

// WatchInstruction is an optional short instruction delivered when a watch wakes a conversation. The zero WatchInstruction is empty.
type WatchInstruction struct{ watchInstruction string }

// ParseWatchInstruction validates an optional wake instruction.
func ParseWatchInstruction(raw string) (out outcome.Of[WatchInstruction, Fail]) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return out.Ok(WatchInstruction{})
	}
	if len(text) > 1000 || !utf8.ValidString(text) || strings.ContainsFunc(text, func(r rune) bool {
		return unicode.IsControl(r) && r != '\n' && r != '\t'
	}) {
		return out.Err(wrong("watch.instruction.invalid", "instruction"))
	}
	return out.Ok(WatchInstruction{watchInstruction: text})
}

// Wire is the instruction as the wire carries it. Adapters only.
func (i WatchInstruction) Wire() string { return i.watchInstruction }

// WatchAckText is the fixed sentence a watch rule sends, as the owner, back into the Lark chat or topic it matched.
// The zero WatchAckText is no automatic reply.
type WatchAckText struct{ watchAckText string }

func ParseWatchAckText(raw string) (out outcome.Of[WatchAckText, Fail]) {
	text := strings.TrimSpace(raw)
	switch {
	case text == "":
		return out.Ok(WatchAckText{})
	case !utf8.ValidString(text):
		return out.Err(wrong("watch.ack_text.encoding", "ackText.encoding"))
	case utf8.RuneCountInString(text) > 200:
		return out.Err(wrong("watch.ack_text.length", "ackText.length"))
	case strings.ContainsFunc(text, func(r rune) bool { return unicode.IsControl(r) || unicode.In(r, unicode.Zl, unicode.Zp) }):
		return out.Err(wrong("watch.ack_text.control", "ackText.control"))
	case strings.Contains(strings.ToLower(text), "<at"):
		return out.Err(wrong("watch.ack_text.mention", "ackText.mention"))
	}
	return out.Ok(WatchAckText{watchAckText: text})
}

func (a WatchAckText) Wire() string { return a.watchAckText }

const (
	watchDelayMaxSeconds  = 3600
	watchRunIfMaxCommand  = 4096
	watchRunIfDefaultWait = 30
	watchRunIfMaxTimeout  = 60
)

// WatchDelay is how many seconds to wait after an event arrives before evaluating run_if and firing a watch.
// The zero WatchDelay is immediate delivery.
type WatchDelay struct{ watchDelay int }

// ParseWatchDelay accepts a non-negative delay up to one hour.
func ParseWatchDelay(seconds int) (out outcome.Of[WatchDelay, Fail]) {
	if seconds < 0 || seconds > watchDelayMaxSeconds {
		return out.Err(wrong("watch.delay_seconds.invalid", "delaySeconds"))
	}
	return out.Ok(WatchDelay{watchDelay: seconds})
}

// Wire is the delay in seconds. Adapters only.
func (d WatchDelay) Wire() int { return d.watchDelay }

// WatchRunIfCommand is a shell command evaluated before a watch fires. The zero WatchRunIfCommand is empty.
type WatchRunIfCommand struct{ watchRunIfCommand string }

// ParseWatchRunIfCommand validates a non-empty UTF-8 command up to 4096 bytes with no NUL byte.
func ParseWatchRunIfCommand(raw string) (out outcome.Of[WatchRunIfCommand, Fail]) {
	if strings.TrimSpace(raw) == "" || len(raw) > watchRunIfMaxCommand || !utf8.ValidString(raw) || strings.ContainsRune(raw, 0) {
		return out.Err(wrong("watch.run_if.command.invalid", "runIf.command"))
	}
	return out.Ok(WatchRunIfCommand{watchRunIfCommand: raw})
}

// Wire is the command string as the wire carries it. Adapters only.
func (c WatchRunIfCommand) Wire() string { return c.watchRunIfCommand }

// WatchRunIfTimeout is the check command timeout in seconds. The zero WatchRunIfTimeout is unset.
type WatchRunIfTimeout struct{ watchRunIfTimeout int }

// ParseWatchRunIfTimeout accepts 0 (default 30s) or 1..60 seconds.
func ParseWatchRunIfTimeout(seconds int) (out outcome.Of[WatchRunIfTimeout, Fail]) {
	if seconds == 0 {
		seconds = watchRunIfDefaultWait
	}
	if seconds < 1 || seconds > watchRunIfMaxTimeout {
		return out.Err(wrong("watch.run_if.timeout.invalid", "runIf.timeout"))
	}
	return out.Ok(WatchRunIfTimeout{watchRunIfTimeout: seconds})
}

// Wire is the timeout in seconds. Adapters only.
func (t WatchRunIfTimeout) Wire() int { return t.watchRunIfTimeout }

// WatchRunIfErrorPolicy decides what happens when run_if fails unexpectedly (exit > 1, timeout, unreachable node).
// The zero WatchRunIfErrorPolicy is unset.
type WatchRunIfErrorPolicy struct{ watchRunIfErrorPolicy string }

func WatchRunIfErrorPolicySkip() WatchRunIfErrorPolicy {
	return WatchRunIfErrorPolicy{watchRunIfErrorPolicy: "skip"}
}

func WatchRunIfErrorPolicyRun() WatchRunIfErrorPolicy {
	return WatchRunIfErrorPolicy{watchRunIfErrorPolicy: "run"}
}

// ParseWatchRunIfErrorPolicy recognizes skip (default when empty) or run.
func ParseWatchRunIfErrorPolicy(raw string) (out outcome.Of[WatchRunIfErrorPolicy, Fail]) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "skip":
		return out.Ok(WatchRunIfErrorPolicySkip())
	case "run":
		return out.Ok(WatchRunIfErrorPolicyRun())
	default:
		return out.Err(wrong("watch.run_if.on_error.invalid", "runIf.onError"))
	}
}

// Wire is the error policy as the wire carries it. Adapters only.
func (p WatchRunIfErrorPolicy) Wire() string { return p.watchRunIfErrorPolicy }

// WatchRunIf is an owner-approved pre-trigger shell check for a watch rule. The zero WatchRunIf is no check.
type WatchRunIf struct {
	watchRunIfCommand     WatchRunIfCommand
	watchRunIfTimeout     WatchRunIfTimeout
	watchRunIfErrorPolicy WatchRunIfErrorPolicy
}

// NewWatchRunIf constructs a validated WatchRunIf.
func NewWatchRunIf(command WatchRunIfCommand, timeout WatchRunIfTimeout, onError WatchRunIfErrorPolicy) (out outcome.Of[WatchRunIf, Fail]) {
	if command == (WatchRunIfCommand{}) {
		return out.Err(wrong("watch.run_if.command.invalid", "runIf.command"))
	}
	if timeout == (WatchRunIfTimeout{}) {
		return out.Err(wrong("watch.run_if.timeout.invalid", "runIf.timeout"))
	}
	if onError == (WatchRunIfErrorPolicy{}) {
		return out.Err(wrong("watch.run_if.on_error.invalid", "runIf.onError"))
	}
	return out.Ok(WatchRunIf{
		watchRunIfCommand:     command,
		watchRunIfTimeout:     timeout,
		watchRunIfErrorPolicy: onError,
	})
}

// WatchRunIfVisitor is told a WatchRunIf's command, timeout and error policy.
type WatchRunIfVisitor interface {
	VisitWatchRunIf(WatchRunIfCommand, WatchRunIfTimeout, WatchRunIfErrorPolicy)
}

// Accept tells v the check's command, timeout and error policy.
func (r WatchRunIf) Accept(v WatchRunIfVisitor) {
	v.VisitWatchRunIf(r.watchRunIfCommand, r.watchRunIfTimeout, r.watchRunIfErrorPolicy)
}
