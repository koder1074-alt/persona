import SwiftUI

/// Permanent host-owned Health read-only history & NDJSON export view (#41753, part of #38391).
///
/// Remains available even when the Health extension is disabled, uninstalled with data retained,
/// or omitted in a core-only build. All reads and exports route strictly to the Health space's
/// default Manager (`space=health`, `api.manager(nil)`).
struct HealthReadOnlyHistoryView: View {
    @Environment(AppModel.self) private var model
    var showsDisabledBanner = true
    var showsCompanionSections = true
    var embedsNavigationTitle = true
    @State private var history = HealthReadOnlyHistoryModel()

    private nonisolated struct ScopeTaskID: Hashable, Sendable {
        var group: String
        var hellos: Int
        var isDemo: Bool
        var machine: String
        var defaultManager: String?
    }

    private var scopeTaskID: ScopeTaskID {
        ScopeTaskID(
            group: model.hubGroup,
            hellos: model.hubHellos,
            isDemo: model.isDemo,
            machine: model.healthMachineID,
            defaultManager: model.managerRoster?.defaultID
        )
    }

    var body: some View {
        let base = listContent
            .themedPage()
            .tabActiveTask(id: scopeTaskID) {
                await history.loadInitial(includeCompanions: showsCompanionSections)
            }
            .refreshable {
                await history.refresh(includeCompanions: showsCompanionSections)
            }
        if embedsNavigationTitle {
            base.pageTitle(String(localized: "Health"))
        } else {
            base
        }
    }

    private var listContent: some View {
        List {
            if showsDisabledBanner {
                Section {
                    HStack(alignment: .top, spacing: Theme.Space.m) {
                        ThemedIcon(Theme.Icon.health)
                            .foregroundStyle(Theme.Hue.pink)
                            .accessibilityHidden(true)
                        VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                            Text("Health is turned off")
                                .font(Theme.Font.heading)
                            Text("Your saved health records, checkup reports, chats, and health memory stay available here in read-only mode and can be exported anytime.")
                                .font(Theme.Font.secondary)
                                .foregroundStyle(.secondary)
                        }
                    }
                    .padding(.vertical, Theme.Space.xxs)
                    .accessibilityIdentifier("health-readonly-banner")
                }
            }

            if !model.isDemo {
                recordsSections
            }

            if showsCompanionSections {
                conversationsSection
                if !model.isDemo {
                    reportsSection
                    memorySection
                }
            }
        }
    }

    @ViewBuilder private var recordsSections: some View {
        #if os(iOS)
        Section {
            CapsuleFilterBar(
                items: HealthHistory.Dataset.allCases.map { ds in
                    CapsuleFilterItemData(id: ds.rawValue, title: datasetTitle(ds))
                },
                selection: history.dataset.rawValue,
                choose: { raw in
                    guard let ds = HealthHistory.Dataset(rawValue: raw) else { return }
                    Task { await history.selectDataset(ds) }
                },
                scrollID: "health.history.datasets",
                itemIDPrefix: "health.history.dataset.",
                showsTrailing: false
            ) {
                EmptyView()
            }
            .listRowInsets(EdgeInsets(top: Theme.Space.xs, leading: Theme.Space.page, bottom: Theme.Space.xs, trailing: Theme.Space.page))
            .listRowBackground(Color.clear)

            if let exportFile = history.exportFile(for: history.dataset) {
                ShareLink(
                    item: exportFile,
                    preview: SharePreview(exportFile.suggestedFilename, icon: Image(systemName: Theme.Icon.share))
                ) {
                    Label {
                        Text(exportLabel(for: history.dataset)).lineLimit(1)
                    } icon: {
                        ThemedIcon(Theme.Icon.share)
                    }
                }
                .accessibilityIdentifier("health-history-export")
            }

            datasetRows(for: history.dataset)
        } header: {
            Text("Saved Health Records")
        } footer: {
            Text("Read-only history stored on your hub. Exports download as NDJSON files.")
        }
        #else
        ForEach(HealthHistory.Dataset.allCases) { ds in
            Section {
                DisclosureSection {
                    if let exportFile = history.exportFile(for: ds) {
                        ShareLink(
                            item: exportFile,
                            preview: SharePreview(exportFile.suggestedFilename, icon: Image(systemName: Theme.Icon.share))
                        ) {
                            Label {
                                Text(exportLabel(for: ds)).lineLimit(1)
                            } icon: {
                                ThemedIcon(Theme.Icon.share)
                            }
                        }
                        .accessibilityIdentifier("health-history-export-\(ds.rawValue)")
                    }
                    datasetRows(for: ds)
                        .task {
                            let st = history.state(for: ds)
                            if !st.loaded && !st.loading {
                                await history.loadDataset(ds, append: false)
                            }
                        }
                } label: {
                    Text(datasetTitle(ds))
                        .accessibilityIdentifier("health-history-dataset-\(ds.rawValue)")
                }
            } header: {
                if ds == .intake { Text("Saved Health Records") }
            } footer: {
                if ds == .samples {
                    Text("Read-only history stored on your hub. Exports download as NDJSON files.")
                }
            }
        }
        #endif
    }

    @ViewBuilder private func datasetRows(for ds: HealthHistory.Dataset) -> some View {
        let st = history.state(for: ds)
        if st.loading && st.isEmpty {
            HStack {
                Spacer()
                ProgressView()
                Spacer()
            }
            .padding(.vertical, Theme.Space.s)
        } else if let error = st.error, st.isEmpty {
            EmptyStateView(
                symbol: Theme.Icon.error,
                title: String(localized: "Couldn't load health records"),
                message: error,
                action: (String(localized: "Retry [Components b8784c]"), {
                    Task { await history.retry(for: ds) }
                })
            )
            .listRowBackground(Color.clear)
        } else if st.isEmpty {
            Text(emptyMessage(for: ds))
                .font(Theme.Font.secondary)
                .foregroundStyle(.secondary)
                .accessibilityIdentifier("health-history-empty")
        } else {
            switch ds {
            case .intake:
                ForEach(st.intakeRows) { row in
                    intakeRowView(row)
                }
            case .strength:
                ForEach(st.strengthRows) { row in
                    strengthRowView(row)
                }
            case .samples:
                ForEach(st.sampleRows) { row in
                    sampleRowView(row)
                }
            }
            if let moreError = st.loadMoreError {
                VStack(alignment: .leading, spacing: Theme.Space.xs) {
                    LoadProblem(text: moreError)
                    Button {
                        Task { await history.retry(for: ds) }
                    } label: {
                        Text("Retry [Components b8784c]").lineLimit(1)
                    }
                    .accessibilityIdentifier("health-history-retry")
                }
            } else if st.hasMore {
                HStack {
                    Spacer()
                    ProgressView()
                    Spacer()
                }
                .padding(.vertical, Theme.Space.xs)
                .onAppear {
                    Task { await history.loadMore(for: ds) }
                }
                .accessibilityIdentifier("health-history-load-more")
            }
        }
    }

    private func intakeRowView(_ row: HealthHistory.IntakeRow) -> some View {
        let title: String = switch row.kind {
        case "water": String(localized: "Water")
        case "protein": String(localized: "Protein")
        default: row.kind.isEmpty ? String(localized: "Intake") : row.kind
        }
        let unit: String = switch row.kind {
        case "water": "ml"
        case "protein": "g"
        default: ""
        }
        let amountText = HealthReadOnlyHistoryModel.formattedNumber(row.amount, maxFractionDigits: 1) + (unit.isEmpty ? "" : " \(unit)")
        let detail = row.note.isEmpty ? amountText : "\(amountText) · \(row.note)"
        let time = HealthReadOnlyHistoryModel.formattedTimestamp(row.at.isEmpty ? row.createdAt : row.at)
        return historyRow(title: title, detail: detail, timestamp: time, removed: row.deletedAt != nil)
    }

    private func strengthRowView(_ row: HealthHistory.StrengthRow) -> some View {
        let title = !row.exerciseName.isEmpty ? row.exerciseName : (!row.exercise.isEmpty ? row.exercise : String(localized: "Strength"))
        let weightText = HealthReadOnlyHistoryModel.formattedNumber(row.weight, maxFractionDigits: 1)
        let base = "\(weightText) × \(row.reps)"
        let detail = row.warmup ? "\(base) · \(String(localized: "Warmup"))" : base
        let time = HealthReadOnlyHistoryModel.formattedTimestamp(row.at.isEmpty ? row.createdAt : row.at)
        return historyRow(title: title, detail: detail, timestamp: time, removed: row.deletedAt != nil)
    }

    private func sampleRowView(_ row: HealthHistory.ArchiveSampleRow) -> some View {
        let title = HealthHistory.formatSampleType(row.type)
        let displayTitle = title.isEmpty ? String(localized: "Samples") : title
        var parts: [String] = []
        if let label = row.valueLabel, !label.isEmpty {
            parts.append(label)
        } else if let value = row.value {
            let formatted = HealthReadOnlyHistoryModel.formattedNumber(value, maxFractionDigits: 2)
            parts.append(row.unit.isEmpty ? formatted : "\(formatted) \(row.unit)")
        }
        if !row.sourceName.isEmpty {
            parts.append(row.sourceName)
        }
        let detail = parts.joined(separator: " · ")
        let time = HealthReadOnlyHistoryModel.formattedTimestamp(row.start?.isEmpty == false ? row.start : row.receivedAt)
        return historyRow(title: displayTitle, detail: detail, timestamp: time, removed: row.op == "delete" || row.deletedAt != nil)
    }

    private func historyRow(title: String, detail: String, timestamp: String, removed: Bool) -> some View {
        HStack(alignment: .center, spacing: Theme.Space.m) {
            VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                HStack(spacing: Theme.Space.s) {
                    Text(title)
                        .font(Theme.Font.body)
                        .lineLimit(1)
                    if removed {
                        Chip(text: String(localized: "Removed"), look: .neutral)
                    }
                }
                if !detail.isEmpty {
                    Text(detail)
                        .font(Theme.Font.secondary.monospacedDigit())
                        .foregroundStyle(.secondary)
                        .lineLimit(2)
                }
            }
            Spacer(minLength: Theme.Space.s)
            if !timestamp.isEmpty {
                Text(timestamp)
                    .font(Theme.Font.label.monospacedDigit())
                    .foregroundStyle(.secondary)
                    .lineLimit(1)
            }
        }
        .padding(.vertical, Theme.Space.xxs)
    }

    @ViewBuilder private var conversationsSection: some View {
        let chats = model.healthConversations
        if !chats.isEmpty {
            Section {
                ForEach(chats) { session in
                    ConversationHistoryRow(session: session) { model.openAssistantConversation($0) }
                        .themedRow()
                        .accessibilityIdentifier("health-conversation")
                }
            } header: {
                Text("Health Chats")
            }
        }
    }

    @ViewBuilder private var reportsSection: some View {
        if !history.reports.isEmpty || history.reportsError != nil {
            Section {
                if let error = history.reportsError, history.reports.isEmpty {
                    LoadProblem(text: error)
                } else {
                    ForEach(history.reports) { report in
                        DisclosureSection {
                            reportSummaryContent(report)
                                .task {
                                    await history.loadReportSummary(report)
                                }
                        } label: {
                            HStack(spacing: Theme.Space.m) {
                                ThemedIcon(Theme.Icon.document)
                                    .foregroundStyle(Theme.Hue.pink)
                                    .accessibilityHidden(true)
                                VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                                    Text(report.title)
                                        .font(Theme.Font.body)
                                        .lineLimit(1)
                                    Text(report.recordPath == nil
                                         ? String(localized: "Not summarized yet")
                                         : String(localized: "Summarized"))
                                        .font(Theme.Font.secondary)
                                        .foregroundStyle(.secondary)
                                        .lineLimit(1)
                                }
                                Spacer(minLength: Theme.Space.s)
                                if let at = report.modifiedAt {
                                    Text(at.formatted(date: .numeric, time: .omitted))
                                        .font(Theme.Font.label)
                                        .foregroundStyle(.secondary)
                                        .lineLimit(1)
                                }
                            }
                            .accessibilityIdentifier("health-readonly-report")
                        }
                    }
                }
            } header: {
                Text("Checkup reports")
            }
        }
    }

    @ViewBuilder private func reportSummaryContent(_ report: APIClient.HealthReport) -> some View {
        if report.recordPath == nil {
            Text("No summary text available.")
                .font(Theme.Font.secondary)
                .foregroundStyle(.secondary)
        } else if history.loadingReportPreviews.contains(report.id) {
            HStack(spacing: Theme.Space.s) {
                ProgressView().controlSize(.small)
                Text("Loading… [File Viewer 86b6d0]")
                    .font(Theme.Font.secondary)
                    .foregroundStyle(.secondary)
            }
        } else if let preview = history.reportPreviews[report.id] {
            Text(preview)
                .font(Theme.Font.secondary)
                .foregroundStyle(.primary)
                .textSelection(.enabled)
        } else if let error = history.reportPreviewErrors[report.id] {
            Text(error)
                .font(Theme.Font.secondary)
                .foregroundStyle(.secondary)
        }
    }

    @ViewBuilder private var memorySection: some View {
        if !history.memoryEntries.isEmpty || history.memoryError != nil {
            Section {
                if let error = history.memoryError, history.memoryEntries.isEmpty {
                    LoadProblem(text: error)
                } else {
                    ForEach(history.memoryEntries) { entry in
                        DisclosureSection {
                            VStack(alignment: .leading, spacing: Theme.Space.xs) {
                                if let desc = entry.description, !desc.isEmpty {
                                    Text(desc)
                                        .font(Theme.Font.secondary)
                                        .foregroundStyle(.secondary)
                                }
                                if !entry.body.isEmpty {
                                    Text(entry.body)
                                        .font(Theme.Font.secondary)
                                        .foregroundStyle(.primary)
                                        .textSelection(.enabled)
                                }
                            }
                            .padding(.vertical, Theme.Space.xxs)
                        } label: {
                            HStack(spacing: Theme.Space.s) {
                                ThemedIcon(Theme.Icon.memory)
                                    .foregroundStyle(.secondary)
                                    .accessibilityHidden(true)
                                VStack(alignment: .leading, spacing: Theme.Space.xxs) {
                                    Text(entry.title)
                                        .font(Theme.Font.body)
                                        .lineLimit(1)
                                    if let desc = entry.description, !desc.isEmpty {
                                        Text(desc)
                                            .font(Theme.Font.secondary)
                                            .foregroundStyle(.secondary)
                                            .lineLimit(1)
                                    }
                                }
                                Spacer(minLength: Theme.Space.s)
                                if let type = entry.type, !type.isEmpty {
                                    Chip(text: AssistantMemoryEntry.categoryTitle(type), look: .tint(entry.typeColor.opacity(0.14), text: .primary))
                                }
                            }
                            .accessibilityIdentifier("health-readonly-memory")
                        }
                    }
                }
            } header: {
                Text("Health Memory")
            }
        }
    }

    private func datasetTitle(_ ds: HealthHistory.Dataset) -> String {
        switch ds {
        case .intake: String(localized: "Intake")
        case .strength: String(localized: "Strength")
        case .samples: String(localized: "Samples")
        }
    }

    private func exportLabel(for ds: HealthHistory.Dataset) -> String {
        switch ds {
        case .intake: String(localized: "Export Intake History (NDJSON)")
        case .strength: String(localized: "Export Strength History (NDJSON)")
        case .samples: String(localized: "Export Sample History (NDJSON)")
        }
    }

    private func emptyMessage(for ds: HealthHistory.Dataset) -> String {
        switch ds {
        case .intake: String(localized: "No intake history recorded yet.")
        case .strength: String(localized: "No strength history recorded yet.")
        case .samples: String(localized: "No archived health samples yet.")
        }
    }
}
