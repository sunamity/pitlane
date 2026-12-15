import XCTest
@testable import PitlaneCore

final class NotificationTests: XCTestCase {
    let me = Identity(names: ["dev"])
    let links = WebLinks(server: "http://pitlane.example.ts.net:7420")

    func testJobFailedOnlyMine() {
        let s = AppSettings() // only my jobs; failed on, passed off
        let mine = job("j1", JobState.failed, finished: 95, started: 5, exit: 2)
        let n = NotificationRules.jobFinished(mine, settings: s, identity: me, links: links)
        XCTAssertEqual(n?.kind, .jobFailed)
        XCTAssertEqual(n?.id, "job:j1")
        XCTAssertEqual(n?.title, "Failed: web unit")
        XCTAssertEqual(n?.body, "main · exit 2 · 1m")
        XCTAssertEqual(n?.url?.absoluteString, "http://pitlane.example.ts.net:7420/jobs/j1")

        // Someone else's failure: not under "Only my jobs"; under "All jobs", named.
        let theirs = job("j2", JobState.failed, by: "ci-bot", finished: 10, started: 5)
        XCTAssertNil(NotificationRules.jobFinished(theirs, settings: s, identity: me, links: links))
        var all = s
        all.jobScope = .all
        XCTAssertEqual(NotificationRules.jobFinished(theirs, settings: all, identity: me, links: links)?.title, "Failed: web unit (ci-bot)")

        // Failures off: nothing.
        var off = s
        off.notifyJobFailed = false
        XCTAssertNil(NotificationRules.jobFinished(mine, settings: off, identity: me, links: links))
    }

    func testJobPassedAndOthers() {
        var s = AppSettings()
        let passed = job("p", JobState.passed, finished: 10, started: 5)
        XCTAssertNil(NotificationRules.jobFinished(passed, settings: s, identity: me, links: links))
        s.notifyJobPassed = true
        XCTAssertEqual(NotificationRules.jobFinished(passed, settings: s, identity: me, links: links)?.kind, .jobPassed)
        // Cancelled or withdrawn: someone chose it; running: not finished.
        XCTAssertNil(NotificationRules.jobFinished(job("c", JobState.cancelled, finished: 10), settings: s, identity: me, links: links))
        XCTAssertNil(NotificationRules.jobFinished(job("w", JobState.withdrawn, finished: 10), settings: s, identity: me, links: links))
        XCTAssertNil(NotificationRules.jobFinished(job("r", JobState.running, started: 1), settings: s, identity: me, links: links))
        // Lost and error are failures.
        var lost = job("l", JobState.lost, finished: 10)
        lost.reason = "the machine stopped reporting"
        let n = NotificationRules.jobFinished(lost, settings: s, identity: me, links: links)
        XCTAssertEqual(n?.kind, .jobFailed)
        XCTAssertEqual(n?.title, "Lost: web unit")
        XCTAssertEqual(n?.body, "main · the machine stopped reporting")
        XCTAssertEqual(NotificationRules.jobFinished(job("e", JobState.error, finished: 10), settings: s, identity: me, links: links)?.title, "Error: web unit")
    }

    func testApprovalRequested() throws {
        let a = try XCTUnwrap(try decodeFixture([Approval].self, "approvals.json").first)
        var s = AppSettings()
        let n = try XCTUnwrap(NotificationRules.approvalRequested(a, settings: s, links: links))
        XCTAssertEqual(n.kind, .approvalRequested)
        XCTAssertEqual(n.title, "coder wants to feat: login form")
        XCTAssertEqual(n.body, "demo #7 · Login form")
        XCTAssertEqual(n.id, "approval:\(a.id)/1/1")
        XCTAssertEqual(n.url?.absoluteString, "http://pitlane.example.ts.net:7420/approvals?project=demo#approval-\(a.id)")
        s.notifyApprovalRequested = false
        XCTAssertNil(NotificationRules.approvalRequested(a, settings: s, links: links))
    }

    func testMachineStopped() {
        var s = AppSettings()
        let up = Machine(name: "studio-mac", budget: Budget(cpus: 4, memory: "8GiB"), state: MachineState.active, online: true)
        var down = up
        down.online = false
        XCTAssertNil(NotificationRules.machineStopped(before: up, after: down, settings: s, links: links, now: t0)) // off by default
        s.notifyMachineStopped = true
        let n = NotificationRules.machineStopped(before: up, after: down, settings: s, links: links, now: t0)
        XCTAssertEqual(n?.kind, .machineStopped)
        XCTAssertEqual(n?.title, "This Mac stopped (studio-mac)")
        XCTAssertNotNil(NotificationRules.machineStopped(before: up, after: nil, settings: s, links: links, now: t0))
        XCTAssertNil(NotificationRules.machineStopped(before: down, after: down, settings: s, links: links, now: t0))
        XCTAssertNil(NotificationRules.machineStopped(before: nil, after: down, settings: s, links: links, now: t0))
        XCTAssertNil(NotificationRules.machineStopped(before: up, after: up, settings: s, links: links, now: t0))
    }

    func testDiskLow() {
        var s = AppSettings()
        let data: [String: JSONValue] = ["disk_free": .number(4_617_089_843), "min_free_disk": .number(16_106_127_360)]
        let low = Event(seq: 25, type: EventType.machineDiskLow, at: t0, machine: "studio-mac", data: data)
        let n = NotificationRules.diskLow(low, thisMachine: "studio-mac", settings: s, links: links) // on by default
        XCTAssertEqual(n?.kind, .diskLow)
        XCTAssertEqual(n?.id, "disk:studio-mac:25")
        XCTAssertEqual(n?.title, "This Mac is low on disk (studio-mac)")
        XCTAssertEqual(n?.body, "4.3 GiB free for jobs, needs 15 GiB. No new jobs run here until there is room; running ones go on.")
        XCTAssertEqual(n?.url?.absoluteString, "http://pitlane.example.ts.net:7420/machines")
        XCTAssertNil(NotificationRules.diskLow(low, thisMachine: "other-mac", settings: s, links: links))
        XCTAssertNil(NotificationRules.diskLow(low, thisMachine: nil, settings: s, links: links))
        let ok = Event(seq: 26, type: EventType.machineDiskOK, at: t0, machine: "studio-mac", data: data)
        XCTAssertNil(NotificationRules.diskLow(ok, thisMachine: "studio-mac", settings: s, links: links))
        let bare = Event(seq: 27, type: EventType.machineDiskLow, at: t0, machine: "studio-mac")
        XCTAssertEqual(NotificationRules.diskLow(bare, thisMachine: "studio-mac", settings: s, links: links)?.body,
                       "No new jobs run here until there is room; running ones go on.")
        s.notifyDiskLow = false
        XCTAssertNil(NotificationRules.diskLow(low, thisMachine: "studio-mac", settings: s, links: links))
    }

    func testWorkChanges() throws {
        let fixtureWork = try decodeFixture(Work.self, "work.json")
        let now = try XCTUnwrap(fixtureWork.items.first { $0.key == "pr:6" }?.mergedAt).addingTimeInterval(60)
        let s = AppSettings()

        // #7 merges and #6 is released in v0.3.0.
        var after = fixtureWork
        after.stages = after.stages.map { st in
            var st = st
            st.items = st.items.map { i in
                var i = i
                if i.key == "pr:7" { i.mergedAt = now.addingTimeInterval(-5); i.stage = WorkStageName.merged }
                if i.key == "pr:6" { i.releasedIn = "v0.3.0"; i.stage = WorkStageName.released }
                return i
            }
            return st
        }
        let got = NotificationRules.workChanges(before: fixtureWork, after: after, settings: s, links: links, now: now)
        XCTAssertEqual(got.map(\.kind), [.prMerged, .releasePublished])
        XCTAssertEqual(got[0].title, "Merged: feat: login form")
        XCTAssertEqual(got[0].body, "demo #7 by dev-a")
        XCTAssertEqual(got[0].url?.absoluteString, "https://github.com/example-org/app/pull/7")
        XCTAssertEqual(got[1].title, "Released v0.3.0 of demo")
        XCTAssertEqual(got[1].body, "With fix: empty list")
        XCTAssertEqual(got[1].id, "release:demo:v0.3.0")

        // Nothing changed: nothing. Merges and releases off: nothing.
        XCTAssertTrue(NotificationRules.workChanges(before: after, after: after, settings: s, links: links, now: now).isEmpty)
        var off = s
        off.notifyPRMerged = false
        off.notifyReleasePublished = false
        XCTAssertTrue(NotificationRules.workChanges(before: fixtureWork, after: after, settings: off, links: links, now: now).isEmpty)

        // A merged pull request the earlier read did not have: only when it merged just now.
        let empty = Work(project: "demo", stages: [])
        let recent = Work(project: "demo", stages: [WorkStage(stage: "merged", items: [WorkItem(key: "pr:9", stage: "merged", number: 9, title: "x", mergedAt: now)])])
        XCTAssertEqual(NotificationRules.workChanges(before: empty, after: recent, settings: s, links: links, now: now).count, 1)
        XCTAssertTrue(NotificationRules.workChanges(before: empty, after: recent, settings: s, links: links, now: now.addingTimeInterval(3600)).isEmpty)
    }

    func testFreshness() {
        XCTAssertTrue(NotificationRules.fresh(t0, now: t0.addingTimeInterval(60)))
        XCTAssertFalse(NotificationRules.fresh(t0, now: t0.addingTimeInterval(11 * 60)))
    }
}
