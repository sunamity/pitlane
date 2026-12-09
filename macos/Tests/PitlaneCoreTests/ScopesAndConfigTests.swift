import XCTest
@testable import PitlaneCore

final class ScopesTests: XCTestCase {
    func testScopeOrder() {
        XCTAssertTrue(Scope.allows(["operate"], .read))
        XCTAssertTrue(Scope.allows(["operate"], .submit))
        XCTAssertFalse(Scope.allows(["submit"], .operate))
        XCTAssertTrue(Scope.allows(["read", "admin"], .operate))
        XCTAssertFalse(Scope.allows(["machine"], .read)) // not a person scope
        XCTAssertFalse(Scope.allows([], .read))
        XCTAssertEqual(Scope.highest(["read", "operate", "submit"]), .operate)
        XCTAssertNil(Scope.highest(["machine"]))
    }

    func testCapabilities() {
        let mine = job("a", JobState.running, by: "menubar")
        let theirs = job("b", JobState.running, by: "ci")

        let read = Capabilities(scopes: ["read"], tokenName: "menubar")
        XCTAssertTrue(read.canRead)
        XCTAssertFalse(read.canDecide)
        XCTAssertFalse(read.canOperateMachines)
        XCTAssertFalse(read.canCancel(mine))
        XCTAssertEqual(read.decideBlocked, "Approving needs a token with the operate scope; this token has read.")
        XCTAssertNotNil(read.machinesBlocked)
        XCTAssertTrue(read.cancelBlocked(mine)?.contains("submit scope") == true)

        let submit = Capabilities(scopes: ["submit"], tokenName: "MenuBar")
        XCTAssertTrue(submit.canCancel(mine)) // names compare without case
        XCTAssertFalse(submit.canCancel(theirs))
        XCTAssertEqual(submit.cancelBlocked(theirs), "This token may cancel only its own jobs; cancelling others' needs the operate scope.")
        XCTAssertNil(submit.cancelBlocked(mine))

        var operate = Capabilities(scopes: ["operate"], tokenName: "menubar")
        XCTAssertTrue(operate.canDecide) // not known yet: allowed, the server decides
        XCTAssertTrue(operate.canCancel(theirs))
        XCTAssertNil(operate.machinesBlocked)
        XCTAssertNil(operate.decideBlocked)
        operate.mayDecide = false
        operate.decideHint = "sign in at https://pitlane.example.ts.net"
        XCTAssertFalse(operate.canDecide)
        XCTAssertEqual(operate.decideBlocked,
                       "This server lets only a person signed in to its web UI decide approvals: sign in at https://pitlane.example.ts.net")
        XCTAssertEqual(Capabilities.describe([]), "no scope")
    }
}

final class LocalConfigTests: XCTestCase {
    func testFlatYAML() {
        let y = FlatYAML.parse("""
        # written by pitlane login
        server: http://pitlane.example.ts.net:7420/
        token: "pl_abc\\"def"
        name: 'it''s-mac'
        labels:
          - macos
        nested:
          key: skipped
        plain: value # a comment
        empty:
        """)
        XCTAssertEqual(y["server"], "http://pitlane.example.ts.net:7420/")
        XCTAssertEqual(y["token"], "pl_abc\"def")
        XCTAssertEqual(y["name"], "it's-mac")
        XCTAssertEqual(y["plain"], "value")
        XCTAssertNil(y["key"])
        XCTAssertNil(y["labels"])
        XCTAssertNil(y["empty"])
    }

    func testNormalizeAndSameServer() {
        XCTAssertEqual(normalizeServer(" pitlane.example.ts.net:7420/ "), "http://pitlane.example.ts.net:7420")
        XCTAssertEqual(normalizeServer("https://x.example/"), "https://x.example")
        XCTAssertEqual(normalizeServer(""), "")
        XCTAssertTrue(sameServer("pitlane.example.ts.net:7420", "http://PITLANE.example.ts.net:7420/"))
        XCTAssertFalse(sameServer("pitlane.example.ts.net:7420", "pitlane.example.ts.net:7421"))
        XCTAssertTrue(sameServer("https://x.example", "https://x.example:443"))
        XCTAssertFalse(sameServer("https://x.example", "https://y.example"))
    }

    func testReadsTheCLIFiles() throws {
        let home = FileManager.default.temporaryDirectory.appendingPathComponent("pitlane-home-\(UUID().uuidString)")
        defer { try? FileManager.default.removeItem(at: home) }
        XCTAssertEqual(LocalPitlane.read(home: home), LocalPitlane())

        let dir = LocalPitlane.configDir(home: home)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        try "server: pitlane.example.ts.net:7420\ntoken: pl_login\n".write(to: dir.appendingPathComponent("config.yaml"), atomically: true, encoding: .utf8)
        try "server: http://pitlane.example.ts.net:7420\nname: studio-mac\ntoken: pl_machine\n".write(to: dir.appendingPathComponent("agent.yaml"), atomically: true, encoding: .utf8)
        let l = LocalPitlane.read(home: home)
        XCTAssertEqual(l.loginServer, "http://pitlane.example.ts.net:7420")
        XCTAssertEqual(l.loginToken, "pl_login")
        XCTAssertEqual(l.agentName, "studio-mac")
        XCTAssertEqual(l.machineName(on: "http://pitlane.example.ts.net:7420/"), "studio-mac")
        XCTAssertNil(l.machineName(on: "http://other.example.ts.net:7420"))
        XCTAssertEqual(l.loginToken(for: "pitlane.example.ts.net:7420"), "pl_login")
        XCTAssertNil(l.loginToken(for: "http://other.example.ts.net:7420"))
    }
}

final class FormatAndLinksTests: XCTestCase {
    func testFormat() {
        XCTAssertEqual(Format.duration(0), "0s")
        XCTAssertEqual(Format.duration(42.9), "42s")
        XCTAssertEqual(Format.duration(180), "3m")
        XCTAssertEqual(Format.duration(3900), "1h 05m")
        XCTAssertEqual(Format.duration(2 * 86400 + 3 * 3600 + 59), "2d 3h")
        XCTAssertEqual(Format.duration(-5), "0s")
        XCTAssertEqual(Format.ago(t0, now: t0.addingTimeInterval(10)), "just now")
        XCTAssertEqual(Format.ago(t0, now: t0.addingTimeInterval(120)), "2m ago")
        XCTAssertEqual(Format.ago(t0, now: t0.addingTimeInterval(3 * 3600 + 10)), "3h ago")
        XCTAssertEqual(Format.ago(t0, now: t0.addingTimeInterval(5 * 86400)), "5d ago")
        XCTAssertEqual(Format.budget(Budget(cpus: 1.5, memory: "512MiB")), "1.5 cpu / 512 MiB")
        XCTAssertEqual(Format.memory("8GiB"), "8 GiB")
        XCTAssertEqual(Format.memory("GiB"), "GiB")
    }

    func testWebLinks() throws {
        let l = try XCTUnwrap(WebLinks(server: "pitlane.example.ts.net:7420/"))
        XCTAssertEqual(l.home.absoluteString, "http://pitlane.example.ts.net:7420/")
        XCTAssertEqual(l.job("j 1").absoluteString, "http://pitlane.example.ts.net:7420/jobs/j%201")
        XCTAssertEqual(l.approvals().absoluteString, "http://pitlane.example.ts.net:7420/approvals")
        XCTAssertEqual(l.work(project: "a&b").absoluteString, "http://pitlane.example.ts.net:7420/work?project=a%26b")
        let tunnel = try XCTUnwrap(WebLinks(server: "pitlane.example.ts.net:7420", override: "https://pitlane.example.ts.net/"))
        XCTAssertEqual(tunnel.machines.absoluteString, "https://pitlane.example.ts.net/machines")
        let blankOverride = try XCTUnwrap(WebLinks(server: "pitlane.example.ts.net:7420", override: "  "))
        XCTAssertEqual(blankOverride.base.absoluteString, "http://pitlane.example.ts.net:7420")
        XCTAssertNil(WebLinks(server: ""))
    }

    func testClientRequests() async throws {
        let c = PitlaneClient(server: "pitlane.example.ts.net:7420/", token: " pl_secret\n")
        let server = await c.server
        XCTAssertEqual(server, "http://pitlane.example.ts.net:7420")
        let req = try c.eventsRequest(since: 42)
        XCTAssertEqual(req.url?.path, "/v1/events")
        XCTAssertEqual(req.value(forHTTPHeaderField: "Last-Event-ID"), "42")
        XCTAssertEqual(req.value(forHTTPHeaderField: "Accept"), "text/event-stream")
        XCTAssertEqual(req.value(forHTTPHeaderField: "Authorization"), "Bearer pl_secret")
        XCTAssertEqual(req.value(forHTTPHeaderField: "User-Agent"), "PitlaneMenuBar")
        let q = try XCTUnwrap(URLComponents(url: try XCTUnwrap(req.url), resolvingAgainstBaseURL: false)?.queryItems)
        XCTAssertEqual(q.first { $0.name == "since" }?.value, "42")
        XCTAssertEqual(q.first { $0.name == "types" }?.value, EventType.followed.joined(separator: ","))
        XCTAssertEqual(PitlaneClient.segment("branch:feat/x"), "branch:feat%2Fx")
        XCTAssertEqual(PitlaneClient.segment("pr:7"), "pr:7")
        XCTAssertEqual(PitlaneClient.segment("a b%"), "a%20b%25")
    }

    func testSessionCookie() throws {
        let url = try XCTUnwrap(URL(string: "https://pitlane.example.ts.net/v1/session"))
        XCTAssertEqual(SessionCookie.from(headers: ["Set-Cookie": "__Host-pitlane_session=abc; Path=/; Secure; HttpOnly; SameSite=Lax"], url: url),
                       "__Host-pitlane_session=abc")
        let plain = try XCTUnwrap(URL(string: "http://pitlane.example.ts.net:7420/v1/session"))
        XCTAssertEqual(SessionCookie.from(headers: ["Set-Cookie": "pitlane_session=xyz; Path=/; HttpOnly"], url: plain), "pitlane_session=xyz")
        XCTAssertNil(SessionCookie.from(headers: ["Set-Cookie": "other=1; Path=/"], url: plain))
        XCTAssertNil(SessionCookie.from(headers: [:], url: plain))
    }
}
