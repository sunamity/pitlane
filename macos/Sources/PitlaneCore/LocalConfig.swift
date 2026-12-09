import Foundation

/// Reads the top-level scalars of a flat YAML file such as the pitlane CLI writes
/// (~/.config/pitlane/config.yaml, agent.yaml): `key: value`, the value plain or quoted, a
/// trailing comment dropped. Nested blocks and lists are skipped. Enough for server, token and
/// name; never used to write.
public enum FlatYAML {
    public static func parse(_ text: String) -> [String: String] {
        var out = [String: String]()
        for raw in text.split(omittingEmptySubsequences: false, whereSeparator: { $0 == "\n" || $0 == "\r\n" || $0 == "\r" }) {
            let line = String(raw)
            guard let first = line.first, first != " ", first != "\t", first != "#", first != "-" else { continue }
            guard let colon = line.firstIndex(of: ":") else { continue }
            let key = String(line[..<colon]).trimmingCharacters(in: .whitespaces)
            var value = String(line[line.index(after: colon)...]).trimmingCharacters(in: .whitespaces)
            if key.isEmpty || value.isEmpty { continue }
            if let q = value.first, q == "\"" || q == "'" {
                value = unquote(value, q)
            } else if let hash = value.range(of: " #") {
                value = String(value[..<hash.lowerBound]).trimmingCharacters(in: .whitespaces)
            }
            out[key] = value
        }
        return out
    }

    private static func unquote(_ v: String, _ q: Character) -> String {
        var s = v.dropFirst()
        var out = ""
        while let c = s.first {
            s = s.dropFirst()
            if c == q {
                if q == "'", s.first == "'" { // '' is a quote in a single-quoted scalar
                    out.append("'")
                    s = s.dropFirst()
                    continue
                }
                return out
            }
            if q == "\"", c == "\\", let n = s.first {
                s = s.dropFirst()
                switch n {
                case "n": out.append("\n")
                case "t": out.append("\t")
                default: out.append(n)
                }
                continue
            }
            out.append(c)
        }
        return out
    }
}

/// Normalizes a server URL as the CLI does: http:// when no scheme is given, no trailing
/// slashes, surrounding spaces dropped.
public func normalizeServer(_ s: String) -> String {
    var v = s.trimmingCharacters(in: .whitespacesAndNewlines)
    if !v.isEmpty, !v.contains("://") { v = "http://" + v }
    while v.hasSuffix("/") { v.removeLast() }
    return v
}

/// What the pitlane CLI and the machine agent left on this Mac.
public struct LocalPitlane: Equatable, Sendable {
    /// `pitlane login` (~/.config/pitlane/config.yaml).
    public var loginServer: String?
    public var loginToken: String?
    /// `pitlane machine join` (~/.config/pitlane/agent.yaml): this Mac is a machine.
    public var agentServer: String?
    public var agentName: String?

    public init(loginServer: String? = nil, loginToken: String? = nil, agentServer: String? = nil, agentName: String? = nil) {
        self.loginServer = loginServer
        self.loginToken = loginToken
        self.agentServer = agentServer
        self.agentName = agentName
    }

    /// ~/.config/pitlane on every OS (the CLI does not use Application Support).
    public static func configDir(home: URL) -> URL {
        home.appendingPathComponent(".config", isDirectory: true).appendingPathComponent("pitlane", isDirectory: true)
    }

    public static func read(home: URL = FileManager.default.homeDirectoryForCurrentUser) -> LocalPitlane {
        let dir = configDir(home: home)
        var out = LocalPitlane()
        if let text = try? String(contentsOf: dir.appendingPathComponent("config.yaml"), encoding: .utf8) {
            let y = FlatYAML.parse(text)
            out.loginServer = y["server"].map(normalizeServer)
            out.loginToken = y["token"]
        }
        if let text = try? String(contentsOf: dir.appendingPathComponent("agent.yaml"), encoding: .utf8) {
            let y = FlatYAML.parse(text)
            out.agentServer = y["server"].map(normalizeServer)
            out.agentName = y["name"]
        }
        return out
    }

    /// This Mac's machine name on `server`: the agent's name when the agent joined that server.
    /// Servers compare by host and port (sameServer), so a trailing slash or a missing scheme
    /// does not matter; a machine of another server does not match.
    public func machineName(on server: String) -> String? {
        guard let name = agentName, !name.isEmpty, let agent = agentServer else { return nil }
        return sameServer(agent, server) ? name : nil
    }

    /// The CLI login's token, when it is for `server`.
    public func loginToken(for server: String) -> String? {
        guard let s = loginServer, let t = loginToken, !t.isEmpty, sameServer(s, server) else { return nil }
        return t
    }
}

/// Whether two server URLs name the same server: same host (case-insensitive) and port.
public func sameServer(_ a: String, _ b: String) -> Bool {
    guard let ua = URLComponents(string: normalizeServer(a)), let ub = URLComponents(string: normalizeServer(b)),
          let ha = ua.host?.lowercased(), let hb = ub.host?.lowercased() else { return false }
    func port(_ u: URLComponents) -> Int { u.port ?? (u.scheme == "https" ? 443 : 80) }
    return ha == hb && (ua.port == ub.port || port(ua) == port(ub))
}
