package node

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/node/agentexec/claude"
	nodeassistant "github.com/nwverse/persona/server/internal/node/assistant"
	"github.com/nwverse/persona/server/internal/node/nodekit"
	"github.com/nwverse/persona/server/internal/node/sessionexec/transcripttail"
	"github.com/nwverse/persona/server/internal/rpc"
	screenstate "github.com/nwverse/persona/server/internal/screen"
)

// editQueue takes the queued input back out of claude (the TUI's "press up to edit queued messages" pulls every
// queued message into the input box), clears the input, and re-queues the ones listed in keep, in order.
// Nothing is pressed when the queue is no longer expected, what the app shows (nil when it does not say).
// It returns the messages that were queued so the phone can put the edited one in its composer.
func (n *Node) editQueue(ctx context.Context, id string, keep []int, expected []string) ([]string, error) {
	pane, err := n.paneFor(ctx, id)
	if err != nil {
		return nil, n.paneless(id, "queue_edit_unsupported", "its queue is on its own screen, in no pane Persona can type in", err)
	}
	unlock, err := n.inputTurn(ctx, id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	p := n.transcriptPath(id)
	if p == "" {
		return nil, fmt.Errorf("transcript for session %s not found", id)
	}
	st, err := os.Stat(p)
	if err != nil {
		return nil, err
	}
	beforeSize, beforeMod := st.Size(), st.ModTime()
	queue := n.metaNow(p, st).queue
	if len(queue) == 0 {
		return nil, fmt.Errorf("nothing is queued")
	}
	if nodeassistant.QueueChanged(expected, queue) {
		n.notifySessionsSoon()
		return queue, nodeassistant.QueueChangedRefusal()
	}
	reconcile := false
	defer func() {
		if reconcile {
			n.forgetMeta(p)
			n.notifySessionsSoon()
			transcripttail.GoWatchQueueChanges(&n.firstWait, n.firstPromptParent, p, beforeSize, beforeMod, func() {
				n.forgetMeta(p)
				n.notifySessionsSoon()
			})
		}
	}()
	if err := n.sendKeys(ctx, pane, "up"); err != nil {
		return nil, err
	}
	reconcile = true
	time.Sleep(300 * time.Millisecond)
	// ctrl+u only clears the current line: walk back through every line of the pulled-back text.
	lines := 0
	for _, q := range queue {
		lines += strings.Count(q, "\n") + 1
	}
	for i := 0; i < lines; i++ {
		_ = n.sendKeys(ctx, pane, "ctrl+u", "backspace")
	}
	_ = n.sendKeys(ctx, pane, "ctrl+u")
	for _, k := range keep {
		if k >= 0 && k < len(queue) {
			if err := n.promptClaude(ctx, pane, queue[k]); err != nil {
				return queue, fmt.Errorf("re-queue: %w", err)
			}
			time.Sleep(150 * time.Millisecond)
		}
	}
	return queue, nil
}

// paneless is a queue call's error when paneFor found no pane: a refusal with code for a session a claude outside
// Persona's panes has open in none (Claude's desktop app, a background session), whose queued messages still go in
// order at its next step (#12789); err itself for any other session, such as one no claude has open.
func (n *Node) paneless(id, code, why string, err error) error {
	if c, ok := n.outsideClaude(id); ok && outsidePane(c) == "" {
		return refusal(code, why, nil)
	}
	return err
}

// sendNowWait is how long the node looks for the send-now hint to go once the key is pressed.
var sendNowWait = 3 * time.Second

// sendNowScrollWait is how long the node waits for a scrolled-up Claude Code to be back at its end.
var sendNowScrollWait = time.Second

// threadQueue is a CLI that keeps the queue on its thread, not on its screen.
type threadQueue interface {
	sendThreadQueued(ctx context.Context, id string) error
}

// Codex has its own app-server reconcile (steer + persistent queue removal, #21867).
func (c codexCLI) sendThreadQueued(ctx context.Context, id string) error {
	return c.n.sendCodexQueuedNow(ctx, id)
}

// paneQueue is a CLI whose own keys send what waits on its screen. stillQueued says messages the transcript does not
// show wait in the pane; queueSent forgets them.
type paneQueue interface {
	stillQueued(id, pane string) bool
	queueSent(id, pane string)
}

func (claudeCLI) stillQueued(_, _ string) bool { return false }
func (claudeCLI) queueSent(_, _ string)        {}

// sendQueuedNow gives the agent what waits in its queue now (#6088, #14871), with the CLI's own send-now keys named
// by its hint (Claude Code's ctrl+enter / ctrl+x ctrl+s, Antigravity CLI's alt+m). Pressed only while the screen offers
// it: that is the queue right now (the transcript says a message was taken about a second late, and a key pressed then
// would hit a turn that already has it), and an older CLI without it offers nothing.
func (n *Node) sendQueuedNow(ctx context.Context, id string) error {
	a, _ := n.agent(id)
	if q, ok := n.cli(a.Agent).(threadQueue); ok {
		return q.sendThreadQueued(ctx, id)
	}
	return n.sendQueuedNowAt(ctx, id, "")
}

// expected qualifies an automatic in-turn send to just the message this call
// queued. The user's explicit queue action keeps the existing whole-queue mode.
func (n *Node) sendQueuedNowAt(ctx context.Context, id, expected string) error {
	a, hasAgent := n.agent(id)
	queue, ok := n.cli(a.Agent).(paneQueue)
	if hasAgent && (a.Agent == "" || !ok) {
		return refusal("send_now_unsupported", "only Claude Code and Antigravity CLI can send queued messages now", nil)
	}
	pane, err := n.paneFor(ctx, id)
	if err != nil {
		return n.paneless(id, "send_now_unsupported", "its send-now is a key on its own screen, in no pane Persona can press it in", err)
	}
	screen, err := n.readPane(ctx, pane, "visible", 80)
	if err != nil {
		if expected != "" {
			return refusal("send_now_unrecognized", "The native send-now screen could not be read safely.", nil)
		}
		return err
	}
	// A fullscreen Claude Code scrolled up shows older lines, with the queued message and its hint off screen (#4537):
	// back to the end with its own scroll key, which sends nothing, and the hint is read there.
	if jump, ok := nodekit.ScrolledUp(screen); ok && n.sendKeys(ctx, pane, jump...) == nil {
		for deadline := time.Now().Add(sendNowScrollWait); time.Now().Before(deadline); {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(100 * time.Millisecond):
			}
			if s, err := n.readPane(ctx, pane, "visible", 80); err == nil {
				screen = s
				if _, still := nodekit.ScrolledUp(s); !still {
					break
				}
			}
		}
	}
	p := n.transcriptPath(id)
	var beforeSize int64
	var beforeMod time.Time
	hasStat := false
	if p != "" {
		if st, err := os.Stat(p); err == nil {
			hasStat = true
			beforeSize, beforeMod = st.Size(), st.ModTime()
		}
	}
	if expected != "" {
		ansi, err := n.readPaneANSI(ctx, pane, "visible", 80)
		if err != nil {
			return refusal("send_now_unrecognized", "The native input screen could not be read safely.", nil)
		}
		code, input := screenstate.CheckClaude(ansi)
		if code != "" || !input.Box {
			return refusal("send_now_unrecognized", "The native input is not empty or a dialog is open.", nil)
		}
		screen = screenstate.Plain(ansi)
		if !strings.Contains(strings.Join(strings.Fields(screen), ""), strings.Join(strings.Fields(expected), "")) {
			return refusal("send_now_unrecognized", "The expected queued message is not visible.", nil)
		}
		if !hasStat {
			return refusal("send_now_unrecognized", "The queued message cannot be identified safely.", nil)
		}
		st, err := os.Stat(p)
		if err != nil {
			return refusal("send_now_unrecognized", "The queued message cannot be read safely.", nil)
		}
		waiting := n.metaNow(p, st).queue
		if len(waiting) == 0 {
			return refusal("nothing_queued", "The message is no longer queued.", nil)
		}
		if len(waiting) != 1 || waiting[0] != expected {
			return refusal("send_now_other_inputs", "Other inputs are queued; they must not be sent by this message.", nil)
		}
	}
	hint, keys := nodekit.SendNowOffer(screen)
	if expected != "" && keys != nil {
		switch strings.Join(keys, " ") {
		case "ctrl+enter", "ctrl+x ctrl+s":
		default:
			return refusal("send_now_unrecognized", "This native send-now binding has not been verified for automatic delivery.", nil)
		}
	}
	if keys == nil {
		// Something is queued but its hint is not one Persona can press: nothing pressed, and no guess at the keys.
		if hint != "" {
			return refusal("send_now_unrecognized", fmt.Sprintf("the screen offers send-now as %q, keys Persona cannot press", hint), nil)
		}
		if p != "" {
			if st, err := os.Stat(p); err == nil && len(n.metaNow(p, st).queue) > 0 {
				return refusal("send_now_unrecognized", "messages are queued but the screen shows no send-now hint Persona knows", nil)
			}
		}
		if queue.stillQueued(id, pane) {
			return refusal("send_now_unrecognized", "messages are queued but the screen shows no send-now hint Persona knows", nil)
		}
		return refusal("nothing_queued", "nothing is queued for the agent any more", nil)
	}
	if err := n.sendKeys(ctx, pane, keys...); err != nil {
		return err
	}
	for deadline := time.Now().Add(sendNowWait); time.Now().Before(deadline); {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
		s, readErr := n.readPane(ctx, pane, "visible", 80)
		absorbed := expected != "" && claude.QueuedMessageAbsorbed(p, beforeSize, expected)
		if absorbed || (expected == "" && readErr == nil && !nodekit.OffersSendNow(s)) {
			queue.queueSent(id, pane)
			if p != "" {
				n.forgetMeta(p)
				if hasStat {
					transcripttail.GoWatchQueueChanges(&n.firstWait, n.firstPromptParent, p, beforeSize, beforeMod, func() {
						n.forgetMeta(p)
						n.notifySessionsSoon()
					})
				}
			}
			n.notifySessionsSoon()
			return nil
		}
	}
	// the key went in and the queue is still shown: perhaps it was taken, perhaps not (not "none", as a refusal says)
	return &rpc.Error{Code: "send_now_in_doubt", Message: "the queued messages are still shown as queued", Data: json.RawMessage(`{"delivered":"unknown"}`)}
}
