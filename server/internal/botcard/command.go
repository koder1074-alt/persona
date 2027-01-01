package botcard

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/compat"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
)

// The commands every channel has (docs/extensions/channels.md "Message flow" step 3): what each does, who may use it and
// what it answers. A channel says only where its messages go and how it stops a turn, and may draw a list as a card.

// CommandData is what the commands read of the core and start through it. larkhost.Host has the same methods.
type CommandData interface {
	Conversations(ctx context.Context) (list []proto.Session, main string)
	ConversationName(sess proto.Session, main string) string
	Devices(ctx context.Context) []assistantwire.Device
	Device(ctx context.Context, id string) (assistantwire.Device, bool)
	Sessions(ctx context.Context, machine string) ([]proto.Session, error)
	UseHerdrTabName(ctx context.Context) bool
	SessionNamesAs(sess proto.Session, preferTab bool) (primary, secondary string)
	MainChat(ctx context.Context) (main, machine string)
	SessionModelCatalog(context.Context, assistantwire.ChatModelQuery) (assistantwire.ChatModelCatalog, error)
	SwitchSessionModel(context.Context, assistantwire.ChatModelSwitchReq) (assistantwire.ChatModelSwitchResult, error)
	StartAgent(ctx context.Context, machine string, params map[string]any) (proto.Session, error)
	TasksOverview(ctx context.Context) (cards []*Card, fallbacks []string)
}

// ConversationNamer is implemented by data that can resolve a list without per-row direction lookups.
type ConversationNamer interface {
	ConversationNames(sessions []proto.Session, main string) map[string]string
}

// DisplayNames overlays canonical direction names on ordinary conversation labels.
func DisplayNames(directions map[string]string, sessions []proto.Session, ordinary func(proto.Session) string) map[string]string {
	names := make(map[string]string, len(sessions))
	for _, sess := range sessions {
		names[sess.SessionID] = cmp.Or(directions[sess.SessionID], ordinary(sess))
	}
	return names
}

// ConversationNames resolves every listed conversation's display name in one batch when supported.
func ConversationNames(data CommandData, list []proto.Session, main string) map[string]string {
	if namer, ok := data.(ConversationNamer); ok {
		return namer.ConversationNames(list, main)
	}
	return DisplayNames(nil, list, func(sess proto.Session) string { return data.ConversationName(sess, main) })
}

// CommandHost is one message's channel: where the message goes, what waits there and how the answer is shown.
type CommandHost interface {
	// Target is where the message would go now. The target's kind is set even when it cannot be resolved.
	Target(ctx context.Context) (assistantwire.ChatTarget, assistantwire.ChatResolved, error)
	// Route has the next messages go to t: those of the message's thread when it is in one, else the channel's.
	Route(ctx context.Context, t assistantwire.ChatTarget) error
	// InThread: the message is in a thread of its own conversation, which /new starts over.
	InThread() bool
	// Draw answers a command with the channel's own card; false: it has none, and the text goes to Reply.
	Draw(ctx context.Context, cmd, rest string) bool
	Reply(ctx context.Context, text string)
	// Follow has the turn r waits for answered as the message's own, through the runs every message is answered by. The
	// host says which message r answers.
	Follow(ctx context.Context, r *channel.Run)
	// Once is called before something a repeated delivery of the message must not do again.
	Once(ctx context.Context) error
	Waiting() channel.Waiting
	// TurnPending: a message the channel sent there has not been seen working, or seen to end a turn, since. The
	// conversation may still be read as quiet, and a /stop right after the message is exactly the case it is sent for.
	TurnPending(machine, session string) bool
	// Stop interrupts the turn, clears what the channel shows of it, and says how that went ("": nothing to say).
	Stop(ctx context.Context, rt assistantwire.ChatResolved) (message string, err error)
}

// ErrCommandAborted: the message is to be taken again, or is no longer the channel's. Nothing is answered.
var ErrCommandAborted = errors.New("the command was not run")

// ErrTargetGone: there is no such conversation any more, so nothing runs in it.
var ErrTargetGone = errors.New("the conversation is gone")

// How many rows a list shows; a number picks one of them.
const (
	conversationsShown = 8
	agentsShown        = 10
	modelListMost      = 16000 // bytes
)

// RunCommand runs the command text starts with. Not handled, the message goes on with rest: text as it is for a command
// no channel has (it may be the conversation's own, like /compact), without the command for "/new <message>".
func RunCommand(ctx context.Context, l i18n.Lang, f assistantwire.FeishuFeatures, data CommandData, h CommandHost, messageID, text string) (handled bool, rest string, err error) {
	name, rest, ok := ParseCommand(text)
	if !ok {
		return false, text, nil
	}
	c := command{l: l, f: f, data: data, h: h}
	switch cmd := compat.LegacyBotCommand(name); cmd {
	case "/help", "/帮助": // i18n-ignore: command alias typed by the user
		if !h.Draw(ctx, "/help", "") {
			h.Reply(ctx, c.help())
		}
	case "/main", "/persona", "/主对话": // i18n-ignore: command alias typed by the user
		if !f.Main {
			c.say(ctx, "main_off")
		} else if err = h.Route(ctx, assistantwire.ChatTarget{Kind: assistantwire.ChatMain}); err == nil {
			c.say(ctx, "now_to_main")
		}
	case "/new", "/新对话": // i18n-ignore: command alias typed by the user
		if !f.Main {
			c.say(ctx, "main_off")
			break
		}
		if err = h.Route(ctx, assistantwire.ChatTarget{Kind: assistantwire.ChatPersona}); err != nil {
			break
		}
		if rest != "" {
			return false, rest, nil // "/new help me…": the rest starts it
		}
		if h.InThread() {
			h.Reply(ctx, i18n.T(l, "assistant-channels_plugin.thread_next_is_new"))
		} else {
			c.say(ctx, "next_is_new")
		}
	case "/list", "/对话": // i18n-ignore: command alias typed by the user
		if !f.Main {
			c.say(ctx, "main_off")
		} else if !h.Draw(ctx, "/list", "") {
			err = c.list(ctx, rest)
		}
	case "/agents", "/agent":
		if !f.Agents {
			c.say(ctx, "agents_off")
		} else if !h.Draw(ctx, "/agents", rest) {
			err = c.agents(ctx, rest)
		}
	case "/start", "/开工": // i18n-ignore: command alias typed by the user
		if !f.Agents {
			c.say(ctx, "agents_off")
		} else if !h.Draw(ctx, "/start", rest) {
			err = c.start(ctx, rest)
		}
	case "/stop", "/停止", "/停": // i18n-ignore: command aliases typed by the user
		err = c.stop(ctx)
	case "/status", "/状态": // i18n-ignore: command alias typed by the user
		err = c.status(ctx)
	case "/tasks", "/进展", "/总览": // i18n-ignore: command aliases typed by the user; the catalogs describe them in /help
		if !h.Draw(ctx, "/tasks", "") {
			_, texts := data.TasksOverview(ctx)
			h.Reply(ctx, strings.Join(texts, "\n\n"))
		}
	case "/modellist", "/modelchange":
		err = c.models(ctx, cmd == "/modelchange", rest, messageID)
	default:
		return false, text, nil
	}
	return true, "", err
}

type command struct {
	l    i18n.Lang
	f    assistantwire.FeishuFeatures
	data CommandData
	h    CommandHost
}

func (c command) text(key string, args ...i18n.Args) string {
	return i18n.T(c.l, "assistant-feishu_cards."+key, args...)
}

func (c command) say(ctx context.Context, key string, args ...i18n.Args) {
	c.h.Reply(ctx, c.text(key, args...))
}

func (c command) help() string {
	lines := []string{i18n.T(c.l, "assistant-channels_plugin.help"), "/list " + i18n.T(c.l, "assistant-channels_plugin.help_list")}
	if c.f.Agents {
		lines = append(lines, "/agents "+i18n.T(c.l, "assistant-channels_plugin.help_agents"), "/start "+i18n.T(c.l, "assistant-channels_plugin.help_start"))
	}
	lines = append(lines, "/tasks "+i18n.T(c.l, "assistant-channels_plugin.help_tasks"), "/modellist "+i18n.T(c.l, "assistant-channels_plugin.help_models"))
	return strings.Join(lines, "\n")
}

// allowed is where the message goes when the channel may act there; ok is false when that was answered already.
func (c command) allowed(ctx context.Context) (t assistantwire.ChatTarget, rt assistantwire.ChatResolved, resolveErr error, ok bool) {
	t, rt, resolveErr = c.h.Target(ctx)
	if errors.Is(resolveErr, ErrCommandAborted) {
		return t, rt, resolveErr, false
	}
	if err := BotAllowed(c.l, c.f.Main, c.f.Agents, t.Agent()); err != nil {
		c.h.Reply(ctx, err.Error())
		return t, rt, nil, false
	}
	return t, rt, resolveErr, true
}

// stop interrupts the conversation's current turn, independently of any progress message.
func (c command) stop(ctx context.Context) error {
	_, rt, err, ok := c.allowed(ctx)
	switch {
	case !ok:
		return err
	case errors.Is(err, ErrTargetGone), err == nil && (rt.IsNew || turnOver(rt.Session) && !c.h.TurnPending(rt.Machine, rt.Session.SessionID)):
		c.say(ctx, "nothing_running")
		return nil
	case err != nil:
		c.say(ctx, "not_stopped", i18n.Args{"error": err.Error()})
		return err
	}
	if err := c.h.Once(ctx); err != nil {
		return err
	}
	message, err := c.h.Stop(ctx, rt)
	if message != "" {
		c.h.Reply(ctx, message)
	}
	return err
}

// turnOver says whether the conversation's last turn ended (its result unseen or already seen) and nothing is being
// opened: no turn to stop. An interrupt there would only press Escape into an idle agent's terminal (the node's
// session.interrupt sends that key, node/node.go) and the owner would be told a turn was stopped that had already
// finished. A state that cannot be told is not over: the owner asked to stop, so it is tried.
func turnOver(s proto.Session) bool {
	return !s.Starting && (s.State == proto.StateUnread || s.State == proto.StateIdle)
}

func (c command) status(ctx context.Context) error {
	_, rt, err, ok := c.allowed(ctx)
	if !ok {
		return err
	}
	if c.h.Draw(ctx, "/status", "") {
		return nil
	}
	where := rt.Label
	switch {
	case err != nil:
		where = i18n.T(c.l, "assistant-feishu.not_found")
	case rt.Main:
		where = i18n.T(c.l, "assistant-channels_plugin.main_chat")
	case rt.IsNew:
		where = i18n.T(c.l, "assistant-channels_plugin.next_new_chat")
	}
	text := i18n.T(c.l, "assistant-channels_plugin.status_to", i18n.Args{"target": where})
	w := c.h.Waiting()
	if w.Answers > 0 {
		text += i18n.T(c.l, "assistant-channels_plugin.status_answers", i18n.Args{"count": w.Answers})
	}
	if w.Asks > 0 {
		text += i18n.T(c.l, "assistant-channels_plugin.status_asks", i18n.Args{"count": w.Asks})
	}
	c.h.Reply(ctx, text)
	return nil
}

// RecentConversations are the Persona conversations, the latest first, and which is the main one.
func RecentConversations(ctx context.Context, data CommandData) (list []proto.Session, main string) {
	list, main = data.Conversations(ctx)
	list = slices.Clone(list)
	slices.SortStableFunc(list, func(a, b proto.Session) int { return b.UpdatedAt.Compare(a.UpdatedAt) })
	return list, main
}

// RecentAgents are the agents worth talking to that query names ("": all): needing the owner, working, finished unseen,
// then the ones idle lately. A session's MachineID is its computer's id in Devices.
func RecentAgents(ctx context.Context, data CommandData, query string) (list []proto.Session, machines map[string]string) {
	machines = map[string]string{}
	for _, d := range data.Devices(ctx) {
		machines[d.ID] = d.Name
		sessions, _ := data.Sessions(ctx, d.ID) // a computer that does not answer has none to show
		for _, sess := range sessions {
			if CommandAgentListed(sess, d.Name, query) {
				sess.MachineID = d.ID
				list = append(list, sess)
			}
		}
	}
	slices.SortStableFunc(list, func(a, b proto.Session) int {
		switch {
		case CommandAgentBefore(a, b):
			return -1
		case CommandAgentBefore(b, a):
			return 1
		}
		return 0
	})
	return list, machines
}

// OnlineDevices are the computers an agent can be started on now.
func OnlineDevices(ctx context.Context, data CommandData) []assistantwire.Device {
	return slices.DeleteFunc(slices.Clone(data.Devices(ctx)), func(d assistantwire.Device) bool { return !d.Online })
}

func listName(s string) string { return textfmt.Clip(oneLine(s), 60) }

// numbered is the row of the first most of list that words, a number, picks.
func numbered(list []proto.Session, most int, words string) (proto.Session, bool) {
	n, err := strconv.Atoi(words)
	if err != nil || n < 1 || n > min(len(list), most) {
		return proto.Session{}, false
	}
	return list[n-1], true
}

func (c command) talkTo(ctx context.Context, kind string, sess proto.Session, name string) error {
	if err := c.h.Route(ctx, assistantwire.ChatTarget{Kind: kind, MachineID: sess.MachineID, SessionID: sess.SessionID}); err != nil {
		return err
	}
	c.h.Reply(ctx, i18n.T(c.l, "assistant-channels_plugin.list_switched", i18n.Args{"name": name}))
	return nil
}

func (c command) list(ctx context.Context, rest string) error {
	list, main := RecentConversations(ctx, c.data)
	names := ConversationNames(c.data, list, main)
	if sess, ok := numbered(list, conversationsShown, rest); ok {
		return c.talkTo(ctx, assistantwire.ChatPersona, sess, listName(names[sess.SessionID]))
	}
	if len(list) == 0 {
		c.say(ctx, "no_chats")
		return nil
	}
	lines := []string{c.text("recent_chats")}
	for i, sess := range list[:min(len(list), conversationsShown)] {
		line := fmt.Sprintf("%d. %s", i+1, listName(names[sess.SessionID]))
		if !sess.UpdatedAt.IsZero() {
			line += " · " + CommandAgo(c.l, sess.UpdatedAt)
		}
		lines = append(lines, line)
	}
	c.h.Reply(ctx, strings.Join(append(lines, i18n.T(c.l, "assistant-channels_plugin.list_hint")), "\n"))
	return nil
}

// agents lists the agents rest names, each with its number in the whole list: "/agents <number>" picks from that, so any
// row a filter can show has one.
func (c command) agents(ctx context.Context, rest string) error {
	list, machines := RecentAgents(ctx, c.data, "")
	preferTab := c.data.UseHerdrTabName(ctx)
	name := func(sess proto.Session) string {
		primary, _ := c.data.SessionNamesAs(sess, preferTab)
		return listName(primary) + " · " + listName(machines[sess.MachineID])
	}
	if sess, ok := numbered(list, len(list), rest); ok {
		return c.talkTo(ctx, assistantwire.ChatAgent, sess, name(sess))
	}
	lines, more := []string{c.text("agents_title")}, 0
	for i, sess := range list {
		if !CommandAgentListed(sess, machines[sess.MachineID], rest) {
			continue
		}
		if len(lines) > agentsShown { // the title and the rows
			more++
			continue
		}
		line := fmt.Sprintf("%d. %s", i+1, name(sess))
		if st, ok := agentStateTags[sess.State]; ok {
			line += " · " + i18n.T(c.l, st.key)
		}
		lines = append(lines, line)
	}
	if len(lines) == 1 {
		c.say(ctx, "no_agents")
		return nil
	}
	if more > 0 {
		lines = append(lines, c.text("more_agents", i18n.Args{"count": more}))
	}
	c.h.Reply(ctx, strings.Join(append(lines, i18n.T(c.l, "assistant-channels_plugin.agents_hint")), "\n"))
	return nil
}

func (c command) start(ctx context.Context, rest string) error {
	online := OnlineDevices(ctx, c.data)
	if len(online) == 0 {
		c.say(ctx, "no_machines")
		return nil
	}
	device, prompt := c.startOn(ctx, online, rest)
	if prompt == "" {
		lines := []string{i18n.T(c.l, "assistant-channels_plugin.start_usage")}
		for _, d := range online {
			lines = append(lines, "- "+d.Name)
		}
		c.h.Reply(ctx, strings.Join(lines, "\n"))
		return nil
	}
	if err := c.h.Once(ctx); err != nil {
		return err
	}
	sess, err := c.data.StartAgent(ctx, device.ID, map[string]any{"prompt": prompt})
	if err != nil {
		c.say(ctx, "cannot_start", i18n.Args{"error": textfmt.Clip(oneLine(err.Error()), 200)})
		return nil
	}
	t := assistantwire.ChatTarget{Kind: assistantwire.ChatAgent, MachineID: device.ID, SessionID: sess.SessionID}
	label, _ := c.data.SessionNamesAs(sess, c.data.UseHerdrTabName(ctx))
	FollowStart(ctx, c.h, t, label+" · "+device.Name)
	if err := c.h.Route(ctx, t); err != nil {
		return err
	}
	c.h.Reply(ctx, strings.ReplaceAll(c.text("started_body", i18n.Args{"machine": device.Name, "dir": sess.Cwd}), "**", ""))
	return nil
}

// FollowStart has h's message answered with the first turn of the agent t, just started with instructions.
func FollowStart(ctx context.Context, h CommandHost, t assistantwire.ChatTarget, label string) {
	h.Follow(ctx, &channel.Run{MachineID: t.MachineID, SessionID: t.SessionID, TargetKind: t.Kind, Label: label, Head: true, Started: time.Now().UTC()})
}

// startOn is the computer and the instructions of "/start [computer] <what to do>": the one named first, else the main
// conversation's, else any.
func (c command) startOn(ctx context.Context, online []assistantwire.Device, rest string) (assistantwire.Device, string) {
	for _, d := range online {
		for _, name := range []string{d.ID, d.Name} {
			if name == "" || len(rest) < len(name) || !strings.EqualFold(rest[:len(name)], name) {
				continue
			}
			if prompt := strings.TrimSpace(rest[len(name):]); prompt == "" || prompt != rest[len(name):] {
				return d, prompt
			}
		}
	}
	_, machine := c.data.MainChat(ctx)
	if d, ok := c.data.Device(ctx, machine); ok && d.Online {
		return d, rest
	}
	return online[0], rest
}

func (c command) models(ctx context.Context, change bool, model, messageID string) error {
	if !c.f.Main {
		c.say(ctx, "main_off")
		return nil
	}
	t, rt, err := c.h.Target(ctx)
	switch {
	case errors.Is(err, ErrCommandAborted):
		return err
	case err != nil || t.Agent():
		c.say(ctx, "model_unavailable")
		return nil
	case rt.IsNew:
		c.say(ctx, "model_new")
		return nil
	case change && model == "":
		c.say(ctx, "model_change_usage")
		return nil
	}
	t.MachineID, t.SessionID = rt.Machine, rt.Session.SessionID
	ctx = i18n.With(ctx, c.l)
	cat, err := c.data.SessionModelCatalog(ctx, assistantwire.ChatModelQuery{IncludeListed: true, Target: t, Lang: string(c.l), Candidate: model})
	if err != nil {
		c.say(ctx, "model_error", i18n.Args{"error": i18n.Localize(err, c.l)})
		return nil
	}
	if !change {
		c.h.Reply(ctx, c.modelList(cat))
		return nil
	}
	if !cat.CandidateListed {
		c.say(ctx, "model_change_unknown", i18n.Args{"model": model})
		return nil
	}
	res, err := c.data.SwitchSessionModel(ctx, assistantwire.ChatModelSwitchReq{Target: t, MessageID: assistantwire.ChatMessageID(messageID),
		ListedLauncher: cat.Launcher, Patch: assistantwire.ChatModelPatch{Model: model}})
	if err != nil {
		c.say(ctx, "model_error", i18n.Args{"error": i18n.Localize(err, c.l)})
		return nil
	}
	switch res.Outcome {
	case assistantwire.ChatSwitched:
		c.say(ctx, "model_change_done", i18n.Args{"model": model})
	case assistantwire.ChatQueued:
		c.say(ctx, "model_queued")
	case assistantwire.ChatSwitching:
		c.say(ctx, "model_switching")
	default:
		text := i18n.T(c.l, textfmt.FirstNonEmpty(res.ReasonKey, "assistant-feishu_cards.model_refused"))
		for _, alt := range res.Alternatives {
			text += "\n• " + strings.TrimSpace(alt.Runtime+" "+alt.Model+" "+alt.Effort)
		}
		c.h.Reply(ctx, text)
	}
	return nil
}

func (c command) modelList(cat assistantwire.ChatModelCatalog) string {
	var b strings.Builder
	b.WriteString(c.text("model_list_title") + "\n" + c.text("model_list_launcher", i18n.Args{"launcher": cat.Launcher}))
	if cat.Current.Model != "" {
		b.WriteString("\n" + c.text("model_list_current", i18n.Args{"model": cat.Current.Model}))
	}
	if len(cat.Listed.Models) == 0 {
		b.WriteString("\n" + c.text("model_list_empty"))
	}
	for _, m := range cat.Listed.Models {
		if m.ID == "" {
			continue
		}
		line := "\n• " + m.ID
		if b.Len()+len(line) > modelListMost {
			b.WriteString("\n" + c.text("model_list_truncated"))
			break
		}
		b.WriteString(line)
	}
	b.WriteString("\n" + c.text("model_list_hint"))
	return b.String()
}
