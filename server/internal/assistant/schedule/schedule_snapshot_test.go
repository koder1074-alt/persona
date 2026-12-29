package schedule

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/prompts"
)

func TestSnapshotScheduleSpaceScope(t *testing.T) {
	c := newStorelessL4(t, newFakeHubL4())
	now := time.Date(2026, 1, 9, 9, 0, 0, 0, time.FixedZone("fixture", 8*60*60))
	failedAt := now.Add(-time.Hour)
	mainTask := Task{ID: "daily", Title: "Morning check", Repeat: RepeatDaily, Time: "09:00", Enabled: true,
		LastRun: now, StatusRun: failedAt, LastStatus: RunFailed, LastError: "task summary is not run evidence"}
	followup := Task{ID: "reminder", Title: "Read the notes", Repeat: RepeatInterval, EveryMinutes: 45, Enabled: true, At: now.Add(time.Hour)}
	other := Task{ID: "review", Title: "Team check", Space: "work", Repeat: RepeatDaily, Enabled: true, LastRun: failedAt, LastStatus: RunSkipped}
	var tasks []Task
	var runs []ScheduleRun
	for i := range 12 {
		id := fmt.Sprintf("fixture-%d", i)
		tasks = append(tasks, Task{ID: id, Space: "health", Title: "Other routine", Repeat: RepeatDaily, Enabled: true},
			Task{ID: id + "-once", Space: "health", Title: "Other reminder", Repeat: RepeatOnce, Enabled: true, At: now})
		runs = append(runs, ScheduleRun{RefID: id, SpaceAtRun: new("health"), At: now, Status: RunFailed, Title: "Other miss"})
	}
	tasks = append(tasks, mainTask, followup, other)
	sc := setTasks(c, tasks...)
	sc.Runs = append(runs,
		ScheduleRun{RefID: mainTask.ID, SpaceAtRun: new(""), At: failedAt.Add(time.Minute), Of: failedAt, Status: RunFailed, Title: "Morning run", Error: "first line\nsecond line"},
		ScheduleRun{RefID: mainTask.ID, SpaceAtRun: new("health"), At: now, Status: RunOK}, // cannot clear main's failure
		ScheduleRun{RefID: mainTask.ID, SpaceAtRun: new("health"), At: failedAt, Status: RunFailed, Title: "Before move", Error: "different space"},
		ScheduleRun{RefID: mainTask.ID, At: now, Status: RunFailed, Title: "Legacy unattributed"},
		ScheduleRun{RefID: "deleted", SpaceAtRun: new(""), At: now, Status: RunFailed, Title: "No current task"},
		ScheduleRun{RefID: other.ID, SpaceAtRun: new("work"), At: failedAt, Status: RunSkipped, Title: "Work run", Error: "did not start"},
	)

	got := prompts.Snapshot{Now: now}
	c.FillSnapshot(t.Context(), "", &got)
	if got.RoutinesTotal != 1 || len(got.Routines) != 1 || got.FollowupsTotal != 1 || len(got.Followups) != 1 || got.MissedTotal != 1 || len(got.Missed) != 1 {
		t.Fatalf("main scope: routines=%v/%d follow-ups=%v/%d misses=%v/%d", got.Routines, got.RoutinesTotal, got.Followups, got.FollowupsTotal, got.Missed, got.MissedTotal)
	}
	if r := got.Routines[0]; r.Label != "Morning check" || !r.LastAt.Equal(failedAt) || r.LastStatus != RunFailed || r.LastWhy != "first line second line" {
		t.Fatalf("in-scope routine outcome: %+v", r)
	}
	if f := got.Followups[0]; f.Label != "Read the notes" || f.At != followup.At || f.Every != EveryText(45) {
		t.Fatalf("in-scope follow-up: %+v", f)
	}
	if m := got.Missed[0]; m.Label != "Morning run" || m.Why != "first line second line" || m.Skipped {
		t.Fatalf("in-scope missed run: %+v", m)
	}
	work := prompts.Snapshot{Now: now}
	c.FillSnapshot(t.Context(), "work", &work)
	if work.RoutinesTotal != 1 || len(work.Routines) != 1 || work.Routines[0].Label != "Team check" || work.FollowupsTotal != 0 ||
		work.MissedTotal != 1 || len(work.Missed) != 1 || work.Missed[0].Label != "Work run" || !work.Missed[0].Skipped {
		t.Fatalf("work scope: routines=%v follow-ups=%v misses=%v", work.Routines, work.Followups, work.Missed)
	}
	move := func(id, space string) {
		sc.Mu.Lock()
		defer sc.Mu.Unlock()
		sc.Tasks[sc.IndexLocked(id)].Space = space
	}
	move(mainTask.ID, "health")
	moved := prompts.Snapshot{Now: now}
	c.FillSnapshot(t.Context(), "", &moved)
	if moved.RoutinesTotal != 0 || moved.MissedTotal != 0 || moved.FollowupsTotal != 1 {
		t.Fatalf("previously visible task still shown after move: routines=%v misses=%v", moved.Routines, moved.Missed)
	}
	move(other.ID, "")
	movedIn := prompts.Snapshot{Now: now}
	c.FillSnapshot(t.Context(), "", &movedIn)
	if len(movedIn.Routines) != 1 || movedIn.Routines[0].Label != "Team check" || !movedIn.Routines[0].LastAt.IsZero() ||
		movedIn.Routines[0].LastStatus != "" || movedIn.Routines[0].LastWhy != "" || movedIn.MissedTotal != 0 {
		t.Fatalf("task brought its old space's outcome: routines=%v misses=%v", movedIn.Routines, movedIn.Missed)
	}
	t.Run("while a write holds the schedule lock", func(t *testing.T) {
		sc.Mu.Lock()
		defer sc.Mu.Unlock()
		got := prompts.Snapshot{Now: now}
		c.FillSnapshot(t.Context(), "", &got)
		if got.RoutinesTotal != 0 || len(got.Routines) != 0 {
			t.Fatalf("busy schedule should be omitted, got %v", got.Routines)
		}
	})
}

type snapshotTodoOwner struct{ origin, supervisor, direction string }

func snapshotTodoOwnerCheck(owners map[string]snapshotTodoOwner) func(string) (string, string, string) {
	return func(id string) (string, string, string) {
		o := owners[id]
		return o.origin, o.supervisor, o.direction
	}
}

func TestSnapshotMissedRunsStayWithTheirOwner(t *testing.T) {
	owners := map[string]snapshotTodoOwner{
		"linked": {origin: "source-chat", supervisor: "lead-a", direction: "lead-a"},
	}
	base := newStorelessL4(t, newFakeHubL4())
	c := New(base.host)
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)
	tasks := []Task{
		{ID: "global", Title: "Global brief", Enabled: true},
		{ID: "ordinary", Title: "Ordinary origin", SessionID: "side", Enabled: true},
		{ID: "direction", Title: "Direction origin", SessionID: "lead-a", Enabled: true},
		{ID: "other", Title: "Other direction", SessionID: "lead-b", Enabled: true},
		{ID: "linked", Title: "Linked direction", TodoID: "linked", Enabled: true},
		{ID: "fresh", Title: "Fresh each run", Enabled: true},
	}
	runs := []ScheduleRun{
		{RefID: "global", SpaceAtRun: new(""), At: at, Status: RunFailed, Title: "global failure"},
		{RefID: "ordinary", SpaceAtRun: new(""), At: at, Status: RunFailed, Title: "ordinary failure"},
		{RefID: "direction", SpaceAtRun: new(""), At: at, Status: RunFailed, Title: "direction failure"},
		{RefID: "other", SpaceAtRun: new(""), At: at, Status: RunFailed, Title: "other failure"},
		{RefID: "linked", SpaceAtRun: new(""), At: at, Status: RunFailed, Title: "linked failure"},
		{RefID: "fresh", SpaceAtRun: new(""), At: at, Status: RunFailed, Title: "fresh failure", OriginSessionID: "side", SessionID: "fresh-run"},
	}
	sc := setTasks(c, tasks...)
	sc.Mu.Lock()
	sc.Runs = runs
	sc.Mu.Unlock()

	for _, tc := range []struct {
		viewer string
		want   map[string]bool
	}{
		{"main", map[string]bool{"global failure": true, "ordinary failure": true, "direction failure": true, "other failure": true, "linked failure": true, "fresh failure": true}},
		{"side", map[string]bool{"ordinary failure": true, "fresh failure": true}},
		{"lead-a", map[string]bool{"direction failure": true, "linked failure": true}},
		{"lead-b", map[string]bool{"other failure": true}},
		{"unknown-empty", map[string]bool{}},
		{"unrelated", map[string]bool{}},
	} {
		t.Run(tc.viewer, func(t *testing.T) {
			got := prompts.Snapshot{Now: now}
			if tc.viewer == "main" {
				c.FillSnapshot(t.Context(), "", &got)
			} else if tc.viewer == "unknown-empty" {
				c.FillSnapshotForContext(t.Context(), "", "", false, true, snapshotTodoOwnerCheck(owners), &got)
			} else {
				c.FillSnapshotForContext(t.Context(), "", tc.viewer, false, true, snapshotTodoOwnerCheck(owners), &got)
			}
			if got.MissedTotal != len(tc.want) || len(got.Missed) != len(tc.want) {
				t.Fatalf("missed total/rows = %d/%d, want %d: %+v", got.MissedTotal, len(got.Missed), len(tc.want), got.Missed)
			}
			for _, row := range got.Missed {
				if !tc.want[row.Label] {
					t.Fatalf("unexpected row %q; want only %v (all: %+v)", row.Label, tc.want, got.Missed)
				}
			}
			for _, direct := range []bool{false, true} {
				report := prompts.Snapshot{Now: now, Missed: got.Missed, MissedTotal: got.MissedTotal}
				text := prompts.RenderSnapshot(report)
				profile := "standard"
				if direct {
					text = prompts.RenderSnapshotDirect(report, "")
					profile = "direct"
				}
				for _, run := range runs {
					want := tc.want[run.Title]
					if visible := strings.Contains(text, run.Title); visible != want {
						t.Errorf("%s %s profile visibility for %q = %v, want %v:\n%s", tc.viewer, profile, run.Title, visible, want, text)
					}
				}
			}
		})
	}
}

func TestSnapshotMissedOwnerFilteringPrecedesCap(t *testing.T) {
	c := newStorelessL4(t, newFakeHubL4())
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	at := now.Add(-time.Hour)
	tasks := []Task{{ID: "own", Title: "Own failure", SessionID: "lead-a", Enabled: true}}
	var runs []ScheduleRun
	for i := range 10 {
		id := fmt.Sprintf("other-%02d", i)
		tasks = append(tasks, Task{ID: id, Title: id, SessionID: "lead-b", Enabled: true})
		runs = append(runs, ScheduleRun{RefID: id, SpaceAtRun: new(""), At: at.Add(time.Duration(i) * time.Minute), Status: RunFailed, Title: id})
	}
	runs = append(runs, ScheduleRun{RefID: "own", SpaceAtRun: new(""), At: at, Status: RunFailed, Title: "own failure"})
	sc := setTasks(c, tasks...)
	sc.Mu.Lock()
	sc.Runs = runs
	sc.Mu.Unlock()
	got := prompts.Snapshot{Now: now}
	c.FillSnapshotForContext(t.Context(), "", "lead-a", false, true, nil, &got)
	if got.MissedTotal != 1 || len(got.Missed) != 1 || got.Missed[0].Label != "own failure" {
		t.Fatalf("own run was crowded out: total=%d rows=%+v", got.MissedTotal, got.Missed)
	}
}

func TestSnapshotMissedRunKeepsItsTodoOwnershipAfterRebinding(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  ScheduleRun
	}{
		{
			name: "progress ownership recorded on the run",
			run:  ScheduleRun{TodoProgress: &ScheduleTodoAssessment{TodoID: "old-todo"}},
		},
		{
			name: "direct run todo id takes precedence",
			run:  ScheduleRun{TodoID: "old-todo", TodoProgress: &ScheduleTodoAssessment{TodoID: "new-todo"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			owners := map[string]snapshotTodoOwner{
				"old-todo": {supervisor: "old-lead", direction: "old-lead"},
				"new-todo": {supervisor: "new-lead", direction: "new-lead"},
			}
			base := newStorelessL4(t, newFakeHubL4())
			c := New(base.host)
			now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
			at := now.Add(-time.Hour)
			task := Task{ID: "rebound", Title: "Rebound routine", TodoID: "new-todo", Enabled: true}
			tasks := []Task{task}
			run := tc.run
			run.RefID, run.SpaceAtRun, run.At, run.Status, run.Title = task.ID, new(""), at, RunFailed, "old failure"
			runs := []ScheduleRun{run}
			for i := range 10 {
				id := fmt.Sprintf("unrelated-%02d", i)
				tasks = append(tasks, Task{ID: id, Title: id, SessionID: "other-lead", Enabled: true})
				runs = append(runs, ScheduleRun{RefID: id, SpaceAtRun: new(""), At: at, Status: RunFailed, Title: id})
			}
			sc := setTasks(c, tasks...)
			sc.Mu.Lock()
			sc.Runs = runs
			sc.Mu.Unlock()

			oldView := prompts.Snapshot{Now: now}
			c.FillSnapshotForContext(t.Context(), "", "old-lead", false, true, snapshotTodoOwnerCheck(owners), &oldView)
			if oldView.MissedTotal != 1 || len(oldView.Missed) != 1 || oldView.Missed[0].Label != "old failure" {
				t.Fatalf("old leader lost the historical failure: total=%d rows=%+v", oldView.MissedTotal, oldView.Missed)
			}
			newView := prompts.Snapshot{Now: now}
			c.FillSnapshotForContext(t.Context(), "", "new-lead", false, true, snapshotTodoOwnerCheck(owners), &newView)
			if newView.MissedTotal != 0 || len(newView.Missed) != 0 {
				t.Fatalf("new leader inherited the old failure: total=%d rows=%+v", newView.MissedTotal, newView.Missed)
			}
		})
	}
}

// The settings store must keep a known main space distinct from a missing value.
func TestRunHistoryKeepsTheRecordedSpace(t *testing.T) {
	for _, tc := range []struct {
		name string
		want *string
	}{
		{"legacy", nil}, {"main", new("")}, {"other", new("work")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := json.Marshal(ScheduleRun{SpaceAtRun: tc.want})
			if err != nil {
				t.Fatal(err)
			}
			var got ScheduleRun
			if err := json.Unmarshal(data, &got); err != nil {
				t.Fatal(err)
			}
			if tc.want == nil {
				if got.SpaceAtRun != nil || strings.Contains(string(data), "space_at_run") {
					t.Fatalf("unattributed legacy run changed: %s", data)
				}
			} else if got.SpaceAtRun == nil || *got.SpaceAtRun != *tc.want {
				t.Fatalf("known run space not retained: %s", data)
			}
		})
	}
}
