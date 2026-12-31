package transcript

import (
	"bufio"
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"os"
	"strings"

	"github.com/nwverse/persona/server/internal/lazyre"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// QueuedMessageAbsorbed reports whether Claude recorded that a queued message was absorbed mid-turn after offset.
func QueuedMessageAbsorbed(path string, offset int64, text string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if _, err := f.Seek(offset, 0); err != nil {
		return false
	}
	s := bufio.NewScanner(f)
	s.Buffer(make([]byte, 4096), 1<<20)
	for s.Scan() {
		var event struct{ Type, Operation, Reason, Content string }
		if json.Unmarshal(s.Bytes(), &event) == nil && event.Type == "queue-operation" && event.Operation == "remove" && event.Reason == "absorbed_mid_turn" && event.Content == text {
			return true
		}
	}
	return false
}

// queuedNoticePrefix starts a system notice Claude Code queues like input (a cross-session message it held and then
// released): something it wrote, not the user.
const queuedNoticePrefix = "[Cross-session delivery notice]"

// queuedInput is an entry of the queue Claude Code keeps while it works; a system notice stays in the order (a dequeue
// takes the first entry, whoever wrote it) but is not shown.
type queuedInput struct {
	text   string
	notice bool
	// internal is structured Persona delivery provenance. It keeps the entry in the real queue for
	// dequeue order but out of Session.Queued; no visible wording is matched here.
	internal bool
}

func (m *Meta) applyQueue(op, content string) {
	// Queued text keeps the <pasted_content> wrapper of long / voice input; show what the user wrote.
	content = strings.TrimSpace(dropTagged(pastedRe, "pasted_content", content))
	notice := strings.HasPrefix(content, queuedNoticePrefix)
	internal := false
	if source := prompts.StructuredItemSource(proto.Item{Role: "user", Kind: proto.KindText, Text: content}); source != nil && source.Kind == proto.SourceSupervision {
		internal = true
	}
	if words, shown, ok := m.orcaQueued(content); ok {
		content, notice = words, !shown
	} else if from, body, ok := CrossSession(content); ok {
		if from == PersonaPeer {
			if sender, _, relayed := prompts.PeerRelayBody(body); relayed && sender != "" {
				from = sender // someone else's words Persona relayed, under their name (peerItem, #25790)
			}
			body = personaWords(body) // the words without Persona's head, as the chat shows them (peerItem)
		}
		content = queuedFrom(from, body)
	}
	removeOne := func() bool {
		for i, q := range m.queued {
			if q.text == content {
				m.queued = append(m.queued[:i:i], m.queued[i+1:]...)
				return true
			}
		}
		return false
	}
	switch op {
	case "enqueue":
		if content != "" {
			m.queued = append(m.queued[:len(m.queued):len(m.queued)], queuedInput{text: content, notice: notice, internal: internal})
		}
	case "dequeue":
		if len(m.queued) > 0 {
			m.queued = m.queued[1:]
		}
	case "remove", "popOne", "popAll":
		if content == "" || !removeOne() {
			if op == "popAll" {
				m.queued = nil
			} else if len(m.queued) > 0 {
				m.queued = m.queued[1:]
			}
		}
	}
	m.Queue = nil
	for _, q := range m.queued {
		if q.notice || q.internal {
			continue
		}
		if text := StripAutomaticPromptContext(q.text); text != "" {
			m.Queue = append(m.Queue, text)
		}
	}
}

// QueuedInternal counts real queued Persona inputs omitted from Queue.
func (m *Meta) QueuedInternal() int {
	n := 0
	for _, q := range m.queued {
		if q.internal {
			n++
		}
	}
	return n
}

// queuedFrom is a queued message of another session's as the queue shows it; the hub words the head in the reader's
// language (assistant/fleetview/text.go).
func queuedFrom(from, body string) string { return "【来自 " + from + "】" + body }

// caveatRe drops Claude Code's note that the lines around it came from a local command (context for the model).
var caveatRe = lazyre.New(`(?s)<local-command-caveat>.*?</local-command-caveat>`)
var inlineReferenceRe = lazyre.New(`(?m)(?:^|\r?\n\r?\n)<!-- persona-inline-v1 \[[^\r\n]*`)

// WithoutInlineReferenceAnchors removes the web composer's anchor map from visible user prose.
// A page clipped in the middle of the anchor line can still show the preceding text.
func WithoutInlineReferenceAnchors(text string) string {
	return dropTagged(inlineReferenceRe, "<!-- persona-inline-v1 ", text)
}

var teammateRe = lazyre.New(`(?s)<teammate-message([^>]*)>\s*(.*?)\s*</teammate-message>`)
var teammateIDRe = lazyre.New(`teammate_id="([^"]*)"`)

// dropTagged removes re's matches from s, every one of which holds lit. A replacement copies s even when nothing
// matches, and every user line comes through here: a line without lit is given back as it is.
// WholePaste is the text of a prompt that is one paste and nothing else, as Claude Code writes a long one
// (<pasted_content id="…">…</pasted_content id="…">). false when words were typed around the paste, or there is none.
func WholePaste(s string) (string, bool) {
	s = strings.TrimSpace(s)
	tags := pastedRe.FindAllStringIndex(s, -1)
	if len(tags) != 2 || tags[0][0] != 0 || tags[1][1] != len(s) || strings.ContainsAny(s[:tags[0][1]], `/\`) ||
		!strings.HasPrefix(s[tags[1][0]:], "</") {
		return "", false
	}
	return strings.TrimSpace(s[tags[0][1]:tags[1][0]]), true
}

func dropTagged(re *lazyre.Regexp, lit, s string) string {
	if !strings.Contains(s, lit) {
		return s
	}
	return re.ReplaceAllString(s, "")
}

// noticeKey is what Meta.notified keeps of a notification: a digest, not the text, which can be kilobytes.
type noticeKey [16]byte

func noticeKeyOf(s string) noticeKey {
	sum := sha256.Sum256([]byte(s))
	return noticeKey(sum[:16])
}

func userText(mk func(int, string, string) proto.Item, s string, meta *Meta) []proto.Item {
	s = StripInterject(withoutT3CodeNote(s, meta.Entrypoint))
	s = dropTagged(caveatRe, "<local-command-caveat>", dropTagged(pastedRe, "pasted_content", StripSnapshot(dropTagged(ViewErrorsRe, "<persona-view-errors", s))))
	trimmed := legacyLarkAgent(strings.TrimSpace(s))
	if trimmed == "" {
		return nil
	}
	if from, body, ok := CrossSession(trimmed); ok {
		it := mk(0, "user", proto.KindText)
		it.Text, it.From = clip(body), from
		return []proto.Item{it}
	}
	if m := teammateRe.FindStringSubmatch(trimmed); m != nil { // agent teams: a teammate reporting to the lead
		from := "队友"
		if n := teammateIDRe.FindStringSubmatch(m[1]); n != nil && n[1] != "" {
			from = n[1]
		}
		it := mk(0, "user", proto.KindText)
		it.Text, it.From = clip(teammateNote(strings.TrimSpace(m[2]))), from
		return []proto.Item{it}
	}
	// "! cmd" typed in Claude Code runs the command directly: the input reads as the user's own line, its output
	// as a Bash call under it (the input line comes first; its command is kept for the output's call).
	if strings.HasPrefix(trimmed, "<bash-input>") {
		cmd := strings.TrimSpace(firstTag(trimmed, "bash-input"))
		meta.bashInput, meta.localInput = strings.Clone(cmd), true // kept until its output: not the whole line
		it := mk(0, "user", proto.KindText)
		it.Text = clip("! " + cmd)
		return []proto.Item{it}
	}
	if strings.HasPrefix(trimmed, "<bash-stdout>") || strings.HasPrefix(trimmed, "<bash-stderr>") {
		out := strings.TrimSpace(strings.TrimSpace(firstTag(trimmed, "bash-stdout")) + "\n" + strings.TrimSpace(firstTag(trimmed, "bash-stderr")))
		input, _ := json.Marshal(map[string]string{"command": meta.bashInput})
		meta.bashInput = ""
		meta.endLocalTurn()
		use := mk(0, "assistant", proto.KindToolUse)
		id := strings.TrimSuffix(use.ID, "#0") + "-bash"
		use.ToolUseID, use.ToolName, use.ToolInput = id, "Bash", input
		res := mk(1, "user", proto.KindToolResult)
		res.ToolUseID, res.Text, res.IsError = id, clip(out), strings.TrimSpace(firstTag(trimmed, "bash-stderr")) != ""
		res.Outcome = &proto.ToolOutcome{Status: proto.OutcomeOK, Tail: outputTail(out)} // no exit code is recorded
		if res.IsError {
			res.Outcome.Status = proto.OutcomeFailed
		}
		return []proto.Item{use, res}
	}
	if strings.HasPrefix(trimmed, "<command-name>") || strings.HasPrefix(trimmed, "<command-message>") {
		name := firstTag(trimmed, "command-name")
		args := firstTag(trimmed, "command-args")
		if name == "/effort" && isUltracodeCommand(args) && !meta.tree.sidechain {
			// The command's confirmed output becomes one notice; the command itself is not a user prompt.
			meta.localInput = true
			return nil
		}
		if strings.TrimSpace(name) == "/model" && meta.systemCommand && !meta.tree.sidechain {
			// A switch of the model (Persona's own live switch, a /model typed into the terminal) is no message to
			// the agent and none the owner wrote: its confirmation becomes one notice that names the model
			// (Item.ModelSwitch), which the apps draw as a marker on the next reply (#26534). Only the system line a
			// newer Claude Code writes: an older one's user line is in Claude's /rewind list, so it stays a message
			// there and here (rewindlist.go), and its confirmation still names the switch.
			meta.localInput = true
			meta.modelSwitch = strings.TrimSpace(args)
			meta.LastTurnWake = false // as the message it used to be did: the owner acted after a background task's turn
			return nil
		}
		if strings.TrimSpace(name) == "/compact" {
			// Persona compacts assistant conversations with instructions (node/assistant_compact.go,
			// node/assistant_reap.go) and users may run /compact with focus text: a notice, not a user
			// message, so it folds into the compaction divider and does not mark the conversation unread.
			it := mk(0, "system", proto.KindNotice)
			it.Text = CompactNotice
			return []proto.Item{it}
		}
		if strings.TrimSpace(name) == "/model" && !meta.tree.sidechain {
			// an older Claude Code's user-line /model stays a message (above), and still names the switch its
			// confirmation reports by the id it passed, not by the name Claude Code shows ("`seed Lite`")
			meta.modelSwitch = strings.TrimSpace(args)
		}
		meta.localInput = true
		it := mk(0, "user", proto.KindText)
		it.Text = strings.TrimSpace(name + " " + args)
		return []proto.Item{it}
	}
	if strings.HasPrefix(trimmed, "<local-command-stdout>") || strings.HasPrefix(trimmed, "<local-command-stderr>") {
		meta.endLocalTurn()
		it := mk(0, "system", proto.KindNotice)
		it.Text = clip(strings.TrimSpace(ansiRe.ReplaceAllString(tagRe.ReplaceAllString(trimmed, "$2"), "")))
		if it.Text == "" {
			return nil
		}
		meta.claudeGoalOutput(it.Text, meta.Updated)
		switched := meta.modelSwitch
		meta.modelSwitch = ""
		if strings.HasPrefix(trimmed, "<local-command-stdout>") && !meta.tree.sidechain {
			if to, ok := strings.CutPrefix(it.Text, "Set model to "); ok {
				meta.clearModelFallback()
				// with no id passed (a pick in Claude Code's own menu), the model as it confirms it, without its
				// Markdown and what it adds after ("`Opus 5.5` and saved as your default for new sessions")
				it.ModelSwitch = cmp.Or(switched, confirmedModel(to))
			}
			if items, ok := meta.claudeUltracodeOutput(it.Text, it.TS, it); ok {
				return items
			}
		}
		return []proto.Item{it}
	}
	if strings.HasPrefix(trimmed, "<task-notification>") {
		key := noticeKeyOf(trimmed)
		if meta.notified[key] {
			return nil
		}
		if meta.notified == nil {
			meta.notified = map[noticeKey]bool{}
		}
		meta.notified[key] = true
		it := mk(0, "system", proto.KindNotice)
		it.Task, it.Text = taskNote(trimmed)
		meta.noteCall(it.Task)
		meta.reportFor(it.Task)
		meta.agentNotification(&it)
		return []proto.Item{it}
	}
	if trimmed == "[Request interrupted by user]" || trimmed == "[Request interrupted by user for tool use]" {
		it := mk(0, "system", proto.KindNotice)
		meta.clearTurnError() // A user interrupt must not leave an older gateway failure eligible for recovery.
		meta.resumesSaid = true
		meta.endTurn(it.Seq, it.TS)
		it.Text = InterruptedNotice
		return []proto.Item{it}
	}
	text := tagRe.ReplaceAllStringFunc(trimmed, func(m string) string {
		if strings.HasPrefix(m, "<system-reminder>") {
			return ""
		}
		return m
	})
	text = strings.TrimSpace(StripAutomaticPromptContext(text))
	if text == "" {
		return nil
	}
	it := mk(0, "user", proto.KindText)
	clipUserText(&it, text)
	return []proto.Item{it}
}

// endLocalTurn: a local command's output came, so the turn it started (no agent reply in between) is over and the
// turn state is what it was before the command: Claude Code writes no turn_duration for it (#4661).
func (m *Meta) endLocalTurn() {
	if m.localTurn && m.TurnOpen {
		m.TurnOpen, m.TurnClosed = m.beforeLocal[0], m.beforeLocal[1]
	}
	m.localTurn = false
}

// userLineProvenance collects non-owner provenance across the text blocks of one user line so pictures sent alongside
// an envelope (even one whose body text is empty, e.g. a scheduled run or chat-app picture) carry the same writer.
type userLineProvenance struct {
	hasOwnerText bool
	from         string
	source       *proto.MessageSource
	injected     *proto.Injected
}

func (p *userLineProvenance) observeItems(items []proto.Item) {
	for _, it := range items {
		if it.Role != "user" || it.Kind != proto.KindText {
			continue
		}
		if it.From != "" {
			if p.from == "" {
				p.from = it.From
			}
			continue
		}
		if prompts.UserAuthoredContext(it.Text) {
			p.hasOwnerText = true
			continue
		}
		if src := prompts.ItemSource(it); src != nil && src.Kind != "" {
			if p.source == nil {
				p.source = src
			}
			continue
		}
		if prompts.IsSideConversation(it.Text) {
			if p.source == nil {
				p.source = &proto.MessageSource{Kind: proto.SourceSideConversation}
			}
			continue
		}
		if rel := prompts.ParseRelaySource(it.Text); rel != nil {
			if p.source == nil {
				p.source = rel
			}
			continue
		}
		if inj := it.Injected; inj != nil {
			if p.injected == nil {
				p.injected = inj
			}
			continue
		}
		if inj := prompts.ParseInjected(it.Text); inj != nil {
			if p.injected == nil {
				p.injected = inj
			}
			continue
		}
		if strings.TrimSpace(it.Text) != "" && !isOriginalImageNotesOnly(it.Text) {
			p.hasOwnerText = true
		}
	}
}

func (p *userLineProvenance) observeEmptyOrca(meta *Meta, text string) {
	if !meta.inOrca() || strings.TrimSpace(text) == "" {
		return
	}
	if in, ok := ReadOrcaInput(text); ok {
		if in.Source != nil && p.source == nil {
			p.source = in.Source
		}
		if in.From != "" && p.from == "" {
			p.from = in.From
		}
	}
}

func (p userLineProvenance) applyToImages(items []proto.Item) {
	if p.hasOwnerText || (p.from == "" && p.source == nil && p.injected == nil) {
		return
	}
	for i := range items {
		if items[i].Role != "user" || items[i].Kind != proto.KindImage || items[i].ToolUseID != "" {
			continue
		}
		switch {
		case p.source != nil && items[i].Source == nil:
			items[i].Source = p.source
		case p.from != "" && items[i].From == "":
			items[i].From = p.from
		case p.injected != nil && items[i].Injected == nil:
			items[i].Injected = p.injected
		}
	}
}

// confirmedModel is the model in Claude Code's "Set model to …" (ANSI styling already gone), without the Markdown it
// wraps a name in and what it says after it: "`Opus 5.5` and saved as your default for new sessions" is "Opus 5.5".
// The apps name it (modelname.Clean reads the same); this package stays a leaf library and does not import it.
func confirmedModel(to string) string {
	if i := strings.Index(strings.ToLower(to), " and saved as "); i > 0 {
		to = to[:i]
	}
	for {
		t := strings.TrimSpace(strings.Trim(strings.TrimSpace(to), "`*\"'"))
		if t == to {
			return to
		}
		to = t
	}
}
