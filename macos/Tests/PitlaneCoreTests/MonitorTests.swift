import XCTest
@testable import PitlaneCore

/// The monitor against a scripted server that answers with the fixtures.
@MainActor
final class MonitorTests: XCTestCase {
    let server = "http://pitlane.example.ts.net:7420"
    let failedJob = "j0rhqm8fvtgmlv0v7"

    /// A server: the fixtures, with `approvals` and `me` swappable.
    final class Server: @unchecked Sendable {
        let lock = NSLock()
        var _approvals = "[]"
        var _me = ""

        var approvals: String {
            get { lock.lock(); defer { lock.unlock() }; return _approvals }
            set { lock.lock(); _approvals = newValue; lock.unlock() }
        }

        var me: String {
            get { lock.lock(); defer { lock.unlock() }; return _me }
            set { lock.lock(); _me = newValue; lock.unlock() }
        }

        func answer(_ r: URLRequest) -> (Int, Data, [String: String]) {
            let path = r.url!.path
            let method = r.httpMethod ?? "GET"
            do {
                switch (method, path) {
                case ("GET", "/v1/me"):
                    return (200, me.isEmpty ? try fixture("me.json") : Data(me.utf8), [:])
                case ("GET", "/v1/events/list"):
                    return (200, try fixture("events-newest.json"), [:])
                case ("GET", "/v1/jobs"):
                    return (200, try fixture("jobs.json"), [:])
                case ("GET", _) where path.hasPrefix("/v1/jobs/"):
                    // The failed job of the fixture, as the job asked for, finished just now.
                    var j = try JSONSerialization.jsonObject(with: try fixture("job.json")) as! [String: Any]
                    j["id"] = r.url!.lastPathComponent
                    j["finished_at"] = "2026-12-09T14:19:30Z"
                    return (200, try JSONSerialization.data(withJSONObject: j), [:])
                case ("GET", "/v1/approvals"):
                    return (200, Data(approvals.utf8), [:])
                case ("GET", "/v1/machines"):
                    return (200, try fixture("machines.json"), [:])
                case ("GET", "/v1/projects"):
                    return (200, try fixture("projects.json"), [:])
                case ("GET", "/v1/work"):
                    return (200, try fixture("work.json"), [:])
                default:
                    return (404, json(["code": "not_found", "message": "no \(method) \(path)"]), [:])
                }
            } catch {
                return (500, Data(), [:])
            }
        }
    }

    func makeMonitor(_ srv: Server, now: @escaping () -> Date, webURL: String = "") -> (PitlaneMonitor, FakeTransport) {
        let t = FakeTransport(handler: srv.answer)
        var s = AppSettings()
        s.server = server
        s.webURL = webURL
        s.extraNames = ["dev-laptop"] // the fixtures' jobs are this token's
        let m = PitlaneMonitor(settings: s, transport: t)
        m.now = now
        m.readLocal = { [server] in LocalPitlane(agentServer: server, agentName: "studio-mac") }
        m.machinePoll = 3600
        return (m, t)
    }

    func event(_ seq: Int, _ type: String, at: Date, job: String? = nil) -> [UInt8] {
        var fields = "\"seq\":\(seq),\"type\":\"\(type)\",\"at\":\"\(RFC3339.format(at))\",\"project\":\"demo\""
        if let j = job { fields += ",\"job_id\":\"\(j)\",\"machine\":\"studio-mac\"" }
        return Array("id: \(seq)\nevent: \(type)\ndata: {\(fields)}\n\n".utf8)
    }

    func testFollowsTheServer() async throws {
        let srv = Server()
        let now = try XCTUnwrap(RFC3339.parse("2026-12-09T14:20:00Z"))
        // The app started two minutes earlier.
        var clock = now.addingTimeInterval(-120)
        let (m, t) = makeMonitor(srv, now: { clock })
        m.reloadAfter = 300
        var notes = [PlannedNotification]()
        var retracted = [String]()
        var events = [Int64]()
        m.onNotify = { notes.append($0) }
        m.onRetract = { retracted += $0 }
        m.onEvent = { events.append($0.seq) }

        m.start(token: "pl_test")
        XCTAssertEqual(m.state.failuresSeenUntil, clock) // failures from before the start show no red mark
        let s1 = try await t.openStream(1)
        await eventually("live") { m.state.connection == .live }

        // The lists are in, nothing notified for what was there before.
        XCTAssertEqual(m.state.jobs.count, 5)
        XCTAssertEqual(m.state.thisMachine?.name, "studio-mac")
        XCTAssertEqual(m.state.capabilities?.tokenName, "menubar")
        XCTAssertEqual(m.identity.names, ["menubar", "dev-laptop"])
        XCTAssertTrue(notes.isEmpty)
        let streamReq = try XCTUnwrap(t.requests.first { $0.url?.path == "/v1/events" })
        XCTAssertEqual(streamReq.value(forHTTPHeaderField: "Last-Event-ID"), "24") // after the newest event
        XCTAssertEqual(m.state.active(.mine, m.identity).map(\.state), [JobState.running, JobState.queued])
        XCTAssertEqual(m.state.icon(.mine, m.identity).failed, false)

        // A job of mine failed: notified once.
        s1.yield(event(25, EventType.jobFinished, at: now, job: failedJob))
        await eventually("the failure notified") { notes.count == 1 }
        XCTAssertEqual(notes[0].kind, .jobFailed)
        XCTAssertEqual(notes[0].title, "Failed: demo unit")
        XCTAssertEqual(notes[0].url?.absoluteString, "\(server)/jobs/\(failedJob)")
        XCTAssertEqual(m.state.icon(.mine, m.identity).failed, true)
        clock = now
        m.markFailuresSeen()
        XCTAssertEqual(m.state.icon(.mine, m.identity).failed, false)

        // An old event (replayed after sleep) updates the state but notifies nobody.
        s1.yield(event(26, EventType.jobFinished, at: now.addingTimeInterval(-3600), job: "jold"))
        await eventually("the old event handled") { events.contains(26) }
        XCTAssertEqual(notes.count, 1)
        XCTAssertNotNil(m.state.jobs["jold"])

        // An approval is requested: notified with its title (read from the list), opening the
        // approval in the web UI.
        srv.approvals = String(decoding: try fixture("approvals.json"), as: UTF8.self)
        s1.yield(event(27, EventType.approvalRequested, at: now))
        await eventually("the approval notified") { notes.count == 2 }
        let a = try XCTUnwrap(m.state.pendingApprovals.first)
        XCTAssertEqual(notes[1].kind, .approvalRequested)
        XCTAssertEqual(notes[1].title, "coder wants to feat: login form")
        XCTAssertEqual(notes[1].url?.absoluteString, "\(server)/approvals?project=demo#approval-\(a.id)")
        XCTAssertEqual(m.state.icon(.mine, m.identity).badge, "1")

        // Decided in the web UI: the approval leaves the menu and its notification is withdrawn.
        srv.approvals = "[]"
        s1.yield(event(28, EventType.approvalDecided, at: now))
        await eventually("the approval gone") { m.state.pendingApprovals.isEmpty }
        XCTAssertEqual(retracted, [PlannedNotification.approvalID(for: a)])

        // The app opens no web session and never decides.
        XCTAssertFalse(t.requests.contains { $0.url?.path == "/v1/session" || $0.url?.path.hasSuffix("/decide") == true })
        XCTAssertTrue(t.requests.allSatisfy { $0.value(forHTTPHeaderField: "Authorization") == "Bearer pl_test" })

        // The connection drops: the monitor goes offline, comes back and resumes after the last
        // event it saw, without reading everything again (the outage was short).
        let readsBefore = t.requests.filter { $0.url?.path == "/v1/jobs" }.count
        s1.finish(throwing: URLError(.networkConnectionLost))
        await eventually("offline") { if case .offline = m.state.connection { return true } else { return false } }
        _ = try await t.openStream(2)
        await eventually("live again") { m.state.connection == .live }
        let again = try XCTUnwrap(t.requests.last { $0.url?.path == "/v1/events" })
        XCTAssertEqual(again.value(forHTTPHeaderField: "Last-Event-ID"), "28")
        XCTAssertEqual(t.requests.filter { $0.url?.path == "/v1/jobs" }.count, readsBefore)

        // A long outage: the lists are read again once the stream is back.
        let s2 = try await t.openStream(2)
        clock = now.addingTimeInterval(600)
        s2.finish(throwing: URLError(.networkConnectionLost))
        _ = try await t.openStream(3)
        await eventually("read again") { t.requests.filter { $0.url?.path == "/v1/jobs" }.count > readsBefore }

        m.stop()
        XCTAssertEqual(m.state.connection, .signedOut)
    }

    func testOversizedEventReconnects() async throws {
        let srv = Server()
        let (m, t) = makeMonitor(srv, now: { Date() })
        m.start(token: "pl_test")
        let s1 = try await t.openStream(1)
        await eventually("live") { m.state.connection == .live }
        // The server writes id: before data:; the event is too large to take.
        s1.yield(Array("id: 30\nevent: job.finished\ndata: ".utf8) + [UInt8](repeating: 0x61, count: SSEParser.defaultMaxEventBytes + 1))
        await eventually("offline") { if case .offline(let why) = m.state.connection { return why.contains("larger") } else { return false } }
        // The reconnect resumes after the skipped event instead of replaying it.
        let s2 = try await t.openStream(2)
        let again = try XCTUnwrap(t.requests.last { $0.url?.path == "/v1/events" })
        XCTAssertEqual(again.value(forHTTPHeaderField: "Last-Event-ID"), "30")
        var seen = [Int64]()
        m.onEvent = { seen.append($0.seq) }
        s2.yield(event(31, EventType.approvalDecided, at: Date()))
        await eventually("the next event") { seen == [31] }
        XCTAssertEqual(t.streamCount, 2)
        m.stop()
    }

    /// A server that answers 200 and drops at once is retried with growing delays; the backoff
    /// starts over only once a connection delivers an event or a ping.
    func testBackoffResetsOnlyWhenTheStreamSpeaks() async throws {
        let srv = Server()
        let (m, t) = makeMonitor(srv, now: { Date() })
        m.backoff = Backoff(initial: 0.01, maximum: 0.05, jitter: 0)
        m.start(token: "pl_test")
        let s1 = try await t.openStream(1)
        await eventually("live") { m.state.connection == .live }
        s1.finish(throwing: URLError(.networkConnectionLost))
        let s2 = try await t.openStream(2)
        s2.finish(throwing: URLError(.networkConnectionLost))
        let s3 = try await t.openStream(3)
        XCTAssertEqual(m.backoff.attempt, 2) // two 200s that said nothing did not reset it
        s3.yield(Array(": ping\n\n".utf8))
        await eventually("reset") { m.backoff.attempt == 0 }
        m.stop()
    }

    func testWebUIAddress() async throws {
        let srv = Server()
        srv.approvals = String(decoding: try fixture("approvals.json"), as: UTF8.self)
        let (m, t) = makeMonitor(srv, now: { Date() }, webURL: "https://pitlane.example.ts.net/")
        m.start(token: "pl_test")
        _ = try await t.openStream(1)
        await eventually("live") { m.state.connection == .live }
        let a = try XCTUnwrap(m.state.pendingApprovals.first)
        // The row and the notification open the approval at the web UI address of the settings.
        XCTAssertEqual(m.links?.approval(a).absoluteString, "https://pitlane.example.ts.net/approvals?project=demo#approval-\(a.id)")
        let n = try XCTUnwrap(NotificationRules.approvalRequested(a, settings: m.settings, links: m.links))
        XCTAssertEqual(n.url, m.links?.approval(a))
        m.stop()
    }

    func testReadTokenCannotAct() async throws {
        let srv = Server()
        srv.me = #"{"name":"viewer","scopes":["read"],"kind":"token"}"#
        let (m, t) = makeMonitor(srv, now: { Date() })
        m.start(token: "pl_view")
        _ = try await t.openStream(1)
        await eventually("live") { m.state.connection == .live }
        do {
            try await m.setThisMachinePaused(true)
            XCTFail("a read token paused a machine")
        } catch let e as APIError {
            XCTAssertEqual(e.status, 403)
            XCTAssertTrue(e.message.contains("operate"))
        }
        let running = try XCTUnwrap(m.state.jobs.values.first { $0.state == JobState.running })
        do {
            try await m.cancel(jobID: running.id)
            XCTFail("a read token cancelled a job")
        } catch let e as APIError {
            XCTAssertEqual(e.status, 403)
        }
        XCTAssertFalse(t.requests.contains { $0.httpMethod == "POST" })
        m.stop()
    }

    func testRefusedToken() async throws {
        let t = FakeTransport { _ in (401, json(["code": "unauthorized", "message": "unknown token"]), [:]) }
        var s = AppSettings()
        s.server = server
        let m = PitlaneMonitor(settings: s, transport: t)
        m.readLocal = { LocalPitlane() }
        m.start(token: "pl_revoked")
        await eventually("offline") { if case .offline = m.state.connection { return true } else { return false } }
        guard case .offline(let why) = m.state.connection else { return XCTFail("not offline") }
        XCTAssertTrue(why.contains("refused the token"), why)
        m.stop()
    }

    func testPlainHTTPBlockedByMacOS() async throws {
        let t = FakeTransport { _ in (200, Data("{}".utf8), [:]) }
        var s = AppSettings()
        s.server = "http://pitlane.example.com:7420"
        let m = PitlaneMonitor(settings: s, transport: t)
        m.readLocal = { LocalPitlane() }
        m.start(token: "pl_test")
        await eventually("offline") { if case .offline = m.state.connection { return true } else { return false } }
        guard case .offline(let why) = m.state.connection else { return XCTFail("not offline") }
        XCTAssertEqual(why, "macOS blocks plain http to pitlane.example.com (App Transport Security): use https, or the server's *.ts.net name.")
        XCTAssertTrue(t.requests.isEmpty) // nothing sent that macOS would refuse anyway
        m.stop()
        XCTAssertEqual(PitlaneMonitor.describe(URLError(.appTransportSecurityRequiresSecureConnection)), AppTransport.message(host: nil))
    }
}
