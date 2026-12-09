import AppKit
import PitlaneCore
import SwiftUI

@main
@MainActor
enum Main {
    static func main() {
        // uninstall.sh runs the app's binary with this flag to remove its login item.
        if CommandLine.arguments.contains("--unregister-login-item") {
            LoginItem.unregisterQuietly()
            exit(0)
        }
        PitlaneApp.main()
    }
}

@MainActor
struct PitlaneApp: App {
    @StateObject private var model = AppModel()

    var body: some Scene {
        MenuBarExtra {
            MenuView()
                .environmentObject(model)
        } label: {
            Image(nsImage: StatusIcon.image(model.icon))
                .accessibilityLabel(model.icon.summary)
        }
        .menuBarExtraStyle(.window)
    }
}

/// The Settings window, opened from the menu (a menu bar app has no app menu to open it from).
@MainActor
enum SettingsWindow {
    private static var window: NSWindow?

    static func show(_ model: AppModel) {
        if window == nil {
            let w = NSWindow(contentViewController: NSHostingController(rootView: SettingsView().environmentObject(model)))
            w.title = "Pitlane Settings"
            w.styleMask = [.titled, .closable, .miniaturizable, .resizable]
            w.isReleasedWhenClosed = false
            w.setContentSize(NSSize(width: 520, height: 640))
            w.center()
            window = w
        }
        model.refreshLoginItem()
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)
    }
}
