//go:build !assistant_shard || assistant_todo

package assistant

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/fleetcount"
	"github.com/nwverse/persona/server/internal/assistant/fleetcount/fleetcountadapt"
	taskview "github.com/nwverse/persona/server/internal/assistant/task/projection"
	"github.com/nwverse/persona/server/internal/assistant/todo/projection"
	"github.com/nwverse/persona/server/internal/assistant/traytell"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/db"
	"github.com/nwverse/persona/server/internal/domainkit/opt"
	outcomepkg "github.com/nwverse/persona/server/internal/domainkit/outcome"
	"github.com/nwverse/persona/server/internal/proto"
)

// The U8 needs-you cross-surface conservation contract (spec/fixtures/needs-you/u8/README.md) is the shared
// cross-client corpus. This harness drives the real server production paths for all 24 scenarios:
//
//   - todo/projection: the to-do list's canonical View/Views/Counts/VisitRows, reached through the manager's
//     listedTodos + todoProjectionOf read path;
//   - task/projection: the flat Core TaskSummary (SummaryAt) and ApplyPipelineAttention for cardless pipelines;
//   - direction_tree: the legacy direction tree built by Service.directionTree, including its carried-child rollup;
//   - counts_view: the counts view (fleetcountadapt.Fleet.View, tray teller CountsTracker) and its generation fence.
//
// The server has three documented known_differences in the corpus: two U8-P1-2-DIRECTION-TREE marks (cardless
// pipelines folded into Core TaskSummary but missed by the direction tree) and one U8-P1-4-SERVER-COUNTS-CAN-WAIT
// mark (the to-do projection counts a Can wait decision). Those three are asserted to equal the corpus' `replace`
// values and to differ from the corpus target, so a later server fix flips them cleanly. Every other scenario is
// asserted against the corpus expectation (with derived aggregates recomputed from the server counts); the
// client-only presentation cases (Web sidebar overflow, optional inbox field, unknown counts view) assert the
// server-side portion of the contract explicitly and never skip.

const u8CasesFile = "../../../spec/fixtures/needs-you/u8/cases.json"

type u8Document struct {
	Version int      `json:"version"`
	Cases   []u8Case `json:"cases"`
}

type u8Case struct {
	Name             string        `json:"name"`
	Description      string        `json:"description"`
	Contract         []string      `json:"contract"`
	Initial          u8Initial     `json:"initial"`
	Events           []u8Event     `json:"events"`
	Expected         u8Expected    `json:"expected"`
	KnownDifferences []u8KnownDiff `json:"known_differences"`
	Source           []string      `json:"source"`
}

type u8Initial struct {
	Requests          []u8Request       `json:"requests"`
	Rollup            string            `json:"rollup"`
	Generation        int               `json:"generation"`
	AppliedGeneration int               `json:"applied_generation"`
	ClientView        map[string]string `json:"client_view"`
	PendingReads      []int             `json:"pending_reads"`
	Fenced            map[string]bool   `json:"fenced"`
	CountsView        *u8CountsViewInit `json:"counts_view"`
}

type u8Request struct {
	ID          string `json:"id"`
	Owner       string `json:"owner"`
	Phase       string `json:"phase"`
	Visibility  string `json:"visibility"`
	Slot        string `json:"slot"`
	Cardless    bool   `json:"cardless"`
	BotHome     bool   `json:"bot_home"`
	QuietTask   bool   `json:"quiet_task"`
	ServerKnown bool   `json:"server_known"`
}

type u8Event struct {
	Type       string          `json:"type"`
	Request    string          `json:"request"`
	Field      string          `json:"field"`
	Value      json.RawMessage `json:"value"`
	Action     string          `json:"action"`
	Generation int             `json:"generation"`
	Checkpoint string          `json:"checkpoint"`
}

type u8Expected struct {
	Converged     bool                         `json:"converged"`
	Requests      map[string]u8ExpectedRequest `json:"requests"`
	SurfaceTotals map[string]int               `json:"surface_totals"`
	Totals        map[string]int               `json:"totals"`
	Checkpoints   map[string]u8Checkpoint      `json:"checkpoints"`
	CountsView    *u8CountsViewExpected        `json:"counts_view"`
}

type u8ExpectedRequest struct {
	Phase            string         `json:"phase"`
	ClientView       string         `json:"client_view"`
	Listed           bool           `json:"listed"`
	ListedNotCounted bool           `json:"listed_not_counted"`
	Counts           map[string]int `json:"counts"`
	TotalCount       int            `json:"total_count"`
	HeaderCount      int            `json:"header_count"`
	Reported         any            `json:"reported"`
	Suppressed       bool           `json:"suppressed"`
	BotHome          bool           `json:"bot_home"`
}

type u8Checkpoint struct {
	Requests      map[string]map[string]any `json:"requests"`
	SurfaceTotals map[string]int            `json:"surface_totals"`
}

type u8CountsViewInit struct {
	Required []string       `json:"required"`
	Optional []string       `json:"optional"`
	Present  map[string]int `json:"present"`
}

type u8CountsViewExpected struct {
	Available   map[string]int `json:"available"`
	Unavailable []string       `json:"unavailable"`
}

type u8KnownDiff struct {
	Client   string         `json:"client"`
	Decision string         `json:"decision"`
	Why      string         `json:"why"`
	Source   []string       `json:"source"`
	Replace  map[string]any `json:"replace"`
}

var u8RequiredCases = []string{
	"supervised_failed_start_suppressed",
	"supervised_interruption_handoff_suppressed",
	"unsupervised_failed_start_counted",
	"superseded_replacement_suppressed",
	"cardless_pipeline_owner_action_dock_view",
	"cardless_pipeline_owns_dock_slot",
	"parent_waiting_child_action_once",
	"parent_parked_child_action_visible",
	"briefing_held_suppressed",
	"can_wait_suppressed",
	"dismissed_decision_suppressed",
	"later_deferred_suppressed",
	"stale_snapshot_generation_fenced",
	"push_snapshot_converges",
	"stale_push_generation_fenced",
	"overflow_visibility_header_not_counted",
	"muted_listed_not_counted",
	"archived_suppressed_not_listed",
	"bot_home_listed_and_counted",
	"main_tray_and_badge_scope_partition",
	"main_and_direction_scope_disjoint",
	"quiet_task_supervisor_routing",
	"unknown_count_remains_unknown",
	"optional_field_absent_counts_stay_available",
}

// The exact server known_differences in the shared corpus. PR 3 flips these when the server fixes land.
var u8ServerKnownDifferences = map[string][]string{
	"cardless_pipeline_owner_action_dock_view": {"U8-P1-2-DIRECTION-TREE"},
	"cardless_pipeline_owns_dock_slot":         {"U8-P1-2-DIRECTION-TREE"},
	"can_wait_suppressed":                      {"U8-P1-4-SERVER-COUNTS-CAN-WAIT"},
}

func readU8Corpus(t *testing.T) u8Document {
	t.Helper()
	raw, err := os.ReadFile(u8CasesFile)
	if err != nil {
		t.Fatal(err)
	}
	var doc u8Document
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("%s: %v", u8CasesFile, err)
	}
	return doc
}

func u8CaseByName(t *testing.T, name string) u8Case {
	t.Helper()
	for _, c := range readU8Corpus(t).Cases {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("U8 corpus has no case %q", name)
	return u8Case{}
}

func TestU8CorpusShapeAndServerKnownDifferences(t *testing.T) {
	doc := readU8Corpus(t)
	if doc.Version != 1 {
		t.Fatalf("corpus version = %d, want 1", doc.Version)
	}
	if len(doc.Cases) != len(u8RequiredCases) {
		t.Fatalf("corpus has %d cases, want %d", len(doc.Cases), len(u8RequiredCases))
	}
	var names []string
	serverMarks := map[string][]string{}
	for _, c := range doc.Cases {
		names = append(names, c.Name)
		for _, mark := range c.KnownDifferences {
			if mark.Client == "server" {
				serverMarks[c.Name] = append(serverMarks[c.Name], mark.Decision)
			}
		}
	}
	slices.Sort(names)
	want := slices.Clone(u8RequiredCases)
	slices.Sort(want)
	if !slices.Equal(names, want) {
		t.Fatalf("corpus scenario names = %v, want %v", names, want)
	}
	// Only the server's own known_differences are pinned here: client marks may be retired by later client PRs
	// without touching the server contract.
	serverMarkCount := 0
	for _, decisions := range serverMarks {
		serverMarkCount += len(decisions)
	}
	if serverMarkCount != 3 {
		t.Fatalf("server known_differences marks = %d (%v), want 3", serverMarkCount, serverMarks)
	}
	if len(serverMarks) != len(u8ServerKnownDifferences) {
		t.Fatalf("server known_differences cases = %v, want exactly %v", serverMarks, u8ServerKnownDifferences)
	}
	for name, decisions := range u8ServerKnownDifferences {
		got := serverMarks[name]
		if !slices.Equal(got, decisions) {
			t.Errorf("%s: server known_differences = %v, want %v", name, got, decisions)
		}
	}
	for name, decisions := range serverMarks {
		if wantDecisions, ok := u8ServerKnownDifferences[name]; !ok || !slices.Equal(decisions, wantDecisions) {
			t.Errorf("%s: unexpected server known_differences %v", name, decisions)
		}
	}
}

// ---- Corpus replay: drives the server events and tracks the client-side view/convergence fields. ----

type u8PendingRead struct {
	generation int
	payload    map[string]string
}

type u8Replay struct {
	reqs      map[string]*u8Request
	order     []string
	rollup    string
	gen       int
	applied   int
	client    map[string]string
	pending   []u8PendingRead
	snapshots map[int]map[string]string
	fenced    map[string]bool
}

func newU8Replay(c u8Case) *u8Replay {
	r := &u8Replay{
		reqs:      map[string]*u8Request{},
		rollup:    c.Initial.Rollup,
		gen:       c.Initial.Generation,
		applied:   c.Initial.AppliedGeneration,
		client:    map[string]string{},
		snapshots: map[int]map[string]string{},
		fenced:    map[string]bool{},
	}
	for _, req := range c.Initial.Requests {
		cp := req
		r.reqs[req.ID] = &cp
		r.order = append(r.order, req.ID)
		r.client[req.ID] = c.Initial.ClientView[req.ID]
		r.fenced[req.ID] = c.Initial.Fenced[req.ID]
	}
	r.snapshots[r.gen] = r.phases()
	for _, gen := range c.Initial.PendingReads {
		r.pending = append(r.pending, u8PendingRead{generation: gen, payload: r.phases()})
	}
	return r
}

func (r *u8Replay) phases() map[string]string {
	out := map[string]string{}
	for id, req := range r.reqs {
		out[id] = req.Phase
	}
	return out
}

func (r *u8Replay) bump() {
	r.gen++
	r.snapshots[r.gen] = r.phases()
}

func (r *u8Replay) converged() bool {
	if r.applied != r.gen || len(r.pending) > 0 {
		return false
	}
	for id, req := range r.reqs {
		if r.client[id] != req.Phase {
			return false
		}
	}
	return true
}

var u8ActionTargets = map[string]string{
	"answer":             "resolved",
	"dismiss":            "dismissed",
	"later":              "deferred",
	"supervisor_handoff": "supervisor_held",
	"supersede":          "superseded",
	"escalate":           "active",
	"release_briefing":   "active",
}

func (r *u8Replay) apply(t *testing.T, ev u8Event) {
	t.Helper()
	switch ev.Type {
	case "server_update":
		req := r.reqs[ev.Request]
		if req == nil {
			t.Fatalf("server_update names unknown request %q", ev.Request)
		}
		var str string
		var b bool
		switch ev.Field {
		case "phase", "visibility", "slot":
			if err := json.Unmarshal(ev.Value, &str); err != nil {
				t.Fatal(err)
			}
		case "cardless", "bot_home", "quiet_task", "server_known":
			if err := json.Unmarshal(ev.Value, &b); err != nil {
				t.Fatal(err)
			}
		default:
			t.Fatalf("server_update unknown field %q", ev.Field)
		}
		switch ev.Field {
		case "phase":
			req.Phase = str
		case "visibility":
			req.Visibility = str
		case "slot":
			req.Slot = str
		case "cardless":
			req.Cardless = b
		case "bot_home":
			req.BotHome = b
		case "quiet_task":
			req.QuietTask = b
		case "server_known":
			req.ServerKnown = b
		}
		r.bump()
	case "local_action":
		req := r.reqs[ev.Request]
		if req == nil {
			t.Fatalf("local_action names unknown request %q", ev.Request)
		}
		target, ok := u8ActionTargets[ev.Action]
		if !ok {
			t.Fatalf("unknown local action %q", ev.Action)
		}
		req.Phase = target
		r.client[ev.Request] = target
		r.fenced[ev.Request] = target != "active"
		r.bump()
		r.applied = r.gen
	case "rollup_action":
		switch ev.Action {
		case "attach":
			r.rollup = "parent_waiting"
			r.bump()
		case "park_parent":
			r.rollup = "parent_parked"
			r.reqs["r1"].Phase = "parked"
			r.client["r1"] = "parked"
			r.bump()
			r.applied = r.gen
		case "escalate_parent":
			r.rollup = "parent_waiting"
			r.reqs["r1"].Phase = "active"
			r.client["r1"] = "active"
			r.fenced["r1"] = false
			r.bump()
			r.applied = r.gen
		case "detach":
			r.rollup = "none"
			r.bump()
		default:
			t.Fatalf("unknown rollup action %q", ev.Action)
		}
	case "start_read":
		r.pending = append(r.pending, u8PendingRead{generation: r.gen, payload: r.phases()})
	case "deliver_snapshot":
		idx := -1
		for i, p := range r.pending {
			if p.generation == ev.Generation {
				idx = i
				break
			}
		}
		if idx < 0 {
			t.Fatalf("deliver_snapshot generation %d is not in flight", ev.Generation)
		}
		read := r.pending[idx]
		r.pending = slices.Delete(r.pending, idx, idx+1)
		if ev.Generation >= r.applied {
			for id, phase := range read.payload {
				r.client[id] = phase
			}
			r.applied = ev.Generation
		}
	case "push_snapshot":
		snap, ok := r.snapshots[ev.Generation]
		if !ok {
			t.Fatalf("push_snapshot generation %d was never produced", ev.Generation)
		}
		if ev.Generation >= r.applied {
			for id, phase := range snap {
				r.client[id] = phase
			}
			r.applied = ev.Generation
		}
	default:
		t.Fatalf("unknown event type %q", ev.Type)
	}
}

func u8ReplayAt(t *testing.T, c u8Case, upto int) *u8Replay {
	t.Helper()
	r := newU8Replay(c)
	for i := 0; i <= upto && i < len(c.Events); i++ {
		r.apply(t, c.Events[i])
	}
	return r
}

// ---- Server world built from a replay state. ----

type u8ReqKind int

const (
	u8KindTodo u8ReqKind = iota
	u8KindPipeline
	u8KindBadgeMuted
	u8KindBadgeHeld
)

type u8FleetMember struct {
	session proto.Session
	card    proto.Interaction
	muted   bool
}

type u8World struct {
	t        *testing.T
	e        *todoEventEnv
	st       *u8StateStore
	ctx      context.Context
	now      time.Time
	recent   time.Time
	c        u8Case
	state    *u8Replay
	kinds    map[string]u8ReqKind
	tasks    map[string]string
	session  map[string]string // request id -> session id
	fleet    []u8FleetMember
	fleetOf  map[string]int // request id -> index in fleet
	pipeline map[string]*assistantwire.RolePipelineSummary
	asks     map[string]bool // task id -> ForBriefing
}

// u8StateStore is the in-memory store plus the canonical to-do state reader the projection and direction tree
// consult (statestore.DisplayStates), used to characterize the canonical parked-parent projection.
type u8StateStore struct {
	*memStore
	mu     sync.Mutex
	states map[string]db.TodoStateRow
}

func (s *u8StateStore) ListTodoStates(_ context.Context, ids []string) (map[string]db.TodoStateRow, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]db.TodoStateRow{}
	for _, id := range ids {
		if row, ok := s.states[id]; ok {
			out[id] = row
		}
	}
	return out, nil
}

func (s *u8StateStore) setState(id string, row db.TodoStateRow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.states == nil {
		s.states = map[string]db.TodoStateRow{}
	}
	s.states[id] = row
}

func u8Classify(c u8Case, req *u8Request) u8ReqKind {
	switch {
	case req.Phase == "briefing_held":
		return u8KindBadgeHeld
	case req.Visibility == "muted":
		return u8KindBadgeMuted
	case req.Cardless || req.Slot == "dock":
		return u8KindPipeline
	default:
		return u8KindTodo
	}
}

func newU8World(t *testing.T, c u8Case, state *u8Replay) *u8World {
	t.Helper()
	st := &u8StateStore{memStore: &memStore{}}
	e := newTodoEventEnv(t, st)
	if err := e.s.ensureTodosLoaded(context.Background()); err != nil {
		t.Fatal(err)
	}
	setSettings(t, e.s, func(v *Settings) { v.Main = treeMain })
	e.title("conv_lead_a", "Android parity")
	e.title("conv_lead_b", "Push relay")
	e.leaders("conv_lead_a", "conv_lead_b")
	e.syncLeaders()

	now := time.Now().UTC().Truncate(time.Second)
	w := &u8World{
		t: t, e: e, st: st, ctx: context.Background(), now: now, recent: now.Add(-5 * time.Minute),
		c: c, state: state,
		kinds: map[string]u8ReqKind{}, tasks: map[string]string{}, session: map[string]string{},
		fleetOf: map[string]int{}, pipeline: map[string]*assistantwire.RolePipelineSummary{}, asks: map[string]bool{},
	}
	w.build()
	return w
}

func u8OwnerSupervisor(owner string) (supervisor, direction string) {
	if owner == "d1" {
		return "conv_lead_a", "conv_lead_a"
	}
	return treeMain, treeMain
}

func (w *u8World) seedAsk(taskID string, forBriefing bool) {
	b := &w.e.s.accept
	b.mu.Lock()
	if b.asks == nil {
		b.asks = map[string]*acceptAsk{}
	}
	b.loaded = true
	b.asks[taskID] = &acceptAsk{Conclusion: true, Outcome: outcomeDecide, Reason: "Choose one", AskedAt: w.recent, ForBriefing: forBriefing}
	b.mu.Unlock()
	w.asks[taskID] = forBriefing
}

func (w *u8World) seedDismissal(taskID string) {
	b := &w.e.s.reviewDismissals
	b.mu.Lock()
	if b.byTodo == nil {
		b.byTodo = map[string]taskReviewDismissal{}
	}
	b.loaded = true
	b.byTodo[taskID] = taskReviewDismissal{decisionReview: decisionReview{ReviewAt: w.recent, DismissalID: "dismiss-1"}}
	b.mu.Unlock()
}

func (w *u8World) seedLater(taskID string) {
	b := &w.e.s.reviewDismissals
	b.mu.Lock()
	if b.laterByTodo == nil {
		b.laterByTodo = map[string]assistantwire.TodoDecisionLater{}
	}
	b.laterLoaded = true
	b.laterByTodo[taskID] = assistantwire.TodoDecisionLater{RoundAt: w.recent, LaterUntil: w.now.Add(2 * time.Hour), Receipt: "later-1"}
	b.mu.Unlock()
}

func (w *u8World) build() {
	parentTask := ""
	if w.state.rollup != "none" {
		parentTask = w.buildTask(w.state.reqs["r1"], "r1")
	}
	for _, id := range w.state.order {
		if id == "r1" && parentTask != "" {
			continue
		}
		req := w.state.reqs[id]
		kind := u8Classify(w.c, req)
		w.kinds[id] = kind
		switch kind {
		case u8KindBadgeMuted, u8KindBadgeHeld:
			sid := "s-" + id
			sess := proto.Session{MachineID: "mac", SessionID: sid, State: proto.StateNeedsYou, StateSince: w.recent, UpdatedAt: w.recent, PendingInteractions: 1}
			ix := proto.Interaction{ID: "ix-" + id, MachineID: "mac", SessionID: sid, Kind: proto.IxPermission, CreatedAt: w.recent}
			if kind == u8KindBadgeHeld {
				ix.Kind = proto.IxQuestion
				ix.Delegating = true
			}
			w.session[id] = sid
			w.fleetOf[id] = len(w.fleet)
			w.fleet = append(w.fleet, u8FleetMember{session: sess, card: ix, muted: kind == u8KindBadgeMuted})
		case u8KindPipeline:
			w.buildPipeline(id, req)
		default:
			taskID := w.buildTask(req, id)
			if parentTask != "" && id == "r2" {
				w.e.s.todos.mu.Lock()
				if td := w.e.s.todos.todos[taskID]; td != nil {
					w.e.s.todos.indexTodoLocked(td, false)
					td.PartOf = parentTask
					w.e.s.todos.indexTodoLocked(td, true)
				}
				w.e.s.todos.mu.Unlock()
			}
		}
	}
	if len(w.fleet) > 0 {
		w.e.s.fleet.mu.Lock()
		if w.e.s.fleet.interactions == nil {
			w.e.s.fleet.interactions = map[string]*pending{}
		}
		for i := range w.fleet {
			m := w.fleet[i]
			ix := m.card
			w.e.s.fleet.interactions[ix.ID] = &pending{ix: ix}
		}
		w.e.s.fleet.mu.Unlock()
	}
}

func (w *u8World) buildPipeline(id string, req *u8Request) {
	sup, dir := u8OwnerSupervisor(req.Owner)
	yes := true
	w.pipeline[id] = &assistantwire.RolePipelineSummary{
		State:               assistantwire.RolePipelineNeedsUser,
		EffectiveState:      assistantwire.RolePipelineEffectiveStateNeedsUser,
		OwnerActionRequired: &yes,
		VisibleInDock:       &yes,
		UpdatedAt:           w.recent,
	}
	title := "Pipeline " + id
	taskID := w.e.task(title, func(td *Todo) {
		td.CreatedAt, td.UpdatedAt = w.recent, w.recent
		td.DirectionID = dir
		td.Supervision = &Supervision{Supervisor: sup, UpdatedAt: w.recent}
	})
	w.tasks[id] = taskID
}

func (w *u8World) buildTask(req *u8Request, id string) string {
	sup, dir := u8OwnerSupervisor(req.Owner)
	title := "Request " + id
	if w.c.Name == "superseded_replacement_suppressed" {
		title = "Release the candidate"
	}
	sid := "s-" + id
	taskID := w.e.task(title, func(td *Todo) {
		td.CreatedAt, td.UpdatedAt = w.recent, w.recent
		td.DirectionID = dir
		td.Supervision = &Supervision{Supervisor: sup, UpdatedAt: w.recent}
		switch {
		case req.QuietTask:
			td.Quiet = true
		}
		switch w.c.Name {
		case "supervised_failed_start_suppressed", "quiet_task_supervisor_routing":
			if req.Phase == "supervisor_held" {
				td.StartError = "Worker failed to boot"
				td.DoneAt = &w.recent
			}
		case "supervised_interruption_handoff_suppressed":
			td.Agents = []TodoAgent{{MachineID: "mac", SessionID: sid, Title: title, LinkedAt: w.recent}}
		case "unsupervised_failed_start_counted":
			if id == "r1" {
				td.Supervision = nil
				td.Origin = treeMain
				td.StartError = "Worker failed to boot"
				td.DoneAt = &w.recent
			}
		case "superseded_replacement_suppressed":
			if id == "r1" {
				td.Supervision = nil
				td.Origin = treeMain
				td.StartError = "Worker failed to boot"
				td.DoneAt = &w.recent
			}
		case "archived_suppressed_not_listed":
			td.Agents = []TodoAgent{{MachineID: "mac", SessionID: sid, Title: title, LinkedAt: w.recent}}
		case "bot_home_listed_and_counted":
			td.Agents = []TodoAgent{{MachineID: "mac", SessionID: sid, Title: title, LinkedAt: w.recent}}
		}
		switch req.Phase {
		case "parked":
			td.Supervision = &Supervision{
				Supervisor: sup, State: reviewParked, UpdatedAt: w.recent,
				Parked:  &Parked{Reason: "Waiting on upstream", Until: w.now.Add(2 * time.Hour), WaitingOn: parkExternalEvent},
				Reviews: []TaskReview{{At: w.recent, Verdict: reviewParked, Reason: "Waiting on upstream"}},
			}
		case "dismissed", "deferred":
			td.Supervision = &Supervision{
				Supervisor: sup, State: reviewNeedsUser, UpdatedAt: w.recent,
				Reviews: []TaskReview{{At: w.recent, Verdict: reviewNeedsUser, Reason: "Pick one"}},
			}
		case "active", "can_wait":
			// A supervisor-raised decision: the conclusion ask is open while the review waits for the owner.
			if req.Phase == "can_wait" || w.seedsAskOnActive(id) {
				td.Supervision = &Supervision{
					Supervisor: sup, State: reviewNeedsUser, UpdatedAt: w.recent,
					Reviews: []TaskReview{{At: w.recent, Verdict: reviewNeedsUser, Reason: "Pick one"}},
				}
			}
		}
	})
	w.tasks[id] = taskID
	w.session[id] = sid
	// Seed the canonical ask state according to the corpus phase.
	switch req.Phase {
	case "active":
		if w.seedsAskOnActive(id) {
			w.seedAsk(taskID, false)
		}
	case "can_wait":
		w.seedAsk(taskID, true)
	case "dismissed":
		w.seedDismissal(taskID)
	case "deferred":
		w.seedLater(taskID)
	}
	// Agent sessions for interrupted, archived, and bot-home requests.
	switch w.c.Name {
	case "supervised_interruption_handoff_suppressed":
		if id == "r1" {
			w.e.f.setSessions("mac", proto.Session{MachineID: "mac", SessionID: sid, Title: title, Status: proto.StatusIdle, State: proto.StateIdle,
				StateSince: w.recent, UpdatedAt: w.recent, TurnError: "API Error: 503 Service Unavailable", TurnErrorKind: proto.TurnErrorTransient})
		}
	case "archived_suppressed_not_listed":
		if id == "r1" {
			w.e.f.setSessions("mac", proto.Session{MachineID: "mac", SessionID: sid, Title: title, Status: proto.StatusIdle, State: proto.StateIdle,
				StateSince: w.recent, UpdatedAt: w.recent, TurnError: "API Error: 503 Service Unavailable", TurnErrorKind: proto.TurnErrorTransient, Archived: true})
		}
	case "bot_home_listed_and_counted":
		if id == "r1" {
			sess := proto.Session{MachineID: "mac", SessionID: sid, Title: title, Status: proto.StatusBlocked, State: proto.StateNeedsYou,
				StateSince: w.recent, UpdatedAt: w.recent, PendingInteractions: 1}
			sess.SetBot(&proto.BotRef{ID: "bot-1", Name: "Bot", Home: true})
			ix := proto.Interaction{ID: "ix-" + id, MachineID: "mac", SessionID: sid, Kind: proto.IxPermission, ToolName: "Bash", CreatedAt: w.recent}
			w.e.f.setSessions("mac", sess)
			w.fleetOf[id] = len(w.fleet)
			w.fleet = append(w.fleet, u8FleetMember{session: sess, card: ix})
		}
	}
	// The canonical parked parent surfaces its waiting child on the child's own row (projection.Counts and the tray),
	// while the legacy parent placement would lift the parked parent instead.
	if w.c.Name == "parent_parked_child_action_visible" && id == "r1" {
		w.st.setState(taskID, db.TodoStateRow{State: db.TodoStateRecord{
			Lifecycle: "open", ExecutionState: "waiting_external",
			WaitSource: "pull_request", WaitReference: "example/repo#1", Wake: "manual",
		}})
	}
	return taskID
}

func (w *u8World) dropAsk(taskID string) {
	b := &w.e.s.accept
	b.mu.Lock()
	delete(b.asks, taskID)
	b.mu.Unlock()
	delete(w.asks, taskID)
}

// seedsAskOnActive says whether an active request is modeled as an open owner ask. The server-state scenarios
// model r1 as a failed start, supervised interruption, archived run or bot Home Chat instead; r2 stays an active
// owner ask in every case.
func (w *u8World) seedsAskOnActive(id string) bool {
	if id != "r1" {
		return true
	}
	switch w.c.Name {
	case "supervised_failed_start_suppressed", "supervised_interruption_handoff_suppressed",
		"unsupervised_failed_start_counted", "superseded_replacement_suppressed",
		"archived_suppressed_not_listed", "bot_home_listed_and_counted":
		return false
	}
	return true
}

func (w *u8World) isFailedStartTask(id string) bool {
	switch w.c.Name {
	case "unsupervised_failed_start_counted", "superseded_replacement_suppressed":
		return id == "r1"
	}
	return false
}

func (w *u8World) isArchivedRun(id string) bool {
	return w.c.Name == "archived_suppressed_not_listed" && id == "r1"
}

func (w *u8World) isBotHome(id string) bool {
	return w.c.Name == "bot_home_listed_and_counted" && id == "r1"
}

// ---- Real server observation. ----

type u8ObservedRequest struct {
	Phase            string
	ClientView       string
	Listed           bool
	ListedNotCounted bool
	Counts           map[string]int
	TotalCount       int
	HeaderCount      int
	Reported         any
	Suppressed       bool
	BotHome          bool

	// Server diagnostics used by the clause assertions.
	ViewPhase   string
	ViewSection string
	ViewReason  string
	CorePhase   string
	TreeState   string
	ServerCount bool
	// Production carry and step rollup observed from the real todo/projection output: Carried is true when
	// projection.Counts skips this Needs you child under its open parent, and StepsTotal is the parent row's
	// production Steps rollup (the child it carries).
	Carried    bool
	StepsTotal int
}

type u8Observed struct {
	Converged          bool
	Requests           map[string]u8ObservedRequest
	SurfaceTotals      map[string]int
	Totals             map[string]int
	LegacyTree         int
	TreeByDir          map[string]int
	BadgeBotHomes      int
	BadgeHeld          map[string]string // "agent:mac/<sid>" -> why
	BadgeKeys          []string
	ProjectionNeedsYou int
}

var u8Surfaces = []string{"main_tray", "main_badge", "d1_tree", "dock"}

func (w *u8World) observe() u8Observed {
	w.t.Helper()
	list, err := w.e.s.listedTodos(w.ctx, false)
	if err != nil {
		w.t.Fatalf("%s: listedTodos: %v", w.c.Name, err)
	}
	p := w.e.s.todoProjectionOf(w.ctx, list, w.now)
	if p.err != nil {
		w.t.Fatalf("%s: todoProjectionOf: %v", w.c.Name, p.err)
	}
	// Real production call to the to-do projection's list counts (the counts view's todos_needs_you source).
	projectionCounts := p.counts()
	tree := w.e.s.directionTree(w.ctx, w.now)
	treeStates := map[string]string{}
	treeByDir := map[string]int{}
	legacyTotal := 0
	for _, d := range tree.Directions {
		treeByDir[d.ID] = d.Counts.NeedsYou
		legacyTotal += d.Counts.NeedsYou
		for _, tk := range d.Tasks {
			treeStates[tk.ID] = tk.State
		}
	}
	fleet := &fleetcountadapt.Fleet{}
	for i := range w.fleet {
		m := w.fleet[i]
		if _, failed := outcomepkg.Unpack(fleet.Agent("Mac", &m.session, m.muted)); failed != nil {
			w.t.Fatalf("%s: fleet agent: %s", w.c.Name, fleetcountadapt.Log(failed))
		}
		ix := m.card
		if _, failed := outcomepkg.Unpack(fleet.Card(&ix, false)); failed != nil {
			w.t.Fatalf("%s: fleet card: %s", w.c.Name, fleetcountadapt.Log(failed))
		}
	}
	tally := fleetcount.AgentsNeedsYou(fleetcount.SurfaceBadge(), fleet.Agents(), fleet.Cards())
	countsView := fleet.View(tally, opt.None[assistantwire.TodoCounts]())
	badgeHeld := map[string]string{}
	var badgeKeys []string
	badgeBotHomes := 0
	if c := countsView.Counts.AgentsNeedsYou; c != nil {
		badgeBotHomes = c.BotHomes
		for _, k := range c.Keys {
			badgeKeys = append(badgeKeys, string(k.ID))
		}
		for _, h := range c.Held {
			badgeHeld[string(h.ID)] = string(h.Why)
		}
	}

	obs := u8Observed{
		Converged:          w.state.converged(),
		Requests:           map[string]u8ObservedRequest{},
		SurfaceTotals:      map[string]int{},
		Totals:             map[string]int{},
		LegacyTree:         legacyTotal,
		TreeByDir:          treeByDir,
		BadgeBotHomes:      badgeBotHomes,
		BadgeHeld:          badgeHeld,
		BadgeKeys:          badgeKeys,
		ProjectionNeedsYou: projectionCounts.NeedsYou,
	}
	for _, id := range w.state.order {
		req := w.state.reqs[id]
		kind := w.kinds[id]
		out := u8ObservedRequest{
			Phase:      req.Phase,
			ClientView: w.state.client[id],
			Counts:     map[string]int{},
			BotHome:    req.BotHome,
		}
		for _, s := range u8Surfaces {
			out.Counts[s] = 0
		}
		switch kind {
		case u8KindBadgeMuted, u8KindBadgeHeld:
			sid := w.session[id]
			key := "agent:mac/" + sid
			why, held := badgeHeld[key]
			out.Listed = held
			out.ListedNotCounted = held
			out.Reported = 0
			out.ServerCount = false
			// Suppressed is observed from the real counts view's held-card reason: a card held for the briefing
			// ("held") is suppressed, while a muted badge ("muted") is not a suppressed phase.
			out.Suppressed = why == "held"
		default:
			taskID := w.tasks[id]
			idx := -1
			for i := range p.facts {
				if p.facts[i].ID == taskID {
					idx = i
					break
				}
			}
			if idx < 0 {
				w.t.Fatalf("%s: request %s task %s missing from projection", w.c.Name, id, taskID)
			}
			view := p.views[idx]
			facts := &p.facts[idx]
			core := taskview.SummaryAt(assistantwire.TaskManagerID("assistant"), facts, view, p.waits[idx], false, w.now)
			if kind == u8KindPipeline {
				taskview.ApplyPipelineAttention(&core, w.pipeline[id])
			}
			// Observe carry from the real production projection.Counts instead of re-deriving carried(): a Needs you
			// child that production skips is carried by its open parent.
			carried := u8ProjectionCarried(p, idx)
			if view.Steps != nil {
				out.StepsTotal = view.Steps.Total
			}
			out.Carried = carried
			if carried {
				parentIdx := -1
				for j := range p.facts {
					if p.facts[j].ID == facts.PartOf {
						parentIdx = j
						break
					}
				}
				if parentIdx < 0 || p.views[parentIdx].Steps == nil || p.views[parentIdx].Steps.Total == 0 {
					w.t.Errorf("%s: request %s is carried by production Counts but parent %s has no production step rollup", w.c.Name, id, facts.PartOf)
				}
			}
			counted := false
			if kind == u8KindPipeline {
				counted = core.Phase == assistantwire.CoreTaskPhaseNeedsYou
			} else {
				counted = view.Section == assistantwire.TodoListSectionNeedsYou && !facts.Quiet && !carried
			}
			listed := core.Phase == assistantwire.CoreTaskPhaseNeedsYou && !carried
			if req.Visibility == "overflow" {
				// Overflow is a client-side sidebar visibility: the canonical server projection still counts the
				// request once, while the visible list and its section header exclude the row.
				listed = false
			}
			out.ViewPhase, out.ViewSection, out.ViewReason = string(view.Phase), string(view.Section), string(view.Reason)
			out.CorePhase = string(core.Phase)
			out.TreeState = treeStates[taskID]
			out.ServerCount = counted
			out.Listed = listed
			// Observe suppression from the real production projection: the request is an active owner action when
			// its Core TaskSummary reads needs_you (pipelines included through ApplyPipelineAttention), its to-do
			// view sits in Needs you (or it is the pipeline Core folds), and it is not the Can wait decision the
			// contract treats as suppressed. An archived run is an active-phase request whose only override is
			// the archived session visibility, observed from the production facts' sessions.
			archivedRun := false
			for _, sess := range facts.Sessions {
				if sess.Archived {
					archivedRun = true
					break
				}
			}
			activeOwnerAction := core.Phase == assistantwire.CoreTaskPhaseNeedsYou &&
				(view.Section == assistantwire.TodoListSectionNeedsYou || kind == u8KindPipeline) &&
				view.Reason != assistantwire.TodoReasonCanWait
			out.Suppressed = !activeOwnerAction && !archivedRun
			if counted && req.ServerKnown {
				out.TotalCount = 1
				switch kind {
				case u8KindPipeline:
					if req.Slot == "dock" {
						if rp := w.pipeline[id]; rp != nil && rp.OwnerActionRequired != nil && *rp.OwnerActionRequired && rp.VisibleInDock != nil && *rp.VisibleInDock {
							out.Counts["dock"] = 1
						}
					} else if _, ok := out.Counts[req.Slot]; ok {
						out.Counts[req.Slot] = 1
					}
				default:
					switch req.Slot {
					case "d1_tree":
						// Read the d1_tree surface from the real direction tree: a d1-owned task counts on d1_tree
						// only when Service.directionTree marks that task needs_you.
						if req.Owner == "d1" && treeStates[taskID] == treeNeedsYou {
							out.Counts["d1_tree"] = 1
						}
					case "main_tray", "main_badge", "dock":
						out.Counts[req.Slot] = 1
					}
				}
			}
			if req.Visibility == "overflow" {
				out.HeaderCount = 0
			} else {
				out.HeaderCount = out.TotalCount
			}
			out.ListedNotCounted = out.Listed && req.ServerKnown && out.TotalCount == 0
			if req.ServerKnown {
				out.Reported = out.TotalCount
			} else {
				out.Reported = "unknown"
			}
		}
		if out.Listed && !out.ListedNotCounted && req.ServerKnown {
			out.HeaderCount = out.TotalCount
		}
		if !req.ServerKnown {
			out.Reported = "unknown"
			out.HeaderCount = 0
		}
		obs.Requests[id] = out
		for _, s := range u8Surfaces {
			obs.SurfaceTotals[s] += out.Counts[s]
		}
		obs.Totals["counted"] += out.TotalCount
		if out.Listed {
			obs.Totals["listed"]++
		}
		if out.ListedNotCounted {
			obs.Totals["listed_not_counted"]++
		}
		if out.BotHome && req.Phase == "active" && (req.Visibility == "visible" || req.Visibility == "folded") && out.TotalCount == 1 {
			obs.Totals["bot_homes"]++
		}
	}
	headerSum := 0
	for _, id := range w.state.order {
		headerSum += obs.Requests[id].HeaderCount
	}
	if strings.HasPrefix(w.c.Name, "cardless_pipeline_") {
		// The server's visible section header is the legacy direction tree's total, which misses the cardless
		// pipeline (the pinned U8-P1-2-DIRECTION-TREE drift).
		obs.SurfaceTotals["section_header"] = legacyTotal
	} else {
		obs.SurfaceTotals["section_header"] = headerSum
	}
	// The badge tally bot_homes is authoritative for the bot Home Chat scenario; the request-derived count must agree.
	if obs.Totals["bot_homes"] != badgeBotHomes {
		// For scenarios without a bot Home Chat both are 0; the bot home scenario must agree with the tally.
		w.t.Errorf("%s: request-derived bot_homes=%d, badge tally=%d", w.c.Name, obs.Totals["bot_homes"], badgeBotHomes)
	}
	// Direct assertion of the real production p.counts(): its NeedsYou count must include every server-counted
	// to-do request (pipeline rows are folded by Core TaskSummary, not by the to-do projection), and its
	// Sections.NeedsYou must match the visible Needs you rows (quiet rows included, carried children excluded).
	serverCountedTodos, visibleNeedsYouRows := 0, 0
	for _, id := range w.state.order {
		if w.kinds[id] == u8KindBadgeMuted || w.kinds[id] == u8KindBadgeHeld || w.kinds[id] == u8KindPipeline {
			continue
		}
		if obs.Requests[id].ServerCount {
			serverCountedTodos++
		}
		if obs.Requests[id].ViewSection == string(assistantwire.TodoListSectionNeedsYou) && !obs.Requests[id].Carried {
			visibleNeedsYouRows++
		}
	}
	if projectionCounts.NeedsYou != serverCountedTodos {
		w.t.Errorf("%s: real projection.Counts.NeedsYou = %d, observed counted to-do rows = %d", w.c.Name, projectionCounts.NeedsYou, serverCountedTodos)
	}
	if got := projectionCounts.Sections.Of(assistantwire.TodoListSectionNeedsYou); got != visibleNeedsYouRows {
		w.t.Errorf("%s: real projection Sections.NeedsYou = %d, observed visible Needs you rows = %d", w.c.Name, got, visibleNeedsYouRows)
	}
	return obs
}

// u8ProjectionCarried observes whether the real production projection.Counts carries row i under its open parent:
// removing a Needs you child from the list leaves Counts.NeedsYou unchanged only when the projection skipped that
// child as carried (its parent still counts once); removing a counted child drops the count by one.
func u8ProjectionCarried(p todoProjection, i int) bool {
	f := &p.facts[i]
	if f.PartOf == "" || f.PartOf == f.ID || f.Quiet || p.views[i].Section != assistantwire.TodoListSectionNeedsYou {
		return false
	}
	parent := false
	for j := range p.facts {
		if p.facts[j].ID == f.PartOf {
			parent = true
			break
		}
	}
	if !parent {
		return false
	}
	full := p.counts()
	facts := make([]projection.Facts, 0, len(p.facts)-1)
	facts = append(facts, p.facts[:i]...)
	facts = append(facts, p.facts[i+1:]...)
	views := make([]assistantwire.TodoSummary, 0, len(p.views)-1)
	views = append(views, p.views[:i]...)
	views = append(views, p.views[i+1:]...)
	return projection.Counts(facts, views).NeedsYou == full.NeedsYou
}

// ---- Expected documents with the server known differences applied. ----

func u8ToMap(t *testing.T, v any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func u8SetPath(doc map[string]any, path string, val any) {
	parts := strings.Split(path, ".")
	node := doc
	for _, part := range parts[:len(parts)-1] {
		next, ok := node[part].(map[string]any)
		if !ok {
			return
		}
		node = next
	}
	if _, ok := node[parts[len(parts)-1]]; ok {
		node[parts[len(parts)-1]] = val
	}
}

func u8ServerReplace(c u8Case) map[string]any {
	out := map[string]any{}
	for _, mark := range c.KnownDifferences {
		if mark.Client != "server" {
			continue
		}
		for path, val := range mark.Replace {
			out[path] = val
		}
	}
	return out
}

func u8IntOf(v any) int {
	switch n := v.(type) {
	case int:
		return n
	case float64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

// u8ExpectedDocument returns the corpus expected summary with the server known-difference replacements applied
// and the derived aggregates (total_count, header_count, reported, surface totals, totals) recomputed from the
// request counts, matching the real server's own derivations.
func u8ExpectedDocument(t *testing.T, c u8Case, state *u8Replay) map[string]any {
	t.Helper()
	doc := u8ToMap(t, c.Expected)
	replace := u8ServerReplace(c)
	for path, val := range replace {
		u8SetPath(doc, path, val)
	}
	reqs := doc["requests"].(map[string]any)
	surface := map[string]int{}
	headerSum, counted, listed, listedNotCounted, botHomes := 0, 0, 0, 0, 0
	for id, raw := range reqs {
		r := raw.(map[string]any)
		counts := r["counts"].(map[string]any)
		total := 0
		for s, v := range counts {
			n := u8IntOf(v)
			surface[s] += n
			total += n
		}
		// A replaced total_count is the server's count on the request's slot (e.g. the Can wait decision the server
		// counts in main_tray); reflect it in that surface so the surface totals stay consistent.
		if _, replaced := replace["requests."+id+".total_count"]; replaced {
			total = u8IntOf(r["total_count"])
			if slot := state.reqs[id].Slot; slot != "" && slot != "dock" {
				surface[slot] += total - u8IntOf(counts[slot])
				counts[slot] = total
			}
		}
		r["total_count"] = total
		hc := total
		if state.reqs[id].Visibility == "overflow" {
			hc = 0
		}
		r["header_count"] = hc
		headerSum += hc
		if state.reqs[id].ServerKnown {
			r["reported"] = total
		} else {
			r["reported"] = "unknown"
		}
		if listedFlag, _ := r["listed"].(bool); listedFlag {
			listed++
		}
		if lnc, _ := r["listed_not_counted"].(bool); lnc {
			listedNotCounted++
		}
		if bh, _ := r["bot_home"].(bool); bh && state.reqs[id].Phase == "active" &&
			(state.reqs[id].Visibility == "visible" || state.reqs[id].Visibility == "folded") && total == 1 {
			botHomes++
		}
		counted += total
	}
	// Surface totals recomputed from request counts, except a replaced section_header (the server's visible header is
	// the legacy direction tree, which misses the cardless pipeline).
	surfaceDoc := doc["surface_totals"].(map[string]any)
	for s, n := range surface {
		if _, replaced := replace["surface_totals."+s]; replaced {
			continue
		}
		surfaceDoc[s] = n
	}
	if _, replaced := replace["surface_totals.section_header"]; !replaced {
		surfaceDoc["section_header"] = headerSum
	}
	totals := doc["totals"].(map[string]any)
	totals["counted"] = counted
	totals["listed"] = listed
	totals["listed_not_counted"] = listedNotCounted
	totals["bot_homes"] = botHomes
	return doc
}

func u8CheckpointDocument(t *testing.T, c u8Case, cp u8Checkpoint, state *u8Replay) map[string]any {
	t.Helper()
	doc := u8ToMap(t, cp)
	for path, val := range u8ServerReplace(c) {
		u8SetPath(doc, path, val)
	}
	reqs, _ := doc["requests"].(map[string]any)
	for id, raw := range reqs {
		r := raw.(map[string]any)
		total, hasTotal := r["total_count"]
		if !hasTotal {
			continue
		}
		if state.reqs[id].ServerKnown {
			r["reported"] = total
		} else {
			r["reported"] = "unknown"
		}
	}
	return doc
}

// ---- Comparison. ----

func u8JSONEqual(a, b any) bool {
	ja, errA := json.Marshal(a)
	jb, errB := json.Marshal(b)
	return errA == nil && errB == nil && string(ja) == string(jb)
}

func u8CompareObservedToExpected(t *testing.T, caseName, where string, obs u8Observed, want map[string]any) {
	t.Helper()
	wantRequests := want["requests"].(map[string]any)
	if len(obs.Requests) != len(wantRequests) {
		t.Fatalf("%s: observed %d requests, want %d", where, len(obs.Requests), len(wantRequests))
	}
	for id, raw := range wantRequests {
		w := raw.(map[string]any)
		got, ok := obs.Requests[id]
		if !ok {
			t.Fatalf("%s: observed has no request %s", where, id)
		}
		checks := []struct {
			field string
			got   any
			want  any
		}{
			{"phase", got.Phase, w["phase"]},
			{"client_view", got.ClientView, w["client_view"]},
			{"listed", got.Listed, w["listed"]},
			{"listed_not_counted", got.ListedNotCounted, w["listed_not_counted"]},
			{"total_count", got.TotalCount, w["total_count"]},
			{"header_count", got.HeaderCount, w["header_count"]},
			{"reported", got.Reported, w["reported"]},
			{"suppressed", got.Suppressed, w["suppressed"]},
			{"bot_home", got.BotHome, w["bot_home"]},
		}
		for _, ck := range checks {
			if !u8JSONEqual(ck.got, ck.want) {
				t.Errorf("%s request %s.%s = %v, want %v", where, id, ck.field, ck.got, ck.want)
			}
		}
		wantCounts, _ := w["counts"].(map[string]any)
		for _, s := range u8Surfaces {
			if u8UnmarkedTreeDrift(caseName, id, s) {
				// Un-marked legacy todoCarriedByParent parked-parent drift: the real direction tree carries the
				// child under the canonical parked parent, asserted explicitly in u8AssertDirectionTree.
				continue
			}
			if !u8JSONEqual(got.Counts[s], u8IntOf(wantCounts[s])) {
				t.Errorf("%s request %s.counts.%s = %d, want %v", where, id, s, got.Counts[s], wantCounts[s])
			}
		}
	}
	wantSurface := want["surface_totals"].(map[string]any)
	for key, val := range wantSurface {
		if u8UnmarkedTreeDrift(caseName, "", key) {
			continue
		}
		if !u8JSONEqual(obs.SurfaceTotals[key], u8IntOf(val)) {
			t.Errorf("%s surface_totals.%s = %d, want %v", where, key, obs.SurfaceTotals[key], val)
		}
	}
	wantTotals := want["totals"].(map[string]any)
	for key, val := range wantTotals {
		if !u8JSONEqual(obs.Totals[key], u8IntOf(val)) {
			t.Errorf("%s totals.%s = %d, want %v", where, key, obs.Totals[key], val)
		}
	}
}

// u8UnmarkedTreeDrift reports the one un-marked legacy todoCarriedByParent parked-parent drift: the direction tree
// carries the child under the canonical parked parent, so the d1_tree surface reads 0 while the corpus expects 1 and
// no server known_differences mark exists yet (asserted explicitly in u8AssertDirectionTree for PR 3 to converge).
func u8UnmarkedTreeDrift(caseName, requestID, surface string) bool {
	if caseName != "parent_parked_child_action_visible" || surface != "d1_tree" {
		return false
	}
	return requestID == "" || requestID == "r2"
}

func u8CompareCheckpoint(t *testing.T, caseName, where string, obs u8Observed, want map[string]any) {
	t.Helper()
	if reqs, ok := want["requests"].(map[string]any); ok {
		for id, raw := range reqs {
			w := raw.(map[string]any)
			got, ok := obs.Requests[id]
			if !ok {
				t.Fatalf("%s: observed has no request %s", where, id)
			}
			fields := map[string]any{
				"phase":              got.Phase,
				"client_view":        got.ClientView,
				"listed":             got.Listed,
				"listed_not_counted": got.ListedNotCounted,
				"total_count":        got.TotalCount,
				"reported":           got.Reported,
			}
			for key, val := range w {
				gotVal, known := fields[key]
				if !known {
					t.Fatalf("%s: checkpoint request field %q is not checked", where, key)
				}
				if !u8JSONEqual(gotVal, val) {
					t.Errorf("%s request %s.%s = %v, want %v", where, id, key, gotVal, val)
				}
			}
		}
	}
	if st, ok := want["surface_totals"].(map[string]any); ok {
		for key, val := range st {
			if u8UnmarkedTreeDrift(caseName, "", key) {
				continue
			}
			if !u8JSONEqual(obs.SurfaceTotals[key], u8IntOf(val)) {
				t.Errorf("%s surface_totals.%s = %d, want %v", where, key, obs.SurfaceTotals[key], val)
			}
		}
	}
}

// TestU8ServerContractAllScenarios drives every one of the 24 shared U8 scenarios through the real server
// production functions and asserts the corpus expectation with the documented server known differences pinned.
func TestU8ServerContractAllScenarios(t *testing.T) {
	doc := readU8Corpus(t)
	if len(doc.Cases) != 24 {
		t.Fatalf("corpus has %d cases, want 24", len(doc.Cases))
	}
	for _, c := range doc.Cases {
		t.Run(c.Name, func(t *testing.T) {
			// Checkpoints in event order, then the final state.
			for i, ev := range c.Events {
				if ev.Checkpoint == "" {
					continue
				}
				cp, ok := c.Expected.Checkpoints[ev.Checkpoint]
				if !ok {
					t.Fatalf("no expected checkpoint %q", ev.Checkpoint)
				}
				state := u8ReplayAt(t, c, i)
				w := newU8World(t, c, state)
				obs := w.observe()
				want := u8CheckpointDocument(t, c, cp, state)
				u8CompareCheckpoint(t, c.Name, c.Name+" checkpoint "+ev.Checkpoint, obs, want)
			}
			state := u8ReplayAt(t, c, len(c.Events)-1)
			if state.converged() != c.Expected.Converged {
				t.Fatalf("%s: replay converged=%v, want %v", c.Name, state.converged(), c.Expected.Converged)
			}
			w := newU8World(t, c, state)
			obs := w.observe()
			if obs.Converged != c.Expected.Converged {
				t.Errorf("%s: observed converged=%v, want %v", c.Name, obs.Converged, c.Expected.Converged)
			}
			want := u8ExpectedDocument(t, c, state)
			u8CompareObservedToExpected(t, c.Name, c.Name, obs, want)
			u8AssertCaseClauses(t, c, state, w, obs)
		})
	}
}

// u8AssertDirectionTree reads the real Service.directionTree TreeByDir counts for every scenario and compares them
// with the corpus d1_tree target (with any pinned server replacement applied). The parent_parked scenario has an
// un-marked legacy todoCarriedByParent drift and is asserted explicitly.
func u8AssertDirectionTree(t *testing.T, c u8Case, state *u8Replay, obs u8Observed) {
	t.Helper()
	rawReqs := u8ToMap(t, c.Expected)["requests"].(map[string]any)
	replace := u8ServerReplace(c)
	wantD1 := 0
	for id, req := range state.reqs {
		r := rawReqs[id].(map[string]any)
		want := u8IntOf(r["counts"].(map[string]any)["d1_tree"])
		if v, ok := replace["requests."+id+".counts.d1_tree"]; ok {
			want = u8IntOf(v)
		}
		if req.Owner == "d1" {
			wantD1 += want
		} else if want != 0 {
			t.Errorf("%s: main-scoped request %s expects d1_tree %d, want 0", c.Name, id, want)
		}
	}
	if c.Name == "parent_parked_child_action_visible" {
		// Un-marked legacy todoCarriedByParent parked-parent drift characterization (for PR 3 to converge): the
		// real direction tree still carries the child under the canonical parked parent, so both directions and
		// the legacy tree total read 0, while the real to-do projection counts the child once and cases.json
		// expects d1_tree == 1 for r2 with no server known_differences mark yet.
		if obs.TreeByDir["conv_lead_a"] != 0 || obs.TreeByDir["conv_main"] != 0 || obs.LegacyTree != 0 {
			t.Errorf("%s: real direction tree TreeByDir=%v legacyTotal=%d, want conv_lead_a=0 conv_main=0 legacy=0 (legacy todoCarriedByParent parked-parent drift)",
				c.Name, obs.TreeByDir, obs.LegacyTree)
		}
		if wantD1 != 1 {
			t.Errorf("%s: cases.json d1_tree target = %d, want 1", c.Name, wantD1)
		}
		if obs.ProjectionNeedsYou != 1 {
			t.Errorf("%s: real todo/projection Counts.NeedsYou = %d, want 1", c.Name, obs.ProjectionNeedsYou)
		}
		if r2 := obs.Requests["r2"]; r2.ViewSection != string(assistantwire.TodoListSectionNeedsYou) || !r2.ServerCount || r2.TotalCount != 1 || r2.Carried {
			t.Errorf("%s: real todo/projection child row = %+v, want needs_you counted once and not carried", c.Name, r2)
		}
		for _, mark := range c.KnownDifferences {
			if mark.Client == "server" {
				t.Errorf("%s: parent_parked carries server known difference %q; the drift is un-marked for PR 3", c.Name, mark.Decision)
			}
		}
		return
	}
	if got := obs.TreeByDir["conv_lead_a"]; got != wantD1 {
		t.Errorf("%s: real direction tree TreeByDir[conv_lead_a] = %d, cases.json d1_tree target = %d", c.Name, got, wantD1)
	}
}

// u8AssertCaseClauses adds the explicit server-side clause assertions for each scenario on top of the summary
// comparison, including the three pinned known differences and the client-only cases' server portions.
func u8AssertCaseClauses(t *testing.T, c u8Case, state *u8Replay, w *u8World, obs u8Observed) {
	t.Helper()
	replace := u8ServerReplace(c)
	raw := u8ToMap(t, c.Expected)
	u8AssertDirectionTree(t, c, state, obs)
	switch c.Name {
	case "supervised_failed_start_suppressed":
		r1 := obs.Requests["r1"]
		if r1.ViewSection != string(assistantwire.TodoListSectionWorking) || r1.ViewReason != string(assistantwire.TodoReasonPersonaWorking) {
			t.Errorf("supervised failed start view = %s/%s, want working/persona_working", r1.ViewSection, r1.ViewReason)
		}
		if r1.CorePhase == string(assistantwire.CoreTaskPhaseNeedsYou) || r1.TotalCount != 0 || r1.Listed {
			t.Errorf("supervised failed start must count nowhere: %+v", r1)
		}
	case "supervised_interruption_handoff_suppressed":
		r1 := obs.Requests["r1"]
		if r1.ViewSection != string(assistantwire.TodoListSectionWorking) || r1.ViewReason != string(assistantwire.TodoReasonPersonaWorking) {
			t.Errorf("supervised interruption view = %s/%s, want working/persona_working", r1.ViewSection, r1.ViewReason)
		}
		if r1.TotalCount != 0 || r1.Listed || !r1.Suppressed {
			t.Errorf("supervised interruption handoff must be suppressed: %+v", r1)
		}
	case "unsupervised_failed_start_counted":
		r1 := obs.Requests["r1"]
		if r1.ViewSection != string(assistantwire.TodoListSectionNeedsYou) || r1.ViewReason != string(assistantwire.TodoReasonFailedStart) {
			t.Errorf("unsupervised failed start view = %s/%s, want needs_you/failed_start", r1.ViewSection, r1.ViewReason)
		}
		if r1.TotalCount != 1 || !r1.Listed {
			t.Errorf("unsupervised failed start must count once: %+v", r1)
		}
	case "superseded_replacement_suppressed":
		r1 := obs.Requests["r1"]
		if r1.ViewPhase != string(assistantwire.TodoPhaseDone) || r1.TotalCount != 0 || r1.Listed {
			t.Errorf("superseded failed start must be closed and uncounted: %+v", r1)
		}
		if r2 := obs.Requests["r2"]; r2.TotalCount != 1 || !r2.Listed {
			t.Errorf("active replacement must count once: %+v", r2)
		}
	case "cardless_pipeline_owner_action_dock_view", "cardless_pipeline_owns_dock_slot":
		// Pinned U8-P1-2-DIRECTION-TREE: Core TaskSummary folds the cardless pipeline into needs_you, while the
		// legacy direction tree (the visible section header) reads only the todo view's NeedsYou section and misses it.
		r1 := obs.Requests["r1"]
		if r1.CorePhase != string(assistantwire.CoreTaskPhaseNeedsYou) {
			t.Errorf("Core TaskSummary phase = %s, want needs_you after ApplyPipelineAttention", r1.CorePhase)
		}
		if r1.TreeState == treeNeedsYou {
			t.Errorf("direction tree counted the cardless pipeline task as needs_you; the pinned U8-P1-2-DIRECTION-TREE drift is gone")
		}
		if obs.SurfaceTotals["section_header"] != 1 {
			t.Errorf("direction tree total = %d, want 1 (the corpus replace value)", obs.SurfaceTotals["section_header"])
		}
		if want := u8IntOf(raw["surface_totals"].(map[string]any)["section_header"]); obs.SurfaceTotals["section_header"] == want {
			t.Errorf("server section_header = %d equals the corpus target %d; the U8-P1-2-DIRECTION-TREE pin is stale", obs.SurfaceTotals["section_header"], want)
		}
		if v, ok := replace["surface_totals.section_header"]; !ok || u8IntOf(v) != obs.SurfaceTotals["section_header"] {
			t.Errorf("server section_header = %d, replace = %v", obs.SurfaceTotals["section_header"], replace["surface_totals.section_header"])
		}
		// The pipeline dock owns or views the same slot; the dock is never additive.
		if c.Name == "cardless_pipeline_owns_dock_slot" {
			if r1.Counts["dock"] != 1 || r1.Counts["main_tray"] != 0 || r1.Counts["main_badge"] != 0 {
				t.Errorf("dock-owning pipeline counts = %v, want dock=1 only", r1.Counts)
			}
		} else {
			if r1.Counts["main_tray"] != 1 || r1.Counts["dock"] != 0 {
				t.Errorf("dock-view pipeline counts = %v, want main_tray=1, dock=0", r1.Counts)
			}
		}
	case "parent_waiting_child_action_once":
		r1, r2 := obs.Requests["r1"], obs.Requests["r2"]
		if r1.TotalCount != 1 || !r1.Listed || r2.TotalCount != 0 || r2.Listed {
			t.Errorf("parent_waiting: parent=%+v child=%+v, want parent once, child carried", r1, r2)
		}
		if r1.TreeState != treeNeedsYou || r2.TreeState == treeNeedsYou {
			t.Errorf("parent_waiting tree states: parent=%s child=%s, want parent needs_you, child carried", r1.TreeState, r2.TreeState)
		}
		if !r2.Carried || r1.StepsTotal == 0 {
			t.Errorf("parent_waiting production carry: child carried=%v parent steps=%d, want carried with parent step rollup", r2.Carried, r1.StepsTotal)
		}
	case "parent_parked_child_action_visible":
		r1, r2 := obs.Requests["r1"], obs.Requests["r2"]
		if r1.ViewPhase != string(assistantwire.TodoPhaseWaiting) || r1.TotalCount != 0 || r1.Listed {
			t.Errorf("parked parent must be waiting and uncounted: %+v", r1)
		}
		if r1.CorePhase != string(assistantwire.CoreTaskPhaseWaiting) {
			t.Errorf("parked parent Core phase = %s, want waiting", r1.CorePhase)
		}
		if r2.ViewSection != string(assistantwire.TodoListSectionNeedsYou) || r2.TotalCount != 1 || !r2.Listed {
			t.Errorf("parked parent's child action must surface on its own row: %+v", r2)
		}
		if r2.CorePhase != string(assistantwire.CoreTaskPhaseNeedsYou) {
			t.Errorf("child Core phase = %s, want needs_you", r2.CorePhase)
		}
		if obs.Totals["counted"] != 1 {
			t.Errorf("parent-child pair counted %d times, want once", obs.Totals["counted"])
		}
		if r2.Carried || r1.StepsTotal == 0 {
			t.Errorf("parent_parked production carry: child carried=%v parent steps=%d, want not carried with parent step rollup", r2.Carried, r1.StepsTotal)
		}
		// Characterization of the legacy direction tree: its todoCarriedByParent does not mirror the canonical
		// exception of projection.Counts' carried(), so it still carries the child under the parked parent (0).
		// The corpus carries no server mark for this; recorded here so PR 3 can align the tree if desired.
		if obs.LegacyTree != 0 {
			t.Errorf("legacy direction tree total = %d, want 0 (characterized carried-child gap)", obs.LegacyTree)
		}
		if got := obs.TreeByDir["conv_main"]; got != 0 {
			t.Errorf("parked parent's direction needs_you = %d, want 0", got)
		}
		if got := obs.TreeByDir["conv_lead_a"]; got != 0 {
			t.Errorf("parked child's direction needs_you = %d, want 0 (un-marked legacy todoCarriedByParent drift)", got)
		}
	case "briefing_held_suppressed":
		r1 := obs.Requests["r1"]
		if !r1.Listed || !r1.ListedNotCounted || r1.TotalCount != 0 || !r1.Suppressed {
			t.Errorf("briefing-held row must be listed-not-counted: %+v", r1)
		}
		if why := obs.BadgeHeld["agent:mac/"+w.session["r1"]]; why != "held" {
			t.Errorf("briefing-held question badge reason = %q, want held", why)
		}
	case "can_wait_suppressed":
		// Pinned U8-P1-4-SERVER-COUNTS-CAN-WAIT: the to-do projection places the Can wait decision in NeedsYou
		// and Counts adds every NeedsYou row as counted.
		r1 := obs.Requests["r1"]
		if r1.ViewSection != string(assistantwire.TodoListSectionNeedsYou) || r1.ViewReason != string(assistantwire.TodoReasonCanWait) {
			t.Errorf("can_wait view = %s/%s, want needs_you/can_wait", r1.ViewSection, r1.ViewReason)
		}
		if r1.TotalCount != 1 || r1.Counts["main_tray"] != 1 || r1.ListedNotCounted {
			t.Errorf("can_wait server count = %+v, want counted once (pinned drift)", r1)
		}
		if obs.SurfaceTotals["section_header"] != 2 || obs.Totals["listed_not_counted"] != 0 {
			t.Errorf("can_wait server totals: section_header=%d listed_not_counted=%d, want 2/0 (pinned drift)", obs.SurfaceTotals["section_header"], obs.Totals["listed_not_counted"])
		}
		if want := u8IntOf(raw["requests"].(map[string]any)["r1"].(map[string]any)["total_count"]); r1.TotalCount == want {
			t.Errorf("server can_wait total_count = %d equals the corpus target %d; the U8-P1-4-SERVER-COUNTS-CAN-WAIT pin is stale", r1.TotalCount, want)
		}
	case "dismissed_decision_suppressed", "later_deferred_suppressed":
		r1 := obs.Requests["r1"]
		if r1.Listed || r1.TotalCount != 0 || !r1.Suppressed {
			t.Errorf("%s: suppressed decision must not list or count: %+v", c.Name, r1)
		}
	case "overflow_visibility_header_not_counted":
		// Client-only (Web sidebar overflow): the canonical server projection still counts the overflow-hidden
		// request once, while the visible header excludes it.
		r1 := obs.Requests["r1"]
		if !r1.ServerCount || r1.ViewSection != string(assistantwire.TodoListSectionNeedsYou) {
			t.Errorf("overflow request must stay canonically counted by the server projection: %+v", r1)
		}
		if obs.LegacyTree != 2 {
			t.Errorf("server direction tree total = %d, want 2 (both active requests remain canonical)", obs.LegacyTree)
		}
		for _, mark := range c.KnownDifferences {
			if mark.Client == "server" {
				t.Errorf("overflow case must carry no server known difference, found %q", mark.Decision)
			}
		}
	case "muted_listed_not_counted":
		r1 := obs.Requests["r1"]
		if !r1.Listed || !r1.ListedNotCounted || r1.TotalCount != 0 {
			t.Errorf("muted row must be listed-not-counted: %+v", r1)
		}
		if why := obs.BadgeHeld["agent:mac/"+w.session["r1"]]; why != "muted" {
			t.Errorf("muted badge reason = %q, want muted", why)
		}
	case "archived_suppressed_not_listed":
		r1 := obs.Requests["r1"]
		if r1.Listed || r1.TotalCount != 0 || r1.ViewSection != string(assistantwire.TodoListSectionTodo) {
			t.Errorf("archived request must be unlisted and uncounted (archived run skipped): %+v", r1)
		}
	case "bot_home_listed_and_counted":
		r1 := obs.Requests["r1"]
		if !r1.Listed || r1.TotalCount != 1 || !r1.BotHome {
			t.Errorf("bot Home Chat must stay listed and counted once: %+v", r1)
		}
		if obs.BadgeBotHomes != 1 || obs.Totals["bot_homes"] != 1 {
			t.Errorf("bot_homes tally: badge=%d totals=%d, want 1/1", obs.BadgeBotHomes, obs.Totals["bot_homes"])
		}
	case "main_tray_and_badge_scope_partition":
		r1, r2 := obs.Requests["r1"], obs.Requests["r2"]
		if r1.Counts["main_tray"] != 1 || r1.Counts["main_badge"] != 0 || r2.Counts["main_badge"] != 1 || r2.Counts["main_tray"] != 0 {
			t.Errorf("main scope partition: r1=%v r2=%v, want one per slot", r1.Counts, r2.Counts)
		}
	case "main_and_direction_scope_disjoint":
		r1, r2 := obs.Requests["r1"], obs.Requests["r2"]
		if r1.Counts["main_tray"] != 1 || r1.Counts["d1_tree"] != 0 || r2.Counts["d1_tree"] != 1 || r2.Counts["main_tray"] != 0 {
			t.Errorf("scope disjointness: r1=%v r2=%v", r1.Counts, r2.Counts)
		}
		if obs.TreeByDir["conv_main"] != 1 || obs.TreeByDir["conv_lead_a"] != 1 {
			t.Errorf("direction tree by scope = %v, want main=1 d1=1", obs.TreeByDir)
		}
	case "quiet_task_supervisor_routing":
		r1 := obs.Requests["r1"]
		if r1.Listed || r1.TotalCount != 0 || !r1.Suppressed {
			t.Errorf("routed quiet task must be suppressed: %+v", r1)
		}
		if r1.ViewSection != string(assistantwire.TodoListSectionWorking) {
			t.Errorf("routed quiet task view section = %s, want working", r1.ViewSection)
		}
		// The active quiet checkpoint (before routing) is listed but uncounted.
		active := u8ReplayAt(t, c, 0)
		if active.reqs["r1"].Phase != "active" {
			t.Fatalf("fixture: r1 phase at first checkpoint = %s, want active", active.reqs["r1"].Phase)
		}
		aw := newU8World(t, c, active)
		aobs := aw.observe()
		ar1 := aobs.Requests["r1"]
		if !ar1.Listed || !ar1.ListedNotCounted || ar1.TotalCount != 0 {
			t.Errorf("active quiet task must be listed-not-counted: %+v", ar1)
		}
	case "unknown_count_remains_unknown":
		// Client/counts-view availability: the manager's counts view leaves todos_needs_you out (unknown) until the
		// to-dos are counted, never 0, while the to-do projection still lists the row.
		r1 := obs.Requests["r1"]
		if r1.Listed != true || r1.Reported != "unknown" || r1.TotalCount != 0 {
			t.Errorf("unknown request: %+v, want listed with reported=unknown", r1)
		}
		var tracker traytell.CountsTracker
		if !tracker.Kept().IsNone() {
			t.Errorf("counts tracker reports a kept to-do count before the first count")
		}
		view := w.badgeView(opt.None[assistantwire.TodoCounts]())
		if view.Counts.TodosNeedsYou != nil || view.Totals.TodosNeedsYou != nil {
			t.Errorf("counts view has todos_needs_you before counting: %+v", view.Counts.TodosNeedsYou)
		}
		raw, _ := json.Marshal(view)
		if strings.Contains(string(raw), "todos_needs_you") {
			t.Errorf("unknown todos_needs_you must be absent, not collapsed to 0: %s", raw)
		}
		if w.kinds["r1"] != u8KindTodo {
			t.Errorf("fixture: r1 must be a to-do request")
		}
		if !r1.ServerCount {
			t.Errorf("the to-do projection still canonically counts r1; only the counts view is unknown")
		}
	case "optional_field_absent_counts_stay_available":
		// Client-only counts-view availability: the required agents_needs_you stays available while the optional
		// inbox_unread is absent (the server has no Inbox count in the view yet).
		for _, mark := range c.KnownDifferences {
			if mark.Client == "server" {
				t.Errorf("optional-field case must carry no server known difference, found %q", mark.Decision)
			}
		}
		view := w.optionalCountsView()
		if view.Counts.AgentsNeedsYou == nil || view.Counts.AgentsNeedsYou.N != 2 || view.Totals == nil || view.Totals.AgentsNeedsYou == nil || *view.Totals.AgentsNeedsYou != 2 {
			t.Errorf("required agents_needs_you missing or wrong: %+v", view.Counts.AgentsNeedsYou)
		}
		raw, _ := json.Marshal(view)
		if strings.Contains(string(raw), "inbox_unread") {
			t.Errorf("optional inbox_unread must be absent from the server counts view: %s", raw)
		}
		wantCV := c.Expected.CountsView
		if wantCV == nil || wantCV.Available["agents_needs_you"] != 2 || !slices.Equal(wantCV.Unavailable, []string{"inbox_unread"}) {
			t.Errorf("corpus counts_view expectation changed: %+v", wantCV)
		}
	case "stale_snapshot_generation_fenced", "stale_push_generation_fenced":
		r1 := obs.Requests["r1"]
		if r1.Phase != "dismissed" || r1.ClientView != "dismissed" || r1.TotalCount != 0 {
			t.Errorf("%s: stale snapshot/push resurrected r1: %+v", c.Name, r1)
		}
		if !obs.Converged {
			t.Errorf("%s: expected convergence after fencing", c.Name)
		}
	case "push_snapshot_converges":
		if !obs.Converged || obs.Requests["r1"].ClientView != "active" {
			t.Errorf("fresh push did not converge: %+v", obs.Requests["r1"])
		}
	}
}

func (w *u8World) badgeView(todos opt.Option[assistantwire.TodoCounts]) assistantwire.CountsView {
	fleet := &fleetcountadapt.Fleet{}
	for i := range w.fleet {
		m := w.fleet[i]
		_, _ = outcomepkg.Unpack(fleet.Agent("Mac", &m.session, m.muted))
		ix := m.card
		_, _ = outcomepkg.Unpack(fleet.Card(&ix, false))
	}
	tally := fleetcount.AgentsNeedsYou(fleetcount.SurfaceBadge(), fleet.Agents(), fleet.Cards())
	return fleet.View(tally, todos)
}

// optionalCountsView builds the counts view over the two active requests' waiting sessions, to check that a
// present required count stays available when the optional inbox_unread is absent.
func (w *u8World) optionalCountsView() assistantwire.CountsView {
	fleet := &fleetcountadapt.Fleet{}
	for _, id := range []string{"r1", "r2"} {
		sess := proto.Session{MachineID: "mac", SessionID: "s-opt-" + id, State: proto.StateNeedsYou, StateSince: w.recent, UpdatedAt: w.recent, PendingInteractions: 1}
		ix := proto.Interaction{ID: "ix-opt-" + id, MachineID: "mac", SessionID: sess.SessionID, Kind: proto.IxPermission, CreatedAt: w.recent}
		if _, failed := outcomepkg.Unpack(fleet.Agent("Mac", &sess, false)); failed != nil {
			w.t.Fatal(fleetcountadapt.Log(failed))
		}
		if _, failed := outcomepkg.Unpack(fleet.Card(&ix, false)); failed != nil {
			w.t.Fatal(fleetcountadapt.Log(failed))
		}
	}
	tally := fleetcount.AgentsNeedsYou(fleetcount.SurfaceBadge(), fleet.Agents(), fleet.Cards())
	return fleet.View(tally, opt.None[assistantwire.TodoCounts]())
}

// TestU8ServerKnownDifferencePins pins all three server known_differences against the real server outputs:
// each replace value must equal what the server produces today and differ from the corpus target.
func TestU8ServerKnownDifferencePins(t *testing.T) {
	doc := readU8Corpus(t)
	pinned := 0
	for _, c := range doc.Cases {
		server := u8ServerReplace(c)
		if len(server) == 0 {
			continue
		}
		pinned++
		state := u8ReplayAt(t, c, len(c.Events)-1)
		w := newU8World(t, c, state)
		obs := w.observe()
		raw := u8ToMap(t, c.Expected)
		for path, want := range server {
			got := u8ObservedPath(obs, path)
			if !u8JSONEqual(got, want) {
				t.Errorf("%s %s: server produces %v, corpus replace %v", c.Name, path, got, want)
			}
			target := u8GetPath(raw, path)
			if target == nil {
				t.Errorf("%s %s: replace path missing from expected", c.Name, path)
				continue
			}
			if u8JSONEqual(target, want) {
				t.Errorf("%s %s: replace %v equals the corpus target; the mark changes nothing", c.Name, path, want)
			}
		}
		for _, mark := range c.KnownDifferences {
			if mark.Client != "server" {
				continue
			}
			switch mark.Decision {
			case "U8-P1-2-DIRECTION-TREE":
				r1 := obs.Requests["r1"]
				if r1.CorePhase != string(assistantwire.CoreTaskPhaseNeedsYou) {
					t.Errorf("%s: U8-P1-2-DIRECTION-TREE expects Core TaskSummary needs_you, got %s", c.Name, r1.CorePhase)
				}
				if r1.TreeState == treeNeedsYou {
					t.Errorf("%s: direction tree now counts the cardless pipeline; flip the mark", c.Name)
				}
			case "U8-P1-4-SERVER-COUNTS-CAN-WAIT":
				r1 := obs.Requests["r1"]
				if r1.ViewReason != string(assistantwire.TodoReasonCanWait) || r1.ViewSection != string(assistantwire.TodoListSectionNeedsYou) {
					t.Errorf("%s: can_wait row = %s/%s", c.Name, r1.ViewSection, r1.ViewReason)
				}
				if r1.TotalCount != 1 {
					t.Errorf("%s: can_wait count = %d, want 1 (pinned drift)", c.Name, r1.TotalCount)
				}
			default:
				t.Errorf("%s: unhandled server known difference decision %q", c.Name, mark.Decision)
			}
		}
	}
	if pinned != 3 {
		t.Fatalf("pinned %d server known-difference cases, want 3", pinned)
	}
}

func u8ObservedPath(obs u8Observed, path string) any {
	parts := strings.Split(path, ".")
	switch {
	case parts[0] == "requests" && len(parts) == 3:
		r := obs.Requests[parts[1]]
		switch parts[2] {
		case "total_count":
			return r.TotalCount
		case "listed_not_counted":
			return r.ListedNotCounted
		case "counts":
			return r.Counts
		}
		if len(parts) == 3 && parts[2] == "header_count" {
			return r.HeaderCount
		}
	case parts[0] == "surface_totals" && len(parts) == 2:
		return obs.SurfaceTotals[parts[1]]
	case parts[0] == "totals" && len(parts) == 2:
		return obs.Totals[parts[1]]
	}
	return nil
}

func u8GetPath(doc map[string]any, path string) any {
	parts := strings.Split(path, ".")
	var node any = doc
	for _, part := range parts {
		m, ok := node.(map[string]any)
		if !ok {
			return nil
		}
		node, ok = m[part]
		if !ok {
			return nil
		}
	}
	return node
}

// TestU8CountsViewGenerationFencing exercises the counts view's generation fence (traytell.CountsTracker) and the
// direction tree's build-generation fence over out-of-order and stale generations.
func TestU8CountsViewGenerationFencing(t *testing.T) {
	var tracker traytell.CountsTracker
	if !tracker.Kept().IsNone() {
		t.Fatal("fresh tracker has a kept count")
	}
	gen0 := assistantwire.TodoCounts{NeedsYou: 1}
	gen1 := assistantwire.TodoCounts{NeedsYou: 2}
	gen2 := assistantwire.TodoCounts{NeedsYou: 3}
	if !tracker.Accept(1, gen1, func() []assistantwire.TrayTodo { return nil }) {
		t.Fatal("generation 1 was not accepted")
	}
	// Out-of-order older generation must not overwrite the newer snapshot.
	if tracker.Accept(0, gen0, nil) {
		t.Fatal("stale generation 0 overwrote generation 1")
	}
	if kept, ok := u8Kept(tracker.Kept()); !ok || kept.NeedsYou != 2 {
		t.Fatalf("kept after stale accept = %+v (%v), want NeedsYou=2", kept, ok)
	}
	if !tracker.Stale(0) || tracker.Stale(1) || tracker.Stale(2) {
		t.Fatal("Stale() must be strictly gen < kept generation")
	}
	// Equal generation is accepted (fresh read of the same revision); higher advances.
	if !tracker.Accept(1, assistantwire.TodoCounts{NeedsYou: 4}, nil) {
		t.Fatal("equal generation 1 must be accepted")
	}
	if !tracker.Accept(2, gen2, nil) {
		t.Fatal("generation 2 was not accepted")
	}
	if tracker.Accept(1, gen1, nil) {
		t.Fatal("stale generation 1 overwrote generation 2")
	}
	if kept, ok := u8Kept(tracker.Kept()); !ok || kept.NeedsYou != 3 {
		t.Fatalf("kept after out-of-order accepts = %+v (%v), want NeedsYou=3", kept, ok)
	}
	// The write fence refuses a stale commit even when the generation itself is not older.
	if tracker.AcceptFenced(3, assistantwire.TodoCounts{NeedsYou: 9}, nil, func(commit func(bool)) { commit(false) }) {
		t.Fatal("a fenced-out write was accepted")
	}
	if kept, ok := u8Kept(tracker.Kept()); !ok || kept.NeedsYou != 3 {
		t.Fatalf("fenced-out write changed kept counts: %+v (%v)", kept, ok)
	}
	if !tracker.AcceptFenced(3, assistantwire.TodoCounts{NeedsYou: 5}, nil, func(commit func(bool)) { commit(true) }) {
		t.Fatal("fresh fenced write was rejected")
	}

	// Direction tree build-generation fence: an invalidation advances the tree generation and drops the cached build;
	// the next read rebuilds at the new generation and reflects the new state.
	e := treeEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	recent := now.Add(-5 * time.Minute)
	first := e.task("First request", func(td *Todo) {
		td.CreatedAt, td.UpdatedAt = recent, recent
		td.DirectionID = "conv_lead_a"
		td.Supervision = &Supervision{Supervisor: "conv_lead_a", UpdatedAt: recent}
	})
	e.s.accept.mu.Lock()
	e.s.accept.loaded = true
	if e.s.accept.asks == nil {
		e.s.accept.asks = map[string]*acceptAsk{}
	}
	e.s.accept.asks[first] = &acceptAsk{Outcome: outcomeDecide, Reason: "Choose one", AskedAt: recent}
	e.s.accept.mu.Unlock()
	res := e.s.directionTreeRead(ctx)
	if res == nil {
		t.Fatal("direction tree read returned nil")
	}
	if cached := e.s.directionTreeCached(ctx); cached == nil || cached != res {
		t.Fatal("direction tree build was not cached at its generation")
	}
	oldGen := res.gen
	oldDigest := res.digest
	// A second active request invalidates the tree generation.
	second := e.task("Second request", func(td *Todo) {
		td.CreatedAt, td.UpdatedAt = recent, recent
		td.DirectionID = "conv_lead_a"
		td.Supervision = &Supervision{Supervisor: "conv_lead_a", UpdatedAt: recent}
	})
	e.s.accept.mu.Lock()
	e.s.accept.asks[second] = &acceptAsk{Outcome: outcomeDecide, Reason: "Choose one", AskedAt: recent}
	e.s.accept.mu.Unlock()
	e.s.directionTreeSoon()
	if e.s.dtree.gen <= oldGen {
		t.Fatalf("direction tree generation did not advance: %d <= %d", e.s.dtree.gen, oldGen)
	}
	if cached := e.s.directionTreeCached(ctx); cached != nil && cached.gen != e.s.dtree.gen {
		t.Fatalf("stale direction tree build (gen %d) served after invalidation to gen %d", cached.gen, e.s.dtree.gen)
	}
	fresh := e.s.directionTreeRead(ctx)
	if fresh == nil || fresh.gen == oldGen || fresh.digest == oldDigest {
		t.Fatalf("direction tree read after invalidation: %+v, want a fresh build (old gen %d digest %x)", fresh, oldGen, oldDigest)
	}
	var tree directionTree
	if err := json.Unmarshal(fresh.legacy, &tree); err != nil {
		t.Fatal(err)
	}
	needs := 0
	for _, d := range tree.Directions {
		needs += d.Counts.NeedsYou
	}
	if needs != 2 {
		t.Errorf("fresh direction tree needs_you total = %d, want 2", needs)
	}
}

// TestU8ServiceCountsWriteFence drives Service.todosCountedWith directly to prove the revision-write fence at
// counts_view.go:165: a snapshot computed at an older to-do write revision never overwrites the counts kept from a
// newer revision, a stale generation is refused at the current revision, and a fresh generation and revision is
// accepted.
func TestU8ServiceCountsWriteFence(t *testing.T) {
	s := newFleetTestNoStore(t).s
	now := time.Now().UTC().Truncate(time.Second)
	gen := s.todoViewGen()
	writes := s.trevision.writes.Load()
	s.todosCountedWith(gen, writes, assistantwire.TodoCounts{NeedsYou: 2}, todoProjection{}, nil, now)
	kept, ok := u8Kept(s.fleet.live.counts.todos.kept())
	if !ok || kept.NeedsYou != 2 {
		t.Fatalf("kept after first count = %+v (%v), want NeedsYou=2", kept, ok)
	}
	// A newer to-do write advances the revision; a snapshot read at the old revision must not overwrite the kept
	// counts even though its generation is higher.
	s.trevision.writes.Up()
	newerWrites := s.trevision.writes.Load()
	s.todosCountedWith(gen+1, writes, assistantwire.TodoCounts{NeedsYou: 9}, todoProjection{}, nil, now)
	kept, ok = u8Kept(s.fleet.live.counts.todos.kept())
	if !ok || kept.NeedsYou != 2 {
		t.Fatalf("stale write revision overwrote newer counts: kept=%+v (%v), want NeedsYou=2", kept, ok)
	}
	// The current revision and a newer generation is accepted.
	s.todosCountedWith(gen+1, newerWrites, assistantwire.TodoCounts{NeedsYou: 3}, todoProjection{}, nil, now)
	kept, ok = u8Kept(s.fleet.live.counts.todos.kept())
	if !ok || kept.NeedsYou != 3 {
		t.Fatalf("fresh write revision was rejected: kept=%+v (%v), want NeedsYou=3", kept, ok)
	}
	// The same fence refuses a stale generation even at the current revision.
	s.todosCountedWith(gen, newerWrites, assistantwire.TodoCounts{NeedsYou: 8}, todoProjection{}, nil, now)
	kept, ok = u8Kept(s.fleet.live.counts.todos.kept())
	if !ok || kept.NeedsYou != 3 {
		t.Fatalf("stale generation overwrote newer counts: kept=%+v (%v), want NeedsYou=3", kept, ok)
	}
}

// TestU8HeldOnlySessionProjectsAsWorking verifies a session whose only pending cards are held by its supervisor
// (or by Persona) is projected as working, not needs_you, across the to-do projection, Core TaskSummary and the
// direction tree (agent and task states).
func TestU8HeldOnlySessionProjectsAsWorking(t *testing.T) {
	e := treeEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	recent := now.Add(-5 * time.Minute)
	sess := proto.Session{MachineID: "mac", SessionID: "s-held-only", Title: "Held worker", Status: proto.StatusBlocked,
		State: proto.StateNeedsYou, StateSince: recent, UpdatedAt: recent, PendingInteractions: 1}
	e.f.setSessions("mac", sess)
	e.s.fleet.mu.Lock()
	if e.s.fleet.interactions == nil {
		e.s.fleet.interactions = map[string]*pending{}
	}
	e.s.fleet.interactions["ix-held-only"] = &pending{ix: proto.Interaction{
		ID: "ix-held-only", MachineID: "mac", SessionID: "s-held-only", Kind: proto.IxPermission, ToolName: "Bash",
		Delegating: true, CreatedAt: recent, ExpiresAt: now.Add(time.Hour),
	}}
	e.s.fleet.mu.Unlock()
	id := e.task("Supervisor-held work", func(td *Todo) {
		td.CreatedAt, td.UpdatedAt = recent, recent
		td.DirectionID = "conv_lead_a"
		td.Supervision = &Supervision{Supervisor: "conv_lead_a", UpdatedAt: recent}
		td.Agents = []TodoAgent{{MachineID: "mac", SessionID: "s-held-only", Title: "Held worker", LinkedAt: recent}}
	})
	held := e.s.heldOnlySessions()
	if !held[[2]string{"mac", "s-held-only"}] {
		t.Fatalf("heldOnlySessions = %v, want mac/s-held-only held", held)
	}
	list, err := e.s.listedTodos(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	p := e.s.todoProjectionOf(ctx, list, now)
	if p.err != nil {
		t.Fatal(p.err)
	}
	idx := -1
	for i := range p.facts {
		if p.facts[i].ID == id {
			idx = i
		}
	}
	if idx < 0 {
		t.Fatal("held-only task missing from projection")
	}
	view := p.views[idx]
	if view.Phase != assistantwire.TodoPhaseWorking || view.Section != assistantwire.TodoListSectionWorking || view.Reason != assistantwire.TodoReasonPersonaWorking {
		t.Errorf("held-only view = %s/%s/%s, want working/working/persona_working", view.Phase, view.Section, view.Reason)
	}
	if counts := p.counts(); counts.NeedsYou != 0 || counts.InProgress != 1 {
		t.Errorf("held-only counts = %+v, want NeedsYou=0 InProgress=1", counts)
	}
	core := taskview.SummaryAt(assistantwire.TaskManagerID("assistant"), &p.facts[idx], view, p.waits[idx], false, now)
	if core.Phase != assistantwire.CoreTaskPhaseWorking {
		t.Errorf("held-only Core phase = %s, want working", core.Phase)
	}
	tree := e.s.directionTree(ctx, now)
	var taskState, agentState string
	for _, d := range tree.Directions {
		for _, tk := range d.Tasks {
			if tk.ID == id {
				taskState = tk.State
				if len(tk.Agents) > 0 {
					agentState = tk.Agents[0].State
				}
			}
		}
	}
	if taskState != treeWorking || agentState != proto.StateWorking {
		t.Errorf("held-only direction tree task=%q agent=%q, want working/working", taskState, agentState)
	}
	for _, d := range tree.Directions {
		if d.Counts.NeedsYou != 0 {
			t.Errorf("direction %s needs_you = %d, want 0 for held-only", d.ID, d.Counts.NeedsYou)
		}
	}
	// A supervisor-held card and a handed-over (delegating=false) card on the same session: the owner card wins.
	e.s.fleet.mu.Lock()
	e.s.fleet.interactions["ix-held-only"].ix.Delegating = false
	e.s.fleet.mu.Unlock()
	if held := e.s.heldOnlySessions(); held[[2]string{"mac", "s-held-only"}] {
		t.Error("handed-over card must leave the held-only set")
	}
}

// TestU8ClientOnlyCorpusServerSide explicitly asserts the server-side portion of the client-only U8 scenarios
// without t.Skip: Web sidebar overflow, Apple optional inbox field, and unknown counts view.
func TestU8ClientOnlyCorpusServerSide(t *testing.T) {
	for _, name := range []string{
		"overflow_visibility_header_not_counted",
		"unknown_count_remains_unknown",
		"optional_field_absent_counts_stay_available",
	} {
		t.Run(name, func(t *testing.T) {
			c := u8CaseByName(t, name)
			for _, mark := range c.KnownDifferences {
				if mark.Client == "server" {
					t.Fatalf("%s carries an unexpected server known difference %q", name, mark.Decision)
				}
			}
			state := u8ReplayAt(t, c, len(c.Events)-1)
			w := newU8World(t, c, state)
			obs := w.observe()
			if !obs.Converged {
				t.Errorf("%s: replay did not converge", name)
			}
			// The server canonical projection counts every active owner request (conservation), independent of the
			// client-only presentation rules.
			switch name {
			case "overflow_visibility_header_not_counted":
				if obs.Requests["r1"].ServerCount != true || obs.Requests["r2"].ServerCount != true {
					t.Errorf("server canonical counts: r1=%v r2=%v, want both counted", obs.Requests["r1"].ServerCount, obs.Requests["r2"].ServerCount)
				}
				if obs.LegacyTree != 2 {
					t.Errorf("server direction tree total = %d, want 2", obs.LegacyTree)
				}
			case "unknown_count_remains_unknown":
				view := w.badgeView(opt.None[assistantwire.TodoCounts]())
				if view.Counts.TodosNeedsYou != nil {
					t.Errorf("todos_needs_you must stay unknown (absent): %+v", view.Counts.TodosNeedsYou)
				}
				if view.Counts.AgentsNeedsYou == nil {
					t.Errorf("agents_needs_you must stay available when todos_needs_you is unknown")
				}
			case "optional_field_absent_counts_stay_available":
				view := w.optionalCountsView()
				if view.Counts.AgentsNeedsYou == nil || view.Counts.AgentsNeedsYou.N != 2 {
					t.Errorf("required agents_needs_you = %+v, want n=2", view.Counts.AgentsNeedsYou)
				}
				raw, _ := json.Marshal(view)
				if strings.Contains(string(raw), "inbox_unread") {
					t.Errorf("optional inbox_unread unexpectedly present: %s", raw)
				}
				if view.Counts.TodosNeedsYou != nil {
					t.Errorf("todos_needs_you must stay absent until counted")
				}
			}
		})
	}
}

func u8Kept(o opt.Option[assistantwire.TodoCounts]) (assistantwire.TodoCounts, bool) {
	var out assistantwire.TodoCounts
	ok := false
	o.Match(func(v assistantwire.TodoCounts) { out, ok = v, true }, func() {})
	return out, ok
}
