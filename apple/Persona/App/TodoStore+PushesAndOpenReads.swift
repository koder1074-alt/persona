import Foundation
import PersonaAppCore

// MARK: - Pushes, Cooldowns & Open Reads

extension TodoStore {
    /// How the store answers the hub's `todos` pushes and the assistant's task feed (`pushed`). On a busy hub every
    /// report of a running Agent pushes, and the whole list can be megabytes: read on each, the Persona page kept the
    /// radio and a core busy. The other reads (connecting, switching hubs, a write's confirmation, pulling to refresh)
    /// never wait for any of this.
    struct Pushes {
        /// How long after the last pushed read ends the next may begin. A push after that reads at once; the pushes
        /// before it are one read, made when it is over. A busy Agent's reports, each changing the list, read it at most
        /// once a `cooldown`. The owner's own reads neither start it nor wait for it, and within a `cooldown` after one
        /// pushed reads are only `ownerFloor` apart.
        var cooldown: Duration = .zero
        /// How far apart pushed reads are within a `cooldown` after the owner's own read.
        var ownerFloor: Duration = .zero
        /// While no page that shows to-dos is in front (`shown`), a push waits for one to come back, at most this long,
        /// so the counts and widgets still catch up. Zero: no wait.
        var hiddenWait: Duration = .zero
        /// Whether the hub's hello lists `todo_revision` (every manager answers `GET /api/v1/todos/revision`).
        var revisionListed: @MainActor () -> Bool = { false }
        /// Whether a page that shows to-dos (the Persona tab: its chat, To-dos and their details) is in front.
        var shown: @MainActor () -> Bool = { true }
        /// Asks whether the revision is still `known`; tests answer it themselves.
        var revision: @MainActor (APIClient, String) async throws -> TodoRevisionAnswer = { try await $0.todoRevision(known: $1) }
        /// Waits; tests wait on their own clock. Throws when cancelled.
        var sleep: @MainActor (Duration) async throws -> Void = { try await Task.sleep(for: $0) }
        /// The time now, on the clock `sleep` waits on.
        var now: @MainActor () -> ContinuousClock.Instant = { .now }

        /// Every push reads the list (a test's own store, unless it says otherwise).
        static var immediate: Pushes { Pushes() }
        /// The app's.
        static var live: Pushes {
            .init(cooldown: .seconds(10), ownerFloor: .seconds(2), hiddenWait: .seconds(30),
                  revisionListed: { AppModel.shared.hub?.hello.features.contains(TodoStore.revisionFeature) == true },
                  shown: { AppModel.shared.selectedTabNow == .assistant })
        }
    }
    static let revisionFeature = "todo_revision"

    /// The owner's own read of the list (a page coming up, a write answered elsewhere, a hub switch): a new read, never one
    /// in flight from before, plus at most one dirty follow-up; it opens the owner's window (`ownerRead`).
    @discardableResult
    func reload(api: APIClient? = nil) -> Task<Void, Never> {
        ownerRead()
        return reads.invalidate { [self] in await fetch(api: api) }
    }

    /// A read the owner caused (a write's confirmation, a pull, a page coming up): within a cooldown after it, pushed reads
    /// are kept only `ownerFloor` apart instead of a cooldown, so the hub's echo of the owner's own write and an Agent
    /// starting on it show within about that, while a busy hub's pushes still read at most once per floor. A push already
    /// waiting for the cooldown is covered by this read, which starts after it: it reads nothing more, unless that read
    /// fails or its answer is thrown away (`coveredPushSettled`), and then it is read again.
    private func ownerRead() {
        ownerReadAt = pushes.now()
        if cooldownWait != nil {
            pushDirty = false
            pushUrgent = false
            pushCoveredAfter = readsBegun
            cooldownWait?.cancel()
        }
    }

    /// A read numbered `readNumber` ended: one begun after a takeover (`pushCoveredAfter`) settles the push it took over,
    /// read if it succeeded, put back to be read again if it failed.
    func coveredPushSettled(by readNumber: Int, succeeded: Bool) {
        guard let after = pushCoveredAfter, readNumber > after else { return }
        pushCoveredAfter = nil
        if !succeeded { pushed() }
    }

    /// Whether a pushed read now is within the owner's window (`ownerRead`).
    private var ownerWindow: Bool {
        guard let at = ownerReadAt else { return false }
        return pushes.now() - at < pushes.cooldown
    }

    /// The list read again by the app itself, not the owner (a reconnect, a views' clock): no skipped cooldown after it.
    @discardableResult
    func reloadAutomatically(api: APIClient? = nil) -> Task<Void, Never> { automaticReload(api: api) }

    /// `refresh` for the app itself, not the owner (the due list's day boundary): no skipped cooldown after it.
    func refreshAutomatically(api: APIClient? = nil) async { await refreshRead(api: api, afterCurrent: false) }

    /// An automatic read that is not the owner's (the views' clock, a change of To-dos V1): no owner window.
    @discardableResult
    func automaticReload(api: APIClient?) -> Task<Void, Never> {
        reads.invalidate { [self] in await fetch(api: api) }
    }

    /// When opening a Persona conversation reads the list again (`conversationOpened`, #41256): the list is the hub's, not
    /// the conversation's, and while the event socket is connected its pushes keep it current.
    struct OpenReads {
        /// How long after an answered read an opening reads nothing.
        var fresh: Duration = .seconds(30)
        /// How long after a notification, a widget or the lock screen brought the person in an opening still reads.
        var outside: Duration = .seconds(10)
        /// The hub-level event socket's connection while it is connected and not stalled (its generation); nil otherwise.
        var connection: @MainActor () -> Int? = { nil }

        /// The app's.
        static var live: OpenReads {
            .init(connection: {
                let model = AppModel.shared
                // A stalled socket (a ping unanswered) is not one: its pushes are not arriving, and the title says Connecting….
                guard let live = model.link(model.hub?.group ?? "")?.live, live.state == .connected, !live.stalled else { return nil }
                return live.generation
            })
        }
    }

    /// A connection of the event socket and a return to the front.
    struct OpenScope: Equatable {
        var connection: Int
        var front: Int
    }

    /// A Persona conversation came up (`TasksStore.load`). The list is read again, as a read of the app's own (it opens
    /// no owner window, so the pushes' cooldown stays), unless all of these hold: the event socket is connected; the last
    /// read was answered on this connection, after the last return to the front, by this hub and account, within
    /// `fresh`; an opening already read on this connection since that return; the last read did not fail; and no
    /// notification, widget or lock screen brought the person in just now (they come for what just appeared).
    func conversationOpened(api: APIClient? = nil) {
        let now = pushes.now()
        let outside = outsideOpenAt.map { now - $0 < openReads.outside } ?? false
        if !outside, !lastReadFailed, let connection = openReads.connection(),
           let hub = (api ?? AppModel.shared.api)?.config, let last = lastAnswered, now - last.at < openReads.fresh,
           last.hub == hub, last.scope == OpenScope(connection: connection, front: frontReturns),
           openedOn == last.scope {
            return
        }
        outsideOpenAt = nil
        openedOn = openReads.connection().map { OpenScope(connection: $0, front: frontReturns) }
        automaticReload(api: api)
    }

    /// A notification, a widget or the lock screen brought the person in: the next conversation opening reads the list.
    func openedFromOutside() { outsideOpenAt = pushes.now() }

    /// The app came back to the front: the first conversation opening after it reads the list.
    func cameToFront() { frontReturns += 1 }

    /// The hub pushed `todos`, or the assistant's feed brought a task, receipt, review or report (`TasksStore`): the
    /// list may have changed. Answered by `pushes`: a push more than `cooldown` after the last pushed read (of the list,
    /// or of its revision) ended reads at once; one sooner waits for the cooldown to pass (only `ownerFloor` within a
    /// cooldown of the owner's own read), and every push meanwhile is that one read (so the last state lands). While the hub lists `todo_revision` the cheap revision is asked first and
    /// an unchanged one reads nothing; while no page that shows to-dos is in front, a push then waits for one
    /// (`hiddenWait`), and a page coming back ends either wait. `now`: a push that cannot wait (a plan waiting for the
    /// owner's Start) reads without the cooldown or the hidden wait.
    func pushed(api: APIClient? = nil, now urgent: Bool = false) {
        if let api { pushAPI = api }
        pushDirty = true
        if urgent {
            pushUrgent = true
            cooldownWait?.cancel()
            hiddenWait?.cancel()
        }
        guard pushLoop == nil else { return }
        pushLoops += 1
        let id = pushLoops, requested = generation
        let task = Task<Void, Never> { [self] in
            defer { if pushLoop?.id == id { pushLoop = nil } }
            while pushDirty, generation == requested, !Task.isCancelled {
                // The cooldown first, then the pages: a page that went behind meanwhile holds the read, and one that comes
                // back ends either wait (`shownChanged`).
                if !pushUrgent, let ended = listReadEnded {
                    let left = (ownerWindow ? pushes.ownerFloor : pushes.cooldown) - (pushes.now() - ended)
                    if left > .zero {
                        let held = Task { [self] in _ = try? await pushes.sleep(left) }
                        cooldownWait = held
                        await held.value
                        if cooldownWait == held { cooldownWait = nil }
                        guard generation == requested, !Task.isCancelled else { return }
                        guard pushDirty else { break } // the owner's read covered it (`ownerRead`)
                    }
                }
                if !pushUrgent, !pushes.shown(), pushes.hiddenWait > .zero {
                    let held = Task { [self] in _ = try? await pushes.sleep(pushes.hiddenWait) }
                    hiddenWait = held
                    await held.value
                    if hiddenWait == held { hiddenWait = nil }
                    guard generation == requested, !Task.isCancelled else { return }
                }
                pushDirty = false
                pushUrgent = false
                await pushedRead(api: pushAPI, generation: requested)
                guard generation == requested, !Task.isCancelled else { return }
            }
        }
        pushLoop = (id, task)
    }

    /// Whether a pushed read is under way or waiting (tests).
    var pushing: Bool { pushLoop != nil }

    /// Waits until the reads for missing to-dos (`ensureTodo`) are done (tests).
    func missingSettled() async {
        while let ensure = missingEnsures.values.first { await ensure.value }
    }

    /// Waits until the pushed reads are done (tests).
    func pushesSettled() async {
        while let loop = pushLoop { await loop.task.value }
    }

    /// The tab in front changed (`AppModel.selectedTab`): a push waiting for the pages reads now if they are back.
    static func frontChanged() { sceneStore?.shownChanged() }

    func shownChanged() {
        guard pushes.shown() else { return }
        hiddenWait?.cancel()
        cooldownWait?.cancel() // the owner looks again: what waited is read now
    }

    /// One pushed read: the revision first while the hub has it and one is known (unchanged: nothing to read; a failure
    /// of any kind, an older manager's 409 included: the list), then the list as every automatic read does.
    private func pushedRead(api injected: APIClient?, generation requested: Int) async {
        // The revision asked and found unchanged counts as a read for the cooldown too.
        defer { if generation == requested { listReadEnded = pushes.now() } }
        if pushes.revisionListed(), let known = revision, let api = (injected ?? AppModel.shared.api)?.manager(nil) {
            let answer = try? await pushes.revision(api, known)
            guard generation == requested, !Task.isCancelled else { return }
            switch answer {
            case .unchanged?:
                // Core's revision covers only the Core snapshot. While Personal To-dos is on, its coarse pushes still
                // refresh the personal side, so do not skip the list read.
                if api.taskRouteFeatures.personalTodosRoute != .module { return }
            case .changed(let tag?)?: revisionAsked = (tag, readsBegun)
            default: break
            }
        }
        let begunBefore = readsBegun
        await automaticReload(api: injected).value // a push's read: no owner window
        // A read begun for this push or after it was thrown away for a change made here meanwhile (a rename, a tick), and
        // none begun after the push landed (a write's confirmation would bring what the push said): the push is still
        // unread, so it is read again at once. Openings used to cover it by reading the list each time (#41256).
        if generation == requested, lastThrownByChange > begunBefore, lastLanded <= begunBefore {
            pushDirty = true
            pushUrgent = true
        }
    }

    /// Manual refresh shares an eligible read; `afterCurrent` starts another read when an older one is in flight.
    func refresh(api: APIClient? = nil, afterCurrent: Bool = false) async {
        // Taking over a push that waits for the cooldown: a read of its own, not one in flight from before the push.
        let covering = cooldownWait != nil
        ownerRead()
        await refreshRead(api: api, afterCurrent: afterCurrent || covering)
    }

    /// `refresh` without opening the owner's window: the reads `ensureTodo` makes for a push that named a missing to-do.
    private func refreshRead(api: APIClient?, afterCurrent: Bool) async {
        let staleRead = afterCurrent || activeReadRevision.map { $0 != mutationRevision } ?? false
        await reads.refresh(afterCurrent: staleRead) { [self] in await fetch(api: api) }
    }

    /// How long since this unknown id was first asked for; zero when it has not been tracked.
    func missingElapsed(_ id: String) -> TimeInterval {
        missingFirstSeen[id].map { Date().timeIntervalSince($0) } ?? 0
    }

    /// A plan/feed named a to-do the held list lacks: bypass the pushed reads' cooldown and read now, coalesced per id.
    /// Old hubs send no water mark, so a second explicit read after the grace window confirms the absence.
    /// An id already looked for and confirmed missing (`legacyRefetchDone`) is not read for again each time a push names
    /// it: the pushes' own reads bring it if it comes, unless the hub's water mark says the list held is older than it.
    func ensureTodo(_ id: String, writeSeq: UInt64? = nil, api: APIClient? = nil) {
        guard !id.isEmpty, byID[id] == nil, missingEnsures[id] == nil else { return }
        if legacyRefetchDone.contains(id) {
            guard let required = writeSeq, syncedWriteSeq > 0, syncedWriteSeq < required else { return }
        }
        if missingFirstSeen[id] == nil { missingFirstSeen[id] = Date() }
        missingEnsures[id] = Task { [self] in
            defer { missingEnsures[id] = nil }
            for attempt in 1...2 {
                let readBefore = readAt
                await refreshRead(api: api, afterCurrent: true)
                guard readAt != readBefore, !Task.isCancelled, byID[id] == nil else { return }
                // A request that began before this id was named may return an older water mark: take one fresh read.
                if let required = writeSeq, required > 0, syncedWriteSeq > 0, syncedWriteSeq < required, attempt == 1 {
                    continue
                }
                break
            }
            guard !Task.isCancelled, byID[id] == nil else { return }
            legacyRefetchDone.insert(id)
            legacyRefetchVersion &+= 1
            guard writeSeq == nil || syncedWriteSeq == 0 else { return }
            let waited = Date().timeIntervalSince(missingFirstSeen[id] ?? Date())
            if waited < DispatchedTasks.todoLegacyGrace {
                try? await Task.sleep(for: .seconds(DispatchedTasks.todoLegacyGrace - waited))
                guard !Task.isCancelled, byID[id] == nil else { return }
                let secondBefore = readAt
                await refreshRead(api: api, afterCurrent: true)
                if readAt != secondBefore, byID[id] == nil {
                    legacyRefetchDone.insert(id)
                    legacyRefetchVersion &+= 1
                }
            }
        }
    }

    /// A direct link can open one detail before the merged list has ever loaded. Read that row through its own
    /// manager, keep a previously loaded rich row when the answer is only a Core summary, and publish its asks at
    /// once. Unlike `ensureTodo`, this also refreshes a known row whose detail was never fetched.
    @discardableResult
    func openTodoDetail(_ id: String, api injected: APIClient? = nil) async throws -> TodoItem {
        // Let launch hydration finish before taking `previous`; otherwise a late disk list can replace this row.
        await waitForDiskCacheLoad()
        let previous = byID[id]
        let requestedGeneration = generation
        let target: APIClient?
        if let injected {
            // A Core deep link already identified its Manager before the row entered the cache.
            target = injected.manager(injected.managerID ?? previous?.manager)
        } else {
            target = client(for: id) ?? AppModel.shared.api?.manager(named(id))
        }
        guard let api = target else { throw Self.notConnectedError() }
        let viewed = try await api.todo(id: id, domain: previous.map { $0.domain })
        guard !Task.isCancelled, generation == requestedGeneration else { throw CancellationError() }
        // Re-read the index after the network await: disk hydration or another detail read may have landed meanwhile.
        let latestPrevious = byID[id]
        var item = viewed.todo
        item.manager = item.manager ?? api.managerID ?? previous?.manager
        if let latestPrevious, latestPrevious.corePhase != nil || item.corePhase != nil {
            item = latestPrevious.mergingCoreDetail(item, routes: api.taskRouteFeatures)
        } else {
            item.keepListClassification(from: latestPrevious ?? item)
        }
        item.applyTaskRouteFeatures(api.taskRouteFeatures)

        if todos.contains(where: { $0.id == id }) {
            var rows = todos
            if let index = rows.firstIndex(where: { $0.id == id }) { rows[index] = item }
            apply(rows, recounting: false)
        } else {
            // A direct detail read is not a merged list answer. Publish this ID for the page without persisting a
            // one-row list or changing the counts of the list that has not loaded yet.
            byID[id] = item
        }

        var nextViews = views
        if let summary = viewed.view {
            nextViews[id] = summary
        } else if item.corePhase != nil || latestPrevious?.corePhase != nil {
            nextViews[id] = CoreTaskViewBuilder.view(for: item, previous: views[id],
                                                     interactions: runtimeInteractions)
        }
        applyView(nextViews, counts)
        if todos.contains(where: { $0.id == id }) { recount() }
        return item
    }

    func confirmWrite(api: APIClient) async {
        ownerRead()
        mutationRevision += 1
        await reads.refresh(afterCurrent: true) { [self] in await fetch(api: api) }
    }

    /// The hub answered a read (`conversationOpened`).
    func answered(_ api: APIClient) {
        lastReadFailed = false
        lastAnswered = openReads.connection().map {
            (pushes.now(), OpenScope(connection: $0, front: frontReturns), api.config)
        }
    }
}
