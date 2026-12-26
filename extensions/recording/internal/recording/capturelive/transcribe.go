package capturelive

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/nwverse/persona/sdk/go/wire"

	"github.com/nwverse/persona-extensions/extensions/recording/internal/recording/livealgo"
)

const (
	liveIdleDefault     = time.Minute
	liveAwayIdleDefault = 10 * time.Second

	liveRedialWait = time.Minute      // a job that could not be opened, or failed, is opened again after this
	liveOpenWait   = 10 * time.Second // the most the audio waits for a job to be opened
	liveEndWait    = 15 * time.Second // after end, the last sentences come within this
	liveCloseWait  = 5 * time.Second
)

// LiveHints returns what a job's start frame says of recording id: its
// language tag and the spellings to use. Both are hints and may be empty.
type LiveHints = func(ctx context.Context, id string) (language string, glossary []string)

// liveMark is what outlives a recording's jobs. It is guarded by markMu.
type liveMark struct {
	edge     int64     // the end of the audio already offered to a job, in samples
	redialAt time.Time // no job is opened before this
}

// LiveTranscriber runs one duplex real-time transcription session for a
// recording: PCM frames go to the Transcriber port, provider interim/sentence
// frames update the live projection and are pushed to feed connections. It
// degrades explicitly when the upstream stream breaks: already persisted
// audio ranges remain readable and the session records a problem state.
//
// It performs no time.Sleep; the read loop is event-driven and cancellation
// driven.
type LiveTranscriber struct {
	s  *Service
	id string

	mu          sync.Mutex
	session     TranscriptionSession
	cancel      context.CancelFunc
	closed      bool
	closeFailed bool
	ending      bool // end was sent: no more audio, the last sentences are coming
	degraded    bool
	problem     string
	openedAt    time.Time
	lastAudioAt time.Time
	sentTo      int64 // the recording position the job's next audio starts at, in samples

	// done is closed by the read pump when it exits, making the run drainable.
	done     chan struct{}
	doneOnce sync.Once

	// live is the ordered transcript segments for this session.
	live []liveSegment
}

// startLiveRun returns the recording's shared live run, opening one from sample
// from when there is none and one may be opened now. Phone and Lark audio entry
// points therefore cannot dial duplicate providers for the same recording. The
// caller holds the recording's transcription lock.
func (s *Service) startLiveRun(ctx context.Context, id string, from int64) (*LiveTranscriber, error) {
	s.liveMu.Lock()
	lt := s.liveRuns[id]
	s.liveMu.Unlock()
	if lt.usable() {
		return lt, nil
	}
	now := s.now()
	if lt.finishing() || now.Before(s.liveMarkOf(id).redialAt) {
		return nil, errLiveWaits
	}

	// The connection is the recording's, not the caller's: a phone that leaves
	// while it is opened neither breaks it nor counts as a failed service.
	ctx, stop := context.WithTimeout(context.WithoutCancel(ctx), liveOpenWait)
	defer stop()
	if lt != nil {
		_ = lt.waitDone(ctx) // the connection replaced is closed first
	}
	start := wire.TranscriptionFrame{Type: wire.TFStart, Mode: wire.TranscriptionLive, At: sampleSeconds(from)}
	if s.liveHints != nil {
		start.Language, start.Glossary = s.liveHints(ctx, id)
	}
	sess, err := s.transcriber.Dial(ctx)
	if err != nil {
		s.holdRedial(id, now.Add(liveRedialWait))
		return nil, wrapWireError(502, codeUnavailable, "transcription dial failed", err)
	}
	if err := sess.Send(ctx, start); err != nil {
		s.holdRedial(id, now.Add(liveRedialWait))
		_ = sess.Close()
		return nil, wrapWireError(502, codeUnavailable, "transcription start failed", err)
	}
	runCtx, cancel := context.WithCancel(context.Background())
	lt = &LiveTranscriber{s: s, id: id, session: sess, cancel: cancel, done: make(chan struct{}),
		openedAt: now, lastAudioAt: now, sentTo: from}
	s.liveMu.Lock()
	s.liveRuns[id] = lt
	s.liveMu.Unlock()

	go lt.readLoop(runCtx)
	return lt, nil
}

// errLiveWaits says no job takes audio now: the last one is finishing, or the
// service failed less than liveRedialWait ago. The final pass has the audio.
var errLiveWaits = errors.New("live transcription is waiting")

func sampleSeconds(n int64) *float64 { return wire.F(float64(n) / audioRate) }

func (s *Service) liveMarkOf(id string) liveMark {
	s.markMu.Lock()
	defer s.markMu.Unlock()
	return s.liveMarks[id]
}

func (s *Service) holdRedial(id string, until time.Time) {
	s.markMu.Lock()
	defer s.markMu.Unlock()
	m := s.liveMarks[id]
	m.redialAt = until
	s.liveMarks[id] = m
}

// advanceLiveEdge moves the live edge to the end of the n samples at from and
// returns how many of them lie behind it: those were offered before and are not
// transcribed, or paid for, again.
func (s *Service) advanceLiveEdge(id string, from, n int64) (heard int64) {
	s.markMu.Lock()
	defer s.markMu.Unlock()
	m := s.liveMarks[id]
	heard = min(max(m.edge-from, 0), n)
	m.edge = max(m.edge, from+n)
	s.liveMarks[id] = m
	return heard
}

// usable reports whether the run can accept more audio. A run whose upstream
// broke is replaced once the service may be dialed again.
func (lt *LiveTranscriber) usable() bool {
	if lt == nil {
		return false
	}
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return !lt.closed && !lt.degraded && !lt.ending && lt.session != nil
}

// finishing reports whether the run was ended and its last sentences are still
// coming: a second connection is not opened beside it.
func (lt *LiveTranscriber) finishing() bool {
	if lt == nil {
		return false
	}
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return lt.ending && !lt.closed
}

// writeLiveAudio forwards one durably stored PCM frame, which starts at sample
// from of the recording, to the shared run. Transcription is an enhancement: a
// provider failure degrades the live view but never turns an already durable
// audio append into a failed upload.
func (s *Service) writeLiveAudio(ctx context.Context, id string, from int64, pcm []byte) {
	if s.transcriber == nil || len(pcm) == 0 {
		return
	}
	unlock := s.lockRecording("transcribe:" + id)
	defer unlock()
	heard := s.advanceLiveEdge(id, from, int64(len(pcm)/2))
	from, pcm = from+heard, pcm[heard*2:]
	if len(pcm) == 0 {
		return
	}
	lt, err := s.startLiveRun(ctx, id, from)
	if err != nil {
		return
	}
	if err := lt.WriteAudio(context.WithoutCancel(ctx), from, pcm); err != nil && !errors.Is(err, ErrQuiescing) {
		lt.drop()
	}
}

// CloseLiveTranscription ends one recording's shared run: the job is told there
// is no more audio, its last sentences are waited for at most liveEndWait, and
// the connection is closed whether they came or not. It is safe when no run
// exists. A run whose read pump has not exited is retained for a later close
// attempt. The caller must not hold the recording's document lock, which the
// last sentences need.
func (s *Service) CloseLiveTranscription(ctx context.Context, id string) error {
	s.liveMu.Lock()
	lt := s.liveRuns[id]
	s.liveMu.Unlock()
	if lt == nil {
		return nil
	}
	lt.end(ctx, s.liveEndWait)

	var errs []error
	if err := lt.Close(); err != nil {
		errs = append(errs, fmt.Errorf("close transcription %s: %w", id, err))
	}
	ctx, cancel := context.WithTimeout(ctx, liveCloseWait)
	defer cancel()
	if err := lt.waitDone(ctx); err != nil {
		errs = append(errs, fmt.Errorf("wait for transcription %s: %w", id, err))
	}
	if lt.doneClosed() {
		s.liveMu.Lock()
		if s.liveRuns[id] == lt {
			delete(s.liveRuns, id)
		}
		s.liveMu.Unlock()
	}
	return errors.Join(errs...)
}

// end sends the end frame, once, and waits until the job said its last sentences
// (it answers done and the read pump exits), at most wait.
func (lt *LiveTranscriber) end(ctx context.Context, wait time.Duration) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	lt.mu.Lock()
	if lt.closed || lt.degraded || lt.session == nil {
		lt.mu.Unlock()
		return
	}
	var err error
	if !lt.ending {
		lt.ending = true
		err = lt.session.Send(ctx, wire.TranscriptionFrame{Type: wire.TFEnd})
	}
	lt.mu.Unlock()
	if err == nil {
		_ = lt.waitDone(ctx)
	}
}

type liveRunRef struct {
	id string
	lt *LiveTranscriber
}

// closeAllLiveTranscriptions drains every shared run after the audio admits
// have reached zero. Every run is closed and waited on; failures are joined
// instead of abandoning the remaining runs.
func (s *Service) closeAllLiveTranscriptions(ctx context.Context) error {
	s.liveMu.Lock()
	runs := make([]liveRunRef, 0, len(s.liveRuns))
	for id, lt := range s.liveRuns {
		delete(s.liveRuns, id)
		runs = append(runs, liveRunRef{id: id, lt: lt})
	}
	s.liveMu.Unlock()

	var errs []error
	// Trigger every upstream close before waiting on any read pump, so one
	// blocked session cannot prevent the others from being closed.
	for _, run := range runs {
		if err := run.lt.Close(); err != nil {
			errs = append(errs, fmt.Errorf("close transcription %s: %w", run.id, err))
		}
	}
	for _, run := range runs {
		if err := run.lt.waitDone(ctx); err != nil {
			errs = append(errs, fmt.Errorf("wait for transcription %s: %w", run.id, err))
		}
		s.restoreLiveRunIfRunning(run.id, run.lt)
	}
	return errors.Join(errs...)
}

// restoreLiveRunIfRunning makes an unfinished run visible to a later Drain,
// Resume or CloseLiveTranscription. A newer run for the same recording wins;
// the old one is never overwritten.
func (s *Service) restoreLiveRunIfRunning(id string, lt *LiveTranscriber) {
	if lt.doneClosed() {
		return
	}
	s.liveMu.Lock()
	defer s.liveMu.Unlock()
	if _, exists := s.liveRuns[id]; !exists {
		s.liveRuns[id] = lt
	}
}

func (lt *LiveTranscriber) doneClosed() bool {
	if lt.done == nil {
		return true
	}
	select {
	case <-lt.done:
		return true
	default:
		return false
	}
}

func (lt *LiveTranscriber) waitDone(ctx context.Context) error {
	if lt.done == nil {
		return nil
	}
	select {
	case <-lt.done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// WriteAudio sends the PCM frame that starts at sample from of the recording,
// after a seek when it does not follow the last one.
func (lt *LiveTranscriber) WriteAudio(ctx context.Context, from int64, pcm []byte) error {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	if lt.closed || lt.ending || lt.session == nil {
		return ErrQuiescing
	}
	lt.lastAudioAt = lt.s.now()
	if from != lt.sentTo {
		if err := lt.session.Send(ctx, wire.TranscriptionFrame{Type: wire.TFSeek, At: sampleSeconds(from)}); err != nil {
			return err
		}
	}
	lt.sentTo = from + int64(len(pcm)/2)
	return lt.session.SendAudio(ctx, pcm)
}

// SweepIdleLiveTranscriptions closes live transcription sessions that have received
// no audio past idleLimit (or awayIdleLimit when no phone or capture feed is attached),
// preventing unbounded provider silence billing after disconnect or pause.
func (s *Service) SweepIdleLiveTranscriptions(ctx context.Context, now time.Time, hasAttached func(id string) bool, idleLimit, awayIdleLimit time.Duration) int {
	if idleLimit <= 0 {
		idleLimit = liveIdleDefault
	}
	if awayIdleLimit <= 0 {
		awayIdleLimit = liveAwayIdleDefault
	}
	s.liveMu.Lock()
	var expired []string
	for id, lt := range s.liveRuns {
		if lt == nil {
			continue
		}
		lt.mu.Lock()
		last := lt.lastAudioAt
		closed := lt.closed
		lt.mu.Unlock()
		if closed {
			expired = append(expired, id)
			continue
		}
		attached := s.hasActiveFeed(id) || (hasAttached != nil && hasAttached(id))
		limit := awayIdleLimit
		if attached {
			limit = idleLimit
		}
		if !last.IsZero() && now.Sub(last) >= limit {
			expired = append(expired, id)
		}
	}
	s.liveMu.Unlock()
	var wg sync.WaitGroup // side by side: one slow service holds up no other recording
	for _, id := range expired {
		wg.Go(func() { _ = s.CloseLiveTranscription(ctx, id) })
	}
	wg.Wait()
	return len(expired)
}

// Close releases the upstream session at once. It is idempotent.
func (lt *LiveTranscriber) Close() error {
	lt.mu.Lock()
	shouldClose := !lt.closed || lt.closeFailed
	lt.closed = true
	sess := lt.session
	cancel := lt.cancel
	lt.mu.Unlock()
	// Cancellation unblocks Read even when the provider Close fails. A failed
	// Close remains retryable on a later drain; a successful one need not be
	// repeated.
	if cancel != nil {
		cancel()
	}
	if sess == nil || !shouldClose {
		return nil
	}
	err := sess.Close()
	lt.mu.Lock()
	lt.closeFailed = err != nil
	lt.mu.Unlock()
	return err
}

// Degraded reports whether the upstream stream broke and live mode degraded.
func (lt *LiveTranscriber) Degraded() bool {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return lt.degraded
}

// Problem returns the standing problem code ("" when healthy).
func (lt *LiveTranscriber) Problem() string {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return lt.problem
}

func (lt *LiveTranscriber) readLoop(ctx context.Context) {
	if lt.done != nil {
		defer lt.doneOnce.Do(func() { close(lt.done) })
	}
	for {
		lt.mu.Lock()
		sess := lt.session
		closed := lt.closed
		lt.mu.Unlock()
		if closed || sess == nil {
			return
		}
		frame, err := sess.Read(ctx)
		if err != nil {
			if ctx.Err() == nil {
				lt.drop()
			}
			return
		}
		lt.handleFrame(frame)
	}
}

func (lt *LiveTranscriber) handleFrame(frame wire.TranscriptionFrame) {
	switch frame.Type {
	case wire.TFInterim:
		if frame.Start == nil || frame.Text == nil {
			return
		}
		lt.s.setInterim(lt.id, *frame.Start, *frame.Text)
		lt.s.broadcast(lt.id, feedEvent{Type: "interim", Start: *frame.Start, Text: *frame.Text})
	case wire.TFSentence:
		sg := liveSegmentFromFrame(frame)
		if sg.Text == "" {
			return
		}
		lt.mu.Lock()
		lt.live = append(lt.live, sg)
		n := len(lt.live)
		lt.mu.Unlock()
		lt.s.appendLiveLine(lt.id, sg)
		lt.s.broadcast(lt.id, feedEvent{
			Type:  "line",
			N:     n,
			Start: sg.Start,
			End:   sg.End,
			Text:  sg.Text,
		})
	case wire.TFError:
		code := frame.Code
		if code == "" {
			code = "transcription_error"
		}
		if !frame.Fatal {
			lt.mu.Lock()
			lt.problem = code
			lt.mu.Unlock()
			lt.s.broadcast(lt.id, feedEvent{Type: "problem", Code: code})
			return
		}
		if lt.markDegraded(code, lt.s.now().Add(liveRedialWait)) {
			lt.s.broadcast(lt.id, feedEvent{Type: "error", Code: code, Fatal: true})
		}
		_ = lt.Close()
	case wire.TFDone:
		lt.drop()
	}
}

// drop closes a run whose connection ended. Unless it was told to end, that is a
// problem: the next audio opens a new job, at once when this one had lasted for
// liveRedialWait, else once that long has passed since it was opened. A service
// that keeps dropping jobs is thus dialed once a minute, not once a frame.
func (lt *LiveTranscriber) drop() {
	lt.mu.Lock()
	ending := lt.ending
	lt.mu.Unlock()
	if !ending {
		lt.markDegraded("session_dropped", lt.openedAt.Add(liveRedialWait))
	}
	_ = lt.Close()
}

// markDegraded records that the run broke and when the next one may be opened,
// and reports whether it was the first to do so.
func (lt *LiveTranscriber) markDegraded(code string, redialAt time.Time) bool {
	lt.mu.Lock()
	if lt.closed || lt.degraded {
		lt.mu.Unlock()
		return false
	}
	lt.s.holdRedial(lt.id, redialAt) // before the run reads as broken: the next frame may come now
	lt.degraded = true
	lt.problem = code
	lt.mu.Unlock()
	// The audio ranges already persisted through AudioStore remain the source
	// for the final pass; broadcast the standing problem without sleeping.
	lt.s.broadcast(lt.id, feedEvent{Type: "problem", Code: code})
	return true
}

func liveSegmentFromFrame(frame wire.TranscriptionFrame) liveSegment {
	sg := liveSegment{}
	if frame.Start != nil {
		sg.Start = *frame.Start
	}
	if frame.End != nil {
		sg.End = *frame.End
	}
	if frame.Text != nil {
		sg.Text = *frame.Text
	}
	return sg
}

// appendLiveLine persists one recognized line and then appends it to the
// projection and advances the positional next cursor. The per-recording lock
// keeps this write ordered with HTTP live appends and PUT segments.
func (s *Service) appendLiveLine(id string, sg liveSegment) {
	unlock := s.lockRecording(id)
	defer unlock()

	s.recMu.RLock()
	var next []liveSegment
	if st := s.recs[id]; st != nil {
		next = append([]liveSegment(nil), st.live...)
	}
	next = append(next, sg)
	s.recMu.RUnlock()

	if err := s.saveLiveProjection(context.Background(), id, next); err != nil {
		s.broadcast(id, feedEvent{Type: "problem", Code: "live_persist_failed"})
		return
	}

	s.recMu.Lock()
	st := s.getLocked(id, true, time.Now().UTC())
	st.live = next
	st.liveNext = len(next)
	st.updatedAt = time.Now().UTC()
	s.recMu.Unlock()
}

// broadcast writes one event to every open feed for id. It is best-effort: a
// slow or closed feed is removed by its own read loop.
func (s *Service) broadcast(id string, ev feedEvent) {
	s.feedMu.Lock()
	feeds := make([]*feedConn, 0, len(s.feeds))
	for f := range s.feeds {
		if f.id == id {
			feeds = append(feeds, f)
		}
	}
	s.feedMu.Unlock()
	for _, f := range feeds {
		// Fan-out writes must not emit to the sink per connection; the single
		// emit below reports this event once for the whole broadcast.
		_ = f.writeJSONFrame(ev)
	}
	s.emitToSubscribers(id, ev)
	s.emitEventSink(id, ev)
}

// encodeTimeline is a small helper used by tests and future timeline apply.
func encodeTimeline(v any) json.RawMessage {
	raw, _ := json.Marshal(v)
	return raw
}

// Ensure livealgo is referenced for the final-pass merge semantics in
// transcribe_final.go; keep the import used here via the audio rate constant
// mirror.
var _ = livealgo.AudioRate

// feedSubscription is one in-process subscriber to a recording's live events.
type feedSubscription struct {
	id string
	fn func(FeedEvent)
}

// Subscribe registers fn for the recording's live events (line, interim,
// problem, error). The returned function removes the subscription; it is safe
// to call more than once. Callbacks run outside Service locks and must not
// block for long.
func (s *Service) Subscribe(id string, fn func(FeedEvent)) func() {
	if fn == nil {
		return func() {}
	}
	sub := &feedSubscription{id: id, fn: fn}
	s.subMu.Lock()
	if s.subs == nil {
		s.subs = map[string]map[*feedSubscription]struct{}{}
	}
	if s.subs[id] == nil {
		s.subs[id] = map[*feedSubscription]struct{}{}
	}
	s.subs[id][sub] = struct{}{}
	s.subMu.Unlock()
	return func() {
		s.subMu.Lock()
		if set := s.subs[id]; set != nil {
			delete(set, sub)
			if len(set) == 0 {
				delete(s.subs, id)
			}
		}
		s.subMu.Unlock()
	}
}

func (s *Service) emitToSubscribers(id string, ev FeedEvent) {
	s.subMu.RLock()
	set := s.subs[id]
	list := make([]*feedSubscription, 0, len(set))
	for sub := range set {
		list = append(list, sub)
	}
	s.subMu.RUnlock()
	for _, sub := range list {
		sub.fn(ev)
	}
}

// liveInterimState is the latest caption of a recording being transcribed,
// with the wall-clock time it arrived and a monotonic revision (milliseconds).
type liveInterimState struct {
	Start float64   `json:"start"`
	Text  string    `json:"text"`
	At    time.Time `json:"-"`
	Rev   int64     `json:"-"`
}

// LiveInterim is the exported alias of the latest caption state.
type LiveInterim = liveInterimState

// Interim returns the recording's latest caption, or nil.
func (s *Service) Interim(id string) *LiveInterim {
	s.subMu.RLock()
	st := s.interims[id]
	s.subMu.RUnlock()
	if st == nil {
		return nil
	}
	cp := *st
	return &cp
}

func (s *Service) setInterim(id string, start float64, text string) {
	now := time.Now().UTC()
	s.subMu.Lock()
	prev := s.interims[id]
	rev := now.UnixMilli()
	if prev != nil && prev.Rev >= rev {
		rev = prev.Rev + 1
	}
	s.interims[id] = &liveInterimState{Start: start, Text: text, At: now, Rev: rev}
	s.subMu.Unlock()
}

// ClearInterim forgets the recording's latest caption (a speaking span opened,
// the socket ended).
func (s *Service) ClearInterim(id string) {
	s.subMu.Lock()
	delete(s.interims, id)
	s.subMu.Unlock()
}

// IngestPhoneAudio forwards a durably stored phone PCM frame, which starts at
// sample from, to the recording's shared live transcription run. Persistent
// audio remains the source of truth; transcription failures only degrade the
// live view.
func (s *Service) IngestPhoneAudio(ctx context.Context, id string, from int64, pcm []byte) {
	s.writeLiveAudio(ctx, id, from, pcm)
}

// Problem returns the recording's standing transcription problem, "" when none.
func (s *Service) Problem(id string) string {
	s.liveMu.Lock()
	lt := s.liveRuns[id]
	s.liveMu.Unlock()
	if lt == nil {
		return ""
	}
	return lt.Problem()
}
