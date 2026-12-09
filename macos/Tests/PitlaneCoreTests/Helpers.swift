import Foundation
import XCTest
@testable import PitlaneCore

/// A fixture: a real answer of the server, written by internal/server/macos_test.go
/// (PITLANE_UPDATE_MACOS_FIXTURES=1 go test ./internal/server -run TestMacOSFixtures).
func fixture(_ name: String) throws -> Data {
    let parts = name.split(separator: ".", maxSplits: 1).map(String.init)
    guard let url = Bundle.module.url(forResource: parts[0], withExtension: parts.count > 1 ? parts[1] : nil, subdirectory: "Fixtures") else {
        throw NSError(domain: "fixture", code: 1, userInfo: [NSLocalizedDescriptionKey: "no fixture \(name)"])
    }
    return try Data(contentsOf: url)
}

func decodeFixture<T: Decodable>(_ type: T.Type, _ name: String) throws -> T {
    try PitlaneJSON.decoder().decode(T.self, from: try fixture(name))
}

let t0 = Date(timeIntervalSince1970: 1_800_000_000)

func job(_ id: String, _ state: String, by: String = "dev", finished: TimeInterval? = nil, started: TimeInterval? = nil,
         created: TimeInterval = 0, project: String = "web", scope: String = "unit", branch: String? = "main", exit: Int? = nil) -> Job {
    Job(id: id, seq: Int64(created), project: project, scope: scope, commit: "0123456789abcdef", branch: branch, state: state, exitCode: exit,
        submittedBy: by, createdAt: t0.addingTimeInterval(created),
        startedAt: started.map { t0.addingTimeInterval($0) }, finishedAt: finished.map { t0.addingTimeInterval($0) })
}

func approval(_ id: String, title: String = "Dark mode", agent: String? = "coder", request: Int = 1, round: Int = 1, at: TimeInterval = 0) -> Approval {
    Approval(id: id, project: "web", subject: "pr:7", title: title, agent: agent.map { WorkAgent(agent: $0) }, state: ApprovalState.pending,
             round: round, request: request, requestedBy: "agent-token", requestedAt: t0.addingTimeInterval(at), headSha: "abc", updatedAt: t0.addingTimeInterval(at))
}

/// A scripted transport: answers requests from a handler, and hands out event streams the test
/// writes into.
final class FakeTransport: HTTPTransport, @unchecked Sendable {
    private let lock = NSLock()
    private var _requests = [URLRequest]()
    private var _handler: (URLRequest) -> (Int, Data, [String: String])
    private var streams = [AsyncThrowingStream<[UInt8], Error>.Continuation]()

    init(handler: @escaping (URLRequest) -> (Int, Data, [String: String])) {
        _handler = handler
    }

    var handler: (URLRequest) -> (Int, Data, [String: String]) {
        get { lock.lock(); defer { lock.unlock() }; return _handler }
        set { lock.lock(); _handler = newValue; lock.unlock() }
    }

    var requests: [URLRequest] {
        lock.lock()
        defer { lock.unlock() }
        return _requests
    }

    var streamCount: Int {
        lock.lock()
        defer { lock.unlock() }
        return streams.count
    }

    func data(for request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        lock.lock()
        _requests.append(request)
        let h = _handler
        lock.unlock()
        let (status, body, headers) = h(request)
        return (body, HTTPURLResponse(url: request.url!, statusCode: status, httpVersion: "HTTP/1.1", headerFields: headers)!)
    }

    func stream(for request: URLRequest) async throws -> (AsyncThrowingStream<[UInt8], Error>, HTTPURLResponse) {
        var cont: AsyncThrowingStream<[UInt8], Error>.Continuation!
        let s = AsyncThrowingStream<[UInt8], Error> { cont = $0 }
        lock.lock()
        _requests.append(request)
        streams.append(cont)
        lock.unlock()
        return (s, HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: "HTTP/1.1", headerFields: ["Content-Type": "text/event-stream"])!)
    }

    /// Waits (up to 10 s) until the n-th event stream (from 1) is open, and returns it.
    func openStream(_ n: Int) async throws -> AsyncThrowingStream<[UInt8], Error>.Continuation {
        for _ in 0..<1000 {
            lock.lock()
            if streams.count >= n {
                let s = streams[n - 1]
                lock.unlock()
                return s
            }
            lock.unlock()
            try await Task.sleep(nanoseconds: 10_000_000)
        }
        throw NSError(domain: "FakeTransport", code: 1, userInfo: [NSLocalizedDescriptionKey: "stream \(n) never opened"])
    }
}

func json(_ v: Any) -> Data { try! JSONSerialization.data(withJSONObject: v) }

/// Waits (up to 5 s) until cond holds, checking on the main actor.
@MainActor
func eventually(_ what: String, _ cond: () -> Bool) async {
    for _ in 0..<500 {
        if cond() { return }
        try? await Task.sleep(nanoseconds: 10_000_000)
    }
    XCTFail("timed out waiting for \(what)")
}
