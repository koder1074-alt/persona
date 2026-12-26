package summarywriter

import (
	"context"
	"errors"
	"time"

	minutesalgo "github.com/nwverse/persona-extensions/extensions/recording/internal/recording/minutesalgo"
	swprompt "github.com/nwverse/persona-extensions/extensions/recording/internal/recording/summarywriter/prompts"
	"github.com/nwverse/persona/sdk/go/kbdoc"
)

type collectedPart struct {
	lines  []minutesalgo.Line
	answer minutesalgo.Answer
}

// minutesCalls are the model calls for the minutes of one recording.
type minutesCalls struct {
	s       *Service
	did     kbdoc.DomainID
	m       *Meta
	owner   swprompt.Owner
	meeting swprompt.MeetingInput
	start   time.Time
	zone    *time.Location
}

// write asks for the minutes of each chunk and merges them when there are several. read are the lines the answer cites.
func (c *minutesCalls) write(ctx context.Context, chunks [][]minutesalgo.Line) (answer minutesalgo.Answer, read []minutesalgo.Line, err error) {
	var collected []collectedPart
	for i, chunk := range chunks {
		parts, err := c.part(ctx, chunk, i+1, len(chunks), 0)
		if err != nil {
			return minutesalgo.Answer{}, nil, err
		}
		collected = append(collected, parts...)
	}
	if len(collected) == 1 {
		return collected[0].answer, collected[0].lines, nil
	}
	return c.merge(ctx, collected)
}

// part asks for the minutes of lines, part n of total. When the answer is cut off at its length limit, each half of the
// lines is asked for instead, at most minutesMaxSplitDepth times over.
func (c *minutesCalls) part(ctx context.Context, lines []minutesalgo.Line, n, total, depth int) ([]collectedPart, error) {
	system := swprompt.MinutesSystem(c.owner)
	user := swprompt.MinutesUser(swprompt.MinutesInput{
		MeetingInput: c.meeting, Part: n, Parts: total,
		Transcript: minutesalgo.RenderMinutesLines(lines, c.start, c.zone),
	})
	key := partKey(PurposeMeetingMinutes, system, user)
	var answer minutesalgo.Answer
	err := ErrModelTruncated
	if held := c.s.parts.get(c.did, key); held == nil || len(held) > 0 {
		err = c.s.askPart(ctx, c.did, PurposeMeetingMinutes, system, user, minutesTokens, func(raw []byte) (err error) {
			answer, err = decodeMinutesAnswer(raw)
			return err
		})
	}
	if err == nil {
		return []collectedPart{{lines: lines, answer: answer}}, nil
	}
	if !errors.Is(err, ErrModelTruncated) || len(lines) < 2 || depth >= minutesMaxSplitDepth {
		return nil, err
	}
	c.s.parts.put(c.did, key, []byte{}) // a later try goes to the halves without paying for this answer again
	left, right := n, n
	if total == 1 {
		left, right, total = 1, 2, 2
	}
	mid := len(lines) / 2
	out, err := c.part(ctx, lines[:mid], left, total, depth+1)
	if err != nil {
		return nil, err
	}
	rest, err := c.part(ctx, lines[mid:], right, total, depth+1)
	if err != nil {
		return nil, err
	}
	return append(out, rest...), nil
}

// merge asks for one answer out of the parts' notes. When that is cut off, it is asked for once more with half the
// notes; cut off again, or unusable at the last try, the parts' own answers are the minutes.
func (c *minutesCalls) merge(ctx context.Context, collected []collectedPart) (minutesalgo.Answer, []minutesalgo.Line, error) {
	each := max(2, minutesMergeItems/len(collected))
	merged, read, err := c.mergeWith(ctx, collected, each)
	if errors.Is(err, ErrModelTruncated) && each > 2 {
		merged, read, err = c.mergeWith(ctx, collected, max(2, each/2))
	}
	lastTry := c.m.MinutesFailRev == c.m.Revision && c.m.MinutesFails+1 >= sUnusableTries
	switch {
	case err == nil:
		merged, read, _ = minutesalgo.CoverParts(merged, read, algoParts(collected))
	case errors.Is(err, ErrModelTruncated) || lastTry && unusableAnswer(err):
		merged, read = minutesalgo.JoinParts(algoParts(collected))
	default:
		return minutesalgo.Answer{}, nil, err
	}
	return merged, read, nil
}

// mergeWith is one merging call with at most each notes of a kind from every part.
func (c *minutesCalls) mergeWith(ctx context.Context, collected []collectedPart, each int) (minutesalgo.Answer, []minutesalgo.Line, error) {
	input := swprompt.MinutesMergeInput{Meeting: c.meeting}
	input.Meeting.Transcript = ""
	var all []minutesalgo.Line
	debateLimit := max(2, minutesMergeDebate/len(collected))
	for i, part := range collected {
		all = append(all, part.lines...)
		notes := minutesalgo.NotesForMerge(i+1, part.answer, part.lines, c.start, c.zone, each)
		if len(notes.Debates) > debateLimit {
			notes.Debates = notes.Debates[:debateLimit]
		}
		input.Parts = append(input.Parts, mergePartToPrompt(notes))
	}
	read := minutesalgo.NotedLines(all, mergePartsToAlgo(input.Parts))
	raw, err := c.s.completeJSON(ctx, PurposeMeetingMinutes, swprompt.MinutesMergeSystem(c.owner), swprompt.MinutesMergeUser(input), minutesMergeTokens)
	if err != nil {
		return minutesalgo.Answer{}, nil, err
	}
	merged, err := decodeMinutesAnswer(raw)
	if err != nil {
		return minutesalgo.Answer{}, nil, err
	}
	if at, _ := minutesalgo.TimesOf(read).Cited(merged); len(at) == 0 {
		return minutesalgo.Answer{}, nil, minutesalgo.ErrMinutesUnusable // it cites nothing: no merge
	}
	return merged, read, nil
}

// unusableAnswer: the model answered, and nothing can be made of it.
func unusableAnswer(err error) bool {
	_, timeout := classifyMinutesError(err)
	return !timeout && !isModelOutage(err) && !errors.Is(err, ErrModelFailed) && !errors.Is(err, context.Canceled)
}
