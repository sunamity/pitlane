import XCTest
@testable import PitlaneCore

/// Pins computed by openssl and by the Go side (internal/tlspin) for the same certificates.
final class ServerPinTests: XCTestCase {
    let ecDER = "MIIBeDCCAR+gAwIBAgIUYc7xZ9qrdlHkvhoEQ4fAGTZwoOUwCgYIKoZIzj0EAwIwEjEQMA4GA1UEAwwHcGl0bGFuZTAeFw0yNjEyMTcyMDQ5NDZaFw0zNjEyMTQyMDQ5NDZaMBIxEDAOBgNVBAMMB3BpdGxhbmUwWTATBgcqhkjOPQIBBggqhkjOPQMBBwNCAATOuPOgV55y6psxJwAW1BBGtab9yVeGZ2nTAumA0/HJnv5/vBhIRGMgIyGIhHmjMv0Gzkpl+UlgYEI9Tw8Lxt5+o1MwUTAdBgNVHQ4EFgQUDDuLyUJRbmdNbNl/4+oGGGgbMQ8wHwYDVR0jBBgwFoAUDDuLyUJRbmdNbNl/4+oGGGgbMQ8wDwYDVR0TAQH/BAUwAwEB/zAKBggqhkjOPQQDAgNHADBEAiAgsDyc4WnYZ2EWvVke7pPf8vUZuS4BroKNivMogotFoAIgBr8JZhSUhtvb9p2BKOQlFDmkLLjk3UReUHhhnnXne70="
    let rsaDER = "MIIDBTCCAe2gAwIBAgIUGy73A3vFI7fpilNyc3oDT3IYBngwDQYJKoZIhvcNAQELBQAwEjEQMA4GA1UEAwwHcGl0bGFuZTAeFw0yNjEyMTcyMDQ5NDZaFw0zNjEyMTQyMDQ5NDZaMBIxEDAOBgNVBAMMB3BpdGxhbmUwggEiMA0GCSqGSIb3DQEBAQUAA4IBDwAwggEKAoIBAQDhIJWIKwhAruAn3UecHySp+b0osI+bj3X88TZ/Oh+jwMLxa53C7fdD/XOxA3vGOQfe9eQPmaFvyU9B+nBdHb3rb/vIkwj1R2Has7FSdXECJHugSM8afFsJsyrt91ezsVa7YgfcEzu8/awWJhTgbIrQ/VdEgC2TShv3l3TYu6z0bxubeSZv0Kut9/dTbKPKFQTousw2aBoIl1/jMge/zgfgNLCzAQBHstBrGJZNxghmkx+eI8UWxLD2ou1yCKew4KBCcG3cyKKD52AeSYDShbxPizVxF7TByDpzxonNBVvC49fjW5N9tyg8V4cSgZ8Al3VYUpl5dDFBVcC6kvWGf1vdAgMBAAGjUzBRMB0GA1UdDgQWBBQGMxz+zelyksdjjGsa11IFXnLvzDAfBgNVHSMEGDAWgBQGMxz+zelyksdjjGsa11IFXnLvzDAPBgNVHRMBAf8EBTADAQH/MA0GCSqGSIb3DQEBCwUAA4IBAQBayHQ3aRAeJPifiz3VNB8TSwti56HVsQG6S95yp5kIWCG9nlrD4IQ3mQjG8ZcfL98KLNGtoix8NRyeNIpyrlayJCgnRE7ybZj+WSswaYpzXpZs0l6dZRbrT03osEYTkL9nQ6SC2+w2fCopmU1dnfligm21BQiJ4F/CEnae2a3eD46PO/8WUPVBl17cVQCLcAVeqICahmGP1PXMvM69kIrJfM8QQ3d7NCWC9NfyAf+RyuLk0uq2NyXCXiwMQdSCB+wH2ryMCpA37FwA7ij1x71x8yJYuTm591r8pi/oWlXu9o52L8ZXbPkO7Dltwh3k6r4KRXVvBqMiqVI7Uu1maRqd"

    func testPinOfCertificate() {
        XCTAssertEqual(ServerPin.of(certificateDER: Data(base64Encoded: ecDER)!), "sha256//2r7faEL8VwV1wlaJ4rWViDMSELusm97y8gLcS9ipkk8=")
        XCTAssertEqual(ServerPin.of(certificateDER: Data(base64Encoded: rsaDER)!), "sha256//KTSKc6yHIz0uB8KRFLFuPapFHPoG8aCWgc+lnAGBdYI=")
        XCTAssertNil(ServerPin.of(certificateDER: Data([0x30, 0x03, 0x02, 0x01, 0x01])))
        XCTAssertNil(ServerPin.of(certificateDER: Data()))
        // Cut short anywhere: nil, never a crash.
        let der = Data(base64Encoded: ecDER)!
        for n in stride(from: 0, to: der.count, by: 7) {
            _ = ServerPin.of(certificateDER: der.prefix(n))
        }
    }

    func testPinLookup() {
        let l = LocalPitlane(loginServer: "https://pitlane.example.com", loginToken: "t", agentServer: "https://203.0.113.7:8443", agentName: "mac",
                             loginPin: "sha256//login", agentPin: "sha256//agent")
        XCTAssertEqual(l.pin(host: "pitlane.example.com", port: 443), "sha256//login")
        XCTAssertEqual(l.pin(host: "203.0.113.7", port: 8443), "sha256//agent")
        XCTAssertNil(l.pin(host: "203.0.113.7", port: 443))
        XCTAssertNil(l.pin(host: "other.example.com", port: 443))
        // A pin of a plain http server is never used.
        let plain = LocalPitlane(agentServer: "http://pitlane.example.ts.net:7420", agentPin: "sha256//x")
        XCTAssertNil(plain.pin(host: "pitlane.example.ts.net", port: 7420))
    }

    func testReadsServerPin() throws {
        let home = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let dir = LocalPitlane.configDir(home: home)
        try FileManager.default.createDirectory(at: dir, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: home) }
        try "server: https://203.0.113.7\nserver_pin: sha256//2r7faEL8VwV1wlaJ4rWViDMSELusm97y8gLcS9ipkk8=\nname: mac\ntoken: x\n"
            .write(to: dir.appendingPathComponent("agent.yaml"), atomically: true, encoding: .utf8)
        let l = LocalPitlane.read(home: home)
        XCTAssertEqual(l.pin(host: "203.0.113.7", port: 443), "sha256//2r7faEL8VwV1wlaJ4rWViDMSELusm97y8gLcS9ipkk8=")
    }
}
