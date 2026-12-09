import Foundation

/// macOS App Transport Security in the app's bundle (macos/Info.plist): plain http is allowed to
/// *.ts.net (Tailscale MagicDNS, an exception domain), to loopback, to IP addresses (a tailnet's
/// 100.x), to unqualified names and to .local (NSAllowsLocalNetworking). Any other http host is
/// blocked by macOS before a request leaves, with NSURLErrorAppTransportSecurityRequiresSecureConnection.
public enum AppTransport {
    /// The exception domain of Info.plist.
    public static let insecureDomain = "ts.net"

    /// Why macOS would block the app's requests to this server, in plain words; nil when it
    /// allows them (https, or an http host above).
    public static func blockedReason(server: String) -> String? {
        guard let c = URLComponents(string: normalizeServer(server)), c.scheme?.lowercased() == "http",
              let host = c.host?.lowercased(), !host.isEmpty else { return nil }
        if allowsPlainHTTP(host: host) { return nil }
        return message(host: host)
    }

    public static func message(host: String?) -> String {
        "macOS blocks plain http to \(host ?? "this server") (App Transport Security): use https, or the server's *.ts.net name."
    }

    static func allowsPlainHTTP(host: String) -> Bool {
        let h = host.hasSuffix(".") ? String(host.dropLast()) : host
        if h == insecureDomain || h.hasSuffix("." + insecureDomain) { return true }
        if h == "localhost" || h.hasSuffix(".local") || !h.contains(".") { return true } // loopback, mDNS, unqualified
        if isIPAddress(h) { return true }
        return false
    }

    static func isIPAddress(_ h: String) -> Bool {
        if h.contains(":") { return true } // IPv6 (URLComponents strips the brackets)
        let parts = h.split(separator: ".", omittingEmptySubsequences: false)
        return parts.count == 4 && parts.allSatisfy { p in
            !p.isEmpty && p.count <= 3 && p.allSatisfy(\.isASCII) && p.allSatisfy(\.isNumber) && (Int(p) ?? 256) <= 255
        }
    }
}
