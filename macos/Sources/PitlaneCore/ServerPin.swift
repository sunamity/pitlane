import CryptoKit
import Foundation
import Security

/// The pin of a server's TLS key, as `pitlane machine join --pin` and `pitlane login --pin` keep
/// it (server_pin in ~/.config/pitlane/agent.yaml or config.yaml): "sha256//" and the standard
/// base64 of the SHA-256 of the certificate's SubjectPublicKeyInfo (curl's --pinnedpubkey form).
/// A server with a self-signed certificate is trusted when its key has the pin, and only then.
public enum ServerPin {
    public static let prefix = "sha256//"

    /// The pin of a DER certificate's public key; nil when the DER cannot be read.
    public static func of(certificateDER der: Data) -> String? {
        guard let spki = subjectPublicKeyInfo(der) else { return nil }
        return prefix + Data(SHA256.hash(data: spki)).base64EncodedString()
    }

    /// Whether the leaf certificate of a TLS trust carries the pinned key.
    public static func matches(_ trust: SecTrust, pin: String) -> Bool {
        guard let chain = SecTrustCopyCertificateChain(trust) as? [SecCertificate], let leaf = chain.first else { return false }
        return of(certificateDER: SecCertificateCopyData(leaf) as Data) == pin
    }

    /// The SubjectPublicKeyInfo element of a DER X.509 certificate, tag and length included:
    /// Certificate ::= SEQUENCE { tbsCertificate SEQUENCE { [0] version OPTIONAL, serial,
    /// signature, issuer, validity, subject, subjectPublicKeyInfo, ... }, ... }.
    static func subjectPublicKeyInfo(_ der: Data) -> Data? {
        let b = [UInt8](der)
        guard let cert = element(b, at: 0), b[0] == 0x30,
              let tbs = element(b, at: cert.contentStart), b[cert.contentStart] == 0x30 else { return nil }
        var pos = tbs.contentStart
        if pos < tbs.end, b[pos] == 0xA0 { // [0] version
            guard let v = element(b, at: pos) else { return nil }
            pos = v.end
        }
        for _ in 0..<5 { // serial, signature, issuer, validity, subject
            guard pos < tbs.end, let e = element(b, at: pos) else { return nil }
            pos = e.end
        }
        guard pos < tbs.end, b[pos] == 0x30, let spki = element(b, at: pos), spki.end <= tbs.end else { return nil }
        return Data(b[pos..<spki.end])
    }

    /// A DER element at `at`: where its content starts and where it ends.
    static func element(_ b: [UInt8], at: Int) -> (contentStart: Int, end: Int)? {
        guard at + 1 < b.count else { return nil }
        var p = at + 1
        var len = Int(b[p])
        p += 1
        if len & 0x80 != 0 {
            let n = len & 0x7F
            guard n >= 1, n <= 4, p + n <= b.count else { return nil }
            len = 0
            for i in 0..<n { len = len << 8 | Int(b[p + i]) }
            p += n
        }
        guard len >= 0, p + len <= b.count else { return nil }
        return (p, p + len)
    }
}

/// Accepts a server's TLS certificate by its key's pin, where this Mac's pitlane configs pin that
/// server (a self-signed certificate); every other server gets the system's checks.
final class PinningDelegate: NSObject, URLSessionDelegate, @unchecked Sendable {
    let pinFor: @Sendable (_ host: String, _ port: Int) -> String?

    init(pinFor: @escaping @Sendable (_ host: String, _ port: Int) -> String?) {
        self.pinFor = pinFor
    }

    func urlSession(_ session: URLSession, didReceive challenge: URLAuthenticationChallenge,
                    completionHandler: @escaping (URLSession.AuthChallengeDisposition, URLCredential?) -> Void) {
        let space = challenge.protectionSpace
        guard space.authenticationMethod == NSURLAuthenticationMethodServerTrust, let trust = space.serverTrust,
              let pin = pinFor(space.host, space.port) else {
            completionHandler(.performDefaultHandling, nil)
            return
        }
        if ServerPin.matches(trust, pin: pin) {
            completionHandler(.useCredential, URLCredential(trust: trust))
        } else {
            completionHandler(.cancelAuthenticationChallenge, nil)
        }
    }
}
