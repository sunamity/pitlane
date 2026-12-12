import AppKit
import Foundation
import PitlaneCore

/// The app's state for the views: the monitor's state, the settings, and the sign-in.
@MainActor
final class AppModel: ObservableObject {
    @Published private(set) var state = MonitorState()
    @Published private(set) var settings: AppSettings
    @Published private(set) var hasToken = false
    /// Why the saved token could not be used (the Keychain did not hand it over): sign in again.
    @Published private(set) var tokenProblem: String?
    /// The last action's error, shown in the menu until the next action.
    @Published var actionError: String?
    /// Actions under way, by job id (or "machine"): their buttons wait.
    @Published private(set) var busy = Set<String>()
    @Published private(set) var loginItemEnabled = LoginItem.isEnabled
    @Published private(set) var loginItemNeedsApproval = LoginItem.needsApproval

    let monitor: PitlaneMonitor
    let notifier = Notifier()
    let local = LocalPitlane.read()

    init() {
        var s = SettingsStore.load() ?? AppSettings()
        if s.server.isEmpty, let server = local.loginServer ?? local.agentServer {
            s.server = server // prefilled from the pitlane CLI on this Mac
        }
        settings = s
        monitor = PitlaneMonitor(settings: s)
        monitor.onChange = { [weak self] st in self?.state = st }
        monitor.onNotify = { [weak self] n in self?.notifier.post(n) }
        monitor.onRetract = { [weak self] ids in self?.notifier.retract(ids) }
        notifier.onOpen = { _ = openURL($0) }
        notifier.setUp()
        connectWithSavedToken()
    }

    var identity: Identity { monitor.identity }
    var links: WebLinks? { monitor.links }
    var icon: IconState { state.icon(settings.jobScope, identity) }

    // ---- sign-in ----

    /// Connects with the token in the Keychain, if it can be read without asking.
    private func connectWithSavedToken() {
        guard !settings.server.isEmpty else { return }
        switch Keychain.read() {
        case .token(let t):
            tokenProblem = nil
            hasToken = true
            monitor.start(token: t)
        case .missing:
            hasToken = false
        case .unreadable(let why):
            hasToken = false
            monitor.stop()
            tokenProblem = "macOS did not let this version of Pitlane read its saved token (\(why)). "
                + "That happens after an update from or to an unsigned (development) build. Sign in again with the token."
        }
    }

    /// Checks the token against the server (session.me), keeps it in the Keychain and connects.
    func signIn(server: String, token: String, webURL: String) async throws -> Me {
        let srv = normalizeServer(server)
        let tok = token.trimmingCharacters(in: .whitespacesAndNewlines)
        guard URL(string: srv)?.host != nil else {
            throw APIError(status: 0, code: "bad_server", message: "Enter the server's address, e.g. http://pitlane.example.ts.net:7420.")
        }
        if let why = AppTransport.blockedReason(server: srv) {
            throw APIError(status: 0, code: "insecure_http", message: why)
        }
        guard !tok.isEmpty else { throw APIError(status: 0, code: "no_token", message: "Paste a token.") }
        if let why = WebLinks.problem(webURL: webURL) {
            throw APIError(status: 0, code: "bad_web_url", message: why)
        }
        let me = try await PitlaneClient(server: srv, token: tok).me()
        guard Scope.allows(me.scopes, .read) else {
            throw APIError(status: 403, code: "forbidden", message: "This is not a person's token (it has \(Capabilities.describe(me.scopes))): create one with pitlane token create.")
        }
        try Keychain.save(tok)
        var s = settings
        s.server = srv
        s.webURL = normalizeServer(webURL)
        apply(s)
        tokenProblem = nil
        hasToken = true
        monitor.start(token: tok)
        return me
    }

    func signOut() {
        monitor.stop()
        Keychain.delete()
        hasToken = false
        tokenProblem = nil
    }

    /// The pitlane CLI's login on this Mac, to prefill the sign-in.
    var cliLogin: (server: String, token: String)? {
        guard let s = local.loginServer, let t = local.loginToken, !t.isEmpty else { return nil }
        return (s, t)
    }

    // ---- settings ----

    func apply(_ s: AppSettings) {
        settings = s
        SettingsStore.save(s)
        monitor.update(settings: s)
    }

    func update(_ change: (inout AppSettings) -> Void) {
        var s = settings
        change(&s)
        apply(s)
    }

    func setLoginItem(_ on: Bool) {
        do {
            try LoginItem.set(on)
            actionError = nil
        } catch {
            actionError = "Launch at login: \(error.localizedDescription)"
        }
        refreshLoginItem()
    }

    func refreshLoginItem() {
        loginItemEnabled = LoginItem.isEnabled
        loginItemNeedsApproval = LoginItem.needsApproval
    }

    // ---- actions ----

    func menuOpened() {
        monitor.markFailuresSeen()
    }

    func retry() {
        connectWithSavedToken()
    }

    /// Opens the approval in the web UI, where a person decides as themselves.
    func review(_ a: Approval) {
        open(links?.approval(a))
    }

    func cancel(_ j: Job) {
        run(j.id) { try await self.monitor.cancel(jobID: j.id) }
    }

    func setThisMachinePaused(_ paused: Bool) {
        run("machine") { try await self.monitor.setThisMachinePaused(paused) }
    }

    private func run(_ key: String, _ action: @escaping () async throws -> Void) {
        busy.insert(key)
        actionError = nil
        Task { @MainActor in
            defer { busy.remove(key) }
            do {
                try await action()
            } catch {
                actionError = PitlaneMonitor.describe(error)
            }
        }
    }

    // ---- links ----

    /// Opens a web UI page (nil: the home page), or says why it cannot.
    func open(_ url: URL?) {
        if openURL(url ?? links?.home) { return }
        actionError = WebLinks.problem(webURL: settings.webURL)
            ?? "There is no web UI address to open: check the server address in Settings."
    }
}
