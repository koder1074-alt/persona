package channelpace

import (
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"
	"github.com/nwverse/persona/server/internal/assistant/ownercard"
	"github.com/nwverse/persona/server/internal/channel"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/proto"
)

// The buttons of a question in a channel with asks: buttons (docs/extensions/channels.md "Questions with buttons").
// The hub decides them here; the channel draws them and says which was pressed. Nothing is stored: the same card gives
// the same token and the same buttons, so a press is read by working them out again.

const (
	maxAskActions  = 6  // ChannelAsk.actions
	maxActionTitle = 20 // MessagingAction.title, in characters
)

// askButton is one button and the answer a press of it gives.
type askButton struct {
	action wire.MessagingAction
	answer proto.Resolution
}

// AskToken names the card of one occurrence of question id in channel ch: 24 characters, the same each time it is
// worked out. It matches a press to its card and proves nothing about who pressed.
func AskToken(ch, id string, at time.Time) string {
	sum := sha256.Sum256([]byte(ch + "\x00" + id + "\x00" + at.UTC().Format(time.RFC3339Nano)))
	return base64.RawURLEncoding.EncodeToString(sum[:18])
}

// ButtonApprovable says whether a button in a channel may approve ix. It is channel.ReplyRefused, what the core turns
// down from any channel, and on top of it what only the app may approve: a settings card (settingsCard, as
// ownercard.ClassifyOnly takes it, which leaves both to their own flows), a form or a secret, an extension's page, a
// payment, an irreversible decision and one that needs the owner in person. An exact owner-action proposal may be
// approved when its whole text is on the card. An outward or deleting action (ownercard.OnlyApproval) is the owner's
// to allow, and it is the owner who presses.
func ButtonApprovable(ix proto.Interaction, settingsCard bool, uiConfirmTool string) bool {
	if settingsCard || channel.ReplyRefused(ix) {
		return false
	}
	why := ownercard.ClassifyOnly(ix, settingsCard, uiConfirmTool)
	if why == ownercard.OnlyOwnerAction && ownercard.IsProposal(ix) && channel.PermissionFits(ix) {
		// What the proposal itself does still counts: read it again as an ordinary card.
		ix.OwnerProposal, ix.ApprovalBatchID = false, ""
		why = ownercard.ClassifyOnly(ix, settingsCard, uiConfirmTool)
	}
	return why == ownercard.OnlyNone || why == ownercard.OnlyApproval
}

// ButtonAsk is ix as a question with buttons in channel a.Channel: the text question (channel.AskText, which fills in a)
// and its buttons. ask is nil when it is answered by typing (several questions, several choices, no options or too many)
// or not in this channel at all: the text then says where. waits is AskText's: a card no button approves waits too, so
// that a yes typed for it reaches no earlier question (channel.Ask.Refused).
func ButtonAsk(l i18n.Lang, ix proto.Interaction, a *channel.Ask, settingsCard bool, uiConfirmTool string) (text string, waits bool, ask *wire.ChannelAsk) {
	text, waits = channel.AskText(l, ix, a)
	if !waits || a.Refused != "" {
		return text, waits, nil
	}
	if !ButtonApprovable(ix, settingsCard, uiConfirmTool) {
		return channel.RefuseInApp(l, ix, a), true, nil
	}
	buttons := askButtons(l, ix)
	if len(buttons) == 0 {
		return text, true, nil
	}
	ask = &wire.ChannelAsk{Token: AskToken(a.Channel, ix.ID, ix.CreatedAt)}
	for _, b := range buttons {
		ask.Actions = append(ask.Actions, b.action)
	}
	return text, true, ask
}

// ButtonPress reads a press of action on the card token names in channel ch as the answer to ix, the question waiting
// now. refused is what to tell the owner when it does not count: another card's or an earlier occurrence's token, an
// action the card does not have, or one still to be confirmed. The caller has checked that the owner pressed.
func ButtonPress(l i18n.Lang, ch string, ix proto.Interaction, settingsCard bool, uiConfirmTool, token, action string, confirmed bool) (r proto.Resolution, refused string) {
	if token == AskToken(ch, ix.ID, ix.CreatedAt) && ButtonApprovable(ix, settingsCard, uiConfirmTool) {
		for _, b := range askButtons(l, ix) {
			switch {
			case b.action.ID != action:
			case b.action.Confirm != "" && !confirmed:
				return r, i18n.T(l, "channel-asks.press_unconfirmed")
			default:
				return b.answer, ""
			}
		}
	}
	return r, i18n.T(l, "channel-asks.press_gone")
}

// askButtons are ix's buttons, in order; none when it is answered by typing.
func askButtons(l i18n.Lang, ix proto.Interaction) []askButton {
	yes, no := true, false
	var out []askButton
	add := func(id, title string, answer proto.Resolution) *wire.MessagingAction {
		out = append(out, askButton{wire.MessagingAction{ID: id, Title: actionTitle(title)}, answer})
		return &out[len(out)-1].action
	}
	label := func(key string) string { return i18n.T(l, "channel-asks."+key) }
	switch ix.Kind {
	case proto.IxQuestion:
		if len(ix.Questions) != 1 || ix.Questions[0].MultiSelect || len(ix.Questions[0].Options) == 0 {
			return nil
		}
		q := ix.Questions[0]
		for i, o := range q.Options {
			add("o"+strconv.Itoa(i), o.Label, proto.Resolution{Answers: map[string]string{q.Question: o.Label}})
		}
		add("dismiss", label("button_dismiss"), proto.Resolution{Dismiss: true})
	case proto.IxPlan:
		add("edits", label("button_approve_edits"), proto.Resolution{Approve: &yes, Mode: "acceptEdits"})
		add("run", label("button_approve_run"), proto.Resolution{Approve: &yes, Mode: "bypassPermissions"}).Confirm = label("confirm_run")
		add("back", label("button_send_back"), proto.Resolution{Approve: &no}).Destructive = true
	case proto.IxPermission:
		if len(ix.SenderOptions) > 0 {
			for i, o := range ix.SenderOptions {
				if !o.Disabled {
					add("s"+strconv.Itoa(i), o.Label, proto.Resolution{Allow: &yes, SelectedSender: o.Key})
				}
			}
		} else {
			add("allow", label("button_allow"), proto.Resolution{Allow: &yes})
		}
		add("deny", label("button_deny"), proto.Resolution{Allow: &no}).Destructive = true
		if keepsAlways(ix) {
			add("always", label("button_always"), proto.Resolution{Allow: &yes, Always: true}).Confirm = label("confirm_always")
		}
	case proto.IxScreen:
		if ix.Dialog == nil || ix.Dialog.Multi {
			return nil
		}
		for i, o := range ix.Dialog.Options {
			if o.Kind == "" { // the others want words typed
				add("o"+strconv.Itoa(i), o.Label, proto.Resolution{Option: o.Key})
			}
		}
	}
	if len(out) > maxAskActions || slices.ContainsFunc(out, func(b askButton) bool { return b.action.Title == "" }) {
		return nil // too many to draw, or one that would say nothing: the text lists them all
	}
	return out
}

// keepsAlways says whether "Always allow" would be kept for permission ix: the manager's word where it gave one, else
// what the card says it keeps, else Claude's own session rule. A choice of sender is made each time.
func keepsAlways(ix proto.Interaction) bool {
	switch {
	case len(ix.SenderOptions) > 0:
		return false
	case ix.AlwaysHonored != nil:
		return *ix.AlwaysHonored
	}
	return ix.AlwaysLabel != "" || (ix.Agent == "" || ix.Agent == "claude") && ix.SessionID != ""
}

// actionTitle is s on one line of at most maxActionTitle characters; the message has the option in full.
func actionTitle(s string) string {
	r := []rune(strings.Join(strings.Fields(s), " "))
	if len(r) > maxActionTitle {
		return strings.TrimSpace(string(r[:maxActionTitle-1])) + "…"
	}
	return string(r)
}
