import Foundation
import PitlaneCore
import UserNotifications

/// Posts the monitor's notifications through the Notification Center. Clicking one opens its
/// page in the web UI; an approval's also has an Open button, which opens the approval there,
/// where the person decides as themselves (the app never decides).
final class Notifier: NSObject, UNUserNotificationCenterDelegate {
    static let approvalCategory = "approval"
    static let openAction = "open"

    var onOpen: ((URL) -> Void)?

    /// Notification Center works only in an app bundle (not a bare `swift run`).
    private var center: UNUserNotificationCenter? {
        Bundle.main.bundleIdentifier == nil ? nil : UNUserNotificationCenter.current()
    }

    func setUp() {
        guard let c = center else { return }
        c.delegate = self
        let open = UNNotificationAction(identifier: Notifier.openAction, title: "Open", options: [.foreground])
        c.setNotificationCategories([UNNotificationCategory(identifier: Notifier.approvalCategory, actions: [open], intentIdentifiers: [], options: [])])
        c.requestAuthorization(options: [.alert, .sound]) { _, _ in }
    }

    func post(_ n: PlannedNotification) {
        guard let c = center else { return }
        let content = UNMutableNotificationContent()
        content.title = n.title
        content.body = n.body
        content.sound = n.kind == .approvalRequested || n.kind == .jobFailed ? .default : nil
        if let u = n.url { content.userInfo = ["url": u.absoluteString] }
        if n.kind == .approvalRequested { content.categoryIdentifier = Notifier.approvalCategory }
        content.threadIdentifier = n.kind.rawValue
        c.add(UNNotificationRequest(identifier: n.id, content: content, trigger: nil)) { _ in }
    }

    func retract(_ ids: [String]) {
        guard let c = center, !ids.isEmpty else { return }
        c.removeDeliveredNotifications(withIdentifiers: ids)
        c.removePendingNotificationRequests(withIdentifiers: ids)
    }

    // ---- UNUserNotificationCenterDelegate ----

    func userNotificationCenter(_ center: UNUserNotificationCenter, willPresent notification: UNNotification,
                                withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void) {
        completionHandler([.banner, .list, .sound])
    }

    /// A click on the banner and the Open button do the same: open the page.
    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
                                withCompletionHandler completionHandler: @escaping () -> Void) {
        let url = (response.notification.request.content.userInfo["url"] as? String).flatMap(URL.init(string:))
        let dismissed = response.actionIdentifier == UNNotificationDismissActionIdentifier
        DispatchQueue.main.async { [weak self] in
            if !dismissed, let u = url, WebLinks.isWebURL(u) { self?.onOpen?(u) }
            completionHandler()
        }
    }
}
