package relayfold

import (
	"context"
	"errors"
	"fmt"

	"github.com/nwverse/persona/server/internal/proto"
)

// quoteSource is one authorized physical or logical transcript read. Public is
// the conversation identity retained in verified quotes and privacy checks.
type quoteSource struct {
	Machine   string
	Session   string
	PublicID  string
	SegmentID string
	Agent     string
	Turns     int
	Logical   bool
}

// QuoteSource keeps the root's source-plan literals readable without declaring
// a new exported application record.
type QuoteSource = quoteSource

// quotePage is the part of a session.items answer quote verification uses.
type quotePage struct {
	Items      []proto.Item
	Partial    bool
	Fallback   bool
	TurnOrigin *proto.TurnOrigin
}

// QuotePage aliases the internal page shape for the root adapter.
type QuotePage = quotePage

// QuoteReadError identifies a transcript read that cannot prove the requested
// selection. Callers keep the existing user-facing not-sent wrapper.
type quoteReadError struct{ Err error }

func (e *quoteReadError) Error() string { return e.Err.Error() }
func (e *quoteReadError) Unwrap() error { return e.Err }

// QuoteReadError aliases the distinguishable read failure.
type QuoteReadError = quoteReadError

// ValidateSources rejects an empty or ambiguous source plan before any read.
func ValidateSources(sources []QuoteSource) error {
	if len(sources) == 0 {
		return errors.New("the sending conversation could not be resolved")
	}
	seen := map[[2]string]bool{}
	for _, source := range sources {
		if source.Machine == "" || source.Session == "" || source.PublicID == "" {
			return errors.New("the sending conversation is incomplete")
		}
		key := [2]string{source.Machine, source.Session}
		if seen[key] {
			return fmt.Errorf("duplicate quote transcript source %s", source.Session)
		}
		seen[key] = true
	}
	return nil
}

// SelectAcross verifies an id or exact words from newest to oldest. Only a
// definitive no-match permits reading another explicit engine stretch.
func SelectAcross[R any](ctx context.Context, sources []QuoteSource,
	read func(context.Context, QuoteSource) (QuotePage, error),
	selectPage func(QuotePage) (R, error), turnStarts func(QuoteSource, []proto.Item, int) int) (R, error) {
	var zero R
	if err := ValidateSources(sources); err != nil {
		return zero, err
	}
	remaining := sources[0].Turns
	var last error = ErrNoMatchingQuote
	for _, source := range sources {
		if remaining <= 0 {
			break
		}
		source.Turns = remaining
		page, err := read(ctx, source)
		if err != nil {
			return zero, &QuoteReadError{Err: err}
		}
		req, err := selectPage(page)
		if err == nil {
			return req, nil
		}
		if page.Partial || page.Fallback {
			return zero, &QuoteReadError{Err: ErrIncompletePage}
		}
		if !errors.Is(err, ErrNoMatchingQuote) {
			return zero, err
		}
		last = err
		// A page containing only wakes, queued input or notices consumes no
		// prompt slot. Do not mistake that for a full page and starve older
		// runtime stretches of the shared turn budget.
		remaining -= min(turnStarts(source, page.Items, remaining), remaining)
	}
	return zero, last
}

// ErrIncompletePage means a partial or fallback read cannot prove that the
// requested quote is absent. Older segments must not be searched on that basis.
var ErrIncompletePage = errors.New("transcript page is incomplete")
