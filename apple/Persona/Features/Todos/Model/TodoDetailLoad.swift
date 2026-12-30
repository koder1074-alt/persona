import Foundation
import Observation

enum TodoDetailReadState: Equatable {
    case idle, loading, loaded, failed, missing
}

/// Drives one direct detail read. Starting from `.idle` performs the first read; `.loading` only coalesces an actual
/// in-flight request, so a cold link cannot lock itself out before its first task runs.
@MainActor
@Observable
final class TodoDetailLoader {
    private(set) var state: TodoDetailReadState
    private var inFlightID: String?

    init(hasTodo: Bool) {
        state = hasTodo ? .loaded : .idle
    }

    /// Returns true when this call owns a read. A cached row stays on screen during refresh; only a missing row switches
    /// to the full-page loading state.
    @discardableResult
    func load(id: String? = nil, hasTodo: Bool, read: @MainActor () async throws -> TodoItem) async -> Bool {
        if let activeID = inFlightID, activeID != id {
            inFlightID = nil
        }
        guard inFlightID == nil else { return false }
        inFlightID = id
        defer {
            if inFlightID == id { inFlightID = nil }
        }
        let hadTodo = hasTodo
        if !hadTodo { state = .loading }
        do {
            _ = try await read()
            guard inFlightID == id else { return false }
            state = .loaded
            return true
        } catch is CancellationError {
            guard inFlightID == id else { return false }
            state = hadTodo ? .loaded : .idle
            return false
        } catch {
            guard inFlightID == id else { return false }
            state = hadTodo ? .loaded : ((error as? APIError)?.status == 404 ? .missing : .failed)
            return false
        }
    }
}
