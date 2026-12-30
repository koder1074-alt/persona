import Foundation
import Testing
@testable import Persona
import PersonaWire

@MainActor
struct TodoDetailAsksTests {
    private let group = "g1"

    private func todo(phase: String? = "needs_you", ask: TodoAsk? = nil,
                      supervision: TaskSupervision? = nil, decisionReview: DecisionReview? = nil,
                      agents: [TodoItem.Agent] = [], doneAt: Date? = nil) -> TodoItem {
        var item = TodoItem(id: "todo_1", title: "Review the release", doneAt: doneAt,
                            agents: agents, supervision: supervision, ask: ask,
                            decisionReview: decisionReview)
        item.corePhase = phase
        return item
    }

    private func summary(asks: [OwnerAsk]? = nil, section: TodoListSection = .needsYou) -> TodoSummary {
        TodoSummary(phase: .needsYou, section: section, reason: .agentAsks, asks: asks)
    }

    private func lookup(_ sessions: [Session] = []) -> TodosLogic.SessionLookup {
        TodosLogic.makeSessionLookup(sessions)
    }

    @Test func runAskOpensTheExactSessionNamedByTheHub() throws {
        let run = TodoRunRef(machineId: MachineID("m1"), sessionId: SessionID("s-worker"), title: "Worker")
        let ask = OwnerAsk(id: "run:m1/s-worker@1", kind: OwnerAskKind.plan, home: OwnerAskHome.run,
                           run: run, risk: OwnerAskRisk.open)
        let selected = try #require(TodoDetailAsks.selections(todo: todo(), view: summary(asks: [ask]),
                                                             group: group, lookup: lookup()).first)
        #expect(selected.kind == .card(ask))
        #expect(selected.reviewSession == SessionKey(group: group, machineID: "m1", sessionID: "s-worker"))
    }

    @Test func runAskWithoutARefStillGivesTheReviewDoorToALinkedAgent() throws {
        let ask = OwnerAsk(id: "run:m1/s1@1", kind: OwnerAskKind.tool, home: OwnerAskHome.run)
        let agent = TodoItem.Agent(machineID: "m1", sessionID: "s1")
        let selected = try #require(TodoDetailAsks.selections(todo: todo(agents: [agent]), view: summary(asks: [ask]),
                                                             group: group, lookup: lookup()).first)
        #expect(selected.reviewSession == SessionKey(group: group, machineID: "m1", sessionID: "s1"))
    }

    @Test func oldDecisionIsKeptWithItsOptionsAndRound() throws {
        let round = "2026-12-30T08:00:00Z"
        let legacy = TodoAsk(outcome: "decide", recommend: "A", askedAt: round,
                             question: "Which option?", options: [.init(label: "A"), .init(label: "B")],
                             risk: OwnerAskRisk.open)
        let selected = try #require(TodoDetailAsks.selections(todo: todo(ask: legacy), view: nil,
                                                             group: group, lookup: lookup()).first)
        guard case .legacy(let ask) = selected.kind else {
            Issue.record("expected the original decision row, got \(selected.kind)")
            return
        }
        #expect(ask.askedAt == round)
        #expect(ask.decisionOptions.map(\.label) == ["A", "B"])
        #expect(selected.reviewSession == nil)
    }

    @Test func verificationComesBeforeAnEarlierDecisionRound() throws {
        let supervision = TaskSupervision(state: "user_check")
        let legacy = TodoAsk(outcome: "decide", askedAt: "2026-12-30T08:00:00Z")
        let selected = try #require(TodoDetailAsks.selections(todo: todo(ask: legacy, supervision: supervision),
                                                             view: nil, group: group, lookup: lookup()).first)
        guard case .verification(let ask) = selected.kind else {
            Issue.record("expected verification, got \(selected.kind)")
            return
        }
        #expect(ask?.askedAt == legacy.askedAt)
    }

    @Test func verificationProjectionUsesThePassAndReturnCardOnce() throws {
        let verify = OwnerAsk(id: "todo:verify@round", kind: OwnerAskKind.verify, home: OwnerAskHome.todo)
        let decision = OwnerAsk(id: "todo:decision@round", kind: OwnerAskKind.decision, home: OwnerAskHome.todo)
        let selected = TodoDetailAsks.selections(todo: todo(), view: summary(asks: [verify, decision]),
                                                 group: group, lookup: lookup())
        #expect(selected.count == 1)
        guard case .verification = selected.first?.kind else {
            Issue.record("expected one verification card, got \(selected)")
            return
        }
    }

    @Test func explicitOwnerWaitingUsesALinkedAgentEvenBeforeTheSessionListLoads() throws {
        let agent = TodoItem.Agent(machineID: "m1", sessionID: "s1", title: "Worker")
        let selected = try #require(TodoDetailAsks.selections(todo: todo(agents: [agent]), view: nil,
                                                             group: group, lookup: lookup()).first)
        #expect(selected.reviewSession == SessionKey(group: group, machineID: "m1", sessionID: "s1"))
    }

    @Test func ordinaryWorkingTaskDoesNotInventAnApprovalDoor() {
        let agent = TodoItem.Agent(machineID: "m1", sessionID: "s1")
        #expect(TodoDetailAsks.selections(todo: todo(phase: "working", agents: [agent]),
                                          view: TodoSummary(phase: .working, section: .working, reason: .agentRunning),
                                          group: group, lookup: lookup()).isEmpty)
        #expect(TodoDetailAsks.selections(todo: todo(phase: "needs_you"), view: nil,
                                          group: group, lookup: lookup()).isEmpty,
                "no linked session means there is no valid Review destination")
    }

    @Test func closedCancelledSupersededAndDismissedRequestsStayHidden() {
        let agent = TodoItem.Agent(machineID: "m1", sessionID: "s1")
        #expect(TodoDetailAsks.selections(todo: todo(agents: [agent], doneAt: .now), view: nil,
                                          group: group, lookup: lookup()).isEmpty)
        var cancelled = todo(agents: [agent]); cancelled.cancelledAt = .now
        #expect(TodoDetailAsks.selections(todo: cancelled, view: nil, group: group, lookup: lookup()).isEmpty)
        #expect(TodoDetailAsks.selections(todo: todo(agents: [agent]),
                                          view: TodoSummary(section: .done, reason: .superseded),
                                          group: group, lookup: lookup()).isEmpty)
        let review = DecisionReview(reviewAt: "2026-12-30T08:00:00Z", dismissalID: "receipt")
        let ask = TodoAsk(outcome: "decide", askedAt: "2026-12-30T08:00:00Z")
        #expect(TodoDetailAsks.selections(todo: todo(ask: ask, decisionReview: review), view: nil,
                                          group: group, lookup: lookup()).isEmpty)
    }

    @Test func everyRunAskRemainsVisibleInsteadOfOnlyTheFirst() {
        let first = OwnerAsk(id: "run:m1/s1@1", kind: OwnerAskKind.plan, home: OwnerAskHome.run)
        let second = OwnerAsk(id: "run:m1/s2@2", kind: OwnerAskKind.tool, home: OwnerAskHome.run)
        let agent = TodoItem.Agent(machineID: "m1", sessionID: "s1")
        let selected = TodoDetailAsks.selections(todo: todo(agents: [agent]), view: summary(asks: [first, second]),
                                                 group: group, lookup: lookup())
        #expect(selected.count == 2)
        #expect(selected.map(\.identity) == ["card:run:m1/s1@1", "card:run:m1/s2@2"])
    }

    @Test func currentNeedsYouRoundSurvivesAnEarlierFailedStartDoneStamp() {
        let ask = OwnerAsk(id: "todo:decision@round", kind: OwnerAskKind.decision, home: OwnerAskHome.todo,
                           round: "round")
        let selected = TodoDetailAsks.selections(todo: todo(doneAt: .now), view: summary(asks: [ask]),
                                                 group: group, lookup: lookup())
        #expect(selected.count == 1)
        #expect(selected.first?.identity == "card:todo:decision@round")
    }

    @Test func bothDetailPagesWireTheExistingAskActionsAndColdRead() throws {
        let root = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent()
        let classic = try String(contentsOf: root.appending(path: "Persona/Views/Todos/TodoDetailView.swift"),
                                 encoding: .utf8)
        let core = try String(contentsOf: root.appending(path: "Persona/Features/TasksKernel/CoreTaskDetailView.swift"),
                              encoding: .utf8)
        for source in [classic, core] {
            #expect(source.contains("TodoDetailAskCard("))
            #expect(source.contains("openAgent: { openAgent($0) }"))
            #expect(source.contains("AskAboutDecision.open"))
            #expect(source.contains("openTodoDetail("))
            #expect(source.contains("Waiting on You [Tasks Kernel]"))
        }
        #expect(core.contains("review: reviewAction"))
        #expect(classic.contains(".task(id: todoID) { await loadDetail() }"))
    }

    @Test func directDetailReadPublishesOnlyThatRowBeforeTheListLoads() async throws {
        let hub = FakeHub()
        hub.taskRouteFeatures = [TaskRouteCapabilities.coreReadFeature]
        let round = "2026-12-30T08:00:00Z"
        hub.on("GET", "/api/v1/tasks/todo_cold", json: #"{"task":{"id":"todo_cold","title":"Approve the plan","phase":"needs_you","ask_pending":true,"agents":[]},"view":{"phase":"needs_you","section":"needs_you","reason":"owner_decides","rank":0,"asks":[{"id":"todo:decision@\#(round)","kind":"decision","home":"todo","round":"\#(round)","text":"Approve?","options":[{"label":"Approve"}]}]}}"#)
        var saved: [[TodoItem]] = []
        let store = TodoStore(cachedTodos: [], cacheWriter: { saved.append($0) }, hubListChanged: {},
                              v1: .on(features: TodoFeatures(view: true, places: false, asks: true)))
        defer { store.forget() }

        let item = try await store.openTodoDetail("todo_cold", api: hub.client)

        #expect(item.id == "todo_cold")
        #expect(store.todos.isEmpty, "a one-row detail read is not the merged list")
        #expect(store.byID["todo_cold"]?.title == "Approve the plan")
        #expect(store.views["todo_cold"]?.asks?.first?.id == "todo:decision@\(round)")
        #expect(saved.isEmpty, "do not persist an incomplete one-row list over the cached list")
    }

    @Test func directPlanReadUsesTheExistingPendingPlanCard() async throws {
        let hub = FakeHub()
        hub.on("GET", "/api/v1/task-plans/plan_cold",
               json: #"{"plan":{"id":"plan_cold","conversation":"main","state":"open","tasks":[{"title":"Approve release","prompt":"Release","machine":"m1","cwd":"/work"}]}}"#)
        let plan = try await hub.client.plan("plan_cold")
        #expect(plan.id == "plan_cold")
        #expect(plan.isPendingStart)
        #expect(plan.pendingTaskCount == 1)
    }
}
