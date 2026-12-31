package devices

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nwverse/persona/server/internal/agentdesc"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/devicewire"
	"github.com/nwverse/persona/server/internal/i18n"
	"github.com/nwverse/persona/server/internal/wireids"
)

// Annual review (Year in Review): GET /api/v1/usage/annual-review[?year=YYYY] and
// PUT /api/v1/usage/annual-review/seen. Aggregates one calendar year of token usage in the user's configured time
// zone from the same usage_dirs / machine_usage history as usage_day and usage_projects, and stores a monotonic
// cross-device seen_year in manager settings (falling back to memory when no store is attached).

const (
	annualReviewSeenYearKey = "usage.annual_review.seen_year"
	annualReviewMinYear     = 2020
	annualReviewTopLimit    = 8
)

// annualReviewWindow returns whether now (in loc) falls inside the annual review display window (Dec 20 – Jan 10),
// the calendar year that window reviews, and the window's inclusive YYYY-MM-DD start and end dates.
func annualReviewWindow(now time.Time, loc *time.Location) (inWindow bool, windowYear int, windowStart, windowEnd string) {
	y, m, d := now.In(loc).Date()
	switch {
	case m == time.December && d >= 20:
		return true, y, fmt.Sprintf("%04d-12-20", y), fmt.Sprintf("%04d-01-10", y+1)
	case m == time.January && d <= 10:
		return true, y - 1, fmt.Sprintf("%04d-12-20", y-1), fmt.Sprintf("%04d-01-10", y)
	default:
		return false, 0, "", ""
	}
}

func validAnnualReviewYear(year int, now time.Time, loc *time.Location) bool {
	return year >= annualReviewMinYear && year <= now.In(loc).Year()+1
}

func parseAnnualReviewYear(raw string, now time.Time, loc *time.Location, inWindow bool, windowYear int) (int, error) {
	if raw == "" {
		if inWindow {
			return windowYear, nil
		}
		return now.In(loc).Year(), nil
	}
	y, err := strconv.Atoi(raw)
	if err != nil || strconv.Itoa(y) != raw || !validAnnualReviewYear(y, now, loc) {
		return 0, fmt.Errorf("year must be between %d and %d", annualReviewMinYear, now.In(loc).Year()+1)
	}
	return y, nil
}

// annualReviewDayBounds returns strictly ascending day start boundaries in loc covering
// [year-01-01 00:00:00, min((year+1)-01-01 00:00:00, now)). Returns nil when the range is empty.
func annualReviewDayBounds(year int, now time.Time, loc *time.Location) []time.Time {
	start := time.Date(year, time.January, 1, 0, 0, 0, 0, loc)
	end := time.Date(year+1, time.January, 1, 0, 0, 0, 0, loc)
	if now.Before(end) {
		end = now
	}
	if !end.After(start) {
		return nil
	}
	bounds := make([]time.Time, 0, 367)
	for day := 0; ; day++ {
		t := time.Date(year, time.January, 1+day, 0, 0, 0, 0, loc)
		if !t.Before(end) {
			break
		}
		bounds = append(bounds, t)
	}
	bounds = append(bounds, end)
	return bounds
}

func annualReviewTokens(t devicewire.UsageTokens) devicewire.AnnualReviewTokens {
	return devicewire.AnnualReviewTokens{
		TotalTokens: tokensTotal(t),
		Input:       t.Input,
		Output:      t.Output,
		CacheRead:   t.CacheRead,
		CacheWrite:  t.CacheWrite,
	}
}

// annualReviewAgentKey folds non-empty spellings of one Agent into its canonical family. Empty/whitespace usage stays
// its own "not split before agents were kept apart" bucket: that history may contain several agents.
func annualReviewAgentKey(agent string) string {
	agent = strings.TrimSpace(agent)
	if agent == "" {
		return ""
	}
	if d, ok := agentdesc.DescriptorForFamily(agent); ok {
		return string(d.Identity.Family)
	}
	return strings.ToLower(agent)
}

func (d *Devices) annualReviewSeenYearRead(ctx context.Context) (int, error) {
	d.annualReviewSeenMu.Lock()
	defer d.annualReviewSeenMu.Unlock()
	best := d.annualReviewSeenYear
	if d.opts.Store != nil {
		var stored int
		found, err := d.opts.Store.Setting(ctx, annualReviewSeenYearKey, &stored)
		if err != nil {
			return 0, err
		}
		if found && stored > best {
			best = stored
			d.annualReviewSeenYear = stored
		}
	}
	return best, nil
}

func (d *Devices) annualReviewMarkSeen(ctx context.Context, year int) (int, error) {
	d.annualReviewSeenMu.Lock()
	defer d.annualReviewSeenMu.Unlock()
	oldSeen := d.annualReviewSeenYear
	var stored int
	var found bool
	if d.opts.Store != nil {
		var err error
		found, err = d.opts.Store.Setting(ctx, annualReviewSeenYearKey, &stored)
		if err != nil {
			return 0, err
		}
		if found && stored > oldSeen {
			oldSeen = stored
		}
	}
	newSeen := max(oldSeen, year)
	if d.opts.Store != nil && (!found || newSeen > stored) {
		if err := d.opts.Store.PutSetting(ctx, annualReviewSeenYearKey, newSeen); err != nil {
			return 0, err
		}
	}
	d.annualReviewSeenYear = newSeen
	return newSeen, nil
}

// annualReview aggregates usage over the given calendar year in the user's time zone and computes the cross-device
// window and auto-show state.
func (d *Devices) annualReview(ctx context.Context, year int, now time.Time) (devicewire.AnnualReview, error) {
	loc := d.location()
	inWindow, windowYear, windowStart, windowEnd := annualReviewWindow(now, loc)
	seenYear, err := d.annualReviewSeenYearRead(ctx)
	if err != nil {
		return devicewire.AnnualReview{}, err
	}
	months := make([]devicewire.AnnualReviewMonth, 12)
	for i := range months {
		months[i].Month = i + 1
	}
	out := devicewire.AnnualReview{
		Year:        year,
		Zone:        loc.String(),
		InWindow:    inWindow,
		WindowYear:  windowYear,
		WindowStart: windowStart,
		WindowEnd:   windowEnd,
		Seen:        seenYear >= year,
		SeenYear:    seenYear,
		Months:      months,
		Agents:      []devicewire.AnnualReviewAgent{},
		Machines:    []devicewire.AnnualReviewMachine{},
		Models:      []devicewire.AnnualReviewModel{},
		Projects:    []devicewire.AnnualReviewProject{},
	}

	bounds := annualReviewDayBounds(year, now, loc)
	if len(bounds) < 2 {
		_, out.Stored = d.opts.Store.(usageProjectStore)
		return out, nil
	}

	dirs, err := d.dirMap(ctx)
	if err != nil {
		return devicewire.AnnualReview{}, err
	}
	spans, stored, err := d.dirSpans(ctx, bounds, true, nil)
	if err != nil {
		return devicewire.AnnualReview{}, err
	}
	out.Stored = stored

	nDays := len(bounds) - 1
	dayTotals := make([]devicewire.UsageTokens, nDays)
	var monthTotals [12]devicewire.UsageTokens
	agents, machines, models := partSums{}, partSums{}, partSums{}
	projects := map[string]*projectSum{}

	for _, s := range spans {
		if s.Span < 0 || s.Span >= nDays {
			continue
		}
		t := dirSpanTokens(s)
		if tokensTotal(t) == 0 && t.Requests == 0 {
			continue
		}
		addTokens(&out.Total, t)
		addTokens(&dayTotals[s.Span], t)
		mIdx := int(bounds[s.Span].In(loc).Month()) - 1
		addTokens(&monthTotals[mIdx], t)
		agents.add(annualReviewAgentKey(s.Agent), t)
		machines.add(s.Machine, t)
		models.add(usageModelKey(s.Model), t)

		key, res, ok := dirs.projectOf(s.Machine, s.Dir)
		if key == "" || projectKind(key) == usageProjectUnknown {
			continue
		}
		p := projects[key]
		if p == nil {
			p = &projectSum{key: key}
			projects[key] = p
		}
		p.add(s.Machine, res, ok, t)
	}

	out.TotalTokens = tokensTotal(out.Total)
	out.ShouldAutoShow = inWindow && year == windowYear && !out.Seen && out.Stored && out.TotalTokens > 0

	var curStreak int
	for i := range nDays {
		tot := tokensTotal(dayTotals[i])
		if tot > 0 {
			out.ActiveDays++
			curStreak++
			if curStreak > out.LongestStreakDays {
				out.LongestStreakDays = curStreak
			}
			if out.PeakDay == nil || tot > out.PeakDay.TotalTokens {
				out.PeakDay = &devicewire.AnnualReviewPeakDay{
					Date:               bounds[i].In(loc).Format(time.DateOnly),
					AnnualReviewTokens: annualReviewTokens(dayTotals[i]),
				}
			}
		} else {
			curStreak = 0
		}
	}

	for i := range 12 {
		out.Months[i].AnnualReviewTokens = annualReviewTokens(monthTotals[i])
	}

	for _, a := range agents.sorted(nil) {
		out.Agents = append(out.Agents, devicewire.AnnualReviewAgent{
			Agent:              a.Key,
			AnnualReviewTokens: annualReviewTokens(a.Tokens),
		})
	}

	machineName := func(id string) string {
		if m := d.machineByID(id); m != nil {
			return m.cfg.Name
		}
		return ""
	}
	for _, m := range machines.sorted(machineName) {
		out.Machines = append(out.Machines, devicewire.AnnualReviewMachine{
			ID:                 wireids.MachineID(m.Key),
			Name:               m.Name,
			AnnualReviewTokens: annualReviewTokens(m.Tokens),
		})
	}

	sortedModels := models.sorted(nil)
	if len(sortedModels) > annualReviewTopLimit {
		sortedModels = sortedModels[:annualReviewTopLimit]
	}
	for _, m := range sortedModels {
		out.Models = append(out.Models, devicewire.AnnualReviewModel{
			Model:              m.Key,
			AnnualReviewTokens: annualReviewTokens(m.Tokens),
		})
	}

	var resolvedProjects []devicewire.UsageProject
	for _, p := range projects {
		if tokensTotal(p.tokens) > 0 {
			resolvedProjects = append(resolvedProjects, p.project(out.TotalTokens))
		}
	}
	slices.SortFunc(resolvedProjects, func(a, b devicewire.UsageProject) int {
		return cmp.Or(cmp.Compare(tokensTotal(b.Tokens), tokensTotal(a.Tokens)), cmp.Compare(a.Key, b.Key))
	})
	if len(resolvedProjects) > annualReviewTopLimit {
		resolvedProjects = resolvedProjects[:annualReviewTopLimit]
	}
	for _, p := range resolvedProjects {
		out.Projects = append(out.Projects, devicewire.AnnualReviewProject{
			Key:                p.Key,
			Kind:               p.Kind,
			Name:               p.Name,
			AnnualReviewTokens: annualReviewTokens(p.Tokens),
		})
	}

	return out, nil
}

func decodeAnnualReviewSeenRequest(w http.ResponseWriter, r *http.Request) (devicewire.AnnualReviewSeenRequest, error) {
	var req devicewire.AnnualReviewSeenRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10))
	if err := dec.Decode(&req); err != nil {
		return devicewire.AnnualReviewSeenRequest{}, err
	}
	var trailing struct{}
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return devicewire.AnnualReviewSeenRequest{}, errors.New("unexpected trailing JSON")
	}
	return req, nil
}

// usageAnnualReviewRoutes registers GET /api/v1/usage/annual-review and PUT /api/v1/usage/annual-review/seen.
func (d *Devices) usageAnnualReviewRoutes(mux *http.ServeMux) {
	mux.HandleFunc(devicewire.UsageAnnualReviewRoute, func(w http.ResponseWriter, r *http.Request) {
		now := time.Now()
		loc := d.location()
		inWindow, windowYear, _, _ := annualReviewWindow(now, loc)
		year, err := parseAnnualReviewYear(r.URL.Query().Get("year"), now, loc, inWindow, windowYear)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		out, err := d.annualReview(r.Context(), year, now)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, out)
	})
	mux.HandleFunc(devicewire.UsageAnnualReviewSeenRoute, func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get(assistantwire.RoleHeader) {
		case "", "full":
		default:
			writeErr(w, http.StatusForbidden, i18n.Err("hub-devices_routes.usage_private"))
			return
		}
		req, err := decodeAnnualReviewSeenRequest(w, r)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		now := time.Now()
		loc := d.location()
		if !validAnnualReviewYear(req.Year, now, loc) {
			writeErr(w, http.StatusBadRequest, fmt.Errorf("year must be between %d and %d", annualReviewMinYear, now.In(loc).Year()+1))
			return
		}
		seenYear, err := d.annualReviewMarkSeen(r.Context(), req.Year)
		if err != nil {
			writeErr(w, http.StatusInternalServerError, err)
			return
		}
		writeJSON(w, devicewire.AnnualReviewSeenReply{SeenYear: seenYear})
	})
}
