#if os(iOS)
import Foundation
import Observation
import PersonalTodos
import PersonaWire
import TasksKernel
import UIKit

/// The personal to-dos as this phone last read them, shown at once when their page opens, before the hub has answered
/// (docs/apple/performance.md P11: one copy, of the hub, account and assistant read last, `items` rows and `bytes` at
/// most). On disk with the other caches (`StateCache`), read off the main actor before the page can open (`warm`).
@MainActor @Observable
final class PersonalTodosKept {
    static let shared = PersonalTodosKept()
    nonisolated static let items = 200
    nonisolated static let bytes = 256 * 1024
    private nonisolated static let name = "personal-todos-page"

    /// What is on disk: whose it is, when it was read, and the module's answer.
    private nonisolated struct Saved: Codable, Sendable {
        var group: String
        var hubURL: String
        var token: String
        var scope: String
        var manager: String
        var readAt: Date
        var answer: Data

        func isOf(_ key: TasksKernelScopeKey) -> Bool {
            group == key.group && hubURL == key.hubURL && token == key.tokenFingerprint && scope == Self.text(key.scope)
        }

        static func text(_ scope: TaskScope) -> String {
            switch scope {
            case .all: "all"
            case .manager(let id): "manager:" + id.rawValue
            }
        }
    }

    struct Page {
        var manager: TaskManagerID
        var readAt: Date
        var page: PersonalTodoPage
    }

    private var held: (saved: Saved, page: PersonalTodoPage)?
    @ObservationIgnored private var reading: Task<Void, Never>?
    /// Bumped by whatever makes a read under way out of date.
    @ObservationIgnored private var generation = 0
    /// Groups that were disconnected, nil in it for all: an answer that still comes for one is not kept, until a page opens
    /// on it again.
    @ObservationIgnored private var gone: Set<String?> = []
    /// Scopes whose module is off: an answer that comes late is not kept either, until it is on again.
    @ObservationIgnored private var off: Set<TasksKernelScopeKey> = []
    @ObservationIgnored private var memoryWarnings: (any NSObjectProtocol)?
    private let folder: URL?

    init(folder: URL? = nil) { self.folder = folder }

    /// The copy kept for `key`; nil when it is another hub's, account's or assistant's, or there is none in memory.
    func page(for key: TasksKernelScopeKey) -> Page? {
        guard let held, held.saved.isOf(key) else { return nil }
        return Page(manager: TaskManagerID(held.saved.manager), readAt: held.saved.readAt, page: held.page)
    }

    /// Reads the copy off the main actor when none is in memory: as the app starts, and as the page opens.
    func warm() {
        if memoryWarnings == nil {
            memoryWarnings = NotificationCenter.default.addObserver(
                forName: UIApplication.didReceiveMemoryWarningNotification, object: nil, queue: .main
            ) { [weak self] _ in MainActor.assumeIsolated { self?.release() } }
        }
        guard held == nil, reading == nil else { return }
        let folder = folder, asked = generation
        reading = Task { [weak self] in
            let read = await Self.read(in: folder)
            guard let self else { return }
            reading = nil
            if generation == asked, held == nil, let read { held = read }
        }
    }

    /// Waits for `warm` (tests).
    func warmed() async { await reading?.value }

    /// Waits for a read under way, no longer than `limit`: what a page shows for good should not be decided a moment too early.
    func warmed(within limit: Duration) async {
        let end = ContinuousClock.now + limit
        while reading != nil, ContinuousClock.now < end, !Task.isCancelled { try? await Task.sleep(for: .milliseconds(20)) }
    }

    @concurrent private nonisolated static func read(in folder: URL?) async -> (saved: Saved, page: PersonalTodoPage)? {
        guard let saved = StateCache.load(name, as: Saved.self, in: folder),
              let page = try? PersonalTodoPage(answer: saved.answer) else { return nil }
        return (saved, page)
    }

    @concurrent private nonisolated static func cut(_ answer: Data) async -> (answer: Data, page: PersonalTodoPage)? {
        guard let kept = PersonalTodoPage.kept(from: answer, items: items, bytes: bytes),
              let page = try? PersonalTodoPage(answer: kept) else { return nil }
        return (kept, page)
    }

    /// Keeps what was just read for `key`, in place of what was kept before.
    func keep(_ answer: Data, manager: TaskManagerID, for key: TasksKernelScopeKey, readAt: Date = .now) {
        guard !gone.contains(key.group), !gone.contains(nil), !off.contains(key) else { return }
        generation &+= 1
        let asked = generation
        Task {
            guard let kept = await Self.cut(answer), generation == asked else { return }
            let saved = Saved(group: key.group, hubURL: key.hubURL, token: key.tokenFingerprint, scope: Saved.text(key.scope),
                              manager: manager.rawValue, readAt: readAt, answer: kept.answer)
            held = (saved, kept.page)
            StateCache.save(Self.name, saved, in: folder)
        }
    }

    /// The groups are gone (Disconnect), nil for all: nothing of theirs is shown or stays on disk.
    func forget(groups: Set<String>? = nil) {
        if let groups { gone.formUnion(groups.map(Optional.some)) } else { gone.insert(nil) }
        generation &+= 1 // also one of theirs that is being cut now
        if let held, let groups, !groups.contains(held.saved.group) { return }
        drop()
    }

    /// The module is off for `key`: its copy is not to be shown again, nor one that is being cut now.
    func forget(_ key: TasksKernelScopeKey) {
        off.insert(key)
        generation &+= 1
        if held?.saved.isOf(key) != false { drop() }
    }

    /// The assistant confirmed the module for `key`.
    func isOn(_ key: TasksKernelScopeKey) { off.remove(key) }

    /// The page is on `key` now: a copy of another account on the same pairing goes, from the disk too.
    func opened(_ key: TasksKernelScopeKey) {
        gone.subtract([key.group, nil])
        if let held, held.saved.group == key.group, held.saved.token != key.tokenFingerprint { drop() }
    }

    /// Whose copy is on disk is only known once it was read: with none in memory that one goes too.
    private func drop() {
        generation &+= 1
        held = nil
        StateCache.remove(Self.name, in: folder)
    }

    /// Memory is short (P11): the file stays, and is read again when the page opens.
    private func release() { held = nil }
}
#endif
