import Foundation
import PersonaWire

/// The current owner request a task detail page must keep actionable. Historical decisions stay in their own ledger.
nonisolated enum TodoDetailAskKind: Equatable, Sendable {
    case card(OwnerAsk)
    /// An older hub's round keeps the row's original acceptance, verification and reply behavior.
    case legacy(TodoAsk)
    case verification(TodoAsk?)
    case session(SessionKey)
}

nonisolated struct TodoDetailAsk: Equatable, Sendable {
    var kind: TodoDetailAskKind
    /// A run's ask lives in its Agent session. Usually `ask.run` names it exactly; linked Agents are the compatibility
    /// fallback for an older projection that omitted the ref.
    var reviewSession: SessionKey? = nil

    var identity: String {
        switch kind {
        case .card(let ask): "card:\(ask.id)"
        case .legacy(let ask): "legacy:\(ask.askedAt)"
        case .verification(let ask): "verification:\(ask?.askedAt ?? "current")"
        case .session(let key): "session:\(key.path)"
        }
    }
}

/// Selects the one request shown at the top of a to-do or Core Task page.
///
/// The hub-owned projection is authoritative. `todo.ask` and `user_check` cover older hubs and a cold read whose rich
/// row has not arrived yet. A session door is only for an explicit owner-waiting state with a linked Agent; an
/// ordinary working/idle task never gains a fabricated approval entry from this fallback.
@MainActor
enum TodoDetailAsks {
    static func selections(todo: TodoItem, view: TodoSummary?, group: String,
                           lookup: TodosLogic.SessionLookup,
                           decisionDismissed: (TodoItem, String) -> Bool = { _, _ in false }) -> [TodoDetailAsk] {
        let explicitlyClosed = todo.corePhase == "done" || todo.corePhase == "cancelled"
            || view?.section == .done || view?.phase == .done
        let ownerWaiting = todo.corePhase == "needs_you" || todo.askPending == true
            || view?.section == .needsYou || view?.phase == .needsYou
        let legacyDone = todo.effectiveDoneAt(view: view) != nil && !ownerWaiting
        guard !todo.isCancelled, !explicitlyClosed, !legacyDone,
              view?.isSuperseded != true else { return [] }

        var out: [TodoDetailAsk] = (view?.asks ?? []).map { ask in
            let run = ask.run.map { SessionKey(group: group, machineID: $0.machineId.rawValue,
                                               sessionID: $0.sessionId.rawValue) }
            return .init(kind: .card(ask),
                          reviewSession: run ?? knownWaitingAgent(todo, group: group, lookup: lookup)
                              ?? unambiguousLinkedAgent(todo, group: group))
        }
        let ownedVerification = out.contains { request in
            guard case .card(let ask) = request.kind else { return false }
            return ask.home == OwnerAskHome.todo && ask.kind == OwnerAskKind.verify
        }
        let verificationRound = todo.openAsk?.askedAt ?? todo.decisionReview?.reviewAt
            ?? todo.supervision?.latestReview?.at.map { String($0.timeIntervalSince1970) } ?? ""
        let verificationHidden = todo.decisionDismissed || decisionDismissed(todo, verificationRound)
        let verification = !verificationHidden && (ownedVerification || todo.reviewState == .userCheck)
        if verification {
            // A verification round has its own Pass/Return card; an older decision payload beside it is the same
            // round's history, not a second action to draw.
            out.removeAll { request in
                guard case .card(let ask) = request.kind else { return false }
                return ask.home == OwnerAskHome.todo
                    && (ask.kind == OwnerAskKind.verify || ask.kind == OwnerAskKind.decision)
            }
            out.append(.init(kind: .verification(todo.openAsk)))
        }
        let hasOwnedDecision = out.contains { request in
            if case .card(let ask) = request.kind {
                return ask.home == OwnerAskHome.todo && ask.kind == OwnerAskKind.decision
            }
            return false
        }
        let legacyHidden = todo.openAsk.map { todo.decisionDismissed || decisionDismissed(todo, $0.askedAt) } ?? false
        if let ask = todo.openAsk, !legacyHidden, !hasOwnedDecision, !verification {
            out.append(.init(kind: .legacy(ask)))
        }
        out.removeAll { request in
            guard case .card(let ask) = request.kind, ask.home == OwnerAskHome.todo,
                  ask.kind == OwnerAskKind.decision || ask.kind == OwnerAskKind.verify,
                  let round = ask.round else { return false }
            return todo.decisionDismissed || decisionDismissed(todo, round)
        }
        if verificationHidden {
            out.removeAll { request in
                guard case .verification = request.kind else { return false }
                return true
            }
        }

        let explicitlyWaiting = view?.section == .needsYou || view?.phase == .needsYou
            || todo.corePhase == "needs_you" || todo.askPending == true || todo.reviewState == .needsUser
        let currentRound = todo.openAsk?.askedAt ?? todo.decisionReview?.reviewAt ?? ""
        let sessionHidden = todo.decisionDismissed || decisionDismissed(todo, currentRound)
        if out.isEmpty, todo.effectiveDoneAt(view: view) == nil, explicitlyWaiting, !sessionHidden,
           let key = leadLinkedAgent(todo, group: group, lookup: lookup) {
            let ask = OwnerAsk(id: "run:\(key.machineID)/\(key.sessionID)@waiting",
                               kind: OwnerAskKind.tool, home: OwnerAskHome.run, risk: OwnerAskRisk.open)
            out.append(.init(kind: .card(ask), reviewSession: key))
        }
        return out
    }

    private static func unambiguousLinkedAgent(_ todo: TodoItem, group: String) -> SessionKey? {
        let linked = todo.agents.filter { $0.releasedAt == nil && !$0.sessionID.isEmpty }
        guard linked.count == 1, let agent = linked.first else { return nil }
        return SessionKey(group: group, machineID: agent.machineID, sessionID: agent.sessionID)
    }

    private static func knownWaitingAgent(_ todo: TodoItem, group: String,
                                          lookup: TodosLogic.SessionLookup) -> SessionKey? {
        let linked = todo.agents.filter { $0.releasedAt == nil && !$0.sessionID.isEmpty }
        guard let agent = linked.first(where: { lookup($0.machineID, $0.sessionID)?.state == .needsYou }) else {
            return nil
        }
        return SessionKey(group: group, machineID: agent.machineID, sessionID: agent.sessionID)
    }

    private static func leadLinkedAgent(_ todo: TodoItem, group: String,
                                        lookup: TodosLogic.SessionLookup) -> SessionKey? {
        let linked = todo.agents.filter { $0.releasedAt == nil && !$0.sessionID.isEmpty }
        let live = linked.compactMap({ lookup($0.machineID, $0.sessionID) }).first { $0.state == .needsYou }
            ?? TodosLogic.taskLeadAgent(todo, lookup: lookup)
        if let live {
            return SessionKey(group: group, machineID: live.machineID, sessionID: live.sessionID)
        }
        guard let agent = linked.first else { return nil }
        return SessionKey(group: group, machineID: agent.machineID, sessionID: agent.sessionID)
    }

    /// Ask in Main Chat keeps its existing context builder on the classic page. Core passes its legacy `TodoAsk`
    /// directly to `AskAboutDecision`; the two models are intentionally not interchangeable at the call site.
    static func discussionAsk(_ ask: OwnerAsk, todo: TodoItem) -> TodoAsk? {
        guard ask.home == OwnerAskHome.todo, ask.kind == OwnerAskKind.decision else { return nil }
        let round = ask.round?.isEmpty == false ? ask.round! : (todo.ask?.askedAt ?? "")
        guard !round.isEmpty else { return nil }
        return TodoAsk(outcome: "decide", verdict: ask.text, recommend: ask.recommend, askedAt: round,
                       question: ask.text,
                       options: ask.options?.map { TodoAsk.Option(label: $0.label, leadsTo: $0.leadsTo,
                                                                  executionPermission: $0.executionPermission) },
                       delivery: ask.delivery, chosen: ask.chosen, risk: ask.risk)
    }

}
