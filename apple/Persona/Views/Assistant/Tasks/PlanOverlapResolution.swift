import Foundation
import PersonaWire

/// One planned task's overlap disposition, aligned with the plan's stable zero-based task index.
nonisolated struct PlanTaskOverlapState: Equatable, Sendable {
    var index: Int
    var overlap: PlanTaskOverlap?
    var alreadyStarted: Bool
    var confirmedCovered: Bool
    var suspected: PlanTaskOverlap?
    var preSkipped: Bool
    var willStart: Bool

    var certainty: PlanOverlapCertainty? { overlap?.certainty }
}

/// The owner's start selection after merging server-computed overlaps with runtime 409 findings. The arrays retain
/// original task indices because permission previews and start edits are aligned with `plan.tasks`, not a filtered row.
nonisolated struct PlanOverlapResolution: Equatable, Sendable {
    var rows: [PlanTaskOverlapState]
    var activeIndices: [Int]
    var skipIndices: [Int]
    var allowOverlapIndices: [Int]
    var settledIndices: [Int]

    var startCount: Int { activeIndices.count }
    var hasAnySkipped: Bool { startCount < rows.count }
    var singleSuspected: Bool {
        rows.count == 1 && startCount == 0 && rows.first?.suspected != nil
    }

    func row(_ index: Int) -> PlanTaskOverlapState? {
        rows.first { $0.index == index }
    }

    /// - Parameter overrides: true means Start anyway; false explicitly keeps a suspected row skipped.
    /// - Parameter editedIndices: edited suspected rows are no longer pre-skipped, matching the web card.
    init(plan: TaskPlan, runtimeConflicts: [PlanTaskOverlap] = [], overrides: [Int: Bool] = [:],
         editedIndices: Set<Int> = []) {
        var overlapsByIndex: [Int: PlanTaskOverlap] = [:]
        for overlap in plan.start?.overlaps ?? [] where overlap.taskIndex >= 0 && overlap.taskIndex < plan.tasks.count {
            if overlapsByIndex[overlap.taskIndex] == nil { overlapsByIndex[overlap.taskIndex] = overlap }
        }
        // The plan projection is authoritative for a duplicate index; runtime findings only fill missing indices.
        for overlap in runtimeConflicts where overlap.taskIndex >= 0 && overlap.taskIndex < plan.tasks.count {
            if overlapsByIndex[overlap.taskIndex] == nil { overlapsByIndex[overlap.taskIndex] = overlap }
        }

        let partial = plan.hasDeferredTasks
        var rows: [PlanTaskOverlapState] = []
        var active: [Int] = []
        var skip: [Int] = []
        var allow: [Int] = []
        var settled: [Int] = []

        for (index, task) in plan.tasks.enumerated() {
            let alreadyStarted = partial && task.permissionDeferred != true && !task.isCoveredOrSkipped
            let overlap = overlapsByIndex[index]
            let confirmed = task.skipped == true || task.coveredBy != nil || overlap?.certainty == .confirmed
            let suspected = !confirmed ? overlap : nil
            let selectedStartAnyway = overrides[index] ?? editedIndices.contains(index)
            let preSkipped = suspected != nil && !selectedStartAnyway
            let willStart = !alreadyStarted && !confirmed && !preSkipped
            let state = PlanTaskOverlapState(
                index: index,
                overlap: overlap,
                alreadyStarted: alreadyStarted,
                confirmedCovered: confirmed,
                suspected: suspected,
                preSkipped: preSkipped,
                willStart: willStart
            )
            rows.append(state)
            if willStart { active.append(index) }
            if confirmed || alreadyStarted { settled.append(index) }
            if task.skipped != true && (overlap?.certainty == .confirmed || preSkipped) {
                skip.append(index)
            }
            if suspected != nil && overrides[index] == true {
                allow.append(index)
            }
        }
        self.rows = rows
        self.activeIndices = active
        self.skipIndices = skip
        self.allowOverlapIndices = allow
        self.settledIndices = settled
    }
}
