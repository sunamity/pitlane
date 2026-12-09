import Foundation
import PitlaneCore
import UserNotifications

/// Posts the monitor's notifications through the Notification Center. An approval's
/// notification has Approve and Request changes (with a comment) actions; clicking any
/// notification opens its page in the web UI.
final class Notifier: NSObject, UNUserNotificationCenterDelegate {
    static let approvalCategory = "approval"
    static let approveAction = "approve"
    static let changesAction = "changes"

    /// An action on an approval: its id, approve or not, the comment.
    var onDecide: ((String, Bool, String?) -> Void)?
    var onOpen: ((URL) -> Void)?

    /// Notification Center works only in an app bundle (not a bare `swift run`).
    private var center: UNUserNotificationCenter? {
        Bundle.main.bundleIdentifier == nil ? nil : UNUserNotificationCenter.current()
    }

    func setUp() {
        guard let c = center else { return }
        c.delegate = self
        let approve = UNNotificationAction(identifier: Notifier.approveAction, title: "Approve", options: [])
        let changes = UNTextInputNotificationAction(identifier: Notifier.changesAction, title: "Request changes…", options: [],
                                                    textInputButtonTitle: "Send", textInputPlaceholder: "What should change?")
        let category = UNNotificationCategory(identifier: Notifier.approvalCategory, actions: [approve, changes], intentIdentifiers: [], options: [])
        c.setNotificationCategories([category])
        c.requestAuthorization(options: [.alert, .sound]) { _, _ in }
    }

    func post(_ n: PlannedNotification) {
        guard let c = center else { return }
        let content = UNMutableNotificationContent()
        content.title = n.title
        content.body = n.body
        content.sound = n.kind == .approvalRequested || n.kind == .jobFailed ? .default : nil
        var info = [String: String]()
        if let u = n.url { info["url"] = u.absoluteString }
        if let a = n.approvalID {
            info["approval"] = a
            content.categoryIdentifier = Notifier.approvalCategory
        }
        content.userInfo = info
        content.threadIdentifier = n.kind.rawValue
        c.add(UNNotificationRequest(identifier: n.id, content: content, trigger: nil)) { _ in }
    }

    /// A plain message (an action from a notification failed).
    func post(title: String, body: String) {
        post(PlannedNotification(id: "message:\(UUID().uuidString)", kind: .jobFailed, title: title, body: body, url: nil))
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

    func userNotificationCenter(_ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
                                withCompletionHandler completionHandler: @escaping () -> Void) {
        let info = response.notification.request.content.userInfo
        let approval = info["approval"] as? String
        let url = (info["url"] as? String).flatMap(URL.init(string:))
        let action = response.actionIdentifier
        let text = (response as? UNTextInputNotificationResponse)?.userText
        DispatchQueue.main.async { [weak self] in
            guard let self else { return }
            switch action {
            case Notifier.approveAction:
                if let a = approval { self.onDecide?(a, true, nil) }
            case Notifier.changesAction:
                if let a = approval { self.onDecide?(a, false, text) }
            default:
                if let u = url { self.onOpen?(u) }
            }
            completionHandler()
        }
    }
}
