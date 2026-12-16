import XCTest
@testable import PitlaneCore

/// The app decodes what the server really answers (the fixtures are its answers).
final class DecodingTests: XCTestCase {
    func testRFC3339() throws {
        let base = try XCTUnwrap(RFC3339.parse("2026-12-09T14:18:32Z"))
        XCTAssertEqual(try XCTUnwrap(RFC3339.parse("2026-12-09T14:18:32.5Z")).timeIntervalSince(base), 0.5, accuracy: 1e-6)
        XCTAssertEqual(try XCTUnwrap(RFC3339.parse("2026-12-09T14:18:32.548759551Z")).timeIntervalSince(base), 0.548759551, accuracy: 1e-6)
        XCTAssertEqual(try XCTUnwrap(RFC3339.parse("2026-12-09T15:18:32.25+01:00")).timeIntervalSince(base), 0.25, accuracy: 1e-6)
        XCTAssertNil(RFC3339.parse("2026-12-09"))
        XCTAssertNil(RFC3339.parse("2026-12-09T14:18:32.Z"))
        XCTAssertNil(RFC3339.parse("yesterday"))
        let d = Date(timeIntervalSince1970: 1_800_000_000.125)
        XCTAssertEqual(try XCTUnwrap(RFC3339.parse(RFC3339.format(d))).timeIntervalSince1970, d.timeIntervalSince1970, accuracy: 1e-3)
    }

    func testJobs() throws {
        let jobs = try decodeFixture([Job].self, "jobs.json")
        XCTAssertEqual(Set(jobs.map(\.state)), [JobState.queued, JobState.running, JobState.passed, JobState.failed, JobState.cancelled])
        for j in jobs {
            XCTAssertEqual(j.project, "demo")
            XCTAssertEqual(j.submittedBy, "dev-laptop")
            XCTAssertEqual(j.ref, "feature/login")
            XCTAssertEqual(j.labels?["agent"], "coder")
        }
        let failed = try XCTUnwrap(jobs.first { $0.state == JobState.failed })
        XCTAssertEqual(failed.exitCode, 1)
        XCTAssertTrue(failed.isFailure)
        XCTAssertNotNil(failed.startedAt)
        XCTAssertNotNil(failed.finishedAt)
        let cancelled = try XCTUnwrap(jobs.first { $0.state == JobState.cancelled })
        XCTAssertEqual(cancelled.reason, PitlaneClient.cancelReason)
        XCTAssertTrue(try XCTUnwrap(jobs.first { $0.state == JobState.queued }).isActive)

        let job = try decodeFixture(Job.self, "job.json")
        XCTAssertEqual(job.machine, "studio-mac")
        XCTAssertEqual(job.title, "Unit tests for the login form")
        XCTAssertEqual(job.attempt, 1)
    }

    func testMachines() throws {
        let ms = try decodeFixture([Machine].self, "machines.json")
        let m = try XCTUnwrap(ms.first)
        XCTAssertEqual(m.name, "studio-mac")
        XCTAssertTrue(m.online)
        XCTAssertFalse(m.isPaused)
        XCTAssertEqual(m.budget, Budget(cpus: 4, memory: "8GiB"))
        XCTAssertEqual(m.freeCpus, 3)
        XCTAssertEqual(Format.budget(m.budget), "4 cpu / 8 GiB")
        XCTAssertNotNil(m.lastSeen)
        // The VM's disk, the one jobs fill, is below the server's floor; the Mac's own has room.
        let h = try XCTUnwrap(m.host)
        XCTAssertEqual(h.diskTotal, 60 * 1_073_741_824)
        XCTAssertEqual(h.hostDiskFree, 29 * 1_073_741_824)
        XCTAssertEqual(m.minFreeDisk, 15 * 1_073_741_824)
        XCTAssertEqual(m.diskState, DiskState.critical)
        XCTAssertEqual(Format.disks(h, state: m.diskState), "disk full: 4.3 GiB free · Mac 29 GiB free")
        // The app's token paused and resumed it last; it is healthy and not quarantined.
        XCTAssertEqual(m.stateBy, "menubar")
        XCTAssertNotNil(m.stateAt)
        XCTAssertNil(m.unhealthy)
        XCTAssertNil(m.quarantine)
        let sick = try JSONDecoder().decode(Machine.self, from: Data(#"{"name":"m","budget":{"cpus":1,"memory":"1GiB"},"state":"active","online":true,"unhealthy":"Docker not responding: connection refused","infra_errors":3,"quarantine":{"reason":"image pull: timeout","wait":"15m","trial":true}}"#.utf8))
        XCTAssertEqual(sick.unhealthy, "Docker not responding: connection refused")
        XCTAssertEqual(sick.infraErrors, 3)
        XCTAssertEqual(sick.quarantine?.trial, true)
        XCTAssertEqual(sick.quarantine?.wait, "15m")
        // An older server's machine has none of it.
        let old = try JSONDecoder().decode(Machine.self, from: Data(#"{"name":"m","budget":{"cpus":1,"memory":"1GiB"},"state":"active","online":true,"host":{"cpus":4}}"#.utf8))
        XCTAssertNil(old.diskState)
        XCTAssertNil(old.minFreeDisk)
        XCTAssertNil(Format.disks(try XCTUnwrap(old.host), state: old.diskState))
    }

    func testApprovals() throws {
        let list = try decodeFixture([Approval].self, "approvals.json")
        let a = try XCTUnwrap(list.first)
        XCTAssertTrue(a.isPending)
        XCTAssertEqual(a.subject, "pr:7")
        XCTAssertEqual(a.pr, 7)
        XCTAssertEqual(a.requester, "coder")
        XCTAssertEqual(a.displayTitle, "feat: login form")
        XCTAssertEqual(a.requestedBy, "coder-agent")
        XCTAssertEqual(a.agent?.sessionTitle, "Login form")
        XCTAssertEqual(a.request, 1)
        XCTAssertNotNil(a.headSha)
    }

    func testMeProjectsWork() throws {
        let me = try decodeFixture(Me.self, "me.json")
        XCTAssertEqual(me.name, "menubar")
        XCTAssertEqual(me.scopes, ["operate"])

        let projects = try decodeFixture([Project].self, "projects.json")
        XCTAssertEqual(projects.map(\.name), ["demo"])
        XCTAssertTrue(projects[0].hasVCS)

        let w = try decodeFixture(Work.self, "work.json")
        XCTAssertEqual(w.project, "demo")
        let merged = try XCTUnwrap(w.items.first { $0.key == "pr:6" })
        XCTAssertNotNil(merged.mergedAt)
        XCTAssertEqual(merged.number, 6)
        XCTAssertNil(w.items.first { $0.key == "pr:7" }?.mergedAt)

        let cancel = try decodeFixture(CancelResult.self, "cancel.json")
        XCTAssertEqual(cancel.cancelled?.count, 1)
    }

    func testEvents() throws {
        let evs = try decodeFixture([Event].self, "events.json")
        XCTAssertGreaterThan(evs.count, 10)
        XCTAssertEqual(evs.map(\.seq), evs.map(\.seq).sorted())
        let finished = evs.filter { $0.type == EventType.jobFinished }
        XCTAssertEqual(finished.count, 3)
        XCTAssertTrue(finished.allSatisfy { $0.jobId != nil })
        XCTAssertEqual(finished.filter { $0.machine == "studio-mac" }.count, 2) // the cancelled one never ran
        // Unknown types decode too (the app ignores them).
        XCTAssertTrue(evs.contains { $0.type == "token.created" })

        let newest = try decodeFixture([Event].self, "events-newest.json")
        XCTAssertEqual(newest.count, 1)
        XCTAssertEqual(newest[0].seq, evs.map(\.seq).max())
    }

    func testErrorBody() throws {
        let e = APIError.from(status: 403, body: try fixture("error-forbidden.json"))
        XCTAssertEqual(e.code, "forbidden")
        XCTAssertEqual(e.status, 403)
        XCTAssertTrue(e.message.contains("operate"))
        XCTAssertNotNil(e.next)
        XCTAssertFalse(e.isUnauthorized)
        let plain = APIError.from(status: 502, body: Data("Bad Gateway\n".utf8))
        XCTAssertEqual(plain.code, "http_502")
        XCTAssertEqual(plain.message, "Bad Gateway")
        XCTAssertTrue(APIError.from(status: 401, body: Data()).isUnauthorized)
    }

    func testJSONValue() throws {
        let v = try JSONDecoder().decode([String: JSONValue].self, from: Data(#"{"a":1,"b":"x","c":true,"d":null,"e":[1],"f":{"g":2.5}}"#.utf8))
        XCTAssertEqual(v["a"]?.int, 1)
        XCTAssertEqual(v["b"]?.string, "x")
        XCTAssertEqual(v["c"]?.bool, true)
        XCTAssertEqual(v["d"], .null)
        XCTAssertEqual(v["e"], .array([.number(1)]))
        XCTAssertEqual(v["f"], .object(["g": .number(2.5)]))
        XCTAssertNil(v["f"]?.int)
    }
}
