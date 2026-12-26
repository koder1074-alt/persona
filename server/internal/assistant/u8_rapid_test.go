//go:build !assistant_shard || assistant_todo

package assistant

import (
	"cmp"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/assistant/fleetcount"
	"github.com/nwverse/persona/server/internal/assistant/fleetcount/fleetcountadapt"
	taskview "github.com/nwverse/persona/server/internal/assistant/task/projection"
	"github.com/nwverse/persona/server/internal/assistant/traytell"
	"github.com/nwverse/persona/server/internal/assistantwire"
	"github.com/nwverse/persona/server/internal/domainkit/opt"
	outcomepkg "github.com/nwverse/persona/server/internal/domainkit/outcome"
	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

// U8 rapid property tests over the real server surfaces: the to-do projection and the legacy direction tree
// (Service.listedTodos + todoProjectionOf and Service.directionTree), plus the counts view's generation fence
// (traytell.CountsTracker and fleetcountadapt.Fleet.View). Randomized task sets cover active, quiet, Can wait,
// supervised and unsupervised failed starts and interruptions, dismissed, deferred, superseded, resolved and parked
// tasks with parent-child part_of graphs. The properties assert conservation, no double counting, suppressed-zero
// with the pinned can_wait drift explicit, parent-child once, scope disjointness, and strict generation-fencing
// monotonicity.

type u8RapidKind int

const (
	u8RapidActive u8RapidKind = iota
	u8RapidQuiet
	u8RapidCanWait
	u8RapidSupervisedFailed
	u8RapidUnsupervisedFailed
	u8RapidSupervisedInterrupted
	u8RapidDismissed
	u8RapidDeferred
	u8RapidSuperseded
	u8RapidResolved
	u8RapidParked
	u8RapidHeldCard
)

var u8RapidKinds = []u8RapidKind{
	u8RapidActive, u8RapidQuiet, u8RapidCanWait, u8RapidSupervisedFailed, u8RapidUnsupervisedFailed,
	u8RapidSupervisedInterrupted, u8RapidDismissed, u8RapidDeferred, u8RapidSuperseded, u8RapidResolved, u8RapidParked,
	u8RapidHeldCard,
}

// u8RapidKindName is the branch label for one generated task kind.
func u8RapidKindName(kind u8RapidKind) string {
	switch kind {
	case u8RapidActive:
		return "active"
	case u8RapidQuiet:
		return "quiet"
	case u8RapidCanWait:
		return "can_wait"
	case u8RapidSupervisedFailed:
		return "supervised_failed"
	case u8RapidUnsupervisedFailed:
		return "unsupervised_failed"
	case u8RapidSupervisedInterrupted:
		return "supervised_interrupted"
	case u8RapidDismissed:
		return "dismissed"
	case u8RapidDeferred:
		return "deferred"
	case u8RapidSuperseded:
		return "superseded"
	case u8RapidResolved:
		return "resolved"
	case u8RapidParked:
		return "parked"
	case u8RapidHeldCard:
		return "held_card"
	}
	return "unknown"
}

// u8RapidRequireBranchHits fails closed when a rapid generator collapsed and never reached a required branch. Only
// -short returns early so repeated short runs stay stable; no witness is injected outside rapid.Check.
func u8RapidRequireBranchHits(t *testing.T, genHits map[string]int, required []string) {
	t.Helper()
	if testing.Short() {
		return
	}
	for _, branch := range required {
		if genHits[branch] == 0 {
			t.Fatalf("rapid generator never hit branch %q (hits=%v)", branch, genHits)
		}
	}
}

type u8RapidTaskSpec struct {
	id            string
	kind          u8RapidKind
	owner         string // "main" or "d1"
	title         string
	partOf        string
	hasChild      bool
	childAsk      bool
	heldEscalated bool // held card escalated to the owner instead of staying held
}

// u8AddTask inserts a task directly into the service's to-do book (no HTTP round trip), as e.task does after
// e.create.
func u8AddTask(t *testing.T, e *todoEventEnv, spec u8RapidTaskSpec, now, recent time.Time) string {
	t.Helper()
	title := cmp.Or(spec.title, "Task "+spec.id)
	sup, dir := u8OwnerSupervisor(spec.owner)
	td := &Todo{ID: spec.id, Title: title, CreatedAt: recent, UpdatedAt: recent, DirectionID: dir, PartOf: spec.partOf}
	td.Supervision = &Supervision{Supervisor: sup, UpdatedAt: recent}
	needsUser := func() {
		td.Supervision = &Supervision{Supervisor: sup, State: reviewNeedsUser, UpdatedAt: recent,
			Reviews: []TaskReview{{At: recent, Verdict: reviewNeedsUser, Reason: "Pick"}}}
	}
	switch spec.kind {
	case u8RapidActive:
		needsUser()
	case u8RapidQuiet:
		td.Quiet = true
		needsUser()
	case u8RapidCanWait:
		needsUser()
	case u8RapidSupervisedFailed:
		td.StartError = "Worker failed to boot"
		td.DoneAt = &recent
	case u8RapidUnsupervisedFailed:
		td.Supervision = nil
		td.Origin = treeMain
		td.StartError = "Worker failed to boot"
		td.DoneAt = &recent
	case u8RapidSupervisedInterrupted:
		sid := "s-" + spec.id
		td.Agents = []TodoAgent{{MachineID: "mac", SessionID: sid, Title: title, LinkedAt: recent}}
	case u8RapidDismissed:
		needsUser()
	case u8RapidDeferred:
		needsUser()
	case u8RapidSuperseded:
		td.Supervision = nil
		td.Origin = treeMain
		td.StartError = "Worker failed to boot"
		td.DoneAt = &recent
	case u8RapidResolved:
		// no ask
	case u8RapidParked:
		td.Supervision = &Supervision{Supervisor: sup, State: reviewParked, UpdatedAt: recent,
			Parked:  &Parked{Reason: "Waiting", Until: now.Add(2 * time.Hour), WaitingOn: parkExternalEvent},
			Reviews: []TaskReview{{At: recent, Verdict: reviewParked, Reason: "Waiting"}}}
	case u8RapidHeldCard:
		td.Supervision = &Supervision{Supervisor: sup, UpdatedAt: recent}
		td.Agents = []TodoAgent{{MachineID: "mac", SessionID: "s-" + spec.id, Title: title, LinkedAt: recent}}
	}
	e.s.todos.mu.Lock()
	e.s.todos.todos[spec.id] = td
	e.s.todos.indexTodoLocked(td, true)
	e.s.todos.mu.Unlock()

	// Ask book entries for open owner decisions.
	seedAsk := func(forBriefing bool) {
		b := &e.s.accept
		b.mu.Lock()
		if b.asks == nil {
			b.asks = map[string]*acceptAsk{}
		}
		b.loaded = true
		b.asks[spec.id] = &acceptAsk{Conclusion: true, Outcome: outcomeDecide, Reason: "Choose", AskedAt: recent, ForBriefing: forBriefing}
		b.mu.Unlock()
	}
	switch spec.kind {
	case u8RapidActive, u8RapidQuiet:
		seedAsk(false)
	case u8RapidCanWait:
		seedAsk(true)
	case u8RapidDismissed:
		seedAsk(false)
		b := &e.s.reviewDismissals
		b.mu.Lock()
		if b.byTodo == nil {
			b.byTodo = map[string]taskReviewDismissal{}
		}
		b.loaded = true
		b.byTodo[spec.id] = taskReviewDismissal{decisionReview: decisionReview{ReviewAt: recent, DismissalID: "d-1"}}
		b.mu.Unlock()
	case u8RapidDeferred:
		seedAsk(false)
		b := &e.s.reviewDismissals
		b.mu.Lock()
		if b.laterByTodo == nil {
			b.laterByTodo = map[string]assistantwire.TodoDecisionLater{}
		}
		b.laterLoaded = true
		b.laterByTodo[spec.id] = assistantwire.TodoDecisionLater{RoundAt: recent, LaterUntil: now.Add(2 * time.Hour), Receipt: "l-1"}
		b.mu.Unlock()
	}
	return spec.id
}

func TestU8RapidDirectionTreeAndProjectionConservation(t *testing.T) {
	genHits := map[string]int{}
	rapid.Check(t, func(rt *rapid.T) {
		e := treeEnv(t)
		ctx := context.Background()
		now := time.Now().UTC().Truncate(time.Second)
		recent := now.Add(-5 * time.Minute)
		n := rapid.IntRange(1, 5).Draw(rt, "tasks")
		specs := make([]u8RapidTaskSpec, 0, n+1)
		for i := range n {
			kind := u8RapidKinds[rapid.IntRange(0, len(u8RapidKinds)-1).Draw(rt, "kind")]
			owner := []string{"main", "d1"}[rapid.IntRange(0, 1).Draw(rt, "owner")]
			genHits["kind:"+u8RapidKindName(kind)]++
			genHits["owner:"+owner]++
			spec := u8RapidTaskSpec{id: "todo_" + string(rune('a'+i)), kind: kind, owner: owner}
			if kind == u8RapidHeldCard {
				spec.heldEscalated = rapid.Bool().Draw(rt, "heldEscalated")
				if spec.heldEscalated {
					genHits["held_card:escalated"]++
				} else {
					genHits["held_card:held"]++
				}
			}
			specs = append(specs, spec)
		}
		// Optionally attach a child to a waiting parent. The parent is drawn active so the parent-child branch is
		// always reachable from the generator.
		if n >= 2 && rapid.Bool().Draw(rt, "attachChild") {
			parentIdx := rapid.IntRange(0, n-2).Draw(rt, "parentIdx")
			parent := &specs[parentIdx]
			parent.kind = u8RapidActive
			parent.hasChild = true
			parent.childAsk = rapid.Bool().Draw(rt, "childAsk")
			if parent.childAsk {
				genHits["child:ask"]++
			} else {
				genHits["child:no_ask"]++
			}
			childIdx := rapid.IntRange(parentIdx+1, n-1).Draw(rt, "childIdx")
			child := &specs[childIdx]
			child.partOf = parent.id
			if parent.childAsk {
				child.kind = u8RapidActive
			} else {
				child.kind = u8RapidResolved
			}
			genHits["rollup:waiting_parent"]++
		} else {
			genHits["rollup:none"]++
		}
		// Superseded failed starts need an open replacement with the same work identity (title) to be superseded.
		for i := range specs {
			if specs[i].kind == u8RapidSuperseded {
				genHits["replacement:superseded"]++
				work := "Superseded work " + specs[i].id
				specs[i].title = work
				repl := u8RapidTaskSpec{id: specs[i].id + "_repl", kind: u8RapidActive, owner: specs[i].owner, title: work}
				specs = append(specs, repl)
			}
		}
		var sessions []proto.Session
		var heldCards []proto.Interaction
		for _, spec := range specs {
			u8AddTask(t, e, spec, now, recent)
			switch spec.kind {
			case u8RapidSupervisedInterrupted:
				sessions = append(sessions, proto.Session{MachineID: "mac", SessionID: "s-" + spec.id, Title: "Task " + spec.id,
					Status: proto.StatusIdle, State: proto.StateIdle, StateSince: recent, UpdatedAt: recent,
					TurnError: "API Error: 503 Service Unavailable", TurnErrorKind: proto.TurnErrorTransient})
			case u8RapidHeldCard:
				sid := "s-" + spec.id
				sessions = append(sessions, proto.Session{MachineID: "mac", SessionID: sid, Title: "Task " + spec.id,
					Status: proto.StatusBlocked, State: proto.StateNeedsYou, StateSince: recent, UpdatedAt: recent, PendingInteractions: 1})
				heldCards = append(heldCards, proto.Interaction{ID: "ix-" + spec.id, MachineID: "mac", SessionID: sid,
					Kind: proto.IxPermission, ToolName: "Bash", Delegating: !spec.heldEscalated, CreatedAt: recent})
			}
		}
		if len(sessions) > 0 {
			e.f.setSessions("mac", sessions...)
		}
		if len(heldCards) > 0 {
			e.s.fleet.mu.Lock()
			if e.s.fleet.interactions == nil {
				e.s.fleet.interactions = map[string]*pending{}
			}
			for i := range heldCards {
				e.s.fleet.interactions[heldCards[i].ID] = &pending{ix: heldCards[i]}
			}
			e.s.fleet.mu.Unlock()
		}
		list, err := e.s.listedTodos(ctx, false)
		if err != nil {
			rt.Fatalf("listedTodos: %v", err)
		}
		p := e.s.todoProjectionOf(ctx, list, now)
		if p.err != nil {
			rt.Fatalf("todoProjectionOf: %v", p.err)
		}
		tree := e.s.directionTree(ctx, now)
		treeStates := map[string]string{}
		treeGroup := map[string]string{}
		treeTotal := 0
		treeNeedsTasks := 0
		for _, d := range tree.Directions {
			treeTotal += d.Counts.NeedsYou
			for _, tk := range d.Tasks {
				treeStates[tk.ID] = tk.State
				treeGroup[tk.ID] = d.ID
				if tk.State == treeNeedsYou {
					treeNeedsTasks++
				}
			}
		}
		// Projection oracle: counted iff in Needs you, not quiet, not carried by an open parent.
		carried := map[string]bool{}
		counted := map[string]bool{}
		listedNeedsYou := 0
		for i := range p.facts {
			f := &p.facts[i]
			if f.PartOf == "" || f.PartOf == f.ID {
				continue
			}
			for j := range p.facts {
				if p.facts[j].ID != f.PartOf {
					continue
				}
				if p.views[j].Phase == assistantwire.TodoPhaseDone {
					break
				}
				carried[f.ID] = p.facts[j].Canonical == nil || p.views[i].Section != assistantwire.TodoListSectionNeedsYou
				break
			}
		}
		for i := range p.facts {
			f, v := &p.facts[i], p.views[i]
			if v.Section == assistantwire.TodoListSectionNeedsYou && !carried[f.ID] {
				listedNeedsYou++
			}
			counted[f.ID] = v.Section == assistantwire.TodoListSectionNeedsYou && !f.Quiet && !carried[f.ID]
		}
		projCounts := p.counts()
		expectedTotal := 0
		for _, v := range counted {
			if v {
				expectedTotal++
			}
		}
		if projCounts.NeedsYou != expectedTotal {
			rt.Fatalf("projection Counts.NeedsYou = %d, oracle = %d", projCounts.NeedsYou, expectedTotal)
		}
		if projCounts.Sections.Of(assistantwire.TodoListSectionNeedsYou) != listedNeedsYou {
			rt.Fatalf("projection Sections.NeedsYou = %d, oracle = %d", projCounts.Sections.Of(assistantwire.TodoListSectionNeedsYou), listedNeedsYou)
		}
		// Can wait rows: the to-do projection counts them (the pinned U8-P1-4-SERVER-COUNTS-CAN-WAIT drift), while
		// the legacy direction tree leaves them out of its open set. Count them first so the tree comparison below
		// accounts for that drift explicitly.
		canWaitEligible, canWaitCounted := 0, 0
		for i := range p.facts {
			f, v := &p.facts[i], p.views[i]
			if v.Reason == assistantwire.TodoReasonCanWait && v.Section == assistantwire.TodoListSectionNeedsYou && !f.Quiet && !carried[f.ID] {
				canWaitEligible++
				if counted[f.ID] {
					canWaitCounted++
				}
			}
		}
		if canWaitCounted != canWaitEligible {
			rt.Fatalf("can_wait tasks counted %d of %d (pinned U8-P1-4-SERVER-COUNTS-CAN-WAIT drift)", canWaitCounted, canWaitEligible)
		}
		// The legacy direction tree agrees with the projection at convergence (legacy, no canonical states) except
		// for the pinned Can wait rows it leaves out.
		if treeTotal != expectedTotal-canWaitCounted {
			rt.Fatalf("direction tree NeedsYou total = %d, projection = %d minus can_wait %d", treeTotal, expectedTotal, canWaitCounted)
		}
		if treeNeedsTasks != treeTotal {
			rt.Fatalf("direction tree tasks with state needs_you = %d, count total = %d", treeNeedsTasks, treeTotal)
		}
		// Per-task clauses.
		byID := map[string]u8RapidTaskSpec{}
		for _, spec := range specs {
			byID[spec.id] = spec
		}
		for i := range p.facts {
			f, v := &p.facts[i], p.views[i]
			spec := byID[f.ID]
			if f.Quiet && counted[f.ID] {
				rt.Fatalf("quiet task %s was counted", f.ID)
			}
			if f.Quiet && treeStates[f.ID] == treeNeedsYou {
				rt.Fatalf("quiet task %s is needs_you in the direction tree", f.ID)
			}
			if v.Reason == assistantwire.TodoReasonCanWait && v.Section == assistantwire.TodoListSectionNeedsYou {
				if treeStates[f.ID] == treeNeedsYou {
					rt.Fatalf("can_wait task %s appears as needs_you in the direction tree", f.ID)
				}
			}
			// Suppressed-zero: supervised failed starts/interruptions, superseded, dismissed, deferred, resolved and
			// parked (without a carried waiting child) count nowhere and are not needs_you in the tree.
			liftedParent := spec.hasChild && spec.childAsk
			switch spec.kind {
			case u8RapidSupervisedFailed, u8RapidSupervisedInterrupted, u8RapidDismissed, u8RapidDeferred,
				u8RapidSuperseded, u8RapidResolved, u8RapidParked:
				if !liftedParent && (counted[f.ID] || treeStates[f.ID] == treeNeedsYou) {
					rt.Fatalf("suppressed task %s (kind %d) counted=%v treeState=%s, want suppressed", f.ID, spec.kind, counted[f.ID], treeStates[f.ID])
				}
			}
			// Held cards: a card delegated to the supervisor stays working/persona_working and uncounted; the
			// escalated variant (Delegating=false) surfaces in Needs you and counts once.
			if spec.kind == u8RapidHeldCard {
				if spec.heldEscalated {
					if !counted[f.ID] || treeStates[f.ID] != treeNeedsYou {
						rt.Fatalf("escalated held card %s counted=%v treeState=%s, want counted needs_you", f.ID, counted[f.ID], treeStates[f.ID])
					}
				} else if counted[f.ID] || treeStates[f.ID] == treeNeedsYou || v.Section == assistantwire.TodoListSectionNeedsYou {
					rt.Fatalf("held card %s view=%s/%s counted=%v treeState=%s, want suppressed working", f.ID, v.Section, v.Reason, counted[f.ID], treeStates[f.ID])
				}
			}
			// Conservation: every active non-quiet request is counted, or is a carried child of a counted parent.
			if spec.kind == u8RapidActive && !f.Quiet && !counted[f.ID] {
				if !carried[f.ID] || !counted[f.PartOf] {
					rt.Fatalf("active task %s is neither counted nor carried by a counted parent (partOf=%q carried=%v)", f.ID, f.PartOf, carried[f.ID])
				}
			}
			// Core TaskSummary agreement: a counted row reads needs_you; suppressed rows do not.
			core := taskview.SummaryAt(assistantwire.TaskManagerID("assistant"), f, v, p.waits[i], false, now)
			if counted[f.ID] && core.Phase != assistantwire.CoreTaskPhaseNeedsYou {
				rt.Fatalf("counted task %s Core phase = %s, want needs_you", f.ID, core.Phase)
			}
			if f.Quiet && spec.kind == u8RapidQuiet && (core.Phase != assistantwire.CoreTaskPhaseNeedsYou || !core.Quiet) {
				rt.Fatalf("quiet task %s Core = %s quiet=%v, want needs_you/quiet", f.ID, core.Phase, core.Quiet)
			}
			switch spec.kind {
			case u8RapidSupervisedFailed, u8RapidSupervisedInterrupted, u8RapidDismissed, u8RapidDeferred,
				u8RapidSuperseded, u8RapidResolved, u8RapidParked:
				if !liftedParent && core.Phase == assistantwire.CoreTaskPhaseNeedsYou {
					rt.Fatalf("suppressed task %s (kind %d) reads needs_you in Core TaskSummary", f.ID, spec.kind)
				}
			}
			if spec.kind == u8RapidHeldCard {
				if spec.heldEscalated && core.Phase != assistantwire.CoreTaskPhaseNeedsYou {
					rt.Fatalf("escalated held card %s Core phase = %s, want needs_you", f.ID, core.Phase)
				}
				if !spec.heldEscalated && core.Phase == assistantwire.CoreTaskPhaseNeedsYou {
					rt.Fatalf("held card %s reads needs_you in Core TaskSummary", f.ID)
				}
			}
			// Scope disjointness: a task appears in its owner's direction group (main = secretary conv_main).
			if group, ok := treeGroup[f.ID]; ok {
				genHits["tree_group:"+group]++
				want := treeMain
				if spec.owner == "d1" {
					want = "conv_lead_a"
				}
				if group != want {
					rt.Fatalf("task %s (owner %s) in direction %s, want %s", f.ID, spec.owner, group, want)
				}
			}
		}
		// Parent-child once: an attached pair with an active child ask counts exactly once.
		for _, spec := range specs {
			if !spec.hasChild || !spec.childAsk || spec.partOf != "" {
				continue
			}
			pair := 0
			if counted[spec.id] {
				pair++
			}
			for _, child := range specs {
				if child.partOf == spec.id && counted[child.id] {
					pair++
				}
			}
			if pair != 1 {
				rt.Fatalf("parent %s pair counted %d times, want 1", spec.id, pair)
			}
		}
	})
	u8RapidRequireBranchHits(t, genHits, []string{
		"kind:active", "kind:quiet", "kind:can_wait", "kind:supervised_failed", "kind:unsupervised_failed",
		"kind:supervised_interrupted", "kind:dismissed", "kind:deferred", "kind:superseded", "kind:resolved",
		"kind:parked", "kind:held_card",
		"owner:main", "owner:d1",
		"rollup:none", "rollup:waiting_parent",
		"child:ask", "child:no_ask",
		"held_card:held", "held_card:escalated",
		"replacement:superseded",
		"tree_group:conv_main", "tree_group:conv_lead_a",
	})
}

// TestU8RapidCountsViewGenerationFencing checks the counts view's generation fence over randomized out-of-order
// generation sequences: the kept generation only advances, stale writes never overwrite newer counts, Stale is
// strict, and the to-dos count stays unknown (absent) until supplied.
func TestU8RapidCountsViewGenerationFencing(t *testing.T) {
	genHits := map[string]int{}
	rapid.Check(t, func(rt *rapid.T) {
		seqLen := rapid.IntRange(1, 16).Draw(rt, "sequence")
		seq := make([]int, seqLen)
		for i := range seq {
			seq[i] = rapid.IntRange(0, 6).Draw(rt, "gen")
		}
		var tracker traytell.CountsTracker
		if !tracker.Kept().IsNone() {
			rt.Fatal("fresh tracker has a kept count")
		}
		keptGen := -1
		keptCount := 0
		for step, gen := range seq {
			genHits[u8RapidGenKey(gen)]++
			counts := assistantwire.TodoCounts{NeedsYou: gen + 1 + step}
			accepted := tracker.Accept(uint64(gen), counts, nil)
			shouldAccept := gen >= keptGen
			if accepted != shouldAccept {
				rt.Fatalf("step %d gen %d: Accept = %v, want %v (kept gen %d)", step, gen, accepted, shouldAccept, keptGen)
			}
			if accepted {
				switch {
				case keptGen < 0:
					genHits["accept:first"]++
				case gen == keptGen:
					genHits["accept:equal"]++
				default:
					genHits["accept:newer"]++
				}
			} else {
				genHits["accept:stale_rejected"]++
			}
			if accepted {
				if gen < keptGen {
					rt.Fatalf("accepted gen %d below kept gen %d", gen, keptGen)
				}
				keptGen, keptCount = gen, counts.NeedsYou
			}
			kept, ok := u8Kept(tracker.Kept())
			if keptGen >= 0 {
				if !ok || kept.NeedsYou != keptCount {
					rt.Fatalf("step %d: kept = %+v (%v), want NeedsYou=%d", step, kept, ok, keptCount)
				}
			} else if ok {
				rt.Fatalf("step %d: kept count before any acceptance: %+v", step, kept)
			}
			for g := 0; g <= 7; g++ {
				wantStale := keptGen >= 0 && g < keptGen
				if got := tracker.Stale(uint64(g)); got != wantStale {
					rt.Fatalf("step %d: Stale(%d) = %v, want %v (kept gen %d)", step, g, got, wantStale, keptGen)
				}
			}
			// A fenced-out write is refused whatever its generation.
			before, beforeOK := u8Kept(tracker.Kept())
			if tracker.AcceptFenced(uint64(gen+1), assistantwire.TodoCounts{NeedsYou: 999}, nil, func(commit func(bool)) { commit(false) }) {
				rt.Fatalf("step %d: fenced-out write was accepted", step)
			}
			genHits["fenced:rejected"]++
			after, afterOK := u8Kept(tracker.Kept())
			if beforeOK != afterOK || before.NeedsYou != after.NeedsYou {
				rt.Fatalf("step %d: fenced-out write changed kept counts from %+v to %+v", step, before, after)
			}
		}
		// Fresh fenced write at a generation not below the kept one is accepted.
		next := keptGen + 1
		if !tracker.AcceptFenced(uint64(next), assistantwire.TodoCounts{NeedsYou: 7}, nil, func(commit func(bool)) { commit(true) }) {
			rt.Fatalf("fresh fenced write at gen %d was rejected (kept gen %d)", next, keptGen)
		}
		genHits["fenced:accepted"]++
		if kept, ok := u8Kept(tracker.Kept()); !ok || kept.NeedsYou != 7 {
			rt.Fatalf("kept after fresh fenced write = %+v (%v), want NeedsYou=7", kept, ok)
		}
	})
	u8RapidRequireBranchHits(t, genHits, []string{
		"accept:first", "accept:newer", "accept:equal", "accept:stale_rejected",
		"fenced:rejected", "fenced:accepted",
		"gen:0", "gen:1", "gen:2", "gen:3", "gen:4", "gen:5", "gen:6",
	})
}

// u8RapidGenKey is the branch label for a generated counts-view generation (0..6).
func u8RapidGenKey(gen int) string {
	return []string{"gen:0", "gen:1", "gen:2", "gen:3", "gen:4", "gen:5", "gen:6"}[gen]
}

// TestU8RapidCountsViewUnknownNotZero checks Fleet.View over randomized counts: an absent to-dos count stays
// unknown (omitted) while a supplied one is written with its total, and agents_needs_you stays available.
func TestU8RapidCountsViewUnknownNotZero(t *testing.T) {
	genHits := map[string]int{}
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.IntRange(0, 4).Draw(rt, "agents")
		if n == 0 {
			genHits["agents:none"]++
		} else {
			genHits["agents:some"]++
		}
		at := time.Now().UTC().Truncate(time.Second)
		var fleet fleetcountadapt.Fleet
		for i := range n {
			sess := proto.Session{MachineID: "mac", SessionID: "s" + string(rune('a'+i)), State: proto.StateNeedsYou, StateSince: at, UpdatedAt: at}
			if _, failed := outcomepkg.Unpack(fleet.Agent("Mac", &sess, false)); failed != nil {
				rt.Fatal(fleetcountadapt.Log(failed))
			}
			ix := proto.Interaction{ID: "ix" + string(rune('a'+i)), MachineID: "mac", SessionID: sess.SessionID, Kind: proto.IxPermission, CreatedAt: at}
			if _, failed := outcomepkg.Unpack(fleet.Card(&ix, false)); failed != nil {
				rt.Fatal(fleetcountadapt.Log(failed))
			}
		}
		tally := fleetcount.AgentsNeedsYou(fleetcount.SurfaceBadge(), fleet.Agents(), fleet.Cards())
		unknown := fleet.View(tally, opt.None[assistantwire.TodoCounts]())
		if unknown.Counts.AgentsNeedsYou == nil || unknown.Counts.AgentsNeedsYou.N != n {
			rt.Fatalf("agents_needs_you = %+v, want n=%d", unknown.Counts.AgentsNeedsYou, n)
		}
		if unknown.Counts.TodosNeedsYou != nil || unknown.Totals.TodosNeedsYou != nil {
			rt.Fatalf("unknown todos_needs_you collapsed to a value: %+v", unknown.Counts.TodosNeedsYou)
		}
		raw, _ := json.Marshal(unknown)
		if json.Valid(raw) && containsSub(string(raw), "todos_needs_you") {
			rt.Fatalf("unknown todos_needs_you present in JSON: %s", raw)
		}
		genHits["unknown:absent"]++
		knownNeedsYou := rapid.IntRange(0, 4).Draw(rt, "todos")
		if knownNeedsYou == 0 {
			genHits["todos:none"]++
		} else {
			genHits["todos:some"]++
		}
		known := fleet.View(tally, opt.Some(assistantwire.TodoCounts{NeedsYou: knownNeedsYou}))
		if known.Counts.TodosNeedsYou == nil || known.Counts.TodosNeedsYou.N != knownNeedsYou ||
			known.Totals.TodosNeedsYou == nil || *known.Totals.TodosNeedsYou != knownNeedsYou {
			rt.Fatalf("todos_needs_you = %+v totals=%+v, want n=%d", known.Counts.TodosNeedsYou, known.Totals, knownNeedsYou)
		}
		genHits["known:present"]++
	})
	u8RapidRequireBranchHits(t, genHits, []string{
		"agents:none", "agents:some",
		"todos:none", "todos:some",
		"unknown:absent", "known:present",
	})
}

func containsSub(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
