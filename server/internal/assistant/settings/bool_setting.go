package settings

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/nwverse/persona/server/internal/i18n"
)

// BoolChangeCard returns the standard localized before→after card formatter for assistant-settings_tool.<cardKey>.
func BoolChangeCard(cardKey string) func(i18n.Lang, string, string) string {
	return func(l i18n.Lang, before, after string) string {
		return i18n.T(l, "assistant-settings_tool."+cardKey, i18n.Args{"before": before, "after": after})
	}
}

// PrepareBoolSetting validates and prepares the standard boolean settings
// used by the assistant profile. The root owns the profile type, persistence
// and settings-change notification.
func PrepareBoolSetting[S any](
	ctx context.Context,
	raw json.RawMessage,
	current func(context.Context) bool,
	unchanged string,
	card func(l i18n.Lang, before, after string) string,
	read func(S) any,
	write func(*S, bool),
	applied string,
	hasStore func() bool,
	save func(context.Context, func(*S) error) error,
	changed func(context.Context),
) (PreparedChange[S], error) {
	var on bool
	if err := json.Unmarshal(raw, &on); err != nil {
		return PreparedChange[S]{}, errors.New("value must be true or false")
	}
	before := current(ctx)
	if on == before {
		return PreparedChange[S]{summary: unchanged}, nil
	}
	if !hasStore() {
		return PreparedChange[S]{}, errors.New("no database on this hub")
	}
	word := map[bool]string{true: "assistant-settings_tool.on", false: "assistant-settings_tool.off"}
	message := fmt.Sprintf(applied, on)
	assign := func(v *S) error { write(v, on); return nil }
	return PreparedChange[S]{
		cardText: func(l i18n.Lang) string {
			return card(l, i18n.T(l, word[before]), i18n.T(l, word[on]))
		},
		apply: func(ctx context.Context) (string, error) {
			if err := save(ctx, assign); err != nil {
				return "", err
			}
			changed(ctx)
			return message, nil
		},
		reversible: &PreparedReversible[S]{
			before:  before,
			after:   on,
			current: read,
			assign:  assign,
			applied: message,
		},
	}, nil
}
