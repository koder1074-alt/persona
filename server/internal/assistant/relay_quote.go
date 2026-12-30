package assistant

import (
	"cmp"
	"context"
	titlebook "github.com/nwverse/persona/server/internal/assistant/conversation/titles"
	"github.com/nwverse/persona/server/internal/assistant/custody"
	"github.com/nwverse/persona/server/internal/assistant/logicalhistory"
	"slices"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/autonomy"
	"github.com/nwverse/persona/server/internal/assistant/relayfold"
	"github.com/nwverse/persona/server/internal/assistant/relayfold/quoteverify"
	"github.com/nwverse/persona/server/internal/assistant/task/briefs"
	"github.com/nwverse/persona/server/internal/assistant/urgentcall"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/prompts"
	"github.com/nwverse/persona/server/internal/proto"
)

// The owner's words across a relay (#3822, docs/assistant/unified-entry.md "Briefs"). A brief records the owner's
// message verbatim only when they spoke in the conversation that hands the work out. When the main conversation passes
// their request on to a leader, the leader's brief would only say a conversation started it. conversation_send and
// conversation_new can therefore carry one of the owner's messages (quote): the hub reads it from the sending
// conversation's own transcript, checks the owner wrote it there (or that the sender received it as a verified quote
// itself, so it passes on), and keeps what it verified. The receiver gets the text in a block after the relay context
// (prompts.RelayQuote); when it hands out work right after, briefOrigin takes the request from what the hub kept, by
// the sender and the id in that block, never from the text a model wrote.
const (
	quoteTurns     = 10 // turns of the sender's transcript read for it
	relayQuotesKey = relayfold.RelayQuotesKey
)

// relayRequest carries the brief fields and the identifier the receiver can pass on.
type relayRequest = quoteverify.Request

func quoteReference(q *relayRequest) string {
	return q.Reference()
}

// relayQuote is the persisted verified-quote record; its wire shape lives in relayfold.
type relayQuote = relayfold.QuoteRecord[briefs.BriefRequest]

// quoteBook keeps the verified quotes by sender and id.
type quoteBook = relayfold.QuoteBook[briefs.BriefRequest]

func quoteRef(from, id string) string { return relayfold.QuoteRef(from, id) }

// verifiedQuote reads only what the manager kept for this sender and block reference.
func (s *Service) verifiedQuote(ctx context.Context, from, id string) *relayRequest {
	req, ok := s.quotes.Verified(ctx, from, id, func(q briefs.BriefRequest) briefs.BriefRequest {
		q.Via = slices.Clone(q.Via)
		return q
	})
	if !ok {
		return nil
	}
	out := &relayRequest{BriefRequest: req}
	if out.Part {
		out.PartRef = id
	}
	return out
}

// keepQuote saves a quote conversation from is sending, before it goes: a receiver that plans at once finds it.
func (s *Service) keepQuote(ctx context.Context, from string, req relayRequest) {
	s.quotes.Keep(ctx, from, quoteReference(&req), req.BriefRequest)
}

// supersedeQuotes marks cached quotes pointing at messages truncated by a rewind or in-place edit
// so subsequent relays cannot pass replaced text downstream, without mutating existing task briefs
// or to-do decisions (#18238).
func (s *Service) supersedeQuotes(ctx context.Context, conversation string, truncatedIDs []string) {
	if conversation == "" || len(truncatedIDs) == 0 {
		return
	}
	cut := make(map[string]bool, len(truncatedIDs))
	for _, id := range truncatedIDs {
		if id != "" {
			cut[id] = true
			if _, raw, prefixed := proto.ParseSegmentItemID(id); prefixed && raw != "" {
				cut[raw] = true
			}
		}
	}
	if len(cut) == 0 {
		return
	}
	s.quotes.Supersede(ctx, func(q briefs.BriefRequest) bool {
		return q.Conversation == conversation && cut[q.MessageID]
	})
}

// receivedQuote is the verified quote a relay item in a conversation carries: the sender (its source) and the id in
// its quote block (prompts.ParseRelayQuoteID) name what the hub kept. nil for any other item.
func (s *Service) receivedQuote(ctx context.Context, it proto.Item, src *proto.MessageSource) *relayRequest {
	if src == nil || src.Kind != proto.SourceConversation {
		return nil
	}
	return s.verifiedQuote(ctx, src.ConversationID, prompts.ParseRelayQuoteID(it.Text))
}

func (s *Service) resolveQuote(ctx context.Context, self, quote string) (*relayRequest, error) {
	return quoteverify.Verify(ctx, self, quote, quoteverify.Deps{
		DefaultMachine: func(ctx context.Context) string {
			return cmp.Or(toolCallerMachine(ctx), s.settings(ctx).MachineID)
		},
		Resolve:       s.quoteSourceForVerify,
		Call:          s.call,
		Private:       s.meetingHooks().JustMeNow,
		Received:      s.receivedQuote,
		PrivatePrefix: justMeMsgPrefix,
		MinimumWords:  urgentcall.QuoteMin,
	})
}

func (s *Service) quoteSourceForVerify(ctx context.Context, machine, self string) (quoteverify.Source, error) {
	source, err := s.quoteTranscriptSource(ctx, machine, self)
	if err != nil {
		return quoteverify.Source{}, err
	}
	return quoteverify.Source{Machine: source.machine, Session: source.session, PublicID: source.publicID,
		Agent: source.agent, Sources: source.sources}, nil
}

// quoteTranscriptSource resolves only the sending conversation. A logical root
// stays on the logical history boundary; an alias without a logical row names
// the active runtime session reported by the node.
type quoteTranscriptSource struct {
	machine, session, publicID, agent string
	sources                           []relayfold.QuoteSource
}

func (s *Service) quoteTranscriptSource(ctx context.Context, machine, self string) (quoteTranscriptSource, error) {
	row, known := s.session(ctx, machine, self)
	if !known || !proto.SessionNamesID(row, self) {
		dev, found, err := s.findAgentFor(ctx, machine, self, "", self, custody.ActionRead())
		if err != nil {
			return quoteTranscriptSource{}, err
		}
		machine, row = dev.ID, found
	}
	publicID := self
	if st, ok := s.store().(logicalhistory.LogicalConversationStore); ok {
		c, err := s.physicalLogicalConversation(ctx, st, machine, self)
		if err != nil {
			return quoteTranscriptSource{}, err
		}
		if c != nil {
			if c.Deleted {
				return quoteTranscriptSource{}, db.ErrConversationDeleted
			}
			if c.SessionID != self || s.logicalHistory().RootMachine(c, machine, self) != c.MachineID {
				return quoteTranscriptSource{}, logicalRefusal(ctx, "private_segment")
			}
			planned := []relayfold.QuoteSource{{Machine: c.MachineID, Session: c.SessionID, PublicID: c.SessionID, Agent: row.Agent, Turns: quoteTurns, Logical: true}}
			return quoteTranscriptSource{machine: c.MachineID, session: c.SessionID, publicID: c.SessionID, agent: row.Agent, sources: planned}, nil
		}
	}
	if row.MachineID != "" {
		machine = row.MachineID
	}
	if row.ExecutionMachineID() != "" {
		machine = string(row.ExecutionMachineID())
	}
	session := cmp.Or(row.SessionID, self)
	planned := quoteverify.Plan(machine, self, row)
	machine, session = planned[0].Machine, planned[0].Session
	return quoteTranscriptSource{machine: machine, session: session, publicID: publicID, agent: row.Agent, sources: planned}, nil
}

// quoteExcerpt keeps the task-decision call sites short; the rule lives in relayfold.
func quoteExcerpt(text, words string) string { return relayfold.QuoteExcerpt(text, words) }

// quoteWords is what a relayed quote needs to say where and when the owner wrote it without an id: the title book,
// which conversation is the main one, the owner's zone and their language. Whoever reads the receiving chat reads
// that line (the card audit's P6, the owner 2026-12-06). The zero value names no conversation and reads UTC in
// Chinese.
type quoteWords struct {
	titles  map[string]titlebook.View
	main    string
	zone    *time.Location
	lang    string // answerLanguage: "" Chinese, "English", "日本語"
	maxHops int
}

func (profile Settings) relayHopLimit() int {
	return autonomy.EffectiveRelayMaxHops(profile.Permissions.SavedPolicy(), profile.RelayMaxHops)
}

func (s *Service) quoteWords(ctx context.Context, quote *relayRequest) quoteWords {
	profile := s.settings(ctx)
	words := quoteWords{maxHops: profile.relayHopLimit()}
	if quote != nil {
		words.titles, _ = s.titles.Snapshot()
		words.main, words.zone, words.lang = profile.Main, s.location(ctx), answerLanguage(s.hello(ctx).Locale)
	}
	return words
}

// relayQuoteOf is the quote as the receiver reads it (assistant/relay.md).
func relayQuoteOf(req *relayRequest, w quoteWords) *prompts.RelayQuote {
	if req == nil {
		return nil
	}
	name, main := relayfold.QuotePlaceName(req.Conversation, w.main, w.titles[req.Conversation].Title())
	return &prompts.RelayQuote{ID: quoteReference(req), Part: req.Part, At: relayfold.QuoteTime(req.At, w.zone),
		Conversation: name, Main: main, Text: req.Text}
}
