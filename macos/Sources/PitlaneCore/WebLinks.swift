import Foundation

/// Pages of the web UI. The server serves the UI at its own address (the API's); a server behind
/// a tunnel (serve.yaml ui_listen) is also reachable at the tunnel's https address, which the
/// server does not know: Settings takes it as the web UI address.
public struct WebLinks: Equatable, Sendable {
    public var base: URL

    public init(base: URL) {
        self.base = base
    }

    /// The web UI address: `override` when given, else the server's. Only an http or https
    /// address with a host: anything else (javascript:, file:, an app's scheme) gives nil.
    public init?(server: String, override: String? = nil) {
        let o = (override ?? "").trimmingCharacters(in: .whitespacesAndNewlines)
        guard let u = WebLinks.address(o.isEmpty ? server : o) else { return nil }
        base = u
    }

    /// Whether the app may open this URL in the browser: http or https, with a host.
    public static func isWebURL(_ u: URL) -> Bool {
        guard let scheme = u.scheme?.lowercased(), scheme == "http" || scheme == "https",
              let host = u.host, !host.isEmpty else { return false }
        return true
    }

    /// An address as typed (`pitlane.example.com:7420` means http), if it is a web address.
    public static func address(_ s: String) -> URL? {
        let t = s.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !t.isEmpty else { return nil }
        // "name:rest" without "//" is a scheme (javascript:, mailto:) unless rest is a port.
        if !t.contains("://"), !t.hasPrefix("["), let colon = t.firstIndex(of: ":") {
            let rest = t[t.index(after: colon)...].prefix { $0 != "/" }
            if rest.isEmpty || !rest.allSatisfy({ $0.isASCII && $0.isNumber }) { return nil }
        }
        guard let u = URL(string: normalizeServer(t)), isWebURL(u) else { return nil }
        return u
    }

    /// Why the web UI address of the settings is not usable, in plain words; nil when it is
    /// empty (the server's own address) or an http or https address.
    public static func problem(webURL: String) -> String? {
        let t = webURL.trimmingCharacters(in: .whitespacesAndNewlines)
        if t.isEmpty || address(t) != nil { return nil }
        return "The web UI address must be an http or https address, e.g. https://pitlane.example.com; leave it empty for the server's own."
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
