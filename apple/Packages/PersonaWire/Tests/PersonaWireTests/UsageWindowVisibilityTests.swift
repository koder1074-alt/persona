import Foundation
import Testing
@testable import PersonaWire

@Suite struct UsageWindowVisibilityTests {
    private struct Fixture: Decodable {
        let now: Date
        let accounts: [UsageAccount]
        let visible: [String]
    }

    @Test func sharedWindowPolicy() throws {
        let file = URL(fileURLWithPath: #filePath).deletingLastPathComponent()
            .appendingPathComponent("../../../../../spec/fixtures/usage-windows/visibility.json")
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        let sample = try decoder.decode(Fixture.self, from: Data(contentsOf: file))
        let live = UsageWindows.live(sample.accounts, now: sample.now)
        #expect(live.map(\.id) == sample.visible)
        #expect(live.flatMap(\.windows).map(\.usedPercent) == [100, 0])
        #expect(UsageWindows.top(live).map(\.id) == sample.visible)
        let before = UsageWindows.live(sample.accounts, now: sample.now.addingTimeInterval(-1))
        #expect(before.contains { $0.id == "expired" })
        let legacy = try JSONDecoder().decode(UsageAccount.self, from: Data(
            #"{"id":"legacy","name":"Old","provider":"agy","stale":true,"windows":[{"label":"7d","used_percent":37,"window_minutes":10080}]}"#.utf8))
        #expect(UsageWindows.live([legacy], now: sample.now).first?.windows.first?.usedPercent == 37)
    }
}
