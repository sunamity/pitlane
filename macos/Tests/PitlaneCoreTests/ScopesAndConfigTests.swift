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
        XCTAssertFalse(read.canOperateMachines)
        XCTAssertFalse(read.canCancel(mine))
        XCTAssertEqual(read.machinesBlocked, "Pausing a machine needs the operate scope; this token has read.")
        XCTAssertEqual(read.cancelBlocked(mine), "Cancelling needs the operate scope; this token has read.")

        let submit = Capabilities(scopes: ["submit"], tokenName: "MenuBar")
        XCTAssertTrue(submit.canCancel(mine)) // its own: names compare without case
        XCTAssertFalse(submit.canCancel(theirs))
        XCTAssertNotNil(submit.cancelBlocked(theirs))

        let operate = Capabilities(scopes: ["operate"], tokenName: "menubar")
        XCTAssertTrue(operate.canCancel(theirs))
        XCTAssertNil(operate.machinesBlocked)
        XCTAssertNil(operate.cancelBlocked(theirs))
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
        let g: Int64 = 1_073_741_824
        XCTAssertEqual(Format.gib(43 * g / 10), "4.3")
        XCTAssertEqual(Format.gib(4 * g), "4")
        XCTAssertEqual(Format.gib(0), "0")
        XCTAssertEqual(Format.gib(996 * g / 100), "10")
        XCTAssertEqual(Format.gib(926 * g + g / 3), "926")
        XCTAssertEqual(Format.disks(HostStats(diskTotal: 480 * g, diskFree: 212 * g), state: nil), "disk 212 GiB free")
        XCTAssertEqual(Format.disks(HostStats(diskFree: 25 * g, hostDiskFree: 300 * g), state: DiskState.low), "disk low: 25 GiB free · Mac 300 GiB free")
        XCTAssertEqual(Format.disks(HostStats(hostDiskFree: 300 * g), state: nil), "Mac 300 GiB free")
        XCTAssertEqual(Format.disks(HostStats(diskFree: 12 * g, hostDiskFree: 12 * g, hostDiskName: "Windows"), state: nil),
                       "disk 12 GiB free · Windows 12 GiB free")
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

    /// The app opens only http and https pages: a web UI address of another scheme is refused,
    /// with a message for Settings and the sign-in.
    func testOnlyWebAddresses() throws {
        for bad in ["javascript:alert(1)", "file:///etc/passwd", "pitlane-evil://open", "mailto:someone@example.com",
                    "ftp://pitlane.example.com/", "https://", "http:///path", "data:text/html,hi"] {
            XCTAssertNil(WebLinks.address(bad), bad)
            XCTAssertNil(WebLinks(server: "pitlane.example.ts.net:7420", override: bad), bad)
            XCTAssertNil(WebLinks(server: bad), bad)
            let why = try XCTUnwrap(WebLinks.problem(webURL: bad), bad)
            XCTAssertTrue(why.contains("http or https"), why)
            if let u = URL(string: bad) { XCTAssertFalse(WebLinks.isWebURL(u), bad) }
        }
        for good in ["https://pitlane.example.com/ui/", "pitlane.example.ts.net:7420", "http://100.64.0.1:7420", "localhost:7420", "[::1]:7420"] {
            XCTAssertNotNil(WebLinks.address(good), good)
            XCTAssertNil(WebLinks.problem(webURL: good), good)
        }
        XCTAssertNil(WebLinks.problem(webURL: "  ")) // empty: the server's own address
        XCTAssertTrue(WebLinks.isWebURL(URL(string: "HTTPS://pitlane.example.com/approvals")!))
        XCTAssertFalse(WebLinks.isWebURL(URL(string: "javascript:alert(1)")!))
        XCTAssertFalse(WebLinks.isWebURL(URL(string: "file:///tmp/x.html")!))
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

    func testApprovalLink() throws {
        let a = try XCTUnwrap(try decodeFixture([Approval].self, "approvals.json").first)
        let plain = try XCTUnwrap(WebLinks(server: "pitlane.example.ts.net:7420"))
        XCTAssertEqual(plain.approval(a).absoluteString, "http://pitlane.example.ts.net:7420/approvals?project=demo#approval-\(a.id)")
        // The web UI address of the settings (a tunnel's https address) wins over the server's.
        let tunnel = try XCTUnwrap(WebLinks(server: "pitlane.example.ts.net:7420", override: "https://pitlane.example.com/ui/"))
        XCTAssertEqual(tunnel.approval(a).absoluteString, "https://pitlane.example.com/ui/approvals?project=demo#approval-\(a.id)")
        var odd = a
        odd.project = "web app"
        XCTAssertEqual(plain.approval(odd).absoluteString, "http://pitlane.example.ts.net:7420/approvals?project=web%20app#approval-\(a.id)")
    }

    func testAppTransport() {
        // Allowed by the app's Info.plist (ts.net exception, NSAllowsLocalNetworking) or https.
        for ok in ["http://pitlane.example.ts.net:7420", "pitlane.example.ts.net", "http://PITLANE.EXAMPLE.TS.NET.", "https://pitlane.example.com",
                   "http://127.0.0.1:7420", "http://100.101.102.103:7420", "http://[fd7a:115c:a1e0::1]:7420", "http://localhost:7420",
                   "http://pitlane:7420", "http://studio.local:7420", ""] {
            XCTAssertNil(AppTransport.blockedReason(server: ok), ok)
        }
        for blocked in ["http://pitlane.example.com:7420", "pitlane.example.com", "http://ts.net.example.com", "http://example-ts.net",
                        "http://999.1.1.1:7420"] {
            XCTAssertNotNil(AppTransport.blockedReason(server: blocked), blocked)
        }
        XCTAssertEqual(AppTransport.blockedReason(server: "http://pitlane.example.com:7420"),
                       "macOS blocks plain http to pitlane.example.com (App Transport Security): use https, or the server's *.ts.net name.")
    }

    /// The bundle's Info.plist (macos/Info.plist, which build-app.sh fills in) lets plain http
    /// through where AppTransport says it does.
    func testInfoPlist() throws {
        let url = URL(fileURLWithPath: #filePath).deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()
            .appendingPathComponent("Info.plist")
        let text = try String(contentsOf: url, encoding: .utf8)
            .replacingOccurrences(of: "@VERSION@", with: "v1.2.3").replacingOccurrences(of: "@SHORT_VERSION@", with: "1.2.3")
        let plist = try XCTUnwrap(PropertyListSerialization.propertyList(from: Data(text.utf8), format: nil) as? [String: Any])
        XCTAssertEqual(plist["CFBundleIdentifier"] as? String, "dev.pitlane.menubar")
        XCTAssertEqual(plist["LSUIElement"] as? Bool, true)
        XCTAssertEqual(plist["CFBundleShortVersionString"] as? String, "1.2.3")
        let ats = try XCTUnwrap(plist["NSAppTransportSecurity"] as? [String: Any])
        XCTAssertEqual(ats["NSAllowsLocalNetworking"] as? Bool, true)
        XCTAssertNil(ats["NSAllowsArbitraryLoads"])
        let domains = try XCTUnwrap(ats["NSExceptionDomains"] as? [String: Any])
        XCTAssertEqual(Array(domains.keys), [AppTransport.insecureDomain])
        let tsnet = try XCTUnwrap(domains[AppTransport.insecureDomain] as? [String: Any])
        XCTAssertEqual(tsnet["NSIncludesSubdomains"] as? Bool, true)
        XCTAssertEqual(tsnet["NSExceptionAllowsInsecureHTTPLoads"] as? Bool, true)
    }
}
