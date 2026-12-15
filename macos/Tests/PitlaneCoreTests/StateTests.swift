import XCTest
@testable import PitlaneCore

final class StateTests: XCTestCase {
    let me = Identity(names: ["dev", "Laptop"])

    func testActiveAndRecent() {
        var s = MonitorState()
        s.replaceJobs([
            job("q1", JobState.queued, created: 10),
            job("r1", JobState.running, started: 30, created: 5),
            job("r2", JobState.running, started: 20, created: 6),
            job("p1", JobState.passed, finished: 50, started: 40),
            job("f1", JobState.failed, finished: 60, started: 40, exit: 2),
            job("x1", JobState.failed, by: "someone-else", finished: 70, started: 40),
        ])
        XCTAssertEqual(s.active(.mine, me).map(\.id), ["r2", "r1", "q1"])
        XCTAssertEqual(s.recent(.mine, me).map(\.id), ["f1", "p1"])
        XCTAssertEqual(s.recent(.all, me).map(\.id), ["x1", "f1", "p1"])
        XCTAssertEqual(s.recent(.all, me, limit: 1).map(\.id), ["x1"])
    }

    func testIdentityIgnoresCase() {
        XCTAssertTrue(me.owns(job("a", JobState.passed, by: "laptop")))
        XCTAssertTrue(me.owns(job("a", JobState.passed, by: "DEV")))
        XCTAssertFalse(me.owns(job("a", JobState.passed, by: "dev-2")))
        XCTAssertTrue(me.includes(job("a", JobState.passed, by: "dev-2"), scope: .all))
        XCTAssertEqual(Identity(appToken: "menubar", cliLogin: "MenuBar", extra: ["ci", ""]).names, ["menubar", "ci"])
        XCTAssertEqual(Identity(appToken: nil, cliLogin: nil, extra: []).names, [])
    }

    func testIcon() {
        var s = MonitorState()
        s.connection = .live
        XCTAssertEqual(s.icon(.mine, me), IconState())
        s.replaceJobs([job("r", JobState.running, started: 5), job("f", JobState.failed, finished: 10, started: 1)])
        XCTAssertEqual(s.icon(.mine, me), IconState(running: true, failed: true))
        // Opening the menu clears the red mark until a newer failure.
        s.failuresSeenUntil = t0.addingTimeInterval(11)
        XCTAssertEqual(s.icon(.mine, me), IconState(running: true))
        s.upsert(job("f2", JobState.failed, finished: 20, started: 12))
        XCTAssertTrue(s.icon(.mine, me).failed)
        // A pass after the failure clears it too.
        s.upsert(job("p", JobState.passed, finished: 30, started: 25))
        XCTAssertFalse(s.icon(.mine, me).failed)
        // Under "only my jobs" another's failure does not mark the icon; under "all" it does.
        s.upsert(job("o", JobState.failed, by: "other", finished: 40, started: 35))
        XCTAssertFalse(s.icon(.mine, me).failed)
        XCTAssertTrue(s.icon(.all, me).failed)

        s.replaceApprovals([approval("a1"), approval("a2")])
        let icon = s.icon(.mine, me)
        XCTAssertEqual(icon.badge, "2")
        XCTAssertEqual(icon.summary, "Pitlane: 2 approvals waiting, jobs running")
        s.connection = .offline("no network")
        XCTAssertFalse(s.icon(.mine, me).online)
        XCTAssertEqual(IconState(online: false).summary, "Pitlane: offline")
        XCTAssertNil(IconState().badge)
    }

    func testPruneKeepsActive() {
        var s = MonitorState()
        var list = (0..<100).map { job("f\($0)", JobState.passed, finished: TimeInterval($0), created: TimeInterval($0)) }
        list.append(job("old-running", JobState.running, started: -1000, created: -1000))
        s.replaceJobs(list)
        XCTAssertEqual(s.jobs.count, MonitorState.keepFinished + 1)
        XCTAssertNotNil(s.jobs["old-running"])
        XCTAssertNotNil(s.jobs["f99"])
        XCTAssertNil(s.jobs["f0"])
    }

    func testReplaceApprovals() {
        var s = MonitorState()
        var r = s.replaceApprovals([approval("a1"), approval("a2", at: 5)])
        XCTAssertEqual(r.new.map(\.id), ["a1", "a2"])
        XCTAssertEqual(s.pendingApprovals.map(\.id), ["a2", "a1"])
        // The same requests again: nothing new.
        r = s.replaceApprovals([approval("a1"), approval("a2", at: 5)])
        XCTAssertTrue(r.new.isEmpty && r.gone.isEmpty)
        // a1 asked again (a new request after changes) is new; a2 was decided.
        r = s.replaceApprovals([approval("a1", request: 2)])
        XCTAssertEqual(r.new.map(\.requestKey), ["a1/1/2"])
        XCTAssertEqual(Set(r.gone.map(\.requestKey)), ["a1/1/1", "a2/1/1"])
        // Decided ones are not pending.
        var decided = approval("a3")
        decided.state = ApprovalState.approved
        r = s.replaceApprovals([decided])
        XCTAssertTrue(s.approvals.isEmpty)
        XCTAssertTrue(r.new.isEmpty)
    }

    func testThisMachine() throws {
        var s = MonitorState()
        s.replaceMachines(try decodeFixture([Machine].self, "machines.json"))
        XCTAssertNil(s.thisMachine)
        s.thisMachineName = "studio-mac"
        XCTAssertEqual(s.thisMachine?.budget.cpus, 4)
        s.server = "http://pitlane.example.ts.net:7420"
        XCTAssertEqual(s.host, "pitlane.example.ts.net")
    }

    func testReducer() {
        func ev(_ type: String, job: String? = nil, machine: String? = nil, project: String? = nil, data: [String: JSONValue]? = nil) -> Event {
            Event(seq: 1, type: type, at: t0, jobId: job, machine: machine, project: project, data: data)
        }
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.jobQueued, job: "j"), thisMachine: "mac", watchesWork: true), [.job("j")])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.jobStarted, job: "j", machine: "mac"), thisMachine: "mac", watchesWork: true),
                       [.job("j"), .machines])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.jobFinished, job: "j", machine: "other"), thisMachine: "mac", watchesWork: true),
                       [.job("j")])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.machineState, machine: "x"), thisMachine: nil, watchesWork: true), [.machines])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.approvalRequested, project: "p"), thisMachine: nil, watchesWork: true), [.approvals])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.attachmentAdded, project: "p"), thisMachine: nil, watchesWork: true), [.approvals])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.attachmentAdded, project: "p", data: ["issue": .number(3)]), thisMachine: nil, watchesWork: true), [])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.workUpdated, project: "p"), thisMachine: nil, watchesWork: true),
                       [.approvals, .work(project: "p")])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.workUpdated, project: "p"), thisMachine: nil, watchesWork: false), [.approvals])
        XCTAssertEqual(Reducer.refreshes(for: ev(EventType.tokenRevoked), thisMachine: nil, watchesWork: true), [.me])
        XCTAssertEqual(Reducer.refreshes(for: ev("project.applied", project: "p"), thisMachine: nil, watchesWork: true), [])
    }

    func testSettingsDecodeOlderCopies() throws {
        let s = try JSONDecoder().decode(AppSettings.self, from: Data(#"{"server":"http://x:7420","notifyJobPassed":true,"jobScope":"bogus"}"#.utf8))
        XCTAssertEqual(s.server, "http://x:7420")
        XCTAssertTrue(s.notifyJobPassed)
        XCTAssertEqual(s.jobScope, .mine)
        XCTAssertTrue(s.notifyApprovalRequested)
        XCTAssertFalse(s.notifyMachineStopped)
        XCTAssertTrue(s.notifyDiskLow)
        let round = try JSONDecoder().decode(AppSettings.self, from: try JSONEncoder().encode(s))
        XCTAssertEqual(round, s)
        XCTAssertEqual(AppSettings.parseNames("ci, laptop  CI\nagent-1,"), ["ci", "laptop", "agent-1"])
    }
}
