import AppKit
import Foundation
import PitlaneCore
import Security
import ServiceManagement

/// The app's token in the login Keychain (a generic password, service dev.pitlane.menubar):
/// never in the settings file. uninstall.sh deletes it with
/// `security delete-generic-password -s dev.pitlane.menubar`.
enum Keychain {
    static let service = "dev.pitlane.menubar"
    static let account = "token"

    private static var base: [String: Any] {
        [kSecClass as String: kSecClassGenericPassword,
         kSecAttrService as String: service,
         kSecAttrAccount as String: account]
    }

    static func read() -> String? {
        var q = base
        q[kSecReturnData as String] = true
        q[kSecMatchLimit as String] = kSecMatchLimitOne
        var out: CFTypeRef?
        guard SecItemCopyMatching(q as CFDictionary, &out) == errSecSuccess, let data = out as? Data else { return nil }
        let s = String(decoding: data, as: UTF8.self)
        return s.isEmpty ? nil : s
    }

    static func save(_ token: String) throws {
        delete()
        var q = base
        q[kSecValueData as String] = Data(token.utf8)
        q[kSecAttrAccessible as String] = kSecAttrAccessibleAfterFirstUnlock
        q[kSecAttrLabel as String] = "Pitlane menu bar app token"
        let status = SecItemAdd(q as CFDictionary, nil)
        guard status == errSecSuccess else {
            let why = SecCopyErrorMessageString(status, nil) as String? ?? "error \(status)"
            throw APIError(status: 0, code: "keychain", message: "Could not save the token in the Keychain: \(why)")
        }
    }

    static func delete() {
        SecItemDelete(base as CFDictionary)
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

func openURL(_ url: URL?) {
    if let u = url { NSWorkspace.shared.open(u) }
}
