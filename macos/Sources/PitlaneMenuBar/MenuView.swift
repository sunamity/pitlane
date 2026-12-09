import AppKit
import PitlaneCore
import SwiftUI

/// The panel under the menu bar icon.
@MainActor
struct MenuView: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            Header()
            Divider()
            TimelineView(.periodic(from: .now, by: 1)) { ctx in
                Content(now: ctx.date)
            }
            Divider()
            Footer()
        }
        .frame(width: 380)
        .onAppear { model.menuOpened() }
    }
}

@MainActor
private struct Header: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        HStack(spacing: 6) {
            Text(title).font(.headline)
            Circle().fill(dotColor).frame(width: 7, height: 7)
            Text(status).foregroundStyle(.secondary).lineLimit(1)
            Spacer()
            Button {
                SettingsWindow.show(model)
            } label: {
                Image(systemName: "gearshape")
            }
            .buttonStyle(.borderless)
            .help("Settings")
            .keyboardShortcut(",")
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 9)
    }

    var title: String {
        model.state.server.isEmpty ? "Pitlane" : "Pitlane · \(model.state.host)"
    }

    var status: String {
        switch model.state.connection {
        case .signedOut: return "signed out"
        case .connecting: return "connecting"
        case .live: return "online"
        case .offline: return "offline"
        }
    }

    var dotColor: Color {
        switch model.state.connection {
        case .live: return .green
        case .connecting: return .yellow
        case .offline: return .red
        case .signedOut: return .gray
        }
    }
}

@MainActor
private struct Content: View {
    @EnvironmentObject var model: AppModel
    let now: Date

    static let maxApprovals = 5
    static let maxActive = 8

    func offline(_ c: MonitorState.Connection) -> String? {
        if case .offline(let why) = c { return why }
        return nil
    }

    var body: some View {
        let s = model.state
        let scope = model.settings.jobScope
        let active = s.active(scope, model.identity)
        let recent = s.recent(scope, model.identity)
        VStack(alignment: .leading, spacing: 0) {
            if let why = offline(s.connection) {
                Notice(text: why, button: "Retry") { model.retry() }
            }
            if !model.hasToken {
                Notice(text: "Sign in with a server address and a token.", button: "Sign in…") { SettingsWindow.show(model) }
            }
            if let err = model.actionError {
                Notice(text: err, button: "Dismiss") { model.actionError = nil }
            }
            if model.hasToken {
                let approvals = s.pendingApprovals
                if !approvals.isEmpty {
                    SectionTitle("Waiting for you")
                    ForEach(approvals.prefix(Content.maxApprovals)) { a in ApprovalRow(approval: a, now: now) }
                    if approvals.count > Content.maxApprovals {
                        LinkRow(url: model.links?.approvals()) {
                            Text("\(approvals.count - Content.maxApprovals) more in the web UI…").foregroundStyle(.secondary)
                        }
                    }
                }
                SectionTitle(scope == .mine ? "Running (yours)" : "Running")
                if active.isEmpty {
                    Empty(text: "Nothing running.")
                }
                ForEach(active.prefix(Content.maxActive)) { j in ActiveRow(job: j, now: now) }
                if active.count > Content.maxActive {
                    LinkRow(url: model.links?.home) {
                        Text("\(active.count - Content.maxActive) more in the web UI…").foregroundStyle(.secondary)
                    }
                }
                SectionTitle("Recent")
                if recent.isEmpty {
                    Empty(text: scope == .mine ? "No recent jobs of yours." : "No recent jobs.")
                }
                ForEach(recent) { j in RecentRow(job: j, now: now) }
                if let m = s.thisMachine {
                    SectionTitle("This Mac")
                    ThisMacRow(machine: m)
                }
            }
        }
        .padding(.vertical, 4)
    }
}

@MainActor
private struct SectionTitle: View {
    let text: String
    init(_ text: String) { self.text = text }

    var body: some View {
        Text(text.uppercased())
            .font(.caption.weight(.semibold))
            .foregroundStyle(.secondary)
            .padding(.horizontal, 12)
            .padding(.top, 8)
            .padding(.bottom, 2)
    }
}

@MainActor
private struct Empty: View {
    let text: String

    var body: some View {
        Text(text).foregroundStyle(.secondary).padding(.horizontal, 12).padding(.vertical, 3)
    }
}

@MainActor
private struct Notice: View {
    let text: String
    let button: String
    let action: () -> Void

    var body: some View {
        HStack(alignment: .top) {
            Text(text).fixedSize(horizontal: false, vertical: true)
            Spacer()
            Button(button, action: action)
        }
        .padding(8)
        .background(RoundedRectangle(cornerRadius: 6).fill(Color.orange.opacity(0.15)))
        .padding(.horizontal, 8)
        .padding(.vertical, 4)
    }
}

/// A row that opens a page of the web UI when clicked.
@MainActor
private struct LinkRow<Content: View>: View {
    let url: URL?
    let content: () -> Content
    @State var hover = false

    init(url: URL?, @ViewBuilder content: @escaping () -> Content) {
        self.url = url
        self.content = content
    }

    var body: some View {
        HStack(spacing: 6) {
            content()
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 4)
        .contentShape(Rectangle())
        .background(hover ? Color.primary.opacity(0.07) : Color.clear)
        .onHover { hover = $0 }
        .onTapGesture { openURL(url) }
    }
}

@MainActor
private struct ApprovalRow: View {
    @EnvironmentObject var model: AppModel
    let approval: Approval
    let now: Date
    @State var asking = false
    @State var comment = ""

    var body: some View {
        let a = approval
        let caps = model.state.capabilities
        let blocked = caps?.decideBlocked
        let busy = model.busy.contains(a.id)
        VStack(alignment: .leading, spacing: 4) {
            LinkRow(url: model.links?.approvals(project: a.project)) {
                Image(systemName: "hand.raised.fill").foregroundStyle(.orange)
                VStack(alignment: .leading, spacing: 1) {
                    Text(a.displayTitle).lineLimit(1)
                    Text(detail(a)).font(.caption).foregroundStyle(.secondary).lineLimit(1)
                }
                Spacer()
                Image(systemName: "chevron.right").font(.caption).foregroundStyle(.tertiary)
            }
            HStack {
                Button("Approve") { model.decide(a, approve: true) }
                    .disabled(blocked != nil || busy)
                Button(asking ? "Cancel" : "Request changes…") { asking.toggle() }
                    .disabled(blocked != nil || busy)
                if busy { ProgressView().controlSize(.small) }
            }
            .help(blocked ?? "Decided as \(caps?.tokenName ?? "this token") through a web session of this token")
            .padding(.horizontal, 12)
            .padding(.leading, 22)
            if asking {
                HStack {
                    TextField("What should change?", text: $comment)
                        .textFieldStyle(.roundedBorder)
                        .onSubmit(send)
                    Button("Send", action: send)
                        .disabled(comment.trimmingCharacters(in: .whitespaces).isEmpty)
                }
                .padding(.horizontal, 12)
                .padding(.leading, 22)
            }
            if let b = blocked {
                Text(b).font(.caption).foregroundStyle(.secondary).fixedSize(horizontal: false, vertical: true)
                    .padding(.horizontal, 12).padding(.leading, 22)
            }
        }
        .padding(.bottom, 4)
    }

    func send() {
        let c = comment.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !c.isEmpty else { return }
        model.decide(approval, approve: false, comment: c)
        asking = false
        comment = ""
    }

    func detail(_ a: Approval) -> String {
        var parts = [a.requester, a.project]
        if let n = a.pr, n > 0 { parts.append("#\(n)") } else if let b = a.branch, !b.isEmpty { parts.append(b) }
        if let t = a.requestedAt { parts.append(Format.ago(t, now: now)) }
        return parts.joined(separator: " · ")
    }
}

@MainActor
private struct ActiveRow: View {
    @EnvironmentObject var model: AppModel
    let job: Job
    let now: Date

    var body: some View {
        let j = job
        let blocked = model.state.capabilities?.cancelBlocked(j)
        LinkRow(url: model.links?.job(j.id)) {
            Image(systemName: j.state == JobState.running ? "circle.dotted" : "clock")
                .foregroundStyle(j.state == JobState.running ? Color.accentColor : .secondary)
            VStack(alignment: .leading, spacing: 1) {
                Text("\(j.project) \(j.scope)").lineLimit(1)
                Text(detail).font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            Spacer()
            Text(Format.duration(now.timeIntervalSince(j.startedAt ?? j.createdAt)))
                .font(.caption.monospacedDigit()).foregroundStyle(.secondary)
            if model.busy.contains(j.id) {
                ProgressView().controlSize(.small)
            } else {
                Button {
                    model.cancel(j)
                } label: {
                    Image(systemName: "xmark.circle")
                }
                .buttonStyle(.borderless)
                .disabled(blocked != nil || j.cancelRequested == true)
                .help(blocked ?? (j.cancelRequested == true ? "Stopping" : "Cancel this job"))
            }
            Image(systemName: "chevron.right").font(.caption).foregroundStyle(.tertiary)
        }
    }

    var detail: String {
        var parts = [job.ref]
        if job.state == JobState.queued { parts.append("queued") }
        if let m = job.machine { parts.append(m) }
        if !model.identity.owns(job) { parts.append(job.submittedBy) }
        return parts.joined(separator: " · ")
    }
}

@MainActor
private struct RecentRow: View {
    @EnvironmentObject var model: AppModel
    let job: Job
    let now: Date

    var body: some View {
        let j = job
        LinkRow(url: model.links?.job(j.id)) {
            Image(systemName: symbol).foregroundStyle(color)
            VStack(alignment: .leading, spacing: 1) {
                Text("\(j.project) \(j.scope)").lineLimit(1)
                Text(detail).font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            Spacer()
            Text(Format.ago(j.finishedAt ?? j.latest, now: now)).font(.caption).foregroundStyle(.secondary)
            Image(systemName: "chevron.right").font(.caption).foregroundStyle(.tertiary)
        }
    }

    var symbol: String {
        if job.state == JobState.passed { return "checkmark.circle.fill" }
        if job.isFailure { return "xmark.circle.fill" }
        return "minus.circle"
    }

    var color: Color {
        if job.state == JobState.passed { return .green }
        if job.isFailure { return .red }
        return .secondary
    }

    var detail: String {
        var parts = [job.ref, job.state]
        if let c = job.exitCode, job.isFailure { parts.append("exit \(c)") }
        if !model.identity.owns(job) { parts.append(job.submittedBy) }
        return parts.joined(separator: " · ")
    }
}

@MainActor
private struct ThisMacRow: View {
    @EnvironmentObject var model: AppModel
    let machine: Machine

    var body: some View {
        let m = machine
        let blocked = model.state.capabilities?.machinesBlocked
        LinkRow(url: model.links?.machines) {
            Image(systemName: "desktopcomputer").foregroundStyle(m.online ? Color.primary : .secondary)
            VStack(alignment: .leading, spacing: 1) {
                Text(m.name).lineLimit(1)
                Text(detail).font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            Spacer()
            if model.busy.contains("machine") {
                ProgressView().controlSize(.small)
            } else {
                Button(m.isPaused ? "Resume" : "Pause") { model.setThisMachinePaused(!m.isPaused) }
                    .disabled(blocked != nil)
                    .help(blocked ?? (m.isPaused ? "Take jobs again" : "Take no new jobs; running ones finish"))
            }
        }
    }

    var detail: String {
        let m = machine
        var parts = [m.online ? m.state : "offline"]
        if let h = m.host, h.stale != true {
            if let c = h.cpuPercent { parts.append(String(format: "cpu %.0f%%", c)) }
            if let used = h.memUsed, let total = h.memTotal, total > 0 {
                parts.append(String(format: "mem %.1f/%.0f GiB", Double(used) / 1_073_741_824, Double(total) / 1_073_741_824))
            }
        } else {
            parts.append(Format.budget(m.budget))
        }
        if let n = m.jobs?.count, n > 0 { parts.append(n == 1 ? "1 job" : "\(n) jobs") }
        return parts.joined(separator: " · ")
    }
}

@MainActor
private struct Footer: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        HStack {
            Button("Open Pitlane") { model.open(nil) }
                .keyboardShortcut("o")
                .disabled(model.links == nil)
            Spacer()
            Button("Quit") { NSApp.terminate(nil) }
                .keyboardShortcut("q")
        }
        .padding(.horizontal, 12)
        .padding(.vertical, 8)
    }
}
