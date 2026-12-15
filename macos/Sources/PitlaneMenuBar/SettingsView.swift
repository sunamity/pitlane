import AppKit
import PitlaneCore
import SwiftUI

/// The command that makes the app's token. operate lets it cancel any job, pause this Mac and see
/// the approvals and pull requests of projects with version control; read only watches the rest.
/// The app never decides approvals: they open in the web UI.
let tokenCommand = "pitlane token create macbook-menubar --scope operate"

@MainActor
struct SettingsView: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        Form {
            SignInSection()
            JobsSection()
            NotificationsSection()
            GeneralSection()
        }
        .formStyle(.grouped)
        .frame(minWidth: 480, minHeight: 560)
    }
}

@MainActor
private struct SignInSection: View {
    @EnvironmentObject var model: AppModel
    @State var server = ""
    @State var token = ""
    @State var webURL = ""
    @State var working = false
    @State var error: String?
    @State var loaded = false

    var body: some View {
        Section {
            TextField("Server", text: $server, prompt: Text("http://pitlane.example.ts.net:7420"))
            if let why = AppTransport.blockedReason(server: server) {
                Text(why).font(.caption).foregroundStyle(.orange).fixedSize(horizontal: false, vertical: true)
            }
            SecureField("Token", text: $token, prompt: Text(model.hasToken ? "saved in the Keychain" : "pl_…"))
            TextField("Web UI address", text: $webURL, prompt: Text("optional: the tunnel's https address"))
            if let why = WebLinks.problem(webURL: webURL) {
                Text(why).font(.caption).foregroundStyle(.orange).fixedSize(horizontal: false, vertical: true)
            }
            HStack {
                if let cli = model.cliLogin, token.isEmpty {
                    Button("Use the pitlane CLI's login") {
                        server = cli.server
                        token = cli.token
                    }
                    .help("Fill in the server and token of `pitlane login` on this Mac")
                }
                Spacer()
                if working { ProgressView().controlSize(.small) }
                if model.hasToken {
                    Button("Sign out") {
                        model.signOut()
                        token = ""
                    }
                }
                Button(model.hasToken ? "Save" : "Sign in") { signIn() }
                    .keyboardShortcut(.defaultAction)
                    .disabled(working || server.isEmpty || (token.isEmpty && !model.hasToken))
            }
            if let e = error {
                Text(e).foregroundStyle(.red).fixedSize(horizontal: false, vertical: true)
            } else if let why = model.tokenProblem {
                Text(why).foregroundStyle(.red).fixedSize(horizontal: false, vertical: true)
            }
            Scopes()
            VStack(alignment: .leading, spacing: 4) {
                Text("Make a token for this app on a computer signed in with an admin token:")
                    .font(.caption).foregroundStyle(.secondary)
                HStack {
                    Text(tokenCommand).font(.caption.monospaced()).textSelection(.enabled)
                    Spacer()
                    Button {
                        NSPasteboard.general.clearContents()
                        NSPasteboard.general.setString(tokenCommand, forType: .string)
                    } label: {
                        Image(systemName: "doc.on.doc")
                    }
                    .buttonStyle(.borderless)
                    .help("Copy")
                }
                Text("operate lets the app cancel any job, pause this Mac and see the approvals and pull requests of projects with version control. "
                    + "read is enough to watch jobs and machines. The app never decides approvals: Review opens them in the web UI, where you decide as yourself.")
                    .font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
            }
        } header: {
            Text("Server")
        }
        .onAppear {
            guard !loaded else { return }
            loaded = true
            server = model.settings.server
            webURL = model.settings.webURL
        }
    }

    func signIn() {
        working = true
        error = nil
        let tok = token.isEmpty ? (Keychain.token ?? "") : token
        Task { @MainActor in
            defer { working = false }
            do {
                _ = try await model.signIn(server: server, token: tok, webURL: webURL)
                token = ""
                server = model.settings.server
                webURL = model.settings.webURL
            } catch {
                self.error = PitlaneMonitor.describe(error)
            }
        }
    }
}

/// What the token may do, and why not.
@MainActor
private struct Scopes: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        if let caps = model.state.capabilities {
            VStack(alignment: .leading, spacing: 4) {
                Text("Signed in as \(caps.tokenName) · scope \(Capabilities.describe(caps.scopes))")
                Can(ok: caps.canRead, text: "See jobs, machines and approvals", why: nil)
                Can(ok: Scope.allows(caps.scopes, .operate), text: "See approvals and pull requests of projects with version control",
                    why: "These need the project's vcs.expose scope, operate unless the project sets it lower.")
                Can(ok: Scope.allows(caps.scopes, .operate), text: "Cancel any job",
                    why: "Cancelling needs the operate scope; this token has \(Capabilities.describe(caps.scopes)).")
                Can(ok: caps.canOperateMachines, text: "Pause and resume this Mac on the server", why: caps.machinesBlocked)
                Text("Approvals open in the web UI, where you decide as yourself.")
                    .font(.caption).foregroundStyle(.secondary)
            }
        } else if model.hasToken {
            Text(connectionText).foregroundStyle(.secondary)
        }
    }

    var connectionText: String {
        switch model.state.connection {
        case .offline(let why): return why
        default: return "Connecting…"
        }
    }
}

@MainActor
private struct Can: View {
    let ok: Bool
    let text: String
    let why: String?

    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            Label(text, systemImage: ok ? "checkmark.circle.fill" : "xmark.circle")
                .foregroundStyle(ok ? Color.primary : Color.secondary)
            if !ok, let w = why {
                Text(w).font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                    .padding(.leading, 22)
            }
        }
    }
}

@MainActor
private struct JobsSection: View {
    @EnvironmentObject var model: AppModel
    @State var names = ""
    @State var loaded = false

    var body: some View {
        Section {
            Picker("Show and notify about", selection: Binding(get: { model.settings.jobScope }, set: { v in model.update { $0.jobScope = v } })) {
                Text("Only my jobs").tag(JobScope.mine)
                Text("All jobs").tag(JobScope.all)
            }
            TextField("Also mine", text: $names, prompt: Text("token names, comma-separated"))
                .onSubmit { model.update { $0.extraNames = AppSettings.parseNames(names) } }
            Text(explanation).font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
        } header: {
            Text("Your jobs")
        }
        .onAppear {
            guard !loaded else { return }
            loaded = true
            names = model.settings.extraNames.joined(separator: ", ")
        }
        .onDisappear { model.update { $0.extraNames = AppSettings.parseNames(names) } }
    }

    var explanation: String {
        let ids = model.identity.names
        let who = ids.isEmpty ? "the tokens above" : ids.joined(separator: ", ")
        return "Pitlane records which token submitted a job, not which person. Your jobs are those submitted by this app's token, "
            + "by the pitlane CLI's login on this Mac (what your shell and the agents you start from it use) and by the names you add here: now \(who). "
            + "\"All jobs\" shows and notifies about everyone's."
    }
}

@MainActor
private struct NotificationsSection: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        Section {
            toggle("An approval waits for you", \.notifyApprovalRequested)
            toggle("Your job failed", \.notifyJobFailed)
            toggle("Your job passed", \.notifyJobPassed)
            toggle("A pull request merged", \.notifyPRMerged)
            toggle("A release was published", \.notifyReleasePublished)
            toggle("This Mac stopped taking jobs (its agent went offline)", \.notifyMachineStopped)
            toggle("This Mac is low on disk (it takes no new jobs until there is room)", \.notifyDiskLow)
            Text("Clicking a notification opens its page in the web UI. An approval's notification opens that approval, where you decide as yourself.")
                .font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
        } header: {
            Text("Notifications")
        }
    }

    func toggle(_ title: String, _ key: WritableKeyPath<AppSettings, Bool>) -> some View {
        Toggle(title, isOn: Binding(get: { model.settings[keyPath: key] }, set: { v in model.update { $0[keyPath: key] = v } }))
    }
}

@MainActor
private struct GeneralSection: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        Section {
            Toggle("Launch at login", isOn: Binding(get: { model.loginItemEnabled }, set: { model.setLoginItem($0) }))
            if model.loginItemNeedsApproval {
                HStack {
                    Text("macOS asks you to allow Pitlane in System Settings, Login Items.").font(.caption)
                    Button("Open") { LoginItem.openSystemSettings() }
                }
            }
            if let name = model.state.thisMachineName {
                Text("This Mac is the machine \(name) of this server (from ~/.config/pitlane/agent.yaml).")
                    .font(.caption).foregroundStyle(.secondary)
            } else {
                Text("This Mac runs no Pitlane agent of this server, so the menu shows no This Mac row.")
                    .font(.caption).foregroundStyle(.secondary)
            }
        } header: {
            Text("General")
        }
    }
}
