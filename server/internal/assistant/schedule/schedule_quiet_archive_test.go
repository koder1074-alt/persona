package schedule

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/proto"
)

func quietArchiveTask() Task {
	return Task{
		ID: "rt_fresh", Title: "CI", Prompt: "Check CI", Repeat: RepeatInterval, EveryMinutes: 30,
		FreshEachRun: true, Enabled: true, RunMachineID: "server", RunSessionID: "run-1", QuietOK: true,
	}
}

func quietArchiveRun() ScheduleRun {
	return ScheduleRun{
		ID: "run_1", RefID: "rt_fresh", Title: "CI", Status: RunOK,
		MachineID: "server", SessionID: "run-1", Conversation: "new",
	}
}

func quietArchiveSession() proto.Session {
	now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	return proto.Session{
		SessionID: "run-1", MachineID: "server", Assistant: true,
		Status: proto.StatusDone, State: proto.StateIdle, Rev: 7, UpdatedAt: now,
	}
}

func TestShouldAutoArchiveQuietRunMatrix(t *testing.T) {
	baseTask := quietArchiveTask()
	baseRun := quietArchiveRun()
	baseSess := quietArchiveSession()

	tests := []struct {
		name string
		task func(*Task)
		run  func(*ScheduleRun)
		sess func(*proto.Session)
		want bool
	}{
		{"fresh new task chat", nil, nil, nil, true},
		{"not fresh", func(t *Task) { t.FreshEachRun = false }, nil, nil, false},
		{"once run", func(t *Task) { t.Repeat = RepeatOnce }, nil, nil, false},
		{"resumed conversation", nil, func(r *ScheduleRun) { r.Conversation = "resumed" }, nil, false},
		{"source conversation", nil, func(r *ScheduleRun) { r.Conversation = "source" }, nil, false},
		{"empty conversation", nil, func(r *ScheduleRun) { r.Conversation = "" }, nil, false},
		{"briefing", func(t *Task) { t.Facts = true }, nil, nil, false},
		{"report", func(t *Task) { t.Report = true }, nil, nil, false},
		{"page routine", func(t *Task) { t.PageID = "page" }, nil, nil, false},
		{"inbox every", func(t *Task) { t.Inbox = InboxEvery }, nil, nil, false},
		{"session mismatch", nil, func(r *ScheduleRun) { r.SessionID = "other" }, nil, false},
		{"not assistant", nil, nil, func(s *proto.Session) { s.Assistant = false }, false},
		{"already archived", nil, nil, func(s *proto.Session) { s.Archived = true }, false},
		{"deleted", nil, nil, func(s *proto.Session) { s.SetDeleted(true) }, false},
		{"user origin", nil, nil, func(s *proto.Session) { s.Origin = "user" }, false},
		{"channel origin", nil, nil, func(s *proto.Session) { s.Origin = "channel" }, false},
		{"needs you", nil, nil, func(s *proto.Session) { s.State = proto.StateNeedsYou }, false},
		{"pending card", nil, nil, func(s *proto.Session) { s.PendingInteractions = 1 }, false},
		{"awaits reply", nil, nil, func(s *proto.Session) { s.AwaitsReply = true }, false},
		{"turn error", nil, nil, func(s *proto.Session) { s.TurnError = "boom" }, false},
		{"empty session id", nil, nil, func(s *proto.Session) { s.SessionID = "" }, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			task, run, sess := baseTask, baseRun, baseSess
			if tc.task != nil {
				tc.task(&task)
			}
			if tc.run != nil {
				tc.run(&run)
			}
			if tc.sess != nil {
				tc.sess(&sess)
			}
			if got := shouldAutoArchiveQuietRun(task, run, sess); got != tc.want {
				t.Fatalf("shouldAutoArchiveQuietRun = %v, want %v", got, tc.want)
			}
		})
	}
}

type quietArchiveTestHost struct {
	*hostST
	mu        sync.Mutex
	calls     int
	err       error
	changed   bool
	onArchive func()
}

func (h *quietArchiveTestHost) QuietRow(proto.Session) func(proto.Session) bool {
	return func(proto.Session) bool { return true }
}

func (h *quietArchiveTestHost) PublishSessions(string) {}

func (h *quietArchiveTestHost) ArchiveQuietScheduledConversation(ctx context.Context, machine, sid string, rev int64, at time.Time) (bool, error) {
	h.mu.Lock()
	h.calls++
	err, changed, onArchive := h.err, h.changed, h.onArchive
	h.mu.Unlock()
	if onArchive != nil {
		onArchive()
	}
	return changed, err
}

func newQuietArchiveComponent(t *testing.T) (*Component, *quietArchiveTestHost, *hubST) {
	t.Helper()
	f := readyHubST()
	c := newStorelessST(t, f)
	base := c.host.(*hostST)
	h := &quietArchiveTestHost{hostST: base, changed: true}
	c.host = h
	return c, h, f
}

func TestRecordQuietRunArchivesAfterReleasingScheduleLock(t *testing.T) {
	c, h, _ := newQuietArchiveComponent(t)
	task := quietArchiveTask()
	run := quietArchiveRun()
	sess := quietArchiveSession()
	setTasks(c, task)
	run.ID = c.RecordRun(run)
	call := quietRunCall{Task: task.ID, label: task.Label(), Summary: "ok", round: time.Now()}

	viewsDone := make(chan struct{})
	var views []assistantwire.TaskView
	h.onArchive = func() {
		views = c.TaskViews(context.Background())
		close(viewsDone)
	}
	archived, err := c.RecordQuietRun(run, call, "server", sess, task)
	if err != nil || !archived {
		t.Fatalf("RecordQuietRun = %v, %v; want archive success", archived, err)
	}
	select {
	case <-viewsDone:
	default:
		t.Fatal("TaskViews did not run while archive host was invoked")
	}
	if len(views) != 1 {
		t.Fatalf("TaskViews = %d tasks, want 1", len(views))
	}
}

func TestRecordQuietRunDoesNotArchiveReusedConversation(t *testing.T) {
	c, h, _ := newQuietArchiveComponent(t)
	task := quietArchiveTask()
	task.FreshEachRun = false
	run := quietArchiveRun()
	run.Conversation = "resumed"
	sess := quietArchiveSession()
	setTasks(c, task)
	run.ID = c.RecordRun(run)
	call := quietRunCall{Task: task.ID, label: task.Label(), Summary: "ok", round: time.Now()}

	archived, err := c.RecordQuietRun(run, call, "server", sess, task)
	if err != nil || archived {
		t.Fatalf("RecordQuietRun = %v, %v; want quiet settlement with no archive", archived, err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.calls != 0 {
		t.Fatalf("archive host called %d times, want 0 for resumed run", h.calls)
	}
}

func TestRetryIncompleteWatchRetriesArchiveFailureAndKeepsQuietRun(t *testing.T) {
	c, h, _ := newQuietArchiveComponent(t)
	c.turnPoll = time.Millisecond
	task := quietArchiveTask()
	run := quietArchiveRun()
	sess := quietArchiveSession()
	setTasks(c, task)
	run.ID = c.RecordRun(run)
	run.Phase = assistantwire.ScheduleSucceeded
	call := quietRunCall{Task: task.ID, label: task.Label(), Summary: "ok", round: time.Now()}

	attempts := 0
	h.err = errors.New("archive unavailable")
	h.onArchive = func() {
		attempts++
		if attempts >= 2 {
			h.mu.Lock()
			h.err = nil
			h.mu.Unlock()
		}
	}
	done := make(chan struct{})
	c.retryIncompleteWatch(context.Background(), task, run, "server", sess, true, call, nil, false, true, func() {
		close(done)
	}, true)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("bounded retry did not finish after archive recovered")
	}
	got, ok := taskByID(c, task.ID)
	if !ok || got.ID != task.ID {
		t.Fatalf("task missing: %+v %v", got, ok)
	}
}
