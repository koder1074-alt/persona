package recordingext

import (
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/nwverse/persona-extensions/extensions/recording/internal/recording/sessionport"
	"github.com/nwverse/persona-extensions/extensions/recording/internal/recording/summarywriter"
)

// modelHost is a host whose assigned-model route answers with answer.
func modelHost(t *testing.T, limit time.Duration, answer http.HandlerFunc) *hostModel {
	t.Helper()
	ln, err := net.Listen("unix", filepath.Join(t.TempDir(), "s.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: answer}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	c, err := sessionport.NewClient(ln.Addr().String(), "grant", sessionport.WithCallTimeout(limit))
	if err != nil {
		t.Fatal(err)
	}
	return &hostModel{sessions: c}
}

// Minutes may take the model much longer than an ordinary request to the host may last: a title asked for after them runs
// into that limit while the model still writes, and the minutes arrive all the same.
func TestLongModelCallsOutliveAnOrdinaryRequest(t *testing.T) {
	for _, purpose := range []string{purposeMeetingMinutes, purposeKBCompress} {
		started, answer := make(chan struct{}), make(chan struct{})
		m := modelHost(t, 100*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
			var req struct {
				Slot string `json:"slot"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			if req.Slot == sessionport.ModelSlotTitle {
				<-r.Context().Done()
				return
			}
			close(started)
			<-answer
			_, _ = w.Write([]byte(`{"text":"{}","model":"m","stop_reason":"end_turn","usage":{}}`))
		})
		type result struct {
			raw []byte
			err error
		}
		long := make(chan result, 1)
		go func() {
			raw, err := m.CompleteJSON(t.Context(), purpose, "s", "u", 10)
			long <- result{raw, err}
		}()
		<-started
		if _, err := m.CompleteJSON(t.Context(), purposeMeetingTitle, "s", "u", 10); err == nil {
			t.Error("a title keeps the ordinary limit")
		}
		close(answer)
		if got := <-long; got.err != nil || string(got.raw) != "{}" {
			t.Errorf("%s: %q, %v", purpose, got.raw, got.err)
		}
	}
}

// An answer the host reports as cut off at its length limit is no answer: what it holds would be saved as the whole.
func TestACutOffAnswerIsNotTakenForAWholeOne(t *testing.T) {
	for _, purpose := range []string{purposeMeetingMinutes, purposeKBCompress} {
		m := modelHost(t, time.Second, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"text":"{\"title\":\"Half\"}","model":"m","stop_reason":"max_tokens","usage":{}}`))
		})
		if raw, err := m.CompleteJSON(t.Context(), purpose, "s", "u", 10); !errors.Is(err, summarywriter.ErrModelTruncated) {
			t.Errorf("%s: %q, %v; want %v", purpose, raw, err, summarywriter.ErrModelTruncated)
		}
	}
}
