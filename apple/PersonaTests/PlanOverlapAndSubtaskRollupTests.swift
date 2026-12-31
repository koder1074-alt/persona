import Foundation
import Testing
@testable import Persona
import PersonaWire

/// Plan-start overlap notices (`code: "plan_overlap"`) and parent to-do active `part_of` subtask rollup (#19136).
@Suite(.serialized)
@MainActor
struct PlanOverlapAndSubtaskRollupTests {
    private func decode<T: Decodable>(_ json: String, as: T.Type) throws -> T {
        try JSON.decoder.decode(T.self, from: Data(json.utf8))
    }

    private func makePlan(id: String = "plan_1", conversation: String = "conv_1") -> TaskPlan {
        TaskPlan(
            id: id,
            conversation: conversation,
            tasks: [PlanTask(title: "Fix login timeout", prompt: "Fix timeout", machine: "box", cwd: "/code/app")],
            state: .open
        )
    }

    private func makeSession(
        machine: String = "m1",
        id: String,
        state: AgentState,
        waits: Bool = false
    ) throws -> Session {
        let work = waits ? #","work":{"phase":"blocked","on":"external","wait":"CI"}"# : ""
        let json = #"{"machine_id":"\#(machine)","session_id":"\#(id)","title":"\#(id)","cwd":"/tmp","status":"\#(state == .working ? "working" : "idle")","state":"\#(state.rawValue)"\#(work)}"#
        return try decode(json, as: Session.self)
    }

    private func makeTodoStore(
        todos: [TodoItem] = [],
        read: @escaping TodoStore.Read = { try await $0.todos(etag: $1) }
    ) -> TodoStore {
        TodoStore(
            cachedTodos: todos,
            cacheWriter: nil,
            hubListChanged: {},
            read: read,
            v1: TodoStore.V1(
                isOn: { false },
                features: { TodoFeatures() },
                lookup: { _ in nil },
                loadCache: { nil },
                saveCache: nil
            )
        )
    }

    private func makeOverlapAPIError(
        message: String,
        todoID: String? = nil,
        todoTitle: String? = nil,
        todoURL: String? = nil,
        conflictsJSON: String? = nil,
        planJSON: String? = nil
    ) -> APIError {
        var payload: [String: Any] = [
            "error": message,
            "code": "plan_overlap",
            "retryable": false,
        ]
        if let todoID { payload["todo_id"] = todoID }
        if let todoTitle { payload["todo_title"] = todoTitle }
        if let todoURL { payload["todo_url"] = todoURL }
        if let conflictsJSON,
           let conflicts = try? JSONSerialization.jsonObject(with: Data(conflictsJSON.utf8)) {
            payload["conflicts"] = conflicts
        }
        if let planJSON,
           let plan = try? JSONSerialization.jsonObject(with: Data(planJSON.utf8)) {
            payload["plan"] = plan
        }
        let data = try! JSONSerialization.data(withJSONObject: payload)
        return APIError(
            status: 409,
            message: APIError.message(in: data) ?? message,
            fields: APIError.fields(in: data),
            rawBody: data,
            requestPath: "/api/v1/task-plans/plan_overlap_1/start"
        )
    }

    private func makeOverlap(index: Int, certainty: PlanOverlapCertainty = .suspected,
                             todoID: String? = "todo_existing", title: String? = "Existing work",
                             state: PlanOverlapTodoState? = .working) -> PlanTaskOverlap {
        PlanTaskOverlap(taskIndex: index, certainty: certainty,
                        todoId: todoID.map(TodoID.init(rawValue:)), todoTitle: title,
                        todoUrl: todoID.map { "/todos/\($0)" }, todoState: state)
    }

    private func makeOverlapPlan(tasks: [PlanTask], overlaps: [PlanTaskOverlap]? = nil,
                                 state: TaskPlan.State = .open) -> TaskPlan {
        TaskPlan(id: "plan_overlap_1", conversation: "conv_1", tasks: tasks, state: state,
                 start: PlanStartView(reason: .startAuthorization, overlaps: overlaps))
    }

    // MARK: - Plan overlap

    @Test func planOverlapParsesFieldsAndURLVariants() throws {
        let err = makeOverlapAPIError(
            message: "这项工作已经由「修复登录超时」在做。",
            todoID: "todo_existing",
            todoTitle: "修复登录超时",
            todoURL: "/todos/todo_existing"
        )
        let notice = try #require(PlanOverlapNotice(error: err))
        #expect(notice.message == "这项工作已经由「修复登录超时」在做。")
        #expect(notice.todoID == "todo_existing")
        #expect(notice.todoTitle == "修复登录超时")
        #expect(notice.hasTarget)
        #expect(!notice.message.contains("todo_"))
        #expect(!notice.message.contains("agent_send"))
        #expect(!notice.message.contains("continues"))
        #expect(!notice.message.contains("distinct_from"))

        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "/todos/todo_rel").todoID == "todo_rel")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "/todos?id=todo_q").todoID == "todo_q")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "https://hub.example/todos/todo_web").todoID == "todo_web")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "https://hub.example/prefix/todos/todo_sub").todoID == "todo_sub")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "persona://open/todos/todo_app").todoID == "todo_app")
        #expect(PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "persona://task/todo_legacy").todoID == "todo_legacy")

        let customURL = PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "https://hub.example/custom/view")
        #expect(customURL.todoID == nil)
        #expect(customURL.url?.absoluteString == "https://hub.example/custom/view")

        let unsafe = PlanOverlapNotice.parseTarget(todoID: nil, rawURL: "javascript:alert(1)")
        #expect(unsafe.todoID == nil && unsafe.url == nil)

        let otherErr = APIError(status: 400, message: "bad request", fields: ["code": "invalid_request"])
        #expect(PlanOverlapNotice(error: otherErr) == nil)
    }

    @Test func planOverlapDecodesConflictsAndRefreshedPlan() throws {
        let planJSON = #"{"id":"plan_overlap_1","conversation":"conv_1","state":"open","resolution":"covered","tasks":[{"title":"Fix login timeout","prompt":"Fix timeout","machine":"box","cwd":"/code/app","skipped":true,"covered_by":{"todo_id":"todo_cover","todo_title":"Existing fix","todo_url":"/todos/todo_cover"}}],"start":{"reason":"start_authorization","overlaps":[{"task_index":0,"certainty":"confirmed","todo_id":"todo_cover","todo_title":"Existing fix","todo_url":"/todos/todo_cover","todo_state":"working"}]}}"#
        let error = makeOverlapAPIError(
            message: "Already covered",
            todoID: "todo_legacy",
            conflictsJSON: #"[{"task_index":0,"certainty":"confirmed","todo_id":"todo_cover","todo_title":"Existing fix","todo_url":"/todos/todo_cover","todo_state":"working"}]"#,
            planJSON: planJSON
        )
        let notice = try #require(PlanOverlapNotice(error: error))
        #expect(notice.conflicts.count == 1)
        #expect(notice.conflicts[0].taskIndex == 0)
        #expect(notice.conflicts[0].certainty == .confirmed)
        #expect(notice.conflicts[0].todoId == TodoID("todo_cover"))
        #expect(notice.conflicts[0].todoState == .working)
        #expect(notice.plan?.id == "plan_overlap_1")
        #expect(notice.plan?.resolution == "covered")
        #expect(notice.plan?.isAutoCovered == false, "dismissed/covered is the settled receipt; open/covered stays pending")
        #expect(notice.plan?.tasks[0].coveredBy?.todoId == TodoID("todo_cover"))

        let oldStyle = PlanOverlapNotice(message: "Legacy", todoID: "todo_legacy")
        #expect(oldStyle.conflicts.isEmpty && oldStyle.plan == nil)
    }

    @Test func startPlanEncodesOverlapIndicesOnlyWhenNonEmpty() async throws {
        let hub = FakeHub()
        let path = "/api/v1/task-plans/plan_overlap_1/start"
        hub.on("POST", path, json: #"{"plan":{"id":"plan_overlap_1","conversation":"conv_1","state":"started","tasks":[]}}"#)
        _ = try await hub.client.startPlan("plan_overlap_1")
        _ = try await hub.client.startPlan("plan_overlap_1", skipIndices: [0, 2], allowOverlapIndices: [1])
        let requests = hub.sent("POST", path)
        #expect(requests.count == 2)
        let empty = try #require(try JSONSerialization.jsonObject(with: #require(requests[0].body)) as? [String: Any])
        let populated = try #require(try JSONSerialization.jsonObject(with: #require(requests[1].body)) as? [String: Any])
        #expect(empty["skip_indices"] == nil && empty["allow_overlap_indices"] == nil)
        #expect(populated["skip_indices"] as? [Int] == [0, 2])
        #expect(populated["allow_overlap_indices"] as? [Int] == [1])
    }

    @Test func previewAndStoreForwardOverlapIndices() async throws {
        let hub = FakeHub()
        let path = "/api/v1/task-plans/plan_overlap_1/permission-preview"
        hub.on("POST", path, json: #"{"permissions":[],"ready_count":0,"blocked_count":0}"#)
        let plan = makeOverlapPlan(tasks: [
            PlanTask(title: "A", prompt: "A", machine: "box", cwd: "/a"),
            PlanTask(title: "B", prompt: "B", machine: "box", cwd: "/b"),
        ])
        let store = TasksStore(todoStore: makeTodoStore(), toast: { _ in })
        _ = try await store.previewPlanPermissions(plan, skipIndices: [0], allowOverlapIndices: [1], api: hub.client)
        _ = try await store.previewPlanPermissions(plan, api: hub.client)
        let requests = hub.sent("POST", path)
        let body = try #require(try JSONSerialization.jsonObject(with: #require(requests.first?.body)) as? [String: Any])
        let empty = try #require(try JSONSerialization.jsonObject(with: #require(requests.last?.body)) as? [String: Any])
        #expect(body["skip_indices"] as? [Int] == [0])
        #expect(body["allow_overlap_indices"] as? [Int] == [1])
        #expect(empty["skip_indices"] == nil && empty["allow_overlap_indices"] == nil)
    }

    @Test func storeAbsorbsRuntimeConflictsRefreshedPlanAndClearsAfterSuccess() async throws {
        let hub = FakeHub()
        let plan = makeOverlapPlan(tasks: [PlanTask(title: "A", prompt: "A", machine: "box", cwd: "/a")])
        let path = "/api/v1/task-plans/\(plan.id)/start"
        let refreshed = #"{"id":"plan_overlap_1","conversation":"conv_1","state":"open","tasks":[{"title":"A","prompt":"A","machine":"box","cwd":"/a","skipped":true}],"start":{"reason":"start_authorization"}}"#
        hub.on("POST", path) { _ in
            self.makeOverlapAPIError(message: "Overlap", conflictsJSON: #"[{"task_index":0,"certainty":"suspected","todo_id":"todo_new","todo_title":"New cover","todo_url":"/todos/todo_new"}]"#, planJSON: refreshed)
        }
        let store = TasksStore(todoStore: makeTodoStore(), toast: { _ in })
        let result = await store.start(plan, api: hub.client)
        #expect(result == .overlap)
        #expect(store.planOverlapConflicts[plan.id]?.count == 1)
        #expect(store.planOverlapConflicts[plan.id]?.first?.todoId == TodoID("todo_new"))
        #expect(store.plans[plan.id]?.tasks.first?.skipped == true)
        #expect(store.planOverlaps[plan.id]?.conflicts.count == 1)

        var toasts: [Toast] = []
        let coveredStore = TasksStore(todoStore: makeTodoStore(), toast: { toasts.append($0) })
        hub.on("POST", path) { _ in
            self.makeOverlapAPIError(message: "Overlap", conflictsJSON: #"[{"task_index":0,"certainty":"suspected","todo_id":"todo_new"}]"#)
        }
        _ = await coveredStore.start(plan, api: hub.client)
        #expect(coveredStore.planOverlapConflicts[plan.id] != nil)
        hub.on("POST", path, json: #"{"plan":{"id":"plan_overlap_1","conversation":"conv_1","state":"dismissed","resolution":"covered","tasks":[]}}"#)
        hub.on("GET", "/api/v1/todos", json: #"{"todos":[]}"#)
        let covered = await coveredStore.start(plan, api: hub.client)
        #expect(covered == .autoCovered)
        #expect(coveredStore.planOverlapConflicts[plan.id] == nil)
        #expect(coveredStore.planOverlaps[plan.id] == nil)
        #expect(toasts.last?.style == .success)
    }

    @Test func overlapResolutionConfirmedSkipsOnlyUnskippedRows() {
        let tasks = [
            PlanTask(title: "Confirmed", prompt: "A", machine: "box", cwd: "/a"),
            PlanTask(title: "Already skipped", prompt: "B", machine: "box", cwd: "/b", skipped: true),
            PlanTask(title: "Covered", prompt: "C", machine: "box", cwd: "/c",
                     coveredBy: PlanTaskCoveredBy(todoId: TodoID("todo_c"))),
            PlanTask(title: "Start", prompt: "D", machine: "box", cwd: "/d"),
        ]
        let plan = makeOverlapPlan(tasks: tasks, overlaps: [makeOverlap(index: 0, certainty: .confirmed)])
        let resolution = PlanOverlapResolution(plan: plan)
        #expect(resolution.activeIndices == [3])
        #expect(resolution.skipIndices == [0], "already settled skipped/covered rows must not be sent again")
        #expect(resolution.allowOverlapIndices.isEmpty)
        #expect(resolution.rows[0].confirmedCovered)
        #expect(resolution.rows[1].confirmedCovered)
        #expect(resolution.rows[2].confirmedCovered)
        #expect(resolution.settledIndices == [0, 1, 2])
        #expect(resolution.startCount == 1 && resolution.hasAnySkipped)
    }

    @Test func overlapResolutionSingleAndParallelSuspectedStartWithoutOverridesAtZero() {
        let single = makeOverlapPlan(tasks: [PlanTask(title: "A", prompt: "A", machine: "box", cwd: "/a")],
                                     overlaps: [makeOverlap(index: 0)])
        let singleState = PlanOverlapResolution(plan: single)
        #expect(singleState.startCount == 0)
        #expect(singleState.activeIndices.isEmpty)
        #expect(singleState.skipIndices == [0])
        #expect(singleState.allowOverlapIndices.isEmpty)
        #expect(singleState.singleSuspected)
        #expect(singleState.rows[0].preSkipped)

        let both = makeOverlapPlan(tasks: [
            PlanTask(title: "A", prompt: "A", machine: "box", cwd: "/a"),
            PlanTask(title: "B", prompt: "B", machine: "box", cwd: "/b"),
        ], overlaps: [makeOverlap(index: 0), makeOverlap(index: 1, todoID: "todo_b")])
        let double = PlanOverlapResolution(plan: both)
        #expect(double.startCount == 0 && !double.singleSuspected)
        #expect(double.skipIndices == [0, 1])
        #expect(double.rows.map(\.suspected?.taskIndex) == [0, 1])

        let overridden = PlanOverlapResolution(plan: both, overrides: [0: true])
        #expect(overridden.activeIndices == [0])
        #expect(overridden.skipIndices == [1])
        #expect(overridden.allowOverlapIndices == [0])
        let skippedAgain = PlanOverlapResolution(plan: both, overrides: [0: false, 1: true])
        #expect(skippedAgain.activeIndices == [1])
        #expect(skippedAgain.skipIndices == [0])
        #expect(skippedAgain.allowOverlapIndices == [1])
    }

    @Test func overlapResolutionMergesRuntimeDeduplicatesAndClearsStaleOverrides() {
        let plan = makeOverlapPlan(tasks: [
            PlanTask(title: "A", prompt: "A", machine: "box", cwd: "/a"),
            PlanTask(title: "B", prompt: "B", machine: "box", cwd: "/b"),
            PlanTask(title: "C", prompt: "C", machine: "box", cwd: "/c"),
        ], overlaps: [makeOverlap(index: 0, todoID: "plan_a")])
        let runtime = [makeOverlap(index: 0, todoID: "runtime_a"), makeOverlap(index: 1, todoID: "runtime_b"),
                       makeOverlap(index: 99, todoID: "out_of_range")]
        let merged = PlanOverlapResolution(plan: plan, runtimeConflicts: runtime)
        #expect(merged.rows.count == 3)
        #expect(merged.rows[0].overlap?.todoId == TodoID("plan_a"), "plan projection wins duplicate index")
        #expect(merged.rows[1].overlap?.todoId == TodoID("runtime_b"))
        #expect(merged.rows[2].overlap == nil)

        let choices = PlanChoices()
        choices.overlapOverrides = [0: true, 1: false]
        choices.ownerConfirmed = [0: "rev", 1: "rev"]
        choices.clearOverrides(for: [makeOverlap(index: 1)])
        #expect(choices.overlapOverrides == [0: true])
        #expect(choices.ownerConfirmed == [0: "rev"], "both true and false overrides are invalidated")
    }

    @Test func overlapResolutionEditedIndexAndPartialDeferredAreMixedSafely() {
        let tasks = [
            PlanTask(title: "Started", prompt: "A", machine: "box", cwd: "/a", todoID: "todo_started"),
            PlanTask(title: "Deferred suspected", prompt: "B", machine: "box", cwd: "/b", permissionDeferred: true),
            PlanTask(title: "Deferred clean", prompt: "C", machine: "box", cwd: "/c", permissionDeferred: true),
        ]
        let plan = makeOverlapPlan(tasks: tasks, overlaps: [makeOverlap(index: 1)], state: .started)
        let initial = PlanOverlapResolution(plan: plan)
        #expect(initial.rows[0].alreadyStarted && !initial.rows[0].willStart)
        #expect(initial.activeIndices == [2])
        #expect(initial.skipIndices == [1])
        #expect(initial.settledIndices == [0])

        let edited = PlanOverlapResolution(plan: plan, editedIndices: [1])
        #expect(edited.activeIndices == [1, 2])
        #expect(edited.allowOverlapIndices.isEmpty, "an edit reopens review but is not an explicit allow_overlap override")
        #expect(edited.skipIndices.isEmpty)
        let explicitlyAllowed = PlanOverlapResolution(plan: plan, overrides: [1: true])
        #expect(explicitlyAllowed.allowOverlapIndices == [1])
        #expect(explicitlyAllowed.activeIndices == [1, 2])

        let choices = PlanChoices()
        let initial = choices.resolution(for: plan)
        let keyBefore = choices.makePreviewKey(for: plan, edits: nil, resolution: initial)
        choices.setOverlapStartAnyway(true, index: 1)
        let changed = choices.resolution(for: plan)
        let keyAfter = choices.makePreviewKey(for: plan, edits: nil, resolution: changed)
        #expect(keyBefore != keyAfter, "overlap choices participate in the permission-preview key")
    }

    @Test func planChoicesSendOverlapIndicesThroughDirectAndPermissionStarts() async throws {
        let task = PlanTask(title: "A", prompt: "A", machine: "box", cwd: "/a")
        let plan = makeOverlapPlan(tasks: [task, task], overlaps: [makeOverlap(index: 0), makeOverlap(index: 1)])
        let hub = FakeHub()
        let startPath = "/api/v1/task-plans/\(plan.id)/start"
        let permissionPath = "/api/v1/task-plans/\(plan.id)/permission-start"
        let startedPlan = #"{"plan":{"id":"plan_overlap_1","conversation":"conv_1","state":"started","tasks":[]}}"#
        hub.on("POST", startPath, json: startedPlan)
        hub.on("POST", permissionPath, json: startedPlan)
        hub.on("GET", "/api/v1/todos", json: #"{"todos":[]}"#)
        let store = TasksStore(todoStore: makeTodoStore(), toast: { _ in })
        let zero = PlanChoices()
        #expect(zero.startDirect(plan, store: store) == nil, "zero active rows never sends an empty start")

        let direct = PlanChoices()
        direct.setOverlapStartAnyway(true, index: 0)
        await direct.startDirect(plan, store: store)?.value

        let permission = PlanChoices()
        permission.setOverlapStartAnyway(true, index: 0)
        let overlap = permission.resolution(for: plan)
        let review = PlanPermissionReview(permissions: [
            TaskPermissionPreview(effective: "auto", revision: "rev-0"),
            TaskPermissionPreview(),
        ], readyCount: 1, blockedCount: 0)
        permission.preview = review
        permission.previewKey = permission.makePreviewKey(for: plan, edits: nil, resolution: overlap)
        await permission.startChecked(plan, store: store)?.value

        let directBody = try #require(try JSONSerialization.jsonObject(with: #require(hub.sent("POST", startPath).first?.body)) as? [String: Any])
        let permissionBody = try #require(try JSONSerialization.jsonObject(with: #require(hub.sent("POST", permissionPath).first?.body)) as? [String: Any])
        for (name, body) in [("direct", directBody), ("permission", permissionBody)] {
            #expect(body["skip_indices"] as? [Int] == [1], "\(name) skips the second suspected row")
            #expect(body["allow_overlap_indices"] as? [Int] == [0], "\(name) allows the first explicit override")
        }
    }

    @Test func autoCoveredPlanDecodesResolutionAndCalmSummary() throws {
        let json = #"{"id":"plan_covered","conversation":"conv_1","state":"dismissed","resolution":"covered","tasks":[{"title":"A","prompt":"A","machine":"box","cwd":"/a","skipped":true,"covered_by":{"todo_id":"todo_a","todo_title":"Existing A","todo_url":"/todos/todo_a"}}]}"#
        let plan = try JSON.decoder.decode(TaskPlan.self, from: Data(json.utf8))
        #expect(plan.isAutoCovered)
        #expect(plan.resolution == "covered")
        let summary = PlanCard.settledSummary(plan: plan, todos: [])
        #expect(summary.dispatchedCount == 0 && summary.failed.isEmpty)
        #expect(summary.covered.first?.todoID == "todo_a")
    }

    @Test func startPlanOverlapShowsLocalizedMessageAndOpensExistingTodo() async throws {
        let hub = FakeHub()
        let plan = makePlan(id: "plan_overlap_1")
        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start") { _ in
            throw self.makeOverlapAPIError(
                message: "这项工作已经由「修复登录超时」在做。",
                todoID: "todo_existing",
                todoTitle: "修复登录超时",
                todoURL: "/todos/todo_existing"
            )
        }
        var toasts: [Toast] = []
        var openedTodos: [String] = []
        let todoStore = makeTodoStore()
        let store = TasksStore(
            todoStore: todoStore,
            toast: { toasts.append($0) },
            openTodo: { openedTodos.append($0) }
        )

        await store.start(plan, api: hub.client)

        let toast = try #require(toasts.last)
        #expect(toast.style == .error)
        #expect(toast.message == "这项工作已经由「修复登录超时」在做。")
        #expect(!toast.message.hasPrefix("没开起来"))
        #expect(toast.action?.title == "打开任务")
        #expect(store.planOverlaps[plan.id]?.todoID == "todo_existing")

        toast.action?.run()
        #expect(openedTodos == ["todo_existing"])
    }

    @Test func startPlanOverlapFallsBackToTodoURLWhenTodoIDIsAbsent() async throws {
        let hub = FakeHub()
        let planFromPath = makePlan(id: "plan_url_path")
        let planFromHTTP = makePlan(id: "plan_url_http")
        let planNoTarget = makePlan(id: "plan_no_target")

        hub.on("POST", "/api/v1/task-plans/\(planFromPath.id)/start") { _ in
            throw self.makeOverlapAPIError(
                message: "这项工作已经由「日志清理」在做。",
                todoURL: "/todos/todo_from_path"
            )
        }
        hub.on("POST", "/api/v1/task-plans/\(planFromHTTP.id)/start") { _ in
            throw self.makeOverlapAPIError(
                message: "这项工作已经在做了。",
                todoURL: "https://hub.example/work/item-42"
            )
        }
        hub.on("POST", "/api/v1/task-plans/\(planNoTarget.id)/start") { _ in
            throw self.makeOverlapAPIError(message: "这项工作已经在做了。")
        }

        var toasts: [Toast] = []
        var openedTodos: [String] = []
        var openedURLs: [URL] = []
        let todoStore = makeTodoStore()
        let store = TasksStore(
            todoStore: todoStore,
            toast: { toasts.append($0) },
            openTodo: { openedTodos.append($0) },
            openURL: { openedURLs.append($0) }
        )

        await store.start(planFromPath, api: hub.client)
        toasts.last?.action?.run()
        #expect(openedTodos == ["todo_from_path"])

        await store.start(planFromHTTP, api: hub.client)
        toasts.last?.action?.run()
        #expect(openedURLs.map(\.absoluteString) == ["https://hub.example/work/item-42"])

        await store.start(planNoTarget, api: hub.client)
        #expect(toasts.last?.message == "这项工作已经在做了。")
        #expect(toasts.last?.action == nil)
    }

    @Test func startPlanNonOverlapErrorKeepsExistingPrefixAndSuccessfulStartClearsOverlap() async throws {
        let hub = FakeHub()
        let plan = makePlan(id: "plan_other")
        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start") { _ in
            throw APIError(status: 400, message: "工作目录不存在", fields: ["code": "invalid_request"])
        }
        var toasts: [Toast] = []
        let todoStore = makeTodoStore()
        let store = TasksStore(todoStore: todoStore, toast: { toasts.append($0) })

        await store.start(plan, api: hub.client)

        let toast = try #require(toasts.last)
        #expect(toast.message == "没开起来：工作目录不存在")
        #expect(toast.action == nil)
        #expect(store.planOverlaps[plan.id] == nil)

        // An overlap notice recorded on a plan clears once the plan starts cleanly.
        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start") { _ in
            throw self.makeOverlapAPIError(message: "这项工作已经由「A」在做。", todoID: "todo_a")
        }
        await store.start(plan, api: hub.client)
        #expect(store.planOverlaps[plan.id]?.todoID == "todo_a")

        hub.on("POST", "/api/v1/task-plans/\(plan.id)/start", json: #"{"plan":{"id":"plan_other","conversation":"conv_1","state":"started","tasks":[{"title":"Fix login timeout","prompt":"Fix timeout","machine":"box","cwd":"/code/app"}]}}"#)
        hub.on("GET", "/api/v1/todos", json: #"{"todos":[]}"#)
        await store.start(plan, api: hub.client)
        #expect(store.planOverlaps[plan.id] == nil)
    }

    // MARK: - Parent to-do active subtask rollup

    @Test func todoSummaryActiveStepViewMatchesWorkingAndWaitingOnly() {
        let working = TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 2))
        let waiting = TodoSummary(phase: .waiting, section: .waiting, reason: .parked, steps: TodoStepCount(done: 1, total: 3))
        let noSteps = TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: nil)
        let zeroSteps = TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 0))
        let idleSteps = TodoSummary(phase: .todo, section: .todo, reason: .rest, steps: TodoStepCount(done: 0, total: 2))
        let needsYouSteps = TodoSummary(phase: .needsYou, section: .needsYou, reason: .ownerDecides, steps: TodoStepCount(done: 0, total: 2))

        #expect(working.activeStepTaskState == .working && working.hasActiveStepView)
        #expect(waiting.activeStepTaskState == .waiting && waiting.hasActiveStepView)
        #expect(noSteps.activeStepTaskState == nil && !noSteps.hasActiveStepView)
        #expect(zeroSteps.activeStepTaskState == nil && !zeroSteps.hasActiveStepView)
        #expect(idleSteps.activeStepTaskState == nil && !idleSteps.hasActiveStepView)
        #expect(needsYouSteps.activeStepTaskState == nil && !needsYouSteps.hasActiveStepView)
    }

    @Test func tasksStoreStateRollsUpActiveStepViewAndPartOfSubtasks() async throws {
        let workingSession = try makeSession(id: "s_work", state: .working)
        let waitingSession = try makeSession(id: "s_wait", state: .idle, waits: true)
        let idleSession = try makeSession(id: "s_idle", state: .idle)
        let sessionsByID = ["s_work": workingSession, "s_wait": waitingSession, "s_idle": idleSession]

        let parentWorking = TodoItem(id: "parent_work", title: "总待办（子任务在跑）")
        let childWorking = TodoItem(
            id: "child_work",
            title: "实现接口",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_work"
        )
        let parentWaiting = TodoItem(id: "parent_wait", title: "总待办（子任务在等）")
        let childWaiting = TodoItem(
            id: "child_wait",
            title: "等待 CI",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_wait")],
            partOf: "parent_wait"
        )
        let parentIdle = TodoItem(id: "parent_idle", title: "总待办（子任务已停/完成）")
        let childDone = TodoItem(
            id: "child_done",
            title: "已完成子任务",
            doneAt: .now,
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_idle"
        )
        let childOwnerDecision = TodoItem(
            id: "todo_od_123",
            title: "内部决策项",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_idle"
        )
        let childIdle = TodoItem(
            id: "child_idle",
            title: "空闲子任务",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_idle")],
            partOf: "parent_idle"
        )
        let parentViewOnly = TodoItem(id: "parent_view", title: "总待办（服务端视图汇总）")
        let doneParent = TodoItem(id: "parent_done", title: "已完成总待办", doneAt: .now)
        let childOfDone = TodoItem(
            id: "child_of_done",
            title: "子任务",
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_done"
        )

        let allTodos = [
            parentWorking, childWorking,
            parentWaiting, childWaiting,
            parentIdle, childDone, childOwnerDecision, childIdle,
            parentViewOnly,
            doneParent, childOfDone,
        ]
        let views: [String: TodoSummary] = [
            "parent_view": TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 2)),
            "parent_done": TodoSummary(phase: .working, section: .working, reason: .agentRunning, steps: TodoStepCount(done: 0, total: 1)),
        ]
        let todoStore = makeTodoStore(
            todos: allTodos,
            read: { _, _ in TodosPage(list: allTodos, views: views) }
        )
        await todoStore.refresh(api: FakeHub().client)

        let store = TasksStore(todoStore: todoStore, sessionLookup: { sessionsByID[$0.sessionID] })
        #expect(store.state(parentWorking) == .working)
        #expect(store.state(parentWaiting) == .waiting)
        #expect(store.state(parentViewOnly) == .working)
        #expect(store.state(parentIdle) == .notStarted)
        #expect(store.state(doneParent) == .done)
    }

    @Test func todosLogicTriageAndDetailRollUpActiveSubtasksWithoutAbsorbingNeedsYou() throws {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let old = now.addingTimeInterval(-72 * 3600)
        let working = try makeSession(id: "s_work", state: .working)
        let waiting = try makeSession(id: "s_wait", state: .idle, waits: true)
        let asking = try makeSession(id: "s_ask", state: .needsYou)
        let lookup = TodosLogic.makeSessionLookup([working, waiting, asking])

        let parent = TodoItem(id: "parent_1", title: "发布前总待办", createdAt: old, updatedAt: old, origin: "c1")
        let childWork = TodoItem(
            id: "child_1",
            title: "子任务：跑编译",
            createdAt: now,
            updatedAt: now,
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_work")],
            partOf: "parent_1"
        )
        let childWait = TodoItem(
            id: "child_2",
            title: "子任务：等 CI",
            createdAt: now.addingTimeInterval(-60),
            updatedAt: now.addingTimeInterval(-60),
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_wait")],
            partOf: "parent_1"
        )
        let parentAskOnly = TodoItem(id: "parent_ask", title: "只有等回复子任务的总待办", createdAt: now, updatedAt: now)
        let childAsk = TodoItem(
            id: "child_ask",
            title: "需要确认的子任务",
            createdAt: now,
            updatedAt: now,
            agents: [TodoItem.Agent(machineID: "m1", sessionID: "s_ask")],
            partOf: "parent_ask"
        )

        let all = [parent, childWork, childWait, parentAskOnly, childAsk]

        #expect(TodosLogic.resolvedTodoStatus(parent, in: all, lookup: lookup) == .working)
        #expect(TodosLogic.hasActiveSubtasks(parent, in: all, lookup: lookup))
        #expect(TodosLogic.activeSubtasks(for: parent.id, in: all, lookup: lookup).map(\.todo.id) == ["child_1", "child_2"])

        // Working wins over waiting; waiting-only still rolls up as waiting.
        #expect(TodosLogic.resolvedTodoStatus(parent, in: [parent, childWait], lookup: lookup) == .waiting)

        // Needs-you child surfaces independently and is not absorbed onto the parent.
        #expect(TodosLogic.resolvedTodoStatus(parentAskOnly, in: all, lookup: lookup) == .notStarted)
        #expect(!TodosLogic.hasActiveSubtasks(parentAskOnly, in: all, lookup: lookup))

        // Triage moves even an older (>48h) idle parent into Working, including when search narrows to only the parent.
        let filtered = TodoListLogic.list(
            all,
            searched: [parent],
            filter: .all,
            lookup: lookup,
            now: now,
            restored: [:],
            calendar: .current
        )
        #expect(filtered.activeSubtasks[parent.id] == .working)
        #expect(filtered.result.groups(.working).map(\.lead.id) == [parent.id])
        #expect(filtered.result.groups(.shelved).isEmpty)
        #expect(filtered.result.groups(.other).isEmpty)

        // AssistantEntries lifts the parent in the tray from notStarted to working.
        let entries = AssistantEntries.split(
            conversation: "c1",
            main: "c1",
            todos: all,
            sessions: [working, waiting, asking],
            interactions: [],
            plans: [:],
            feed: [],
            now: now
        )
        let parentRow = entries.running.first { row in
            if case .task(let id, _, _) = row { return id == parent.id }
            return false
        }
        #expect(parentRow == .task(id: parent.id, status: .working, agents: 0))

        // TodoDetailView demotes "Hand to Agent" from primary pill whenever active subtasks exist.
        #expect(TodoDetailView.handToAgentProminent(canRetry: false, hasActiveSubtasks: false))
        #expect(!TodoDetailView.handToAgentProminent(canRetry: false, hasActiveSubtasks: true))
        #expect(!TodoDetailView.handToAgentProminent(canRetry: true, hasActiveSubtasks: false))
    }

    @Test func stoppedTaskMakesDoneTheOnlyPrimaryAction() {
        for state in [TaskState.followup, .unread] {
            #expect(TodoDetailView.completionProminent(open: true, state: state, canRetry: false, hasActiveSubtasks: false))
            #expect(!TodoDetailView.handToAgentProminent(canRetry: false, hasActiveSubtasks: false, completionProminent: true))
        }
        #expect(!TodoDetailView.completionProminent(open: false, state: .followup, canRetry: false, hasActiveSubtasks: false))
        #expect(!TodoDetailView.completionProminent(open: true, state: .working, canRetry: false, hasActiveSubtasks: false))
        #expect(!TodoDetailView.completionProminent(open: true, state: .followup, canRetry: true, hasActiveSubtasks: false))
        #expect(!TodoDetailView.completionProminent(open: true, state: .followup, canRetry: false, hasActiveSubtasks: true))
    }

    // MARK: - Settled plan coverage & superseded failed starts (#21809)

    @Test func settledPlanCardExcludesSkippedCoveredAndSupersededFromFailuresAndCounts() {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let workingTodo = TodoItem(id: "t_work", title: "Run migration", createdAt: now, updatedAt: now)
        let supersededFailed = TodoItem(
            id: "t_sup",
            title: "Fix login timeout",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            planID: "plan_batch",
            startError: "computer offline"
        )
        let activeReplacement = TodoItem(
            id: "t_cover",
            title: "Fix login timeout",
            createdAt: now.addingTimeInterval(-60),
            updatedAt: now.addingTimeInterval(-60)
        )
        let realFailed = TodoItem(
            id: "t_real_fail",
            title: "Audit firewall rules",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            planID: "plan_batch",
            startError: "launcher missing"
        )

        let plan = TaskPlan(
            id: "plan_batch",
            conversation: "conv_1",
            tasks: [
                PlanTask(title: "Run migration", prompt: "Run", machine: "box", cwd: "/code", todoID: "t_work"),
                PlanTask(
                    title: "Sync docs",
                    prompt: "Sync",
                    machine: "box",
                    cwd: "/code",
                    error: "stale overlap error",
                    skipped: true,
                    coveredBy: PlanTaskCoveredBy(todoId: TodoID("t_docs"), todoTitle: "Update API docs", todoUrl: "/todos/t_docs", auto: true)
                ),
                PlanTask(title: "Fix login timeout", prompt: "Fix", machine: "box", cwd: "/code", todoID: "t_sup", error: "computer offline"),
                PlanTask(title: "Audit firewall rules", prompt: "Audit", machine: "box", cwd: "/code", todoID: "t_real_fail", error: "launcher missing"),
            ],
            state: .started
        )

        let summary = PlanCard.settledSummary(
            plan: plan,
            todos: [workingTodo, supersededFailed, activeReplacement, realFailed],
            views: [:],
            now: now
        )
        #expect(summary.dispatchedCount == 3, "pre-skipped/covered task must not inflate dispatched count")
        #expect(summary.failed.map(\.title) == ["Audit firewall rules"], "only genuine uncovered failures stay red")
        #expect(summary.covered.count == 2)
        #expect(summary.covered[0].taskTitle == "Sync docs")
        #expect(summary.covered[0].todoID == "t_docs")
        #expect(summary.covered[0].todoTitle == "Update API docs")
        #expect(summary.covered[1].taskTitle == "Fix login timeout")
        #expect(summary.covered[1].todoID == "t_cover")
        #expect(summary.covered[1].todoTitle == "Fix login timeout")

        // All-covered multi-task plan uses a calm covered header instead of "Started 0 tasks".
        let allCoveredPlan = TaskPlan(
            id: "plan_all_covered",
            conversation: "conv_1",
            tasks: [
                PlanTask(title: "Task A", prompt: "A", machine: "box", cwd: "/code", skipped: true,
                         coveredBy: PlanTaskCoveredBy(todoId: TodoID("t_a"), todoTitle: "Existing A")),
                PlanTask(title: "Task B", prompt: "B", machine: "box", cwd: "/code", skipped: true),
            ],
            state: .started
        )
        let allCovered = PlanCard.settledSummary(plan: allCoveredPlan, todos: [], views: [:], now: now)
        #expect(allCovered.dispatchedCount == 0)
        #expect(allCovered.failed.isEmpty)
        #expect(allCovered.covered.count == 2)
        #expect(allCovered.headerText == String(localized: "\(2) covered [Plan Card]"))
    }

    @Test func tasksStoreMarksSupersededFailedStartDoneAndOpensCoveringTodo() {
        let now = Date(timeIntervalSince1970: 1_800_000_000)
        let failed = TodoItem(
            id: "f_sup",
            title: "Ship telemetry patch",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            startError: "computer offline"
        )
        let replacement = TodoItem(
            id: "a_cover",
            title: "Ship telemetry patch",
            createdAt: now.addingTimeInterval(-60),
            updatedAt: now.addingTimeInterval(-60)
        )
        let genuineFail = TodoItem(
            id: "f_real",
            title: "Rotate secrets",
            createdAt: now.addingTimeInterval(-120),
            updatedAt: now.addingTimeInterval(-120),
            startError: "no launcher"
        )

        var openedTodos: [String] = []
        let todoStore = makeTodoStore(todos: [failed, replacement, genuineFail])
        let store = TasksStore(todoStore: todoStore, toast: { _ in }, openTodo: { openedTodos.append($0) })

        #expect(store.state(failed) == .done)
        #expect(store.state(genuineFail) == .failed)
        let info = store.supersededInfo(for: failed, now: now)
        #expect(info?.todoID == "a_cover")
        #expect(info?.todoTitle == "Ship telemetry patch")

        store.openCoveringTodo(id: info?.todoID)
        #expect(openedTodos == ["a_cover"])
    }
}
