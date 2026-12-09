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

/// URLSession without cookie storage or a cache: the client sends its token and, for people
/// operations, the web session cookie itself.
public final class URLSessionTransport: HTTPTransport, @unchecked Sendable {
    let session: URLSession

    public init() {
        let c = URLSessionConfiguration.ephemeral
        c.httpCookieStorage = nil
        c.httpShouldSetCookies = false
        c.httpCookieAcceptPolicy = .never
        c.urlCache = nil
        c.requestCachePolicy = .reloadIgnoringLocalCacheData
        c.timeoutIntervalForResource = 7 * 24 * 3600 // the event stream stays open
        session = URLSession(configuration: c)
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

/// The web session cookie of a session.create answer.
public enum SessionCookie {
    public static let names = ["__Host-pitlane_session", "pitlane_session"]

    /// "name=value" of the session cookie the headers set, if any.
    public static func from(headers: [String: String], url: URL) -> String? {
        let cookies = HTTPCookie.cookies(withResponseHeaderFields: headers, for: url)
        for n in names {
            if let c = cookies.first(where: { $0.name == n && !$0.value.isEmpty }) { return "\(c.name)=\(c.value)" }
        }
        return nil
    }
}

/// The Pitlane API, with a token. People operations (deciding approvals) go through a web
/// session opened with the same token, as the web UI's login does: the server takes no bearer
/// token for them.
public actor PitlaneClient {
    public let server: String
    let token: String
    let transport: HTTPTransport

    private var cookie: String?
    private var session: SessionInfo?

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

    /// Decides an approval on what the person saw (its request, evidence and head), in a web
    /// session. A session that expired is opened again once.
    public func decide(_ a: Approval, approve: Bool, comment: String?) async throws -> Approval {
        let path = "/v1/projects/" + PitlaneClient.segment(a.project) + "/approvals/" + PitlaneClient.segment(a.subject) + "/decide"
        let body = try PitlaneJSON.encoder().encode(DecideRequest(approve: approve, comment: comment, on: a))
        for attempt in 0..<2 {
            _ = try await webSession()
            var req = try request("POST", path, auth: false)
            req.httpBody = body
            req.setValue("application/json", forHTTPHeaderField: "Content-Type")
            req.setValue(cookie, forHTTPHeaderField: "Cookie")
            req.setValue(session?.csrf, forHTTPHeaderField: "X-Pitlane-CSRF")
            let (data, resp) = try await transport.data(for: req)
            if resp.statusCode == 401 && attempt == 0 {
                cookie = nil
                session = nil
                continue
            }
            return try PitlaneClient.decode(data, resp)
        }
        throw APIError(status: 401, code: "unauthorized", message: "the web session was refused")
    }

    // ---- the web session (people operations) ----

    /// This token's web session, opened when first needed: session.create (the token in the
    /// body, no Authorization header), then session.get, which says whether this login may
    /// decide approvals (people) and else where to (decide_hint).
    public func webSession() async throws -> SessionInfo {
        if let s = session, cookie != nil { return s }
        var req = try request("POST", "/v1/session", auth: false)
        req.httpBody = try JSONSerialization.data(withJSONObject: ["token": token])
        req.setValue("application/json", forHTTPHeaderField: "Content-Type")
        let (data, resp) = try await transport.data(for: req)
        _ = try PitlaneClient.decode(data, resp) as SessionInfo
        var headers = [String: String]()
        for (k, v) in resp.allHeaderFields {
            if let k = k as? String, let v = v as? String { headers[k] = v }
        }
        guard let c = SessionCookie.from(headers: headers, url: req.url!) else {
            throw APIError(status: resp.statusCode, code: "no_session", message: "the server opened no web session")
        }
        var get = try request("GET", "/v1/session", auth: false)
        get.setValue(c, forHTTPHeaderField: "Cookie")
        let (d2, r2) = try await transport.data(for: get)
        let info: SessionInfo = try PitlaneClient.decode(d2, r2)
        cookie = c
        session = info
        return info
    }

    /// Ends the web session, if one is open (when the token changes or the app quits).
    public func endSession() async {
        guard let c = cookie, let s = session else { return }
        cookie = nil
        session = nil
        guard var req = try? request("DELETE", "/v1/session", auth: false) else { return }
        req.setValue(c, forHTTPHeaderField: "Cookie")
        req.setValue(s.csrf, forHTTPHeaderField: "X-Pitlane-CSRF")
        _ = try? await transport.data(for: req)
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
