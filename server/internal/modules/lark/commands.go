package lark

import (
	"context"
	"fmt"
	"strings"
	"unicode"

	"github.com/nwverse/persona/server/internal/botcard"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// --- commands (docs/extensions/bots.md "Commands"): which conversation or agent messages go to, the lists to pick one from,
// starting an agent, stopping a turn ---

func botHelp(l i18n.Lang, f FeishuFeatures) string       { return botcard.CommandHelp(l, f) }
func parseBotCommand(text string) (string, string, bool) { return botcard.ParseCommand(text) }
func newTaskWords(rest string) (string, bool)            { return botcard.NewTaskWords(rest) }

// botCommand runs a /command. Not handled, the message goes on with the text returned: as it is for a command it does
// not know (it may be the agent's own, like /compact), without the command for "/new <message>". root and parent are
// the message's thread root and the message it replies to: the commands that act on a conversation follow the target
// the thread binds, like a normal message does. What each command does is botcard.RunCommand's; the bot draws its cards
// (botMessage) and adds the commands only it has.
func (s core) botCommand(ctx context.Context, f FeishuFeatures, messageID, text, root, parent string) (bool, string) {
	l := s.botLang(ctx)
	cmd, rest, ok := parseBotCommand(text)
	if !ok {
		return false, text
	}
	if words, task := newTaskWords(rest); task && f.Main && (cmd == "/new" || cmd == "/新对话") { // i18n-ignore: command alias typed by the user
		if words != "" {
			return false, words
		}
		s.setBotCurrent(botTarget{Kind: targetPersona, Task: true})
		s.botNote(ctx, messageID, i18n.T(l, "assistant-feishu_cards.new_task_needs_text"))
		return true, ""
	}
	m := &botMessage{s: s, f: f, id: messageID, target: s.botTargetFor(root, parent)}
	handled, left, err := botcard.RunCommand(ctx, l, f, s.h.Host, m, messageID, text)
	if err != nil {
		s.logf("bots: %s: %v", cmd, err)
	}
	if handled || left != text {
		return handled, left
	}
	switch cmd {
	case "/decisions", "/decision", "/拍板", "/待拍板": // i18n-ignore: command aliases typed by the user; the catalogs describe them in /help
		m.post(ctx, s.h.DecisionGroupsCards)
		return true, ""
	}
	if s.workbenchCommand(ctx, f, cmd) { // /home, /today, /inbox with the workbench on (workbench.go)
		return true, ""
	}
	// A command the bot does not know goes on as it is (an agent's own, like /compact). A bare one a letter off
	// one of the bot's (/stpo for /stop) sent to a Persona conversation would sit in line behind the turn it
	// meant to stop and be answered: the owner is asked instead. Words after it (/news what is in the news today) make it a
	// message; an agent's may be the project's own (/lint), so it goes. A doubled slash (//stpo) sends the text
	// itself, one slash off, but only before a bot command or a slip of one and outside an agent: other text that
	// starts with // (a "// TODO" note, "//example.com/x") goes as written.
	toAgent := m.target.Agent()
	if word, ok := strings.CutPrefix(cmd, "/"); ok && strings.HasPrefix(word, "/") {
		if literal, ok := strings.CutPrefix(strings.TrimLeftFunc(text, unicode.IsSpace), "/"); ok && !toAgent && (botcard.IsCommandName(word) || botCommandTypo(word) != "") {
			return false, literal
		}
		return false, text
	}
	if want := botCommandTypo(cmd); want != "" && rest == "" && !toAgent {
		s.botNote(ctx, messageID, i18n.T(l, "assistant-feishu_cards.command_typo", i18n.Args{"got": cmd, "want": want}))
		return true, ""
	}
	return false, text
}

// botMessage is the owner's message in the bot's chat as the shared commands see it (botcard.CommandHost).
type botMessage struct {
	s      core
	f      FeishuFeatures
	id     string
	target botTarget
	rt     resolvedTarget // Target's answer, for the /status card
	err    error
}

func (m *botMessage) Target(ctx context.Context) (botTarget, resolvedTarget, error) {
	if m.rt, m.err = m.s.resolveBotTarget(ctx, m.target); m.err != nil {
		return m.target, m.rt, fmt.Errorf("%w: %w", botcard.ErrTargetGone, m.err)
	}
	return m.target, m.rt, nil
}

func (m *botMessage) Route(_ context.Context, t botTarget) error {
	m.s.setBotCurrent(t)
	return nil
}

func (m *botMessage) Follow(_ context.Context, r *channel.Run) {
	r.ID, r.Channel, r.ReplyTo = "fb_"+m.id, channel.Feishu, m.id
	m.s.h.StartChannelRun(r)
}

func (m *botMessage) InThread() bool                         { return false }
func (m *botMessage) Reply(ctx context.Context, text string) { m.s.botNote(ctx, m.id, text) }
func (m *botMessage) Once(context.Context) error             { return nil } // message.go takes a message once
func (m *botMessage) Waiting() channel.Waiting               { return channel.Waiting{Answers: m.s.h.FeishuRuns()} }

func (m *botMessage) TurnPending(machine, session string) bool {
	return m.s.h.TurnPending(machine, session)
}

func (m *botMessage) Stop(ctx context.Context, rt resolvedTarget) (string, error) {
	_, message := m.s.h.InterruptConversation(ctx, rt)
	return message, nil
}

// Draw answers with the bot's cards. A list card carries its own rich text for when Feishu refuses the card.
func (m *botMessage) Draw(ctx context.Context, cmd, rest string) bool {
	card := func(c *botcard.Card, fallback string) {
		m.post(ctx, func(context.Context) ([]*botcard.Card, []string) { return []*botcard.Card{c}, []string{fallback} })
	}
	switch cmd {
	case "/help":
		l := m.s.botLang(ctx)
		title := i18n.T(l, "assistant-feishu_cards.help_title")
		card(botcard.NewCard(title, botcard.Blue, title).Markdown(botHelp(l, m.f)), "")
	case "/list":
		card(m.s.conversationsCard(ctx))
	case "/agents":
		card(m.s.agentsCard(ctx, rest))
	case "/start":
		card(m.s.startAgentCard(ctx, rest), "")
	case "/status":
		card(m.s.statusCard(ctx, m.target, m.rt, m.err))
	case "/tasks":
		if !m.f.Board || !m.s.standingBoardCommand(ctx) {
			m.post(ctx, m.s.h.TasksOverview)
		}
	default:
		return false
	}
	return true
}

func (m *botMessage) post(ctx context.Context, cards func(context.Context) ([]*botcard.Card, []string)) {
	list, fallbacks := cards(ctx)
	for i, c := range list {
		if _, err := m.s.botPost(ctx, m.id, c, fallbacks[i]); err != nil {
			m.s.logf("bots: command reply: %v", err)
		}
	}
}

// statusCard is /status plus the same content as plain text (the fallback when Feishu refuses the card): the
// target's work state (offline / unknown never reads as idle), last activity, goal and pending questions. With the
// fleet online both sources are local; the web button is built once and is nil without a public_url.
func (s core) statusCard(ctx context.Context, t botTarget, rt resolvedTarget, err error) (*botcard.Card, string) {
	l := s.botLang(ctx)
	card := botcard.NewCard("", "", i18n.T(l, "assistant-feishu_cards.status_title"))
	label := i18n.T(l, "assistant-feishu.not_found")
	switch {
	case err == nil && t.Kind == targetPersona && rt.IsNew:
		label = i18n.T(l, "assistant-feishu.new_chat_next")
	case err == nil:
		label = rt.Label
	}
	var head, fb strings.Builder
	to := i18n.T(l, "assistant-feishu_cards.status_to", i18n.Args{"target": botcard.EscapeMarkdown(label)})
	head.WriteString(to)
	fb.WriteString(fallbackText.Replace(i18n.T(l, "assistant-feishu_cards.status_to", i18n.Args{"target": label}))) // ends its own line
	if rt.Secondary != "" {
		head.WriteString(botcard.EscapeMarkdown(rt.Secondary) + "\n")
		fb.WriteString(fallbackText.Replace(rt.Secondary) + "\n")
	}
	if running := s.h.FeishuRuns(); running > 0 {
		waiting := i18n.T(l, "assistant-feishu_cards.status_waiting", i18n.Args{"count": running})
		head.WriteString(waiting)
		fb.WriteString(fallbackText.Replace(waiting))
	}
	card.Markdown(strings.TrimSpace(head.String()))
	if err != nil || rt.IsNew || rt.Session.SessionID == "" {
		return card, strings.TrimSpace(fb.String())
	}

	sess := rt.Session
	if list, err := s.h.Sessions(ctx, rt.Machine); err == nil {
		for _, x := range list {
			if x.SessionID == sess.SessionID {
				sess = x
				break
			}
		}
	}
	stateKey, color := "assistant-feishu_cards.status_state_offline", botcard.Neutral // offline, unknown or unset: never an idle machine
	switch sess.State {
	case proto.StateNeedsYou:
		stateKey, color = "assistant-feishu_cards.status_state_waiting", botcard.Orange
	case proto.StateWorking:
		stateKey, color = "assistant-feishu_cards.status_state_working", botcard.Blue
	case proto.StateUnread, proto.StateIdle:
		stateKey = "assistant-feishu_cards.status_state_idle"
	}
	state := i18n.T(l, stateKey)
	line := botcard.InlineTag(state, color)
	fmt.Fprintf(&fb, "%s\n", fallbackText.Replace(state))
	if sess.LastText != "" {
		last := clip(oneLine(sess.LastText), 90)
		line += "\n" + botcard.EscapeMarkdown(last)
		fb.WriteString(fallbackText.Replace(last) + "\n")
	}
	if g := sess.Goal; g != nil && g.Objective != "" && (g.Status == "" || g.Status == proto.GoalActive) {
		goal := i18n.T(l, "assistant-feishu_cards.status_goal", i18n.Args{"objective": botcard.EscapeMarkdown(clip(oneLine(g.Objective), 90))})
		line += "\n" + goal
		fb.WriteString(fallbackText.Replace(goal) + "\n")
	}
	card.Markdown(line)

	var pending []proto.Interaction
	for _, ix := range s.h.VisiblePending() {
		if ix.MachineID == rt.Machine && ix.SessionID == sess.SessionID && s.h.PendingQuestion(ix) != "" {
			pending = append(pending, ix)
		}
	}
	pendingTitle := i18n.T(l, "assistant-feishu_cards.status_pending")
	card.Markdown(pendingTitle)
	fb.WriteString(fallbackText.Replace(pendingTitle) + "\n")
	if len(pending) == 0 {
		none := i18n.T(l, "assistant-feishu_cards.status_no_pending")
		card.Markdown(none)
		fb.WriteString(none + "\n")
		return card, strings.TrimSpace(fb.String())
	}
	open := s.openButton(ctx, rt.Machine, sess.SessionID) // every row is the same conversation: one link under them
	shown := pending
	if len(pending) > statusPendingMax {
		shown = pending[:statusPendingMax]
	}
	for _, ix := range shown {
		q := clip(s.h.PendingQuestion(ix), 120)
		kind := ""
		if key := ixKindTags[ix.Kind]; key != "" {
			kind = i18n.T(l, key)
		}
		md := "**" + botcard.EscapeMarkdown(q) + "**"
		if kind != "" {
			md = botcard.InlineTag(kind, botcard.Orange) + " " + md
		}
		card.Markdown(md)
		fmt.Fprintf(&fb, "- %s\n", strings.TrimSpace(kind+" "+fallbackText.Replace(q)))
	}
	card.AppendToLinks(open)
	if more := len(pending) - len(shown); more > 0 {
		key := "assistant-feishu_cards.status_more_pending"
		if open == nil { // no web app to send the reader to: just count them
			key = "assistant-feishu_cards.status_more_pending_no_web"
		}
		note := i18n.T(l, key, i18n.Args{"count": more})
		card.Note(note)
		fb.WriteString(note + "\n")
	}
	return card, strings.TrimSpace(fb.String())
}

func botCommandTypo(cmd string) string { return botcard.CommandTypo(cmd) }
func slipOf(got, want string) bool     { return botcard.CommandSlipOf(got, want) }

// botListNameMost bounds a conversation / agent / device name in a list card: the title is often a whole command
// line and the switch button carries the name again, so an unclipped name could make Feishu refuse the whole card.
const botListNameMost = 60

var fallbackText = strings.NewReplacer("`", "", "*", "", "_", "", "[", "", "]", "", "~", "", "\\", "") // strips Markdown metacharacters for the post fallback

// conversationsCard lists recent Persona conversations with a button to switch to each. It also returns the same
// list as plain text: the card goes with it as fallback, so a refused card still shows every conversation.
func (s core) conversationsCard(ctx context.Context) (*botcard.Card, string) {
	list, main := botcard.RecentConversations(ctx, s.h)
	names := botcard.ConversationNames(s.h.Host, list, main)
	st, _ := s.feishuStatusKept(ctx)
	web := strings.TrimRight(st.PublicURL, "/")
	return botcard.CommandConversations(s.botLang(ctx), list, main,
		func(sess proto.Session) string { return names[sess.SessionID] },
		func(sess proto.Session) botcard.Button {
			return s.h.OpenLinkButton(ctx, s.h.SessionLink(web, sess.MachineID, sess.SessionID, sess.Assistant))
		})
}

// agentsCard lists the agents worth talking to: needing you, working, finished unseen, then the ones idle lately.
// It also returns the same list as plain text, used as the card's fallback when Feishu refuses the card.
func (s core) agentsCard(ctx context.Context, query string) (*botcard.Card, string) {
	list, machines := botcard.RecentAgents(ctx, s.h, query)
	l := s.botLang(ctx)
	title := i18n.T(l, "assistant-feishu_cards.agents_title")
	c := botcard.NewCard(title, botcard.Blue, i18n.T(l, "assistant-feishu_cards.agents_summary"))
	startNew := botcard.Btn(i18n.T(l, "assistant-feishu_cards.start_new"), botcard.Primary, map[string]any{"a": "start_form"})
	if len(list) == 0 {
		empty := i18n.T(l, "assistant-feishu_cards.no_agents")
		return c.Markdown(empty).Buttons(startNew), title + "\n\n" + empty
	}
	var b strings.Builder
	b.WriteString(title + "\n")
	preferTab := s.h.UseHerdrTabName(ctx)
	for i, sess := range list {
		if i == 10 {
			more := i18n.T(l, "assistant-feishu_cards.more_agents", i18n.Args{"count": len(list) - 10})
			c.Note(more)
			b.WriteString(more + "\n")
			break
		}
		primary, secondary := s.h.SessionNamesAs(sess, preferTab)
		label := clip(oneLine(primary), botListNameMost)
		name := clip(oneLine(machines[sess.MachineID]), botListNameMost)
		// The row is pressed whole: the chat's messages go to that agent from then on.
		c.Row(map[string]any{"a": "switch", "k": targetAgent, "m": sess.MachineID, "s": sess.SessionID, "t": label + " · " + name},
			agentRowMarkdown(l, label, secondary, name, sess, 90))
		fmt.Fprintf(&b, "- %s · %s · %s\n", fallbackText.Replace(label), fallbackText.Replace(name), i18n.T(l, "assistant-feishu_cards.state_"+sess.State))
	}
	return c.Buttons(startNew), strings.TrimSpace(b.String())
}

// startAgentCard is a form to start a coding agent on a machine.
func (s core) startAgentCard(ctx context.Context, prompt string) *botcard.Card {
	var opts []botcard.Option
	for _, d := range botcard.OnlineDevices(ctx, s.h) {
		opts = append(opts, botcard.Option{Label: d.Name, Value: d.ID})
	}
	var mode any
	if s.workbenchActive() {
		mode = wbModeSelect(s.botLang(ctx))
	}
	return botcard.CommandStartAgent(s.botLang(ctx), opts, prompt, mode)
}

func agentRowMarkdown(l i18n.Lang, label, secondary, machine string, sess proto.Session, last int) string {
	return botcard.CommandAgentRowMarkdown(l, label, secondary, machine, sess, last)
}
func wbModeSelect(l i18n.Lang) map[string]any {
	return botcard.CommandPermissionSelect(func(key string) string { return wbT(l, key) })
}

// statusPendingMax bounds a /status card's pending rows so a long queue cannot get the card refused.
const statusPendingMax = 5
