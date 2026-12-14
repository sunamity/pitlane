import XCTest
@testable import PitlaneCore

/// A runner that answers from a table, recording the arguments.
final class FakeOwnerRunner: OwnerRunner, @unchecked Sendable {
    var calls = [[String]]()
    var answer: Data
    var failure: Error?

    init(_ json: String) { answer = Data(json.utf8) }

    func run(_ args: [String]) async throws -> Data {
        calls.append(args)
        if let f = failure { throw f }
        return answer
    }
}

final class OwnerTests: XCTestCase {
    // As `pitlane availability --json` prints it (internal/cli/availability.go).
    let nightsJSON = """
    {
      "available": false,
      "file": "/Users/x/.config/pitlane/availability.yaml",
      "on_stop": "",
      "paused": "",
      "paused_until": "",
      "reason": "off_schedule",
      "requeue": true,
      "schedule": "Sun-Fri 18:00-08:00, Sat-Sun",
      "until": "2026-12-14T18:00:00+01:00",
      "windows": [
        {"day": 0, "start": 1080, "end": 480}, {"day": 1, "start": 1080, "end": 480},
        {"day": 2, "start": 1080, "end": 480}, {"day": 3, "start": 1080, "end": 480},
        {"day": 4, "start": 1080, "end": 480}, {"day": 5, "start": 1080, "end": 480},
        {"day": 6, "start": 0, "end": 1440}, {"day": 0, "start": 0, "end": 1440}
      ]
    }
    """

    var utcPlus1: Calendar {
        var c = Calendar(identifier: .gregorian)
        c.timeZone = TimeZone(secondsFromGMT: 3600)!
        return c
    }

    func testDecodeAndSummary() throws {
        let st = try PitlaneJSON.decoder().decode(OwnerStatus.self, from: Data(nightsJSON.utf8))
        XCTAssertFalse(st.available)
        XCTAssertFalse(st.isPaused)
        XCTAssertEqual(st.windows?.count, 8)
        let now = RFC3339.parse("2026-12-14T12:00:00+01:00")!
        XCTAssertEqual(st.summary(now: now, calendar: utcPlus1), "Outside working hours until 18:00")
        XCTAssertEqual(st.summary(now: now.addingTimeInterval(-86400), calendar: utcPlus1), "Outside working hours until Mon 18:00")
        XCTAssertEqual(st.detail, "Working hours: nights and weekends")

        // No until, no windows: an older CLI or no schedule.
        let paused = try PitlaneJSON.decoder().decode(OwnerStatus.self, from: Data(#"{"available": true, "paused": "finish", "reason": "paused", "requeue": false}"#.utf8))
        XCTAssertTrue(paused.isPaused)
        XCTAssertNil(paused.until)
        XCTAssertFalse(paused.requeue)
        XCTAssertEqual(paused.hourGrid, HourGrid(all: true), "no schedule: all hours")

        // A CLI older than the app's controls: no windows, no requeue, a zero until.
        let old = try PitlaneJSON.decoder().decode(OwnerStatus.self, from: Data(#"{"available": false, "paused": "now", "reason": "paused", "schedule": "Sat-Sun", "until": "0001-01-01T00:00:00Z"}"#.utf8))
        XCTAssertNil(old.until)
        XCTAssertTrue(old.requeue)
        XCTAssertNil(old.hourGrid, "hours not listed: edited as text, never saved as any time")
        XCTAssertEqual(paused.summary(now: now), "Paused")
        XCTAssertEqual(paused.detail, "Running jobs finish; no new ones start.")
    }

    func testGridRoundTrip() throws {
        let st = try PitlaneJSON.decoder().decode(OwnerStatus.self, from: Data(nightsJSON.utf8))
        let g = try XCTUnwrap(st.hourGrid)
        XCTAssertTrue(g[0, 7]) // Monday 07:00, from Sunday night
        XCTAssertFalse(g[0, 8])
        XCTAssertTrue(g[0, 18])
        XCTAssertTrue(g[5, 12] && g[6, 12]) // the weekend
        XCTAssertFalse(g[4, 12])
        XCTAssertEqual(g.schedule, "Mon-Fri 00:00-08:00, Sat-Sun, Mon-Fri 18:00-24:00")
        XCTAssertEqual(st.windows, OwnerPresets.nightsAndWeekendsWindows, "the preset's windows are the CLI's")

        XCTAssertNil(HourGrid(windows: [ScheduleWindow(day: 1, start: 18 * 60 + 30, end: 22 * 60)]), "minutes: shown as text")
        XCTAssertEqual(HourGrid(windows: [])?.schedule, "", "no windows: any time")
        XCTAssertNil(HourGrid(all: false).schedule, "no hours")
        let office = try XCTUnwrap(HourGrid(windows: (1...5).map { ScheduleWindow(day: $0, start: 9 * 60, end: 17 * 60) }))
        XCTAssertEqual(office.schedule, "Mon-Fri 09:00-17:00")
        var g2 = HourGrid(all: false)
        g2[6, 22] = true
        g2[6, 23] = true
        XCTAssertEqual(g2.schedule, "Sun 22:00-24:00")
        // Sunday night wraps into Monday morning.
        let sunNight = try XCTUnwrap(HourGrid(windows: [ScheduleWindow(day: 0, start: 22 * 60, end: 2 * 60)]))
        XCTAssertTrue(sunNight[6, 23] && sunNight[0, 1])
        XCTAssertFalse(sunNight[0, 2])
    }

    func testCommands() {
        XCTAssertEqual(OwnerCommand.pause(.now), ["availability", "pause", "--json"])
        XCTAssertEqual(OwnerCommand.pause(.finish), ["availability", "pause", "--finish", "--json"])
        XCTAssertEqual(OwnerCommand.pause(.forSeconds(3600)), ["availability", "pause", "--for", "3600s", "--json"])
        XCTAssertEqual(OwnerCommand.schedule("", onStopFinish: true), ["availability", "schedule", "--clear", "--json"])
        XCTAssertEqual(OwnerCommand.schedule("Sat-Sun", onStopFinish: false), ["availability", "schedule", "Sat-Sun", "--on-stop", "requeue", "--json"])
        let cal = utcPlus1
        let seven = RFC3339.parse("2026-12-14T07:00:00+01:00")!
        XCTAssertEqual(OwnerCommand.untilMorning(now: seven, calendar: cal), 3600)
        let nine = RFC3339.parse("2026-12-14T09:00:00+01:00")!
        XCTAssertEqual(OwnerCommand.untilMorning(now: nine, calendar: cal), 23 * 3600)
    }

    func testControlRunsTheCLI() async throws {
        let fake = FakeOwnerRunner(nightsJSON)
        let c = OwnerControl(runner: fake)
        let st = try await c.pause(.finish)
        XCTAssertEqual(st.schedule, OwnerPresets.nightsAndWeekends)
        XCTAssertEqual(fake.calls, [["availability", "pause", "--finish", "--json"]])

        fake.answer = Data("not json".utf8)
        do {
            _ = try await c.status()
            XCTFail("garbage decoded")
        } catch let e as OwnerError {
            XCTAssertTrue(e.message.contains("update Pitlane"))
        }
    }

    func testDescribeFailures() {
        let json = Data(#"{"error": {"code": "internal", "message": "the agent's config (open /x/agent.yaml: no such file or directory): run this as the user the agent runs as"}}"#.utf8)
        XCTAssertTrue(OwnerControl.describe(stdout: json, stderr: Data()).hasPrefix("the agent's config"))
        XCTAssertEqual(OwnerControl.describe(stdout: Data(), stderr: Data("pitlane: --finish and --for go with pause\nUsage: …\n".utf8)), "--finish and --for go with pause")
        XCTAssertEqual(OwnerControl.describe(stdout: Data(), stderr: Data()), "pitlane availability failed.")
    }
}
