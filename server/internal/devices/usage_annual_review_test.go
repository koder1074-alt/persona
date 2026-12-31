package devices

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/proto"
	"github.com/nwverse/persona/server/internal/wireids"
)

// TestUsageHistoryKeepCoversFullPreviousYearOnJan10 checks that usageHistoryKeep retains at least 55 weeks + 1 day
// so reviewing the full previous calendar year through January 10 never prunes January 1–10 (even across a 366-day
// leap year), while leaving usageDaysMax unchanged.
func TestUsageHistoryKeepCoversFullPreviousYearOnJan10(t *testing.T) {
	const minKeep = (55*7 + 1) * 24 * time.Hour
	if usageHistoryKeep < minKeep {
		t.Fatalf("usageHistoryKeep = %v, want at least %v (55w+1d)", usageHistoryKeep, minKeep)
	}
	if usageDaysMax != 53*7 {
		t.Fatalf("usageDaysMax = %d, want 371 unchanged", usageDaysMax)
	}
	// On Jan 10, 2025 23:59:59 UTC (following leap year 2024), the prune cutoff must stay strictly before 2024-01-01.
	jan10 := time.Date(2025, time.January, 10, 23, 59, 59, 0, time.UTC)
	jan1Prev := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)
	if cutoff := jan10.Add(-usageHistoryKeep); !cutoff.Before(jan1Prev) {
		t.Fatalf("prune cutoff %v is not before %v", cutoff, jan1Prev)
	}
}

// TestAnnualReviewWindowBoundaries verifies the Dec 20 – Jan 10 window in the user's configured time zone, including
// cross-year transitions and timezone boundaries.
func TestAnnualReviewWindowBoundaries(t *testing.T) {
	east := time.FixedZone("UTC+8", 8*3600)
	west := time.FixedZone("UTC-5", -5*3600)

	cases := []struct {
		name        string
		now         time.Time
		loc         *time.Location
		wantIn      bool
		wantWinYear int
		wantStart   string
		wantEnd     string
		wantDefYear int
	}{
		{
			name:        "dec 19 before window",
			now:         time.Date(2026, time.December, 19, 23, 59, 59, 0, east),
			loc:         east,
			wantIn:      false,
			wantWinYear: 0,
			wantDefYear: 2026,
		},
		{
			name:        "dec 20 start of window",
			now:         time.Date(2026, time.December, 20, 0, 0, 0, 0, east),
			loc:         east,
			wantIn:      true,
			wantWinYear: 2026,
			wantStart:   "2026-12-20",
			wantEnd:     "2027-01-10",
			wantDefYear: 2026,
		},
		{
			name:        "dec 31 end of year",
			now:         time.Date(2026, time.December, 31, 23, 59, 59, 0, east),
			loc:         east,
			wantIn:      true,
			wantWinYear: 2026,
			wantStart:   "2026-12-20",
			wantEnd:     "2027-01-10",
			wantDefYear: 2026,
		},
		{
			name:        "jan 1 reviews previous year",
			now:         time.Date(2027, time.January, 1, 0, 0, 0, 0, east),
			loc:         east,
			wantIn:      true,
			wantWinYear: 2026,
			wantStart:   "2026-12-20",
			wantEnd:     "2027-01-10",
			wantDefYear: 2026,
		},
		{
			name:        "jan 10 last day of window",
			now:         time.Date(2027, time.January, 10, 23, 59, 59, 0, east),
			loc:         east,
			wantIn:      true,
			wantWinYear: 2026,
			wantStart:   "2026-12-20",
			wantEnd:     "2027-01-10",
			wantDefYear: 2026,
		},
		{
			name:        "jan 11 after window",
			now:         time.Date(2027, time.January, 11, 0, 0, 0, 0, east),
			loc:         east,
			wantIn:      false,
			wantWinYear: 0,
			wantDefYear: 2027,
		},
		{
			// 2026-12-19 16:30 UTC is 2026-12-20 00:30 in UTC+8 (inside window) but 2026-12-19 11:30 in UTC-5 (outside).
			name:        "timezone flip into window",
			now:         time.Date(2026, time.December, 19, 16, 30, 0, 0, time.UTC),
			loc:         east,
			wantIn:      true,
			wantWinYear: 2026,
			wantStart:   "2026-12-20",
			wantEnd:     "2027-01-10",
			wantDefYear: 2026,
		},
		{
			name:        "timezone flip still outside window",
			now:         time.Date(2026, time.December, 19, 16, 30, 0, 0, time.UTC),
			loc:         west,
			wantIn:      false,
			wantWinYear: 0,
			wantDefYear: 2026,
		},
		{
			// 2027-01-11 03:00 UTC is 2027-01-10 22:00 in UTC-5 (still in window) and 2027-01-11 11:00 in UTC+8 (past).
			name:        "timezone flip stays inside jan 10",
			now:         time.Date(2027, time.January, 11, 3, 0, 0, 0, time.UTC),
			loc:         west,
			wantIn:      true,
			wantWinYear: 2026,
			wantStart:   "2026-12-20",
			wantEnd:     "2027-01-10",
			wantDefYear: 2026,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in, wy, ws, we := annualReviewWindow(tc.now, tc.loc)
			if in != tc.wantIn || wy != tc.wantWinYear || ws != tc.wantStart || we != tc.wantEnd {
				t.Fatalf("window = (%v, %d, %q, %q), want (%v, %d, %q, %q)",
					in, wy, ws, we, tc.wantIn, tc.wantWinYear, tc.wantStart, tc.wantEnd)
			}
			defYear, err := parseAnnualReviewYear("", tc.now, tc.loc, in, wy)
			if err != nil || defYear != tc.wantDefYear {
				t.Fatalf("default year = (%d, %v), want (%d, nil)", defYear, err, tc.wantDefYear)
			}
		})
	}
}

// TestAnnualReviewDayBoundsLeapYearAndDST verifies full leap/normal years, DST clock changes, mid-year clipping,
// exact midnight clipping, and future years.
func TestAnnualReviewDayBoundsLeapYearAndDST(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Skip("no zone data:", err)
	}
	// Leap year 2024 viewed in 2025: 366 days (367 bounds), strictly ascending across DST changes.
	leap := annualReviewDayBounds(2024, time.Date(2025, time.January, 5, 12, 0, 0, 0, ny), ny)
	if len(leap) != 367 {
		t.Fatalf("leap year bounds = %d, want 367", len(leap))
	}
	for i := 1; i < len(leap); i++ {
		if !leap[i].After(leap[i-1]) {
			t.Fatalf("bounds not strictly ascending at %d: %v <= %v", i, leap[i], leap[i-1])
		}
	}
	// Normal year 2025 viewed in 2026: 365 days (366 bounds).
	normal := annualReviewDayBounds(2025, time.Date(2026, time.January, 5, 12, 0, 0, 0, ny), ny)
	if len(normal) != 366 {
		t.Fatalf("normal year bounds = %d, want 366", len(normal))
	}
	// Mid-year clipping at now.
	midNow := time.Date(2026, time.January, 3, 14, 30, 0, 0, ny)
	mid := annualReviewDayBounds(2026, midNow, ny)
	if len(mid) != 4 || !mid[0].Equal(time.Date(2026, time.January, 1, 0, 0, 0, 0, ny)) || !mid[3].Equal(midNow) {
		t.Fatalf("mid bounds = %v", mid)
	}
	// Exact midnight: no zero-width trailing span.
	midnight := time.Date(2026, time.January, 3, 0, 0, 0, 0, ny)
	exact := annualReviewDayBounds(2026, midnight, ny)
	if len(exact) != 3 || !exact[2].Equal(midnight) {
		t.Fatalf("exact midnight bounds = %v", exact)
	}
	// Future year: empty range.
	if future := annualReviewDayBounds(2027, time.Date(2026, time.December, 31, 23, 0, 0, 0, ny), ny); future != nil {
		t.Fatalf("future year bounds = %v, want nil", future)
	}
}

// annualReviewMemStore is a thread-safe in-memory store implementing Store, usageHistoryStore and usageProjectStore
// for deterministic annual review aggregation and cross-device persistence tests.
type annualReviewMemStore struct {
	*usageMemStore
	mu   sync.Mutex
	rows []annualReviewRow
	dirs []db.UsageDirRow
}

type annualReviewRow struct {
	at       time.Time
	machine  string
	dir      string
	agent    string
	model    string
	launcher string
	tokens   devicewire.UsageTokens
}

func (s *annualReviewMemStore) RollupUsageHours(context.Context, time.Time) (int64, error) {
	return 0, nil
}

func (s *annualReviewMemStore) UsageSpans(_ context.Context, bounds []time.Time, by db.UsageBy) ([]db.UsageSpan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(bounds) < 2 {
		return nil, nil
	}
	type key struct {
		span           int
		machine, agent string
	}
	sums := map[key]*db.UsageSpan{}
	for _, r := range s.rows {
		for i := 0; i+1 < len(bounds); i++ {
			if !r.at.Before(bounds[i]) && r.at.Before(bounds[i+1]) {
				k := key{span: i}
				if by == db.UsageByMachine {
					k.machine = r.machine
				} else if by == db.UsageByAgent {
					k.agent = r.agent
				}
				sp := sums[k]
				if sp == nil {
					sp = &db.UsageSpan{Span: i, Machine: k.machine, Agent: k.agent}
					sums[k] = sp
				}
				sp.Input += r.tokens.Input
				sp.CacheWrite += r.tokens.CacheWrite
				sp.CacheRead += r.tokens.CacheRead
				sp.Output += r.tokens.Output
				sp.Requests += r.tokens.Requests
				break
			}
		}
	}
	out := make([]db.UsageSpan, 0, len(sums))
	for _, sp := range sums {
		out = append(out, *sp)
	}
	return out, nil
}

func (s *annualReviewMemStore) UsageDirs(context.Context) ([]db.UsageDirRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]db.UsageDirRow, len(s.dirs))
	copy(out, s.dirs)
	return out, nil
}

func (s *annualReviewMemStore) UsageDirSpans(_ context.Context, bounds []time.Time, detail bool, dirs []string) ([]db.UsageDirSpan, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(bounds) < 2 {
		return nil, nil
	}
	var keep map[string]bool
	if dirs != nil {
		keep = map[string]bool{}
		for _, dir := range dirs {
			keep[dir] = true
		}
	}
	type key struct {
		span                                 int
		machine, dir, agent, model, launcher string
	}
	sums := map[key]*db.UsageDirSpan{}
	for _, r := range s.rows {
		if keep != nil && !keep[r.dir] {
			continue
		}
		for i := 0; i+1 < len(bounds); i++ {
			if !r.at.Before(bounds[i]) && r.at.Before(bounds[i+1]) {
				k := key{span: i, machine: r.machine, dir: r.dir}
				if detail {
					k.agent, k.model, k.launcher = r.agent, r.model, r.launcher
				}
				sp := sums[k]
				if sp == nil {
					sp = &db.UsageDirSpan{
						Span: i, Machine: r.machine, Dir: r.dir,
						Agent: k.agent, Model: k.model, Launcher: k.launcher,
					}
					sums[k] = sp
				}
				sp.Input += r.tokens.Input
				sp.CacheWrite += r.tokens.CacheWrite
				sp.CacheRead += r.tokens.CacheRead
				sp.Output += r.tokens.Output
				sp.Requests += r.tokens.Requests
				break
			}
		}
	}
	out := make([]db.UsageDirSpan, 0, len(sums))
	for _, sp := range sums {
		out = append(out, *sp)
	}
	return out, nil
}

// TestAnnualReviewAggregationAndConservation verifies 12-month totals, active_days, longest_streak_days (including
// across Feb 29 in a leap year), peak_day tie-breaking, model key folding and top-8 capping, project merging and
// unknown/empty filtering, cross-year seen state, and exact token conservation across dimensions.
func TestAnnualReviewAggregationAndConservation(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	st := &annualReviewMemStore{
		usageMemStore: &usageMemStore{memStore: newMemStore(), done: make(chan struct{}, 8)},
		dirs: []db.UsageDirRow{
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/alpha", Project: "git:github.com/acme/alpha", Name: "acme/alpha", Host: "github.com"}},
			{Machine: "m2", UsageDir: proto.UsageDir{Dir: "~/src/alpha-wt", Project: "git:github.com/acme/alpha", Name: "Acme/Alpha", Host: "github.com", Worktree: true}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p2", Project: "folder:p2", Name: "p2"}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p3", Project: "folder:p3", Name: "p3"}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p4", Project: "folder:p4", Name: "p4"}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p5", Project: "folder:p5", Name: "p5"}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p6", Project: "folder:p6", Name: "p6"}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p7", Project: "folder:p7", Name: "p7"}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p8", Project: "folder:p8", Name: "p8"}},
			{Machine: "m1", UsageDir: proto.UsageDir{Dir: "~/code/p9", Project: "folder:p9", Name: "p9"}},
		},
	}
	d := newTestDevices(t)
	d.opts.Store = st
	d.opts.Location = func() *time.Location { return loc }
	entry, _ := json.Marshal(MachineConfig{ID: "m1", Name: "Studio", Kind: kindLink})
	d.Configure(devicewire.Config{Machines: []json.RawMessage{entry}})

	add := func(month time.Month, day, hour int, machine, dir, agent, model string, in, out, cr, cw int64, req int) {
		st.rows = append(st.rows, annualReviewRow{
			at:      time.Date(2024, month, day, hour, 0, 0, 0, loc),
			machine: machine, dir: dir, agent: agent, model: model,
			tokens: devicewire.UsageTokens{Input: in, Output: out, CacheRead: cr, CacheWrite: cw, Requests: req},
		})
	}
	// Leap-year 3-day streak: Feb 28, Feb 29, Mar 1 (peak day tie on Feb 28 and Mar 1 -> earliest wins: 2024-02-28).
	// Two model variants ("us.anthropic.claude-opus-4-5-20251101-v1:0" and "claude-opus-4-5") fold into one via usageModelKey.
	add(time.February, 28, 10, "m1", "~/code/alpha", "claude", "us.anthropic.claude-opus-4-5-20251101-v1:0", 100, 200, 500, 50, 3)
	add(time.February, 29, 11, "m2", "~/src/alpha-wt", "codex", "claude-opus-4-5", 10, 20, 30, 40, 1)
	add(time.March, 1, 9, "m1", "~/code/p2", "claude", "gpt-5-20250801", 250, 300, 200, 100, 2)
	// Shorter 2-day streak in Dec + unresolved/empty dirs (filtered from projects, kept in totals).
	add(time.December, 10, 14, "m1", "", "claude", "m3", 10, 5, 0, 0, 1)
	add(time.December, 11, 14, "m1", "/tmp/unresolved", "", "m4", 12, 8, 0, 0, 1)
	// Extra models & projects to verify Top 8 cap (models m5..m10, projects p3..p9).
	add(time.April, 1, 10, "m1", "~/code/p3", "claude", "m5", 90, 0, 0, 0, 1)
	add(time.May, 1, 10, "m1", "~/code/p4", "claude", "m6", 80, 0, 0, 0, 1)
	add(time.June, 1, 10, "m1", "~/code/p5", "claude", "m7", 70, 0, 0, 0, 1)
	add(time.July, 1, 10, "m1", "~/code/p6", "claude", "m8", 60, 0, 0, 0, 1)
	add(time.August, 1, 10, "m1", "~/code/p7", "claude", "m9", 50, 0, 0, 0, 1)
	add(time.September, 1, 10, "m1", "~/code/p8", "claude", "m10", 40, 0, 0, 0, 1)
	add(time.October, 1, 10, "m1", "~/code/p9", "claude", "m11", 30, 0, 0, 0, 1)
	// Out-of-year row (2025-01-01 00:00:00) must not be counted in 2024.
	st.rows = append(st.rows, annualReviewRow{
		at: time.Date(2025, time.January, 1, 0, 0, 0, 0, loc), machine: "m1", agent: "claude", model: "future",
		tokens: devicewire.UsageTokens{Output: 999999, Requests: 1},
	})

	// Viewed on 2025-01-05 (inside 2024 review window).
	now := time.Date(2025, time.January, 5, 10, 0, 0, 0, loc)
	got, err := d.annualReview(context.Background(), 2024, now)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Stored || got.Year != 2024 || got.Zone != "UTC+8" || !got.InWindow || got.WindowYear != 2024 ||
		got.WindowStart != "2024-12-20" || got.WindowEnd != "2025-01-10" || got.Seen || got.SeenYear != 0 || !got.ShouldAutoShow {
		t.Fatalf("header = %+v", got)
	}
	wantTotal := int64(850 + 100 + 850 + 15 + 20 + 90 + 80 + 70 + 60 + 50 + 40 + 30)
	if got.TotalTokens != wantTotal || tokensTotal(got.Total) != wantTotal || got.Total.Requests != 15 {
		t.Fatalf("total = %+v (%d), want %d req 15", got.Total, got.TotalTokens, wantTotal)
	}
	if got.ActiveDays != 12 || got.LongestStreakDays != 3 {
		t.Fatalf("active=%d streak=%d, want 12 / 3", got.ActiveDays, got.LongestStreakDays)
	}
	if got.PeakDay == nil || got.PeakDay.Date != "2024-02-28" || got.PeakDay.TotalTokens != 850 {
		t.Fatalf("peak_day = %+v, want 2024-02-28 (850)", got.PeakDay)
	}

	// Conservation across all 12 months, agents, and machines.
	if len(got.Months) != 12 {
		t.Fatalf("months len = %d, want 12", len(got.Months))
	}
	var monthSum, agentSum, machineSum int64
	for i, m := range got.Months {
		if m.Month != i+1 {
			t.Fatalf("month[%d].Month = %d", i, m.Month)
		}
		monthSum += m.TotalTokens
	}
	for _, a := range got.Agents {
		agentSum += a.TotalTokens
	}
	for _, m := range got.Machines {
		machineSum += m.TotalTokens
	}
	if monthSum != wantTotal || agentSum != wantTotal || machineSum != wantTotal {
		t.Fatalf("conservation mismatch: total=%d months=%d agents=%d machines=%d", wantTotal, monthSum, agentSum, machineSum)
	}
	if got.Months[1].TotalTokens != 950 || got.Months[2].TotalTokens != 850 || got.Months[0].TotalTokens != 0 {
		t.Fatalf("feb/mar/jan = %+v %+v %+v", got.Months[1], got.Months[2], got.Months[0])
	}

	// Machines sorted descending with name mapping (m2 is gone -> Name "").
	if len(got.Machines) != 2 || got.Machines[0].ID != wireids.MachineID("m1") || got.Machines[0].Name != "Studio" ||
		got.Machines[1].ID != wireids.MachineID("m2") || got.Machines[1].Name != "" || got.Machines[1].TotalTokens != 100 {
		t.Fatalf("machines = %+v", got.Machines)
	}

	// Models folded via usageModelKey and capped to Top 8.
	if len(got.Models) != 8 {
		t.Fatalf("models len = %d, want 8: %+v", len(got.Models), got.Models)
	}
	if got.Models[0].Model != "claude-opus-4-5" || got.Models[0].TotalTokens != 950 ||
		got.Models[1].Model != "gpt-5" || got.Models[1].TotalTokens != 850 {
		t.Fatalf("top models = %+v", got.Models[:2])
	}

	// Projects merged across m1+m2 worktrees, unknown/empty filtered, capped to Top 8.
	if len(got.Projects) != 8 {
		t.Fatalf("projects len = %d, want 8: %+v", len(got.Projects), got.Projects)
	}
	if got.Projects[0].Key != "git:github.com/acme/alpha" || got.Projects[0].Kind != devicewire.UsageProjectRepo ||
		got.Projects[0].Name != "acme/alpha" || got.Projects[0].TotalTokens != 950 {
		t.Fatalf("top project = %+v", got.Projects[0])
	}
	for _, p := range got.Projects {
		if p.Kind == devicewire.UsageProjectUnknown || p.Key == "" {
			t.Fatalf("unexpected unknown/empty project: %+v", p)
		}
	}

	// Marking 2024 seen on Dec 22 prevents auto-show both before and after crossing Jan 1.
	if seen, err := d.annualReviewMarkSeen(context.Background(), 2024); err != nil || seen != 2024 {
		t.Fatalf("mark seen = (%d, %v)", seen, err)
	}
	afterSeen, err := d.annualReview(context.Background(), 2024, time.Date(2025, time.January, 2, 8, 0, 0, 0, loc))
	if err != nil || !afterSeen.Seen || afterSeen.SeenYear != 2024 || afterSeen.ShouldAutoShow {
		t.Fatalf("after seen across Jan 1 = %+v, %v", afterSeen, err)
	}

	// Querying another year during a window never auto-shows.
	otherYear, err := d.annualReview(context.Background(), 2023, now)
	if err != nil || otherYear.ShouldAutoShow || otherYear.PeakDay != nil || otherYear.TotalTokens != 0 {
		t.Fatalf("empty 2023 = %+v, %v", otherYear, err)
	}
	// Empty review JSON must omit peak_day and serialize empty slices as [] (not null).
	rawJSON, err := json.Marshal(otherYear)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawJSON), `"peak_day"`) || !strings.Contains(string(rawJSON), `"agents":[]`) ||
		!strings.Contains(string(rawJSON), `"machines":[]`) || !strings.Contains(string(rawJSON), `"models":[]`) ||
		!strings.Contains(string(rawJSON), `"projects":[]`) {
		t.Fatalf("empty json = %s", rawJSON)
	}
}

func TestAnnualReviewKeepsUnsplitAgentSeparateFromClaude(t *testing.T) {
	loc := time.FixedZone("UTC", 0)
	st := &annualReviewMemStore{
		usageMemStore: &usageMemStore{memStore: newMemStore(), done: make(chan struct{}, 1)},
		rows: []annualReviewRow{
			{at: time.Date(2026, time.January, 2, 10, 0, 0, 0, loc), machine: "m1", agent: "",
				tokens: devicewire.UsageTokens{Input: 100, Output: 20, CacheRead: 300, CacheWrite: 40, Requests: 2}},
			{at: time.Date(2026, time.January, 2, 10, 30, 0, 0, loc), machine: "m1", agent: "   ",
				tokens: devicewire.UsageTokens{Input: 20, Output: 5, CacheRead: 60, CacheWrite: 10, Requests: 1}},
			{at: time.Date(2026, time.January, 2, 11, 0, 0, 0, loc), machine: "m1", agent: "claude",
				tokens: devicewire.UsageTokens{Input: 50, Output: 30, CacheRead: 100, CacheWrite: 10, Requests: 1}},
			{at: time.Date(2026, time.January, 2, 12, 0, 0, 0, loc), machine: "m1", agent: " Claude-Code ",
				tokens: devicewire.UsageTokens{Input: 25, Output: 5, CacheRead: 50, CacheWrite: 5, Requests: 1}},
			{at: time.Date(2026, time.January, 2, 13, 0, 0, 0, loc), machine: "m1", agent: "codex",
				tokens: devicewire.UsageTokens{Input: 200, Output: 50, CacheRead: 0, CacheWrite: 0, Requests: 3}},
			{at: time.Date(2026, time.January, 2, 14, 0, 0, 0, loc), machine: "m1", agent: "agy",
				tokens: devicewire.UsageTokens{Input: 100, Output: 25, CacheRead: 50, CacheWrite: 25, Requests: 2}},
		},
	}
	d := newTestDevices(t)
	d.opts.Store = st
	d.opts.Location = func() *time.Location { return loc }

	got, err := d.annualReview(context.Background(), 2026, time.Date(2026, time.December, 31, 12, 0, 0, 0, loc))
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalTokens != 1280 {
		t.Fatalf("total tokens = %d, want 1280", got.TotalTokens)
	}
	if len(got.Agents) != 4 {
		t.Fatalf("agents = %+v, want unsplit, claude, codex, and agy", got.Agents)
	}
	unsplit, claude, codex, agy := got.Agents[0], got.Agents[1], got.Agents[2], got.Agents[3]
	if unsplit.Agent != "" || unsplit.TotalTokens != 555 || unsplit.Input != 120 || unsplit.Output != 25 ||
		unsplit.CacheRead != 360 || unsplit.CacheWrite != 50 {
		t.Fatalf("unsplit bucket = %+v, want empty and whitespace legacy rows summed", unsplit)
	}
	if claude.Agent != "claude" || claude.TotalTokens != 275 || claude.Input != 75 || claude.Output != 35 ||
		claude.CacheRead != 150 || claude.CacheWrite != 15 {
		t.Fatalf("claude bucket = %+v, want named Claude Code spellings summed without unsplit history", claude)
	}
	if codex.Agent != "codex" || codex.TotalTokens != 250 || agy.Agent != "agy" || agy.TotalTokens != 200 {
		t.Fatalf("other agent buckets = codex %+v, agy %+v", codex, agy)
	}
	if got.Agents[0].Agent != "" || got.Agents[1].Agent != "claude" || got.Agents[2].Agent != "codex" || got.Agents[3].Agent != "agy" {
		t.Fatalf("agent order = %+v, want descending tokens then key", got.Agents)
	}
	const wantUnsplitShare = float64(555) / 1280
	const wantClaudeShare = float64(275) / 1280
	const wantCodexShare = float64(250) / 1280
	const wantAgyShare = float64(200) / 1280
	if share(unsplit.TotalTokens, got.TotalTokens) != wantUnsplitShare ||
		share(claude.TotalTokens, got.TotalTokens) != wantClaudeShare ||
		share(codex.TotalTokens, got.TotalTokens) != wantCodexShare || share(agy.TotalTokens, got.TotalTokens) != wantAgyShare ||
		share(unsplit.TotalTokens+claude.TotalTokens+codex.TotalTokens+agy.TotalTokens, got.TotalTokens) != 1 {
		t.Fatalf("agent shares do not add to one: unsplit=%v claude=%v codex=%v agy=%v",
			share(unsplit.TotalTokens, got.TotalTokens), share(claude.TotalTokens, got.TotalTokens),
			share(codex.TotalTokens, got.TotalTokens), share(agy.TotalTokens, got.TotalTokens))
	}
}

// TestAnnualReviewNoDBFallback verifies that without a database store, GET aggregates in-memory buckets with
// stored=false and should_auto_show=false, and PUT persists seen_year monotonically in memory.
func TestAnnualReviewNoDBFallback(t *testing.T) {
	loc := time.FixedZone("UTC+8", 8*3600)
	d := New(Options{Hub: &fakeHost{}, Store: nil, Location: func() *time.Location { return loc }})
	now := time.Date(2026, time.December, 25, 10, 0, 0, 0, loc)
	minute := now.Unix() / 60 * 60
	payload, _ := json.Marshal(map[string]any{
		"full":      true,
		"launchers": true,
		"buckets": []proto.UsageBucket{
			{Minute: minute - 60, Model: "claude-opus-4-5-20251101", Agent: "claude", Dir: "~/code/demo", Input: 100, Output: 50, CacheRead: 200, CacheWrite: 25, Requests: 2},
		},
		"dirs": []proto.UsageDir{
			{Dir: "~/code/demo", Project: "folder:demo", Name: "demo"},
		},
	})
	d.usage.apply("box", payload, now)

	got, err := d.annualReview(context.Background(), 2026, now)
	if err != nil {
		t.Fatal(err)
	}
	if got.Stored || got.ShouldAutoShow || !got.InWindow || got.WindowYear != 2026 || got.TotalTokens != 375 || got.ActiveDays != 1 || got.LongestStreakDays != 1 {
		t.Fatalf("no-DB review = %+v", got)
	}
	if got.PeakDay == nil || got.PeakDay.Date != "2026-12-25" || len(got.Projects) != 1 || got.Projects[0].Name != "demo" {
		t.Fatalf("peak/projects = %+v %+v", got.PeakDay, got.Projects)
	}
	if seen, err := d.annualReviewMarkSeen(context.Background(), 2026); err != nil || seen != 2026 {
		t.Fatalf("mark seen in memory = (%d, %v)", seen, err)
	}
	if seen, err := d.annualReviewMarkSeen(context.Background(), 2025); err != nil || seen != 2026 {
		t.Fatalf("monotonic regression in memory = (%d, %v)", seen, err)
	}
	got2, err := d.annualReview(context.Background(), 2026, now)
	if err != nil || !got2.Seen || got2.SeenYear != 2026 {
		t.Fatalf("after in-memory mark = %+v, %v", got2, err)
	}
}

// TestAnnualReviewSeenMonotonicAndRace verifies monotonic persistence across Devices instances sharing a store and
// concurrent GET/PUT safety under the race detector.
func TestAnnualReviewSeenMonotonicAndRace(t *testing.T) {
	st := newMemStore()
	d1 := newTestDevices(t)
	d1.opts.Store = st

	if got, err := d1.annualReviewMarkSeen(context.Background(), 2025); err != nil || got != 2025 {
		t.Fatalf("first mark = (%d, %v)", got, err)
	}
	if got, err := d1.annualReviewMarkSeen(context.Background(), 2026); err != nil || got != 2026 {
		t.Fatalf("advance mark = (%d, %v)", got, err)
	}
	if got, err := d1.annualReviewMarkSeen(context.Background(), 2024); err != nil || got != 2026 {
		t.Fatalf("older year regressed seen_year: (%d, %v)", got, err)
	}

	// Second Devices instance reading the same store sees the persisted seen_year across devices/restarts.
	d2 := newTestDevices(t)
	d2.opts.Store = st
	if got, err := d2.annualReviewSeenYearRead(context.Background()); err != nil || got != 2026 {
		t.Fatalf("restarted devices read seen_year = (%d, %v), want 2026", got, err)
	}

	// Concurrent PUTs and GETs under -race never regress seen_year.
	d3 := newTestDevices(t)
	d3.opts.Store = newMemStore()
	var wg sync.WaitGroup
	years := []int{2022, 2025, 2023, 2026, 2024, 2026, 2021, 2025}
	for _, y := range years {
		wg.Add(2)
		go func(year int) {
			defer wg.Done()
			if _, err := d3.annualReviewMarkSeen(context.Background(), year); err != nil {
				t.Errorf("concurrent mark(%d): %v", year, err)
			}
		}(y)
		go func(year int) {
			defer wg.Done()
			if _, err := d3.annualReview(context.Background(), year, time.Date(2026, time.December, 25, 0, 0, 0, 0, time.UTC)); err != nil {
				t.Errorf("concurrent get(%d): %v", year, err)
			}
		}(y)
	}
	wg.Wait()
	if got, err := d3.annualReviewSeenYearRead(context.Background()); err != nil || got != 2026 {
		t.Fatalf("final concurrent seen_year = (%d, %v), want 2026", got, err)
	}
}

// TestAnnualReviewRoutesValidationAndRoleGuard verifies HTTP status codes, JSON encoding, year validation, and
// manager-side RoleHeader defense-in-depth on PUT /api/v1/usage/annual-review/seen.
func TestAnnualReviewRoutesValidationAndRoleGuard(t *testing.T) {
	d := newTestDevices(t)
	mux := http.NewServeMux()
	d.usageAnnualReviewRoutes(mux)

	do := func(method, path, body, role string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if role != "" {
			req.Header.Set(assistantwire.RoleHeader, role)
		}
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, req)
		return w
	}

	// Default GET and explicit valid ?year= succeed.
	if w := do(http.MethodGet, "/api/v1/usage/annual-review", "", ""); w.Code != http.StatusOK {
		t.Fatalf("GET default: %d %s", w.Code, w.Body.String())
	} else {
		var out devicewire.AnnualReview
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || len(out.Months) != 12 {
			t.Fatalf("GET decode: %v (%s)", err, w.Body.String())
		}
	}
	if w := do(http.MethodGet, "/api/v1/usage/annual-review?year=2024", "", ""); w.Code != http.StatusOK {
		t.Fatalf("GET ?year=2024: %d %s", w.Code, w.Body.String())
	}

	// Invalid ?year= query values return 400.
	for _, bad := range []string{"?year=2019", "?year=9999", "?year=abc", "?year=+2025", "?year=02025"} {
		if w := do(http.MethodGet, "/api/v1/usage/annual-review"+bad, "", ""); w.Code != http.StatusBadRequest {
			t.Errorf("GET %s: got %d, want 400", bad, w.Code)
		}
	}

	// PUT seen succeeds with full/empty role header and updates monotonically.
	w := do(http.MethodPut, "/api/v1/usage/annual-review/seen", `{"year":2026}`, "full")
	if w.Code != http.StatusOK {
		t.Fatalf("PUT 2026: %d %s", w.Code, w.Body.String())
	}
	var reply devicewire.AnnualReviewSeenReply
	if err := json.Unmarshal(w.Body.Bytes(), &reply); err != nil || reply.SeenYear != 2026 {
		t.Fatalf("PUT 2026 reply = %+v (%v)", reply, err)
	}
	w = do(http.MethodPut, "/api/v1/usage/annual-review/seen", `{"year":2024}`, "full")
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &reply) != nil || reply.SeenYear != 2026 {
		t.Fatalf("PUT 2024 monotonic = %d %s", w.Code, w.Body.String())
	}

	// Non-full RoleHeader returns 403.
	for _, role := range []string{"answer", "readonly", "extension"} {
		if w := do(http.MethodPut, "/api/v1/usage/annual-review/seen", `{"year":2026}`, role); w.Code != http.StatusForbidden {
			t.Errorf("PUT role=%s: got %d, want 403", role, w.Code)
		}
	}

	// Malformed JSON, trailing tokens, and out-of-range years return 400.
	for _, bad := range []string{`{`, `{}`, `{"year":2019}`, `{"year":9999}`, `{"year":2026}{"year":2027}`} {
		if w := do(http.MethodPut, "/api/v1/usage/annual-review/seen", bad, "full"); w.Code != http.StatusBadRequest {
			t.Errorf("PUT body=%q: got %d, want 400", bad, w.Code)
		}
	}
}
