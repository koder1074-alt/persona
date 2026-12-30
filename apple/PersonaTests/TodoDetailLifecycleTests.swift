import Foundation
import Testing
@testable import Persona
import PersonaWire

@MainActor
struct TodoDetailLifecycleTests {
    @Test func coldLoaderStartsInIdleAndPerformsItsFirstRead() async throws {
        let loader = TodoDetailLoader(hasTodo: false)
        #expect(loader.state == .idle)
        var reads = 0
        let owned = await loader.load(hasTodo: false) {
            reads += 1
            return TodoItem(id: "todo_cold", title: "Approve")
        }
        #expect(owned)
        #expect(reads == 1)
        #expect(loader.state == .loaded)
    }

    @Test func failedColdReadCanRetryInsteadOfStuckLoading() async throws {
        let loader = TodoDetailLoader(hasTodo: false)
        var attempts = 0
        let first = await loader.load(hasTodo: false) {
            attempts += 1
            throw APIError(status: 503, message: "unavailable")
        }
        #expect(!first)
        #expect(loader.state == .failed)
        let second = await loader.load(hasTodo: false) {
            attempts += 1
            return TodoItem(id: "todo_cold", title: "Approve")
        }
        #expect(second)
        #expect(attempts == 2)
        #expect(loader.state == .loaded)
    }

    @Test func missingColdReadHasItsOwnState() async {
        let loader = TodoDetailLoader(hasTodo: false)
        _ = await loader.load(hasTodo: false) {
            throw APIError(status: 404, message: "missing")
        }
        #expect(loader.state == .missing)
    }

    @Test func successfulDismissalHidesTheCurrentCardBeforeTheListRefreshes() async throws {
        let hub = FakeHub()
        hub.taskRouteFeatures = [TaskRouteCapabilities.writeRoutesFeature]
        let round = "2026-12-30T08:00:00Z"
        hub.on("POST", "/api/v1/tasks/t1/decision-dismiss",
               json: #"{"review_at":"\#(round)","dismissal_id":"receipt-1"}"#)
        let legacy = TodoAsk(outcome: "decide", askedAt: round)
        let todo = TodoItem(id: "t1", title: "Choose", ask: legacy,
                            decisionReview: DecisionReview(reviewAt: round))
        let summary = TodoSummary(phase: .needsYou, section: .needsYou, reason: .ownerDecides,
                                  asks: [OwnerAsk(id: "todo:decision@\(round)", kind: OwnerAskKind.decision,
                                                  home: OwnerAskHome.todo, round: round)])
        let store = TodoStore(cachedTodos: [todo], cacheWriter: nil, hubListChanged: {},
                              read: { _, _ in throw APIError(status: 503, message: "refresh failed") })
        store.views["t1"] = summary
        let tasks = TasksStore(todoStore: store, toast: { _ in })

        let dismissed = await tasks.dismissDecision(todo, api: hub.client)
        #expect(dismissed)
        #expect(tasks.dismissedDecisions.count == 1)

        let selected = TodoDetailAsks.selections(
            todo: todo, view: store.views["t1"], group: "g1",
            lookup: TodosLogic.makeSessionLookup([]),
            decisionDismissed: { item, round in tasks.detailDecisionDismissed(item, round: round) })
        #expect(selected.isEmpty)
    }

    @Test func directReadWaitsForDiskHydrationAndDoesNotAdvanceTheListGate() async throws {
        let folder = FileManager.default.temporaryDirectory
            .appendingPathComponent("todo-detail-hydration-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: folder) }
        var cached = TodoItem(id: "t1", title: "From disk")
        cached.itemType = .task
        StateCache.saveNow("todo-items", [cached], in: folder)
        let store = TodoStore(cachedTodos: nil, cacheFolder: folder, cacheWriter: nil, hubListChanged: {},
                              v1: .on(features: TodoFeatures(view: true, places: false)))
        defer { store.forget() }
        let hub = FakeHub()
        hub.taskRouteFeatures = [TaskRouteCapabilities.coreReadFeature]
        hub.on("GET", "/api/v1/tasks/t1",
               json: #"{"task":{"id":"t1","title":"From network","phase":"needs_you","agents":[]}}"#)

        let item = try await store.openTodoDetail("t1", api: hub.client)
        #expect(item.title == "From network")
        #expect(store.byID["t1"]?.title == "From network")
        #expect(store.lastLanded == 0)
        #expect(store.isDiskCacheLoaded, "waiting allowed launch hydration to finish")
    }

    @Test func dismissalRoundIsMatchedEvenWhenTheRichTodoPayloadIsStale() async throws {
        let hub = FakeHub()
        hub.taskRouteFeatures = [TaskRouteCapabilities.writeRoutesFeature]
        let round = "2026-12-30T08:00:00.123Z"
        hub.on("POST", "/api/v1/tasks/t1/decision-dismiss",
               json: #"{"review_at":"\#(round)","dismissal_id":"receipt-2"}"#)
        let todo = TodoItem(id: "t1", title: "Choose",
                            decisionReview: DecisionReview(reviewAt: round))
        let store = TodoStore(cachedTodos: [todo], cacheWriter: nil, hubListChanged: {},
                              read: { _, _ in throw APIError(status: 503, message: "refresh failed") })
        let tasks = TasksStore(todoStore: store, toast: { _ in })
        #expect(await tasks.dismissDecision(todo, api: hub.client))

        let projectionOnly = OwnerAsk(id: "todo:decision@round", kind: OwnerAskKind.decision,
                                       home: OwnerAskHome.todo, round: round)
        let selected = TodoDetailAsks.selections(
            todo: todo, view: TodoSummary(phase: .needsYou, section: .needsYou, reason: .ownerDecides,
                                          asks: [projectionOnly]),
            group: "g1", lookup: TodosLogic.makeSessionLookup([]),
            decisionDismissed: { item, round in tasks.detailDecisionDismissed(item, round: round) })
        #expect(selected.isEmpty)
    }
}
