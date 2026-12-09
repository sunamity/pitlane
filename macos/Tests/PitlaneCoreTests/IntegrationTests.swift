import XCTest
@testable import PitlaneCore

/// Against a real `pitlane serve` that macos/integration/run.sh starts and seeds: the app's
/// operate token (PITLANE_IT_TOKEN), an agent's submit token (PITLANE_IT_AGENT_TOKEN) and a job
/// queued by the token dev-laptop (PITLANE_IT_JOB). Skipped without them.
@MainActor
final class IntegrationTests: XCTestCase {
    func testAgainstARealServer() async throws {
        let env = ProcessInfo.processInfo.environment
        guard let server = env["PITLANE_IT_SERVER"], let token = env["PITLANE_IT_TOKEN"],
              let agentToken = env["PITLANE_IT_AGENT_TOKEN"], let jobID = env["PITLANE_IT_JOB"] else {
            throw XCTSkip("run macos/integration/run.sh for this test")
        }
        var settings = AppSettings()
        settings.server = server
        settings.extraNames = ["dev-laptop"]
        let m = PitlaneMonitor(settings: settings)
        m.readLocal = { LocalPitlane() }
        var notes = [PlannedNotification]()
        var types = [String]()
        m.onNotify = { notes.append($0) }
        m.onEvent = { types.append($0.type) }
        m.start(token: token)
        defer { m.stop() }

        // Signed in, the lists read: the queued job is there, the token may decide.
        await eventually("live") { m.state.connection == .live }
        XCTAssertEqual(m.state.capabilities?.tokenName, "menubar")
        XCTAssertEqual(m.state.capabilities?.scopes, ["operate"])
        XCTAssertEqual(m.state.capabilities?.mayDecide, true)
        XCTAssertEqual(m.state.active(.mine, m.identity).map(\.id), [jobID])
        XCTAssertEqual(m.state.jobs[jobID]?.ref, "feature/login")

        // The agent asks for approval: the stream delivers it, the app notifies with its title.
        var req = URLRequest(url: URL(string: server + "/v1/projects/demo/approvals/branch:feature%2Flogin/request")!)
        req.httpMethod = "POST"
        req.setValue("Bearer " + agentToken, forHTTPHeaderField: "Authorization")
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        req.httpBody = json(["summary": "The login form, light and dark.", "title": "Login form",
                             "head_sha": "0123456789abcdef0123456789abcdef01234567", "labels": ["agent": "coder"]])
        let (_, resp) = try await URLSession.shared.data(for: req)
        XCTAssertTrue((200..<300).contains((resp as? HTTPURLResponse)?.statusCode ?? 0))
        await eventually("the approval notified") { notes.contains { $0.kind == .approvalRequested } }
        let note = try XCTUnwrap(notes.first { $0.kind == .approvalRequested })
        XCTAssertEqual(note.title, "coder wants to Login form")
        XCTAssertEqual(note.url?.absoluteString, server + "/approvals?project=demo")
        XCTAssertEqual(m.state.icon(.mine, m.identity).badge, "1")

        // Approve it from the app (a web session opened with the app's token).
        let approvalID = try XCTUnwrap(note.approvalID)
        try await m.decide(approvalID: approvalID, approve: true)
        XCTAssertTrue(m.state.pendingApprovals.isEmpty)
        let client = PitlaneClient(server: server, token: token)
        let decided = try await client.approvals(state: "decided")
        let d = try XCTUnwrap(decided.first { $0.id == approvalID })
        XCTAssertEqual(d.state, ApprovalState.approved)
        XCTAssertEqual(d.decision?.by, "menubar")

        // Cancel the queued job: the stream says it finished, cancelled.
        try await m.cancel(jobID: jobID)
        await eventually("the job cancelled") { m.state.jobs[jobID]?.state == JobState.cancelled }
        await eventually("job.finished on the stream") { types.contains(EventType.jobFinished) }
        XCTAssertTrue(m.state.active(.mine, m.identity).isEmpty)
        XCTAssertEqual(m.state.recent(.mine, m.identity).first?.id, jobID)
        // A cancellation is someone's choice: no notification.
        XCTAssertFalse(notes.contains { $0.kind == .jobFailed })
        XCTAssertTrue(types.contains(EventType.approvalRequested))
        XCTAssertTrue(types.contains(EventType.approvalDecided))
    }
}
