// Package quoteverify resolves the calling transcript and verifies relay
// quotes against its authorized current or explicitly linked runtime segments.
// It keeps no conversation state and adds no component Host interface.
//
//persona:layer application
package quoteverify

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/channelpace"
	dc "github.com/nwverse/persona/server/internal/assistant/dispatch/dispatchcontrol"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/task/briefs"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/textfmt"
	"github.com/nwverse/persona/server/internal/transcript"
)

const Turns = 10
const maxRuntimeStretches = 8

var ErrLatestStart = errors.New("not sent: this transcript does not identify the start of the current turn. Use the message id or the user's exact words in quote, or send without quote")

// Request is the verified brief payload and stable passage reference.
type request struct {
	briefs.BriefRequest
	PartRef string `json:"part_ref,omitempty"`
}

// Request is the persisted brief shape used by the root and its tests.
type Request = request

func (q *Request) Reference() string {
	if q.Part {
		return q.PartRef
	}
	return q.MessageID
}

// source is the resolved calling conversation.
type source struct {
	Machine  string
	Session  string
	PublicID string
	Agent    string
	Sources  []relayfold.QuoteSource
}

// Source aliases the root's resolved source value.
type Source = source

// deps are root-owned adapters. None is a new Host method set.
type deps struct {
	DefaultMachine func(context.Context) string
	Resolve        func(context.Context, string, string) (Source, error)
	Call           func(context.Context, string, string, any, any) error
	Private        func(string, string) bool
	Received       func(context.Context, proto.Item, *proto.MessageSource) *Request
	MinimumWords   int
	PrivatePrefix  string
}

// Deps aliases the dependency bundle without adding an exported record.
type Deps = deps

type page struct {
	Items      []proto.Item      `json:"items"`
	Partial    bool              `json:"partial"`
	Fallback   bool              `json:"fallback"`
	TurnOrigin *proto.TurnOrigin `json:"turn_origin"`
}

// Verify performs the existing strict quote checks. Empty quotes return nil.
func Verify(ctx context.Context, self, quote string, deps Deps) (*Request, error) {
	quote = strings.TrimSpace(quote)
	if quote == "" {
		return nil, nil
	}
	machine := deps.DefaultMachine(ctx)
	if deps.Private(machine, self) {
		return nil, relayfold.ErrPrivateQuote
	}
	cctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	source, err := deps.Resolve(cctx, machine, self)
	if err != nil {
		if quote == "latest" {
			return nil, ErrLatestStart
		}
		return nil, readFailure(err)
	}
	if private(deps.Private, source.Machine, source.Session, source.PublicID) {
		return nil, relayfold.ErrPrivateQuote
	}
	selector := selector(deps)
	var req *Request
	if quote == "latest" {
		if source.Agent == "codex" {
			return nil, ErrLatestStart
		}
		req, err = verifyLatest(ctx, cctx, source, deps, selector)
	} else {
		req, err = relayfold.SelectAcross(cctx, source.Sources,
			func(ctx context.Context, src relayfold.QuoteSource) (relayfold.QuotePage, error) {
				var res page
				if callErr := deps.Call(ctx, src.Machine, assistantwire.DeviceSessionItems, map[string]any{
					"session_id": src.Session, "turns": src.Turns, "lazy_images": true,
				}, &res); callErr != nil {
					return relayfold.QuotePage{}, callErr
				}
				if private(deps.Private, src.Machine, src.Session, src.PublicID) {
					return relayfold.QuotePage{}, relayfold.ErrPrivateQuote
				}
				if src.SegmentID != "" {
					for i := range res.Items {
						if res.Items[i].ID != "" {
							res.Items[i].ID = proto.SegmentItemID(src.SegmentID, res.Items[i].ID)
						}
						if res.Items[i].ToolUseID != "" {
							res.Items[i].ToolUseID = proto.SegmentItemID(src.SegmentID, res.Items[i].ToolUseID)
						}
					}
				}
				return relayfold.QuotePage{Items: res.Items, Partial: res.Partial, Fallback: res.Fallback, TurnOrigin: res.TurnOrigin}, nil
			},
			func(p relayfold.QuotePage) (*Request, error) {
				return selector.ByIDOrWords(ctx, source.PublicID, p.Items, quote)
			}, func(src relayfold.QuoteSource, items []proto.Item, limit int) int {
				return turnStarts(src, items, limit)
			})
		var readErr *relayfold.QuoteReadError
		if errors.Is(err, relayfold.ErrPrivateQuote) {
			return nil, relayfold.ErrPrivateQuote
		}
		if errors.As(err, &readErr) {
			return nil, readFailure(readErr.Unwrap())
		}
	}
	if err != nil {
		return nil, err
	}
	req.LimitText()
	if !slices.Contains(req.Via, self) {
		req.Via = append(req.Via, self)
	}
	return req, nil
}

func verifyLatest(ctx, cctx context.Context, source Source, deps Deps, selector *relayfold.QuoteSelector[*Request]) (*Request, error) {
	var current page
	err := deps.Call(cctx, source.Machine, assistantwire.DeviceSessionItems, map[string]any{
		"session_id": source.Session, "turns": Turns, "lazy_images": true,
	}, &current)
	if err != nil {
		return nil, readFailure(err)
	}
	if private(deps.Private, source.Machine, source.Session, source.PublicID) {
		return nil, relayfold.ErrPrivateQuote
	}
	req, selectErr := selector.InTurn(ctx, source.PublicID, current.Items)
	proven := current.TurnOrigin != nil && current.TurnOrigin.Complete && len(current.TurnOrigin.UserItems) > 0
	if selectErr != nil && proven && !current.Partial && !current.Fallback {
		req, selectErr = selector.InTurn(ctx, source.PublicID, current.TurnOrigin.UserItems)
	}
	return req, selectErr
}

func private(check func(string, string) bool, machine, session, public string) bool {
	return check != nil && (check(machine, session) || check(machine, public))
}

func readFailure(err error) error {
	return fmt.Errorf("not sent: this conversation could not be read to find the user's message to quote (%v). Send it again without quote", err)
}

func selector(deps Deps) *relayfold.QuoteSelector[*Request] {
	ownerWords := func(it proto.Item) string { return dc.OwnerMessageText(it, channelpace.ClipContext) }
	return relayfold.NewQuoteSelector[*Request](
		func(ctx context.Context, self string, it proto.Item) (*Request, bool) {
			if it.Role != "user" || it.Kind != proto.KindText || it.Task != nil || it.Wake {
				return nil, false
			}
			if words := ownerWords(it); words != "" {
				return &Request{BriefRequest: briefs.BriefRequest{Text: words, At: it.TS.UTC(), Conversation: self, MessageID: it.ID}}, true
			}
			q := deps.Received(ctx, it, prompts.ItemSource(it))
			return q, q != nil
		},
		func(q *Request) string { return q.Reference() },
		func(q *Request) string { return q.Text },
		func(q *Request) bool { return q.Truncated },
		func(q *Request) bool { return q.Part },
		func(q *Request) string { return q.MessageID },
		func(q *Request) string { return q.Conversation },
		func(q *Request, excerpt, partRef string) {
			q.Part, q.Truncated = true, false
			q.PartRef, q.Text = partRef, excerpt
		}, ownerWords,
		func(text string) string { return textfmt.Clip(textfmt.OneLine(text), 60) },
		deps.PrivatePrefix, deps.MinimumWords)
}

func turnStarts(src relayfold.QuoteSource, items []proto.Item, limit int) int {
	seen := map[int]bool{}
	n := 0
	for _, it := range items {
		if !pageStart(src, it) {
			continue
		}
		if it.Seq > 0 {
			if seen[it.Seq] {
				continue
			}
			seen[it.Seq] = true
		}
		n++
		if n >= limit {
			break
		}
	}
	return n
}

func pageStart(src relayfold.QuoteSource, it proto.Item) bool {
	if src.Agent == "agy" && !src.Logical {
		// PaneHistory counts every explicit USER_INPUT and attached image;
		// steered records carry Queued but still start a native input step.
		return it.Role == "user" && (it.Kind == proto.KindText || it.Kind == proto.KindImage && it.ToolUseID == "")
	}
	return transcript.IsPagePrompt(it) || it.Role == "user" && it.Kind == proto.KindImage &&
		it.ToolUseID == "" && !it.Queued && !it.Wake && it.Injected == nil && it.Task == nil
}

// Plan maps a resolved row to its active runtime source and explicit earlier
// engine stretches. Logical roots are handled by logicalhistory separately.
func Plan(machine, requested string, row proto.Session) []relayfold.QuoteSource {
	if row.MachineID != "" {
		machine = row.MachineID
	}
	if row.ExecutionMachineID() != "" {
		machine = string(row.ExecutionMachineID())
	}
	session := cmp.Or(row.SessionID, requested)
	sources := []relayfold.QuoteSource{{Machine: machine, Session: session, PublicID: requested, Agent: row.Agent, Turns: Turns}}
	seen := map[[2]string]bool{{machine, session}: true}
	for _, leg := range slices.Backward(row.EngineHistory()) {
		if leg.SessionID == "" || leg.SessionID == session || len(sources) >= maxRuntimeStretches {
			continue
		}
		key := [2]string{row.MachineID, leg.SessionID}
		if seen[key] {
			continue
		}
		seen[key] = true
		sources = append(sources, relayfold.QuoteSource{Machine: row.MachineID, Session: leg.SessionID,
			PublicID: requested, SegmentID: leg.SessionID, Agent: leg.Agent, Turns: Turns})
	}
	return sources
}
