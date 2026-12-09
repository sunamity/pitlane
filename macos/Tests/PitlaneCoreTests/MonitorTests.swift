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
        var decided: URLRequest?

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
                case ("POST", "/v1/session"):
                    return (201, try fixture("session.json"), ["Set-Cookie": "pitlane_session=s3cret; Path=/; HttpOnly"])
                case ("GET", "/v1/session"):
                    if r.value(forHTTPHeaderField: "Cookie") != "pitlane_session=s3cret" { return (401, Data(), [:]) }
                    return (200, try fixture("session.json"), [:])
                case ("DELETE", "/v1/session"):
                    return (204, Data(), [:])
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
                case ("POST", _) where path.hasSuffix("/decide"):
                    lock.lock()
                    decided = r
                    lock.unlock()
                    let a = try JSONSerialization.jsonObject(with: try fixture("approvals.json")) as! [Any]
                    approvals = "[]"
                    return (200, try JSONSerialization.data(withJSONObject: a[0]), [:])
                default:
                    return (404, json(["code": "not_found", "message": "no \(method) \(path)"]), [:])
                }
            } catch {
                return (500, Data(), [:])
            }
        }
    }

    func makeMonitor(_ srv: Server, now: Date) -> (PitlaneMonitor, FakeTransport) {
        let t = FakeTransport(handler: srv.answer)
        var s = AppSettings()
        s.server = server
        s.extraNames = ["dev-laptop"] // the fixtures' jobs are this token's
        let m = PitlaneMonitor(settings: s, transport: t)
        m.now = { now }
        m.readLocal = { [server] in LocalPitlane(agentServer: server, agentName: "studio-mac") }
        m.machinePoll = 3600
        return (m, t)
    }

    func event(_ seq: Int, _ type: String, at: Date, job: String? = nil, extra: String = "") -> [UInt8] {
        var fields = "\"seq\":\(seq),\"type\":\"\(type)\",\"at\":\"\(RFC3339.format(at))\",\"project\":\"demo\""
        if let j = job { fields += ",\"job_id\":\"\(j)\",\"machine\":\"studio-mac\"" }
        return Array("id: \(seq)\nevent: \(type)\ndata: {\(fields)\(extra)}\n\n".utf8)
    }

    func testFollowsTheServer() async throws {
        let srv = Server()
        let now = try XCTUnwrap(RFC3339.parse("2026-12-09T14:20:00Z"))
        let (m, t) = makeMonitor(srv, now: now)
        var notes = [PlannedNotification]()
        var retracted = [String]()
        var events = [Int64]()
        m.onNotify = { notes.append($0) }
        m.onRetract = { retracted += $0 }
        m.onEvent = { events.append($0.seq) }

        m.start(token: "pl_test")
        let s1 = try await t.openStream(1)
        await eventually("live") { m.state.connection == .live }

        // The lists are in, nothing notified for what was there before.
        XCTAssertEqual(m.state.jobs.count, 5)
        XCTAssertEqual(m.state.thisMachine?.name, "studio-mac")
        XCTAssertEqual(m.state.capabilities?.tokenName, "menubar")
        XCTAssertEqual(m.state.capabilities?.mayDecide, true)
        XCTAssertEqual(m.identity.names, ["menubar", "dev-laptop"])
        XCTAssertTrue(notes.isEmpty)
        let streamReq = try XCTUnwrap(t.requests.first { $0.url?.path == "/v1/events" })
        XCTAssertEqual(streamReq.value(forHTTPHeaderField: "Last-Event-ID"), "24") // after the newest event
        XCTAssertEqual(m.state.active(.mine, m.identity).map(\.state), [JobState.running, JobState.queued])

        // A job of mine failed: notified once.
        s1.yield(event(25, EventType.jobFinished, at: now, job: failedJob))
        await eventually("the failure notified") { notes.count == 1 }
        XCTAssertEqual(notes[0].kind, .jobFailed)
        XCTAssertEqual(notes[0].title, "Failed: demo unit")
        XCTAssertEqual(notes[0].url?.absoluteString, "\(server)/jobs/\(failedJob)")
        XCTAssertEqual(m.state.icon(.mine, m.identity).failed, true)
        m.markFailuresSeen()
        XCTAssertEqual(m.state.icon(.mine, m.identity).failed, false)

        // An old event (replayed after sleep) updates the state but notifies nobody.
        s1.yield(event(26, EventType.jobFinished, at: now.addingTimeInterval(-3600), job: "jold"))
        await eventually("the old event handled") { events.contains(26) }
        XCTAssertEqual(notes.count, 1)

        // An approval is requested: notified with its title (read from the list).
        srv.approvals = String(decoding: try fixture("approvals.json"), as: UTF8.self)
        s1.yield(event(27, EventType.approvalRequested, at: now))
        await eventually("the approval notified") { notes.count == 2 }
        XCTAssertEqual(notes[1].kind, .approvalRequested)
        XCTAssertEqual(notes[1].title, "coder wants to feat: login form")
        let a = try XCTUnwrap(m.state.pendingApprovals.first)
        XCTAssertEqual(m.state.icon(.mine, m.identity).badge, "1")

        // Requesting changes needs a comment.
        do {
            try await m.decide(approvalID: a.id, approve: false, comment: " ")
            XCTFail("requesting changes without a comment went through")
        } catch let e as APIError {
            XCTAssertEqual(e.status, 400)
        }

        // Approving goes through the web session: its cookie and CSRF token, never the token.
        try await m.decide(approvalID: a.id, approve: true)
        let d = try XCTUnwrap(srv.decided)
        XCTAssertEqual(d.url?.path, "/v1/projects/demo/approvals/pr:7/decide")
        XCTAssertEqual(d.value(forHTTPHeaderField: "Cookie"), "pitlane_session=s3cret")
        XCTAssertEqual(d.value(forHTTPHeaderField: "X-Pitlane-CSRF"), try decodeFixture(SessionInfo.self, "session.json").csrf)
        XCTAssertNil(d.value(forHTTPHeaderField: "Authorization"))
        let body = try XCTUnwrap(JSONSerialization.jsonObject(with: try XCTUnwrap(d.httpBody)) as? [String: Any])
        XCTAssertEqual(body["decision"] as? String, "approved")
        XCTAssertEqual(body["request"] as? Int, 1)
        XCTAssertTrue(m.state.pendingApprovals.isEmpty)
        XCTAssertEqual(retracted, [PlannedNotification.approvalID(for: a)])

        // The connection drops: the monitor goes offline, comes back and resumes after the last
        // event it saw.
        s1.finish(throwing: URLError(.networkConnectionLost))
        await eventually("offline") { if case .offline = m.state.connection { return true } else { return false } }
        _ = try await t.openStream(2)
        await eventually("live again") { m.state.connection == .live }
        let again = try XCTUnwrap(t.requests.last { $0.url?.path == "/v1/events" })
        XCTAssertEqual(again.value(forHTTPHeaderField: "Last-Event-ID"), "27")

        m.stop()
        XCTAssertEqual(m.state.connection, .signedOut)
        await eventually("the session ended") { t.requests.contains { $0.httpMethod == "DELETE" && $0.url?.path == "/v1/session" } }
    }

    func testReadTokenCannotAct() async throws {
        let srv = Server()
        srv.me = #"{"name":"viewer","scopes":["read"],"kind":"token"}"#
        srv.approvals = String(decoding: try fixture("approvals.json"), as: UTF8.self)
        let (m, t) = makeMonitor(srv, now: Date())
        m.start(token: "pl_view")
        _ = try await t.openStream(1)
        await eventually("live") { m.state.connection == .live }
        // A read token opens no web session at all.
        XCTAssertFalse(t.requests.contains { $0.url?.path == "/v1/session" })
        XCTAssertEqual(m.state.capabilities?.canDecide, false)
        let a = try XCTUnwrap(m.state.pendingApprovals.first)
        do {
            try await m.decide(approvalID: a.id, approve: true)
            XCTFail("a read token decided")
        } catch let e as APIError {
            XCTAssertEqual(e.status, 403)
            XCTAssertTrue(e.message.contains("operate"))
        }
        do {
            try await m.setThisMachinePaused(true)
            XCTFail("a read token paused a machine")
        } catch let e as APIError {
            XCTAssertEqual(e.status, 403)
        }
        XCTAssertNil(srv.decided)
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
}
