import Foundation

/// Pages of the web UI. The server serves the UI at its own address (the API's); a server behind
/// a tunnel (serve.yaml ui_listen) is also reachable at the tunnel's https address, which the
/// server does not know: Settings takes it as the web UI address.
public struct WebLinks: Equatable, Sendable {
    public var base: URL

    public init(base: URL) {
        self.base = base
    }

    /// The web UI address: `override` when given, else the server's.
    public init?(server: String, override: String? = nil) {
        let o = override.map(normalizeServer) ?? ""
        guard let u = URL(string: o.isEmpty ? normalizeServer(server) : o), u.scheme != nil, u.host != nil else { return nil }
        base = u
    }

    public var home: URL { page("/") }
    public var machines: URL { page("/machines") }

    public func job(_ id: String) -> URL { page("/jobs/" + escape(id)) }

    public func approvals(project: String? = nil) -> URL {
        page("/approvals", query: project.map { ["project": $0] } ?? [:])
    }

    /// One approval: the approvals page of its project, scrolled to its card (the web UI gives
    /// each card the id approval-<id>). The person decides there, signed in as themselves.
    public func approval(_ a: Approval) -> URL {
        page("/approvals", query: ["project": a.project], fragment: "approval-" + a.id)
    }

    public func work(project: String? = nil) -> URL {
        page("/work", query: project.map { ["project": $0] } ?? [:])
    }

    private func escape(_ s: String) -> String {
        s.addingPercentEncoding(withAllowedCharacters: .urlPathAllowed.subtracting(CharacterSet(charactersIn: "/?#"))) ?? s
    }

    private func page(_ path: String, query: [String: String] = [:], fragment: String? = nil) -> URL {
        var c = URLComponents(url: base, resolvingAgainstBaseURL: false)!
        var p = c.percentEncodedPath
        while p.hasSuffix("/") { p.removeLast() }
        c.percentEncodedPath = p + path
        c.queryItems = query.isEmpty ? nil : query.sorted { $0.key < $1.key }.map { URLQueryItem(name: $0.key, value: $0.value) }
        c.fragment = fragment
        return c.url!
    }
}
