import AppKit
import Foundation
import PitlaneCore
import Security
import ServiceManagement

/// What reading the token from the Keychain gave.
enum KeychainRead: Equatable {
    case token(String)
    case missing
    /// There is one, but macOS did not hand it over without asking (or refused): an update
    /// from or to an ad hoc signed build changes the signature, and the login Keychain then no
    /// longer trusts the app. Developer ID signed releases keep the same identity across updates.
    case unreadable(String)
}

/// The app's token in the login Keychain (a generic password, service dev.pitlane.menubar):
/// never in the settings file. uninstall.sh deletes it with
/// `security delete-generic-password -s dev.pitlane.menubar`.
///
/// Releases are signed with a Developer ID, so an update stays the same app to the Keychain. An
/// ad hoc signed build (development, or a release built without the signing secrets) is another
/// app each time, and the Keychain may ask whether the new one may read the old item. The app never lets it ask (that would block a
/// launch at login with nobody at the screen): such an item reads as unreadable, and the menu
/// says to sign in again, which replaces it.
enum Keychain {
    static let service = "dev.pitlane.menubar"
    static let account = "token"

    private static var base: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: service,
         kSecAttrAccount as String: account]
    }

    /// A query that fails instead of showing a dialog.
    private static var quiet: [String: Any] {
        var q = base
        q[kSecUseAuthenticationUI as String] = kSecUseAuthenticationUIFail
        return q
    }

    static func read() -> KeychainRead {
        var q = quiet
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        var out: CFTypeRef?
        let status = SecItemCopyMatching(q as CFDictionary, &out)
        switch status {
        case errSecSuccess:
            guard let data = out as? Data, !data.isEmpty else { return .missing }
            return .token(String(decoding: data, as: UTF8.self))
        case errSecItemNotFound:
            return .missing
        default:
            return .unreadable(message(status))
        }
    }

    /// The token, when it can be read without asking.
    static var token: String? {
        if case .token(let t) = read() { return t }
        return nil
    }

    static func save(_ token: String) throws {
        delete()
        var q = base
        q[kSecValueData as String] = Data(token.utf8)
        q[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
        q[kSecAttrLabel as String] = "Pitlane menu bar app token"
        let status = SecItemAdd(q as CFDictionary, nil)
        guard status == errSecSuccess else {
            var why = "Could not save the token in the Keychain: \(message(status))."
            if status == errSecDuplicateItem {
                why += " An older Pitlane's item is in the way: remove it with `security delete-generic-password -s \(service)` (or in Keychain Access), then sign in again."
            }
            throw APIError(status: 0, code: "keychain", message: why)
        }
    }

    static func delete() {
        SecItemDelete(quiet as CFDictionary)
    }

    private static func message(_ status: OSStatus) -> String {
        SecCopyErrorMessageString(status, nil) as String? ?? "error \(status)"
    }
}

/// The settings, as JSON in the app's defaults (dev.pitlane.menubar).
enum SettingsStore {
    static let key = "settings"

    static func load() -> AppSettings? {
        guard let data = UserDefaults.standard.data(forKey: key) else { return nil }
        return try? JSONDecoder().decode(AppSettings.self, from: data)
    }

    static func save(_ s: AppSettings) {
        if let data = try? JSONEncoder().encode(s) { UserDefaults.standard.set(data, forKey: key) }
    }
}

/// Launch at login: the app itself as a login item (SMAppService.mainApp, macOS 13).
enum LoginItem {
    static var status: SMAppService.Status { SMAppService.mainApp.status }
    static var isEnabled: Bool { status == .enabled }
    /// macOS asks the person to allow it in System Settings, Login Items.
    static var needsApproval: Bool { status == .requiresApproval }

    static func set(_ on: Bool) throws {
        if on {
            try SMAppService.mainApp.register()
        } else {
            try SMAppService.mainApp.unregister()
        }
    }

    /// For uninstall.sh: `Pitlane.app/Contents/MacOS/Pitlane --unregister-login-item`.
    static func unregisterQuietly() {
        if SMAppService.mainApp.status != .notRegistered { try? SMAppService.mainApp.unregister() }
    }

    static func openSystemSettings() {
        SMAppService.openSystemSettingsLoginItems()
    }
}

/// The menu bar icon, drawn from the Pitlane mark (the web UI's favicon: a P and a dot): the P
/// alone when idle, with its dot while jobs run, with a red dot when the last job failed, dimmed
/// when offline, and the number of approvals waiting next to it.
enum StatusIcon {
    static func image(_ s: IconState) -> NSImage {
        let h: CGFloat = 18
        let font = NSFont.monospacedDigitSystemFont(ofSize: 12, weight: .semibold)
        let badge = s.badge
        let template = !s.failed
        let textColor: NSColor = template ? .black : .labelColor
        let attrs: [NSAttributedString.Key: Any] = [.font: font, .foregroundColor: textColor]
        let textSize = badge.map { ($0 as NSString).size(withAttributes: attrs) } ?? .zero
        let size = NSSize(width: h + (badge == nil ? 0 : textSize.width + 2), height: h)
        let img = NSImage(size: size, flipped: true) { _ in
            let scale = h / 32
            let alpha: CGFloat = s.online ? 1 : 0.45
            let ink = (template ? NSColor.black : NSColor.labelColor).withAlphaComponent(alpha)

            let p = NSBezierPath()
            p.move(to: NSPoint(x: 9, y: 24))
            p.line(to: NSPoint(x: 9, y: 8))
            p.line(to: NSPoint(x: 16.5, y: 8))
            p.appendArc(withCenter: NSPoint(x: 16.5, y: 13), radius: 5, startAngle: -90, endAngle: 90, clockwise: false)
            p.line(to: NSPoint(x: 13, y: 18))
            p.transform(using: AffineTransform(scale: scale))
            p.lineWidth = 3.2 * scale
            p.lineCapStyle = .round
            p.lineJoinStyle = .round
            ink.setStroke()
            p.stroke()

            if s.failed || s.running {
                let r: CGFloat = (s.failed ? 4 : 3.4) * scale
                let c = NSPoint(x: 23 * scale, y: 23 * scale)
                let dot = NSBezierPath(ovalIn: NSRect(x: c.x - r, y: c.y - r, width: 2 * r, height: 2 * r))
                (s.failed ? NSColor.systemRed : ink).setFill()
                dot.fill()
            }
            if let b = badge {
                (b as NSString).draw(at: NSPoint(x: h + 1, y: (h - textSize.height) / 2), withAttributes: attrs)
            }
            return true
        }
        img.isTemplate = template
        img.accessibilityDescription = s.summary
        return img
    }
}

/// Opens a web UI page in the default browser: only http and https, never another scheme
/// (a file, a script, another app). False when it did not open anything.
@discardableResult
func openURL(_ url: URL?) -> Bool {
    guard let u = url, WebLinks.isWebURL(u) else { return false }
    return NSWorkspace.shared.open(u)
}
