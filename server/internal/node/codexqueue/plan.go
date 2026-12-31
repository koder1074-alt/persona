package codexqueue

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/rpc"
)

type entryInput struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

// Entry is one entry of a Codex app-server thread's persistent queue (`thread/queue/list`).
type Entry struct {
	id                       string
	clientUserMessageID      string
	clientUserMessageIDSnake string
	clientID                 string
	input                    []entryInput
}

// NewTextEntry builds a text-only queue entry.
func NewTextEntry(id, text string) Entry {
	return Entry{
		id:    id,
		input: []entryInput{{Type: "text", Text: text}},
	}
}

// UnmarshalJSON decodes a `thread/queue/list` JSON item into Entry.
func (e *Entry) UnmarshalJSON(data []byte) error {
	var raw struct {
		ID                       string       `json:"id"`
		ClientUserMessageID      string       `json:"clientUserMessageId"`
		ClientUserMessageIDSnake string       `json:"client_user_message_id"`
		ClientID                 string       `json:"client_id"`
		Input                    []entryInput `json:"input"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	e.id = raw.ID
	e.clientUserMessageID = raw.ClientUserMessageID
	e.clientUserMessageIDSnake = raw.ClientUserMessageIDSnake
	e.clientID = raw.ClientID
	e.input = raw.Input
	return nil
}

// ID returns the persistent queuedSubmissionId.
func (e Entry) ID() string {
	return e.id
}

// HasID reports whether the entry carries a persistent queuedSubmissionId.
func (e Entry) HasID() bool {
	return e.id != ""
}

// ClientMsgID returns the trimmed Persona client message id carried by the entry, if any.
func (e Entry) ClientMsgID() string {
	return FirstTrimmedNonEmpty(e.clientUserMessageID, e.clientUserMessageIDSnake, e.clientID)
}

// Text concatenates the entry's text input items separated by newlines.
func (e Entry) Text() string {
	out := ""
	for _, in := range e.input {
		if in.Type == "text" && in.Text != "" {
			if out != "" {
				out += "\n"
			}
			out += in.Text
		}
	}
	return out
}

// TextOnly reports whether the entry contains at least one input and only text items.
func (e Entry) TextOnly() bool {
	if len(e.input) == 0 {
		return false
	}
	for _, in := range e.input {
		if in.Type != "text" {
			return false
		}
	}
	return true
}

// Listed reports whether the session list shows a queue entry with this text. One without words, such as a picture
// alone, is left out there, so the positions a client edits by do not count it.
func Listed(text string) bool { return text != "" }

// Internal reports whether queued text carries verified Persona supervision provenance.
func Internal(text string) bool {
	source := prompts.StructuredItemSource(proto.Item{Role: "user", Kind: proto.KindText, Text: text})
	return source != nil && source.Kind == proto.SourceSupervision
}

// ExtractSnapshot returns non-empty display texts and Persona client message ids from queue entries.
func ExtractSnapshot(entries []Entry) (texts, clientIDs []string) {
	texts = make([]string, 0, len(entries))
	clientIDs = make([]string, 0, len(entries))
	for _, e := range entries {
		if tx := e.Text(); Listed(tx) && !Internal(tx) {
			texts = append(texts, tx)
		}
		if cid := e.ClientMsgID(); cid != "" {
			clientIDs = append(clientIDs, cid)
		}
	}
	return texts, clientIDs
}

// ProjectSnapshot separates visible entries from real internal entries without discarding their order or ids upstream.
func ProjectSnapshot(entries []Entry) (texts, clientIDs []string, internal int) {
	texts, clientIDs = ExtractSnapshot(entries)
	for _, entry := range entries {
		if Internal(entry.Text()) {
			internal++
		}
	}
	return texts, clientIDs, internal
}

// ListSnapshot reads every queue page and separates visible and internal submissions in one projection.
func ListSnapshot(ctx context.Context, call QueueCall, threadID string) (texts, clientIDs []string, internal int, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	entries, err := ListAll(ctx, call, threadID)
	if errors.Is(err, ErrQueueTooManyPages) {
		return nil, nil, 0, &rpc.Error{Code: "send_now_unrecognized", Message: "Codex's queue has too many pages to check for a unique message.", Data: json.RawMessage(`{"delivered":"none"}`)}
	}
	if err != nil {
		return nil, nil, 0, err
	}
	texts, clientIDs, internal = ProjectSnapshot(entries)
	return texts, clientIDs, internal, nil
}

// ContainsClientID reports whether ids contains target case-insensitively.
func ContainsClientID(ids []string, target string) bool {
	if target == "" {
		return false
	}
	for _, cid := range ids {
		if cid != "" && strings.EqualFold(cid, target) {
			return true
		}
	}
	return false
}
