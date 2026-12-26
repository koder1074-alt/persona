package askround

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nwverse/persona/server/internal/assistant/askround/askroundwire"
)

// Only a recorded source check paces the next request. A sweep or a snapshot
// read cannot make an unanswered question current or settle it.
func (a AskTodo) recheckDue(now time.Time) bool {
	c := a.Recheck
	if c == nil || c.At.IsZero() || c.At.After(now) || c.At.Before(a.AskedAt) || strings.TrimSpace(c.Basis) == "" {
		return true
	}
	switch c.Outcome {
	case askroundwire.RecheckValid, askroundwire.RecheckUnknown:
		return now.Sub(c.At) >= 24*time.Hour
	}
	return true
}

func (a AskTodo) asker(machine, self string) bool {
	return machine != "" && self != "" && string(a.MachineID) == machine && string(a.SessionID) == self
}

// CheckNote is private to the caller that recorded the source check. Do not
// copy source material into the shared snapshot or the owner's original notes.
func (a AskTodo) CheckNote(machine, self string, outward bool) string {
	if outward || a.Recheck == nil || !a.asker(machine, self) {
		return ""
	}
	return fmt.Sprintf("asker source check (%s): %s, %q\n", a.Recheck.At.UTC().Format(time.RFC3339), a.Recheck.Outcome, a.Recheck.Basis)
}

func parseCheck(raw json.RawMessage, now time.Time) (*askroundwire.AskRecheck, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	if len(fields) != 2 || fields["id"] == nil {
		return nil, errors.New("record a question check separately: id and either ask_valid or ask_unknown")
	}
	c := &askroundwire.AskRecheck{At: now.UTC()}
	value := fields["ask_valid"]
	if value != nil {
		c.Outcome = askroundwire.RecheckValid
	} else {
		value = fields["ask_unknown"]
		c.Outcome = askroundwire.RecheckUnknown
	}
	if json.Unmarshal(value, &c.Basis) != nil || strings.TrimSpace(c.Basis) == "" || utf8.RuneCountInString(c.Basis) > 500 || strings.ContainsRune(c.Basis, 0) {
		return nil, errors.New("give the source checked or what prevented verification in 1 to 500 characters")
	}
	c.Basis = strings.TrimSpace(c.Basis)
	return c, nil
}

type checkHost interface {
	Host
	todoOpenReader
}

// RecordCheck saves an open question's latest source assessment, not a
// decision. The ordinary owner-confirmation and answer paths are untouched.
func RecordCheck(ctx context.Context, h checkHost, b *AskTodoBook, machine, self, id string, args json.RawMessage, now time.Time, stale func()) (string, error) {
	check, err := parseCheck(args, now)
	if err != nil {
		return "", err
	}
	if open, known := h.AskTodoStillOpen(ctx, id); !known || !open {
		return "", errors.New("the question is no longer open or could not be read")
	}
	b.Lock()
	defer b.Unlock()
	if h.Store() == nil || !LoadAskTodos(ctx, h, b) {
		return "", ErrUnreadable
	}
	i := IndexAskTodo(b, id)
	if !IsAskTodo(id) || i < 0 || !b.list[i].asker(machine, self) {
		return "", errors.New("only the asking conversation can record a question check")
	}
	a := b.list[i]
	if !a.AskerClosedAt.IsZero() || !a.AnsweredAt.IsZero() || !a.DroppedAt.IsZero() || a.ByDefault || a.Held(now) {
		return "", errors.New("the question is already being handled")
	}
	if a.Recheck != nil && a.Recheck.At.After(check.At) {
		return "", errors.New("the question has a newer check")
	}
	previous := slices.Clone(b.list)
	b.list[i].Recheck = check
	if err := SaveAskTodos(ctx, h, b); err != nil {
		b.list = previous
		return "", err
	}
	stale()
	return "Source check recorded; the question remains open.", nil
}
