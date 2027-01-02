package relayfold

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/nwverse/persona/server/internal/proto"
	"pgregory.net/rapid"
)

type openingRapidRecord struct {
	id          string
	asker       string
	actual      string
	preassigned bool
	forget      func()
	answered    bool
	gone        bool
	completed   bool
}

type openingRapidSM struct {
	b       *HandoverBook
	records []*openingRapidRecord
	claims  map[string]int
	release map[string][]func()
	now     time.Time
}

func newOpeningRapidSM() *openingRapidSM {
	return &openingRapidSM{
		b:       newTestHandoverBook(newMemSettings()),
		claims:  map[string]int{},
		release: map[string][]func(){},
		now:     time.Now().UTC(),
	}
}

func (m *openingRapidSM) pickRecord(t *rapid.T) *openingRapidRecord {
	var live []*openingRapidRecord
	for _, r := range m.records {
		if !r.gone {
			live = append(live, r)
		}
	}
	if len(live) == 0 {
		return nil
	}
	return live[rapid.IntRange(0, len(live)-1).Draw(t, "record")]
}

func (m *openingRapidSM) AddOpening(t *rapid.T) {
	n := len(m.records)
	asker := []string{"main", "lead"}[rapid.IntRange(0, 1).Draw(t, "asker")]
	actual := fmt.Sprintf("child-%d", rapid.IntRange(0, 2).Draw(t, "actual"))
	preassigned := rapid.Bool().Draw(t, "preassigned")
	id, forget := m.b.ForOpening(asker, "", "New", asker, fmt.Sprintf("m%d", n))
	r := &openingRapidRecord{id: id, asker: asker, actual: actual, preassigned: preassigned, forget: forget}
	if preassigned {
		m.b.BindOpening(id, actual, "Child")
	} else {
		switch rapid.IntRange(0, 2).Draw(t, "baseline") {
		case 0: // The baseline write has not happened yet.
		case 1:
			m.b.NoteOpeningSessions(id, nil, false)
		case 2:
			// A complete pre-start inventory includes every child created earlier in the model. Omitting one would
			// model an impossible "complete" list and let a historical sender look newly created.
			existing := make([]proto.Session, 0, len(m.records)+1)
			for _, previous := range m.records {
				existing = append(existing, proto.Session{SessionID: previous.actual})
			}
			actualExisted := false
			if rapid.Bool().Draw(t, "actual existed") {
				actualExisted = true
				existing = append(existing, proto.Session{SessionID: actual})
			}
			if !actualExisted && len(m.records) == 0 {
				existing = append(existing, proto.Session{SessionID: "other-child"})
			}
			m.b.NoteOpeningSessions(id, existing, true)
		}
	}
	m.records = append(m.records, r)
}

func (m *openingRapidSM) Resolve(t *rapid.T) {
	m.b.Mu.Lock()
	var pending []*openingRapidRecord
	for _, r := range m.records {
		if _, ok := m.b.Pending[r.id]; ok {
			pending = append(pending, r)
		}
	}
	m.b.Mu.Unlock()
	if len(pending) > 0 {
		r := pending[rapid.IntRange(0, len(pending)-1).Draw(t, "pending record")]
		m.b.Mu.Lock()
		wasUnbound := m.b.Pending[r.id].To == ""
		settledOwner := ""
		for otherID, other := range m.b.M {
			if otherID != r.id && other.To == r.actual {
				settledOwner = otherID
				break
			}
		}
		m.b.Mu.Unlock()
		m.b.ResolveOpening(r.asker, r.actual, func(id string) bool {
			for _, candidate := range m.records {
				if candidate.actual == id && candidate.completed {
					return true
				}
			}
			return false
		})
		if wasUnbound && settledOwner != "" {
			m.b.Mu.Lock()
			got := m.b.Pending[r.id].To
			m.b.Mu.Unlock()
			if got == r.actual {
				t.Fatalf("pending legacy opening %s newly claimed settled recipient %s owned by %s", r.id, r.actual, settledOwner)
			}
		}
	}
}

func (m *openingRapidSM) Claim(t *rapid.T) {
	r := m.pickRecord(t)
	if r == nil || r.answered {
		return
	}
	id, release := m.b.ToAnswer(r.actual, r.asker, nil)
	if id == "" {
		return
	}
	if m.claims[id] != 0 {
		release()
		t.Fatalf("handover %s had %d outstanding claims before another claim", id, m.claims[id])
	}
	m.claims[id] = 1
	m.release[id] = append(m.release[id], release)
}

func (m *openingRapidSM) CompetingClaims(t *rapid.T) {
	r := m.pickRecord(t)
	if r == nil || r.answered || m.claims[r.id] != 0 {
		return
	}
	workers := rapid.IntRange(2, 5).Draw(t, "workers")
	var mu sync.Mutex
	var winners []func()
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			id, release := m.b.ToAnswer(r.actual, r.asker, nil)
			if id == r.id {
				mu.Lock()
				winners = append(winners, release)
				mu.Unlock()
			} else if id != "" {
				release()
			}
		}()
	}
	wg.Wait()
	if len(winners) > 1 {
		for _, release := range winners {
			release()
		}
		t.Fatalf("%d concurrent claims won handover %s", len(winners), r.id)
	}
	if len(winners) == 1 {
		m.claims[r.id] = 1
		m.release[r.id] = append(m.release[r.id], winners[0])
	}
}

func (m *openingRapidSM) ReleaseClaim(t *rapid.T) {
	r := m.pickRecord(t)
	if r == nil || len(m.release[r.id]) == 0 {
		return
	}
	last := len(m.release[r.id]) - 1
	release := m.release[r.id][last]
	m.release[r.id] = m.release[r.id][:last]
	release()
	m.claims[r.id] = 0
}

func (m *openingRapidSM) ConfirmDelivered(t *rapid.T) {
	if r := m.pickRecord(t); r != nil {
		m.b.SettleOpening(r.id, r.actual, r.actual, "Child", false)
	}
}

func (m *openingRapidSM) SettleUncertain(t *rapid.T) {
	r := m.pickRecord(t)
	if r != nil && r.preassigned {
		m.b.SettleOpening(r.id, r.actual, "", "", true)
	}
}

func (m *openingRapidSM) SettleLegacyUncertain(t *rapid.T) {
	if r := m.pickRecord(t); r != nil && !r.preassigned {
		m.b.KeepLegacyUncertain(r.id)
	}
}

func (m *openingRapidSM) SettleBoundLegacyUncertain(t *rapid.T) {
	if r := m.pickRecord(t); r != nil && !r.preassigned {
		m.b.BindOpening(r.id, r.actual, "Child")
		m.b.KeepLegacyUncertain(r.id)
	}
}

func (m *openingRapidSM) CompleteSiblingStart(t *rapid.T) {
	if r := m.pickRecord(t); r != nil {
		r.completed = true
	}
}

func (m *openingRapidSM) ConfirmFailed(t *rapid.T) {
	r := m.pickRecord(t)
	if r == nil {
		return
	}
	r.forget()
	for _, release := range m.release[r.id] {
		release()
	}
	r.gone = true
	delete(m.claims, r.id)
}

func (m *openingRapidSM) AnswerWentIn(t *rapid.T) {
	r := m.pickRecord(t)
	if r == nil || r.gone {
		return
	}
	m.now = m.now.Add(time.Millisecond)
	for _, release := range m.release[r.id] {
		release()
	}
	m.b.WentIn(r.asker, r.actual, "", r.id, m.now)
	if e, ok := m.b.Entry(r.id); ok && e.State == HandoverAnswered {
		r.answered = true
	}
	m.claims[r.id] = 0
	m.release[r.id] = nil
}

func (m *openingRapidSM) Check(t *rapid.T) {
	t.Helper()
	m.b.Mu.Lock()
	defer m.b.Mu.Unlock()
	bound := map[string]string{}
	for _, r := range m.records {
		if r.gone {
			if _, ok := m.b.Pending[r.id]; ok {
				t.Fatalf("confirmed failed opening %s remains pending", r.id)
			}
			continue
		}
		e, pending := m.b.Pending[r.id]
		if pending {
			if e.From != r.asker {
				t.Fatalf("%s asker changed to %q", r.id, e.From)
			}
			if e.To != "" && e.To != r.actual {
				t.Fatalf("%s bound unexpected recipient %q, want %q", r.id, e.To, r.actual)
			}
			if e.To != "" {
				if owner := bound[e.To]; !r.preassigned && owner != "" && owner != r.id {
					t.Fatalf("recipient %s bound to both %s and %s", e.To, owner, r.id)
				}
				bound[e.To] = r.id
			}
			if e.To != "" && !r.preassigned {
				baseline, checked := m.b.openingBaselines[r.id]
				if !checked || !baseline.known || baseline.existing == nil {
					t.Fatalf("%s resolved without a complete baseline", r.id)
				}
				if _, existed := baseline.existing[r.actual]; existed {
					t.Fatalf("%s resolved an ID that existed before the start", r.id)
				}
			}
			continue
		}
		e, ok := m.b.M[r.id]
		if !ok {
			t.Fatalf("opening %s disappeared without confirmed failure", r.id)
		}
		if e.State == HandoverAnswered || e.State == HandoverNotDelivered {
			if id := m.b.openToAnswerLocked(r.actual, r.asker, nil); id == r.id {
				t.Fatalf("terminal handover %s remained selectable", r.id)
			}
		}
	}
}

func TestRapidOpeningHandoverStateMachine(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		m := newOpeningRapidSM()
		t.Repeat(rapid.StateMachineActions(m))
	})
}

func TestUncertainOpeningIsClaimableAndAnsweredOnce(t *testing.T) {
	st := newMemSettings()
	b := newTestHandoverBook(st)
	id, forget := b.ForOpening("main", "child-1", "Child", "main", "m1")
	defer forget()
	b.SettleOpening(id, "child-1", "", "", true)
	e, ok := b.Entry(id)
	if !ok || e.State != HandoverQueued || e.Code != HandoverStartUncertain {
		t.Fatalf("uncertain opening = %+v, ok=%v", e, ok)
	}
	if !b.HasOpen("child-1", "main", nil) {
		t.Fatal("uncertain start is not claimable without a relay-queue doubt mark")
	}
	claimed, release := b.ToAnswer("child-1", "main", nil)
	if claimed != id {
		t.Fatalf("claim = %q, want %q", claimed, id)
	}
	release()
	b.WentIn("main", "child-1", "", id, time.Now().UTC())
	if e, _ = b.Entry(id); e.State != HandoverAnswered || e.AnswerAt.IsZero() {
		t.Fatalf("answer settlement = %+v, want answered with answer time", e)
	}
	if claimed, _ = b.ToAnswer("child-1", "main", nil); claimed != "" {
		t.Fatalf("answered uncertain opening was claimed again as %q", claimed)
	}

	restarted := newTestHandoverBook(st)
	if !restarted.LoadLocked(t.Context()) {
		t.Fatal("reload failed")
	}
	if e, ok = restarted.Entry(id); !ok || e.State != HandoverAnswered {
		t.Fatalf("reloaded answer = %+v, ok=%v", e, ok)
	}
	if restarted.HasOpen("child-1", "main", nil) {
		t.Fatal("answered uncertain opening reopened after reload")
	}
}

func TestResolveOpeningDoesNotSkipAnotherUnresolvedAttempt(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	ready, forgetReady := b.ForOpening("main", "", "New", "main", "m-ready")
	defer forgetReady()
	missing, forgetMissing := b.ForOpening("main", "", "New", "main", "m-missing")
	defer forgetMissing()
	b.NoteOpeningSessions(ready, nil, true)

	b.ResolveOpening("main", "child-new")
	for _, id := range []string{ready, missing} {
		if got := b.Pending[id]; got.To != "" {
			t.Fatalf("%s was bound despite another unresolved attempt: %+v", id, got)
		}
	}
}

func TestResolveOpeningDoesNotUseAPreassignedSiblingAsEvidence(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	unbound, forget := b.ForOpening("main", "", "New", "main", "m-legacy")
	defer forget()
	preassigned, forgetSibling := b.ForOpening("main", "child-preassigned", "Child", "main", "m-given")
	defer forgetSibling()
	b.NoteOpeningSessions(unbound, nil, true)

	b.ResolveOpening("main", "child-preassigned")
	if got := b.Pending[unbound]; got.To != "" {
		t.Fatalf("legacy opening was bound from its preassigned sibling: %+v", got)
	}
	if got := b.Pending[preassigned]; got.To != "child-preassigned" {
		t.Fatalf("preassigned sibling changed: %+v", got)
	}
}

func TestLegacyUncertainOpeningWaitsForANewUnownedChild(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	id, forget := b.ForOpening("main", "", "New", "main", "m1")
	defer forget()
	if b.KeepLegacyUncertain(id) {
		t.Fatal("uncertain opening without a complete baseline was retained")
	}
	b.NoteOpeningSessions(id, []proto.Session{{SessionID: "old-child"}}, true)
	if !b.KeepLegacyUncertain(id) || !b.LegacyUncertain(id) {
		t.Fatal("complete-baseline uncertain opening was not retained")
	}
	b.ResolveOpening("main", "old-child")
	if got := b.Pending[id]; got.To != "" {
		t.Fatalf("baseline member claimed uncertain opening: %+v", got)
	}
	b.ResolveOpening("main", "completed-sibling", func(string) bool { return true })
	if got := b.Pending[id]; got.To != "" {
		t.Fatalf("completed sibling claimed uncertain opening: %+v", got)
	}
	b.ResolveOpening("main", "new-child", func(string) bool { return false })
	if got := b.Pending[id]; got.To != "new-child" {
		t.Fatalf("new unowned child did not resolve uncertain opening: %+v", got)
	}
}

func TestExpiredUncertainOpeningIsPrunedBeforeAnotherLegacyStart(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	expired, forget := b.ForOpening("main", "", "New", "main", "m-old")
	defer forget()
	b.NoteOpeningSessions(expired, nil, true)
	if !b.KeepLegacyUncertain(expired) {
		t.Fatal("retain uncertain opening")
	}
	b.Mu.Lock()
	e := b.Pending[expired]
	e.At = time.Now().UTC().Add(-HandoverMemory - time.Minute)
	b.Pending[expired] = e
	b.Mu.Unlock()

	fresh, forgetFresh := b.ForOpening("main", "", "New", "main", "m-new")
	defer forgetFresh()
	if _, ok := b.Pending[expired]; ok {
		t.Fatal("expired uncertain opening remained pending")
	}
	if _, ok := b.openingBaselines[expired]; ok {
		t.Fatal("expired uncertain baseline remained cached")
	}
	b.NoteOpeningSessions(fresh, nil, true)
	b.ResolveOpening("main", "child-new")
	if got := b.Pending[fresh]; got.To != "child-new" {
		t.Fatalf("expired opening blocked the new legacy start: %+v", got)
	}
}

func TestLegacyUncertainAskerFiltersByTarget(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	mainID, forgetMain := b.ForOpening("main", "", "New", "main", "m-main")
	defer forgetMain()
	leadID, forgetLead := b.ForOpening("lead", "", "New", "lead", "m-lead")
	defer forgetLead()
	for _, id := range []string{mainID, leadID} {
		b.NoteOpeningSessions(id, nil, true)
		if !b.KeepLegacyUncertain(id) {
			t.Fatalf("retain %s", id)
		}
	}
	if got := b.LegacyUncertainAsker("other", "child-main"); got != "" {
		t.Fatalf("another conversation's send selected %q", got)
	}
	if got := b.LegacyUncertainAsker("main", "child-main"); got != "main" {
		t.Fatalf("main target asker = %q, want main", got)
	}
	if got := b.LegacyUncertainAsker("lead", "child-lead"); got != "lead" {
		t.Fatalf("lead target asker = %q, want lead", got)
	}
}

func TestLegacyOpeningCandidateSkipsEmptyAndPreassignedSessions(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	id, forget := b.ForOpening("main", "", "New", "main", "m-legacy")
	defer forget()
	b.NoteOpeningSessions(id, nil, true)
	other, forgetOther := b.ForOpening("lead", "child-given", "Child", "lead", "m-other")
	defer forgetOther()
	b.BindOpening(other, "child-given", "Child")

	got := b.LegacyOpeningCandidate(id, []proto.Session{
		{SessionID: ""},
		{SessionID: "child-given", Assistant: true},
		{SessionID: "child-new", Assistant: true},
	}, func(string) bool { return false })
	if got != "child-new" {
		t.Fatalf("candidate = %q, want the sole unbound nonempty session", got)
	}
}

func TestResolveOpeningDoesNotClaimRecipientSettledInBook(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	older, forgetOlder := b.ForOpening("main", "", "Older", "main", "m-old")
	defer forgetOlder()
	b.NoteOpeningSessions(older, []proto.Session{{SessionID: "main", Assistant: true}}, true)
	if !b.KeepLegacyUncertain(older) {
		t.Fatal("retain older legacy uncertain opening")
	}

	// A newer uncertain start settles into b.M for child-new without a start-authored origin.
	newer, forgetNewer := b.ForOpening("main", "child-new", "Newer", "main", "m-new")
	defer forgetNewer()
	if !b.SettleOpening(newer, "child-new", "", "Newer", true) {
		t.Fatal("settle newer uncertain opening into b.M")
	}

	if asker := b.LegacyUncertainAsker("main", "child-new"); asker != "" {
		t.Fatalf("LegacyUncertainAsker matched settled recipient to older opening: %q", asker)
	}
	b.ResolveOpening("main", "child-new", func(string) bool { return false })
	if got := b.Pending[older]; got.To != "" {
		t.Fatalf("older pending opening claimed settled recipient: %+v", got)
	}
	if cand := b.LegacyOpeningCandidate(older, []proto.Session{{SessionID: "child-new", Assistant: true}}, func(string) bool { return false }); cand != "" {
		t.Fatalf("LegacyOpeningCandidate selected recipient already settled in b.M: %q", cand)
	}

	claimed, release := b.ToAnswer("child-new", "main", nil)
	if claimed != newer {
		release()
		t.Fatalf("first reply claimed %q, want newer %q (older=%q)", claimed, newer, older)
	}
	release()
	b.WentIn("main", "child-new", "", claimed, time.Now().UTC())
	if e, ok := b.Entry(newer); !ok || e.State != HandoverAnswered {
		t.Fatalf("newer entry = %+v, ok=%v, want answered", e, ok)
	}
	if _, ok := b.Entry(older); ok {
		t.Fatal("older opening was settled by newer child's reply")
	}

	// Even after newer is answered, child-new must remain excluded from older's unresolved opening.
	b.ResolveOpening("main", "child-new", func(string) bool { return false })
	if got := b.Pending[older]; got.To != "" {
		t.Fatalf("older pending opening claimed already-answered recipient: %+v", got)
	}
}

func TestLegacyOpeningCandidateExcludesNonAssistantSubagentAndDeletedRows(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	id, forget := b.ForOpening("main", "", "New", "main", "m-legacy")
	defer forget()
	b.NoteOpeningSessions(id, []proto.Session{{SessionID: "main", Assistant: true}}, true)

	deletedRow := proto.Session{
		SessionID: "deleted-asst",
		Assistant: true,
		Hierarchy: &proto.SessionHierarchy{Deleted: true},
	}
	agentIntroRow := proto.Session{
		SessionID: "agent-intro-asst",
		Assistant: true,
	}
	agentIntroRow.SetAgentIntroduced(true)
	noise := []proto.Session{
		{SessionID: "coding-agent", Assistant: false, Cwd: "/code/app"},
		{SessionID: "terminal-pane", Assistant: false, PaneID: "%1", Cwd: "/code/app"},
		{SessionID: "pane-marked-asst", Assistant: true, PaneID: "%2"},
		{SessionID: "subagent-row", Assistant: true, IsSubagent: true},
		{SessionID: "child-ancestry", Assistant: true, ParentSessionID: "main"},
		{SessionID: "root-ancestry", Assistant: true, RootSessionID: "main"},
		agentIntroRow,
		deletedRow,
		{SessionID: "archived-asst", Assistant: true, Archived: true},
		{SessionID: "placeholder-asst", Assistant: true, LogicalPlaceholder: true},
		{SessionID: "meeting-asst", Assistant: true, Origin: "meeting"},
	}

	// Each non-assistant / subagent / deleted / archived / meeting row alone must not be selected.
	for _, row := range noise {
		if got := b.LegacyOpeningCandidate(id, []proto.Session{row}, func(string) bool { return false }); got != "" {
			t.Fatalf("LegacyOpeningCandidate selected non-candidate row %q", got)
		}
	}

	// Alongside the real new top-level assistant child, noise rows must be ignored so the real child is chosen uniquely.
	withReal := append(append([]proto.Session(nil), noise...), proto.Session{SessionID: "real-child", Assistant: true})
	if got := b.LegacyOpeningCandidate(id, withReal, func(string) bool { return false }); got != "real-child" {
		t.Fatalf("LegacyOpeningCandidate = %q, want real-child", got)
	}
}

func TestLegacyOpeningCandidateRefusesWhileAnotherOpeningIsUnresolved(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	older, forgetOlder := b.ForOpening("main", "", "Older", "main", "m-old")
	defer forgetOlder()
	b.NoteOpeningSessions(older, []proto.Session{{SessionID: "main", Assistant: true}}, true)
	if !b.KeepLegacyUncertain(older) {
		t.Fatal("retain older unresolved opening")
	}

	newer, forgetNewer := b.ForOpening("main", "", "Newer", "main", "m-new")
	defer forgetNewer()
	b.NoteOpeningSessions(newer, []proto.Session{{SessionID: "main", Assistant: true}}, true)
	if !b.KeepLegacyUncertain(newer) {
		t.Fatal("retain newer unresolved opening")
	}

	observed := []proto.Session{{SessionID: "main", Assistant: true}, {SessionID: "child-late", Assistant: true}}
	if got := b.LegacyOpeningCandidate(newer, observed, func(string) bool { return false }); got != "" {
		t.Fatalf("LegacyOpeningCandidate settled %q while older opening remained unresolved", got)
	}

	// Once the older unresolved opening has expired, pruning lets the fresh opening recover uniquely.
	b.Mu.Lock()
	e := b.Pending[older]
	e.At = time.Now().UTC().Add(-HandoverMemory - time.Minute)
	b.Pending[older] = e
	b.Mu.Unlock()
	if got := b.LegacyOpeningCandidate(newer, observed, func(string) bool { return false }); got != "child-late" {
		t.Fatalf("LegacyOpeningCandidate after older expiry = %q, want child-late", got)
	}
}

func TestKeepLegacyUncertainPreservesAnAlreadyBoundOpening(t *testing.T) {
	st := newMemSettings()
	b := newTestHandoverBook(st)
	id, forget := b.ForOpening("main", "child-early", "Child", "main", "m1")
	defer forget()
	b.BindOpening(id, "child-early", "Child")

	if !b.KeepLegacyUncertain(id) {
		t.Fatal("bound opening was discarded after an uncertain start")
	}
	e, ok := b.Entry(id)
	if !ok || e.State != HandoverQueued || e.Code != HandoverStartUncertain || e.To != "child-early" {
		t.Fatalf("bound uncertain opening = %+v, ok=%v", e, ok)
	}
	if b.LegacyUncertain(id) {
		t.Fatal("persisted bound opening retained an unresolved baseline")
	}
	if !b.HasOpen("child-early", "main", nil) {
		t.Fatal("bound uncertain opening cannot accept the child's answer")
	}
	if claimed, release := b.ToAnswer("child-early", "main", nil); claimed != id {
		release()
		t.Fatalf("claim = %q, want %q", claimed, id)
	}
}

func TestResolveOpeningIDDoesNotBypassAmbiguityWhenAnotherOpeningIsPending(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	older, forgetOlder := b.ForOpening("main", "", "Old", "main", "m-old")
	defer forgetOlder()
	b.NoteOpeningSessions(older, nil, true)
	if !b.KeepLegacyUncertain(older) {
		t.Fatal("retain older uncertain opening")
	}
	newer, forgetNewer := b.ForOpening("main", "", "New", "main", "m-new")
	defer forgetNewer()
	b.NoteOpeningSessions(newer, nil, true)

	b.ResolveOpeningID(newer, "main", "child-ambiguous")
	if b.Pending[older].To != "" || b.Pending[newer].To != "" {
		t.Fatalf("ResolveOpeningID bound while another opening was pending: older=%+v newer=%+v", b.Pending[older], b.Pending[newer])
	}
}

func TestOrdinaryQueuedHandoverStillNeedsQueueDoubt(t *testing.T) {
	b := newTestHandoverBook(newMemSettings())
	id, forget := b.For("main", "child-1", "Child", "main", "m1")
	defer forget()
	if !b.Set(id, HandoverQueued, "", nil) {
		t.Fatal("queue")
	}
	if b.HasOpen("child-1", "main", nil) {
		t.Fatal("ordinary queued handover became claimable without inDoubt evidence")
	}
	marks := func(string, string) (map[string][]time.Time, map[string]bool) {
		return nil, map[string]bool{id: true}
	}
	if !b.HasOpen("child-1", "main", marks) {
		t.Fatal("ordinary queued handover with inDoubt evidence is not claimable")
	}
}
