import Foundation

/// An error answer of the server (api.Error), or a transport failure in its words.
public struct APIError: Error, LocalizedError, Equatable, Sendable {
    public var status: Int
    public var code: String
    public var message: String
    public var next: String?

    public init(status: Int, code: String, message: String, next: String? = nil) {
        self.status = status
        self.code = code
        self.message = message
        self.next = next
    }

    public var errorDescription: String? {
        next.map { "\(message) (\($0))" } ?? message
    }

    public var isUnauthorized: Bool { status == 401 || code == "unauthorized" }

    static func from(status: Int, body: Data) -> APIError {
        if let e = try? PitlaneJSON.decoder().decode(APIErrorBody.self, from: body) {
            return APIError(status: status, code: e.code, message: e.message, next: e.next)
        }
        let text = String(decoding: body.prefix(300), as: UTF8.self).trimmingCharacters(in: .whitespacesAndNewlines)
        return APIError(status: status, code: "http_\(status)", message: text.isEmpty ? "HTTP \(status)" : text)
    }
}

/// How the client talks HTTP; tests may replace it.
public protocol HTTPTransport: Sendable {
    func data(for request: URLRequest) async throws -> (Data, HTTPURLResponse)
    /// Opens a streaming response; its body arrives in chunks.
    func stream(for request: URLRequest) async throws -> (AsyncThrowingStream<[UInt8], Error>, HTTPURLResponse)
}

/// URLSession without cookie storage or a cache: the client sends its token with each request.
public final class URLSessionTransport: HTTPTransport, @unchecked Sendable {
    let session: URLSession

    /// pinFor gives the pin of a server's TLS key (host, port), or nil for the system's checks;
    /// by default the pins `pitlane machine join --pin` and `pitlane login --pin` left on this Mac.
    public init(pinFor: @escaping @Sendable (_ host: String, _ port: Int) -> String? = { host, port in
        LocalPitlane.read().pin(host: host, port: port)
    }) {
        let c = URLSessionConfiguration.ephemeral
        c.httpCookieStorage = nil
        c.httpShouldSetCookies = false
        c.httpCookieAcceptPolicy = .never
        c.urlCache = nil
        c.requestCachePolicy = .reloadIgnoringLocalCacheData
        c.timeoutIntervalForResource = 7 * 24 * 3600 // the event stream stays open
        session = URLSession(configuration: c, delegate: PinningDelegate(pinFor: pinFor), delegateQueue: nil)
    }

    public func data(for request: URLRequest) async throws -> (Data, HTTPURLResponse) {
        let (data, resp) = try await session.data(for: request)
        guard let http = resp as? HTTPURLResponse else { throw APIError(status: 0, code: "not_http", message: "not an HTTP response") }
        return (data, http)
    }

    public func stream(for request: URLRequest) async throws -> (AsyncThrowingStream<[UInt8], Error>, HTTPURLResponse) {
        let (bytes, resp) = try await session.bytes(for: request)
        guard let http = resp as? HTTPURLResponse else { throw APIError(status: 0, code: "not_http", message: "not an HTTP response") }
        let stream = AsyncThrowingStream<[UInt8], Error> { cont in
            let task = Task {
                do {
                    var buf = [UInt8]()
                    buf.reserveCapacity(4096)
                    for try await b in bytes {
                        buf.append(b)
                        if b == 0x0A || buf.count >= 4096 {
                            cont.yield(buf)
                            buf.removeAll(keepingCapacity: true)
                        }
                    }
                    if !buf.isEmpty { cont.yield(buf) }
                    cont.finish()
                } catch {
                    cont.finish(throwing: error)
                }
            }
            cont.onTermination = { _ in task.cancel() }
        }
        return (stream, http)
    }
}

/// The Pitlane API, with a bearer token. The app opens no web session and decides no approval:
/// a person decides in the web UI, as themselves.
public actor PitlaneClient {
    public let server: String
    let token: String
    let transport: HTTPTransport

    /// The agent the app sends; the token, never.
    public static let userAgent = "PitlaneMenuBar"
    /// The reason recorded with a cancellation from the menu.
    public static let cancelReason = "cancelled from the Pitlane menu bar app"

    public init(server: String, token: String, transport: HTTPTransport = URLSessionTransport()) {
        self.server = normalizeServer(server)
        self.token = token.trimmingCharacters(in: .whitespacesAndNewlines)
        self.transport = transport
    }

    // ---- reads ----

    public func me() async throws -> Me { try await get("/v1/me") }

    public func jobs(states: [String] = [], limit: Int = 50) async throws -> [Job] {
        var q = [("limit", String(limit))]
        if !states.isEmpty { q.append(("state", states.joined(separator: ","))) }
        return try await get("/v1/jobs", query: q)
    }

    public func job(_ id: String) async throws -> Job { try await get("/v1/jobs/" + PitlaneClient.segment(id)) }

    public func machines() async throws -> [Machine] { try await get("/v1/machines") }

    public func approvals(state: String = ApprovalState.pending) async throws -> [Approval] {
        try await get("/v1/approvals", query: [("state", state)])
    }

    public func projects() async throws -> [Project] { try await get("/v1/projects") }

    public func work(project: String) async throws -> Work { try await get("/v1/work", query: [("project", project)]) }

    /// The newest event's seq (0 when there is none): the stream starts after it, so it does
    /// not replay the history.
    public func newestEventSeq() async throws -> Int64 {
        let evs: [Event] = try await get("/v1/events/list", query: [("newest", "true"), ("limit", "1")])
        return evs.first?.seq ?? 0
    }

    // ---- actions ----

    public func cancel(job id: String) async throws -> CancelResult {
        try await send("POST", "/v1/jobs/" + PitlaneClient.segment(id) + "/cancel", body: ["reason": PitlaneClient.cancelReason])
    }

    public func pause(machine name: String) async throws -> Machine {
        try await send("POST", "/v1/machines/" + PitlaneClient.segment(name) + "/pause", body: Optional<[String: String]>.none)
    }

    public func resume(machine name: String) async throws -> Machine {
        try await send("POST", "/v1/machines/" + PitlaneClient.segment(name) + "/resume", body: Optional<[String: String]>.none)
    }

    // ---- the event stream ----

    /// GET /v1/events from after `since`, the followed types only. The request times out when
    /// nothing arrives for 45 s: the server pings every 15 s, so a silent stream is a dead one.
    public nonisolated func eventsRequest(since: Int64, types: [String] = EventType.followed) throws -> URLRequest {
        var req = try request("GET", "/v1/events", query: [("since", String(since)), ("types", types.joined(separator: ","))])
        req.setValue("text/event-stream", forHTTPHeaderField: "Accept")
        req.setValue(String(since), forHTTPHeaderField: "Last-Event-ID")
        req.timeoutInterval = 45
        return req
    }

    // ---- plumbing ----

    /// A path segment, escaped: a branch subject's slash stays inside its segment.
    public static func segment(_ s: String) -> String {
        s.addingPercentEncoding(withAllowedCharacters: CharacterSet.urlPathAllowed.subtracting(CharacterSet(charactersIn: "/;?#%"))) ?? s
    }

    nonisolated func request(_ method: String, _ path: String, query: [(String, String)] = [], auth: Bool = true) throws -> URLRequest {
        guard var c = URLComponents(string: server + path), c.host != nil else {
            throw APIError(status: 0, code: "bad_server", message: "the server address \(server) is not a URL")
        }
        if !query.isEmpty {
            c.percentEncodedQuery = query.map { k, v in
                let allowed = CharacterSet.urlQueryAllowed.subtracting(CharacterSet(charactersIn: "&=+;"))
                return k + "=" + (v.addingPercentEncoding(withAllowedCharacters: allowed) ?? v)
            }.joined(separator: "&")
        }
        guard let url = c.url else { throw APIError(status: 0, code: "bad_server", message: "bad URL \(server + path)") }
        var req = URLRequest(url: url, cachePolicy: .reloadIgnoringLocalCacheData, timeoutInterval: 30)
        req.httpMethod = method
        req.setValue(PitlaneClient.userAgent, forHTTPHeaderField: "User-Agent")
        req.setValue("application/json", forHTTPHeaderField: "Accept")
        if auth { req.setValue("Bearer " + token, forHTTPHeaderField: "Authorization") }
        return req
    }

    private func get<T: Decodable>(_ path: String, query: [(String, String)] = []) async throws -> T {
        let req = try request("GET", path, query: query)
        let (data, resp) = try await transport.data(for: req)
        return try PitlaneClient.decode(data, resp)
    }

    private func send<T: Decodable, B: Encodable>(_ method: String, _ path: String, body: B?) async throws -> T {
        var req = try request(method, path)
        if let b = body {
            req.httpBody = try PitlaneJSON.encoder().encode(b)
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        }
        let (data, resp) = try await transport.data(for: req)
        return try PitlaneClient.decode(data, resp)
    }

    static func decode<T: Decodable>(_ data: Data, _ resp: HTTPURLResponse) throws -> T {
        guard (200..<300).contains(resp.statusCode) else { throw APIError.from(status: resp.statusCode, body: data) }
        do {
            return try PitlaneJSON.decoder().decode(T.self, from: data)
        } catch {
            throw APIError(status: resp.statusCode, code: "bad_response", message: "unexpected answer from the server: \(error)")
        }
    }
}
