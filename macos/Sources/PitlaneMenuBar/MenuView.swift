import AppKit
import PitlaneCore
import SwiftUI

/// The panel under the menu bar icon.
@MainActor
struct MenuView: View {
    @EnvironmentObject var model: AppModel
    @State private var height: CGFloat = 0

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
        .fixedSize(horizontal: false, vertical: true)
        .background(GeometryReader { g in Color.clear.preference(key: MenuHeight.self, value: g.size.height) })
        .onPreferenceChange(MenuHeight.self) { height = $0 }
        .background(FitWindow(height: height))
        .onAppear { model.menuOpened() }
    }
}

private struct MenuHeight: PreferenceKey {
    static var defaultValue: CGFloat = 0
    static func reduce(value: inout CGFloat, nextValue: () -> CGFloat) { value = max(value, nextValue()) }
}

/// Keeps the menu's window as tall as the menu. SwiftUI grows a MenuBarExtra window when its
/// content grows but does not shrink it again, and then centres the content in the empty space
/// (a list of jobs that empties leaves a panel that is mostly blank). The top edge stays put,
/// under the menu bar.
@MainActor
private struct FitWindow: NSViewRepresentable {
    let height: CGFloat

    func makeNSView(context: Context) -> NSView { NSView() }

    func updateNSView(_ view: NSView, context: Context) {
        let height = height
        DispatchQueue.main.async {
            guard height > 0, let w = view.window else { return }
            let content = w.contentRect(forFrameRect: w.frame)
            guard abs(content.height - height) > 0.5 else { return }
            let fitted = NSRect(x: content.minX, y: content.maxY - height, width: content.width, height: height)
            w.setFrame(w.frameRect(forContentRect: fitted), display: true)
        }
    }
}

@MainActor
private struct Header: View {
    @EnvironmentObject var model: AppModel

    var body: some View {
        HStack(spacing: 6) {
            Text(title).font(.headline)
            if model.hasToken || !model.isMachine { // a friend's Mac needs no sign-in: no "signed out"
                Circle().fill(dotColor).frame(width: 7, height: 7)
                Text(status).foregroundStyle(.secondary).lineLimit(1)
            }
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
            if model.isMachine {
                OwnerSection(now: now)
            }
            if let why = model.tokenProblem {
                Notice(text: why, button: "Sign in again…") { SettingsWindow.show(model) }
            } else if !model.hasToken && model.isMachine {
                QuietLink(text: "Sign in to see the server's jobs\u{2026}") { SettingsWindow.show(model) }
            } else if !model.hasToken {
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
    @EnvironmentObject var model: AppModel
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
        .onTapGesture { model.open(url) }
    }
}

@MainActor
private struct ApprovalRow: View {
    @EnvironmentObject var model: AppModel
    let approval: Approval
    let now: Date

    var body: some View {
        let a = approval
        // The app never decides: the approval opens in the web UI, where you decide as yourself.
        HStack(spacing: 0) {
            LinkRow(url: model.links?.approval(a)) {
                Image(systemName: "hand.raised.fill").foregroundStyle(.orange)
                VStack(alignment: .leading, spacing: 1) {
                    Text(a.displayTitle).lineLimit(1)
                    Text(detail(a)).font(.caption).foregroundStyle(.secondary).lineLimit(1)
                }
                Spacer()
            }
            Button("Review\u{2026}") { model.review(a) }
                .help("Open this approval in the web UI, where you decide as yourself")
                .padding(.trailing, 12)
        }
        .padding(.bottom, 4)
    }

    func detail(_ a: Approval) -> String {
        var parts = [a.requester, a.project]
        if let n = a.pr, n > 0 { parts.append("#\(n)") } else if let b = a.branch, !b.isEmpty { parts.append(b) }
        if let t = a.requestedAt { parts.append(Format.ago(t, now: now)) }
        return parts.joined(separator: " \u{00B7} ")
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

/// This Mac's owner controls: when it takes jobs. They need no sign-in (the pitlane CLI writes
/// availability.yaml); signed in, the machine's row on the server follows.
@MainActor
private struct OwnerSection: View {
    @EnvironmentObject var model: AppModel
    let now: Date

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            SectionTitle("This Mac")
            VStack(alignment: .leading, spacing: 4) {
                if let o = model.owner {
                    HStack(spacing: 6) {
                        Circle().fill(color(o)).frame(width: 8, height: 8)
                        Text(o.summary(now: now)).lineLimit(1)
                    }
                    Text(o.detail).font(.caption).foregroundStyle(.secondary).lineLimit(2)
                } else if model.ownerError == nil && model.ownerControl != nil {
                    Text("Reading\u{2026}").foregroundStyle(.secondary)
                }
                if let err = model.ownerError ?? (model.ownerControl == nil ? AppModel.noCLI : nil) {
                    Text(err).font(.caption).foregroundStyle(.orange).fixedSize(horizontal: false, vertical: true)
                }
                HStack(spacing: 8) {
                    if model.owner?.isPaused == true {
                        Button("Resume") { model.ownerResume() }
                    } else {
                        // Also with no state read (a broken file): a pause writes it afresh.
                        Menu("Pause") {
                            Section("Running jobs go back to the queue") {
                                Button("Pause now") { model.ownerPause(.now) }
                                Button("Pause for 1 hour") { model.ownerPause(.forSeconds(3600)) }
                                Button("Pause until 08:00") { model.ownerPause(.forSeconds(OwnerCommand.untilMorning(now: Date()))) }
                            }
                            Section("Running jobs finish") {
                                Button("Pause after the running jobs") { model.ownerPause(.finish) }
                            }
                        }
                        .fixedSize()
                    }
                    Button("Working hours\u{2026}") { HoursWindow.show(model) }
                    Spacer()
                    if model.ownerBusy { ProgressView().controlSize(.small) }
                }
                .disabled(model.ownerControl == nil || model.ownerBusy)
                .padding(.top, 2)
            }
            .padding(.horizontal, 12)
            .padding(.vertical, 4)
            if let m = model.state.thisMachine {
                ThisMacRow(machine: m)
            }
        }
    }

    func color(_ o: OwnerStatus) -> Color {
        switch o.reason {
        case "paused": return .gray
        case "off_schedule": return Color(red: 0.36, green: 0.49, blue: 0.69)
        default: return Color(red: 0.18, green: 0.62, blue: 0.36)
        }
    }
}

/// A plain text button, for what a friend's Mac does not need.
@MainActor
private struct QuietLink: View {
    let text: String
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Text(text).font(.caption).foregroundStyle(.secondary)
        }
        .buttonStyle(.plain)
        .padding(.horizontal, 12)
        .padding(.vertical, 6)
    }
}

@MainActor
private struct ThisMacRow: View {
    @EnvironmentObject var model: AppModel
    let machine: Machine

    var body: some View {
        let m = machine
        LinkRow(url: model.links?.machines) {
            Image(systemName: "desktopcomputer").foregroundStyle(m.online ? Color.primary : .secondary)
            VStack(alignment: .leading, spacing: 1) {
                Text(m.name).lineLimit(1)
                Text(detail).font(.caption).foregroundStyle(.secondary).lineLimit(1)
            }
            Spacer()
            // The server's pause, next to the owner's: an admin's hold for everyone, which only
            // a person with the operate scope lifts. Without that scope there is nothing to press.
            if model.state.capabilities?.canOperateMachines == true {
                if model.busy.contains("machine") {
                    ProgressView().controlSize(.small)
                } else {
                    if m.quarantine != nil && !m.isPaused {
                        Button("Lift quarantine") { model.setThisMachinePaused(false) }
                            .help("Lift the quarantine: the scheduler gives this Mac jobs again now, without waiting for a trial job.")
                    } else {
                        Button(m.isPaused ? "Resume on server" : "Pause on server") { model.setThisMachinePaused(!m.isPaused) }
                            .help(m.isPaused
                                ? "Lift the server's pause: the scheduler gives this Mac jobs again (the owner's pause above still applies)."
                                : "Pause this Mac on the server: no new jobs until someone with the operate scope resumes it here, in the web UI or with pitlane machine resume. Running jobs finish.")
                    }
                }
            } else {
                Image(systemName: "chevron.right").font(.caption).foregroundStyle(.tertiary)
            }
        }
    }

    var detail: String {
        let m = machine
        var parts = [m.online ? m.state : "offline"]
        // Why the Mac takes no jobs comes first: the line is cut at the menu's width.
        if m.online, m.unhealthy != nil {
            parts.append("unhealthy: no jobs")
        }
        if let q = m.quarantine {
            if q.trial == true {
                parts.append("quarantined: next job is a trial")
            } else if let until = q.until {
                parts.append("quarantined until " + until.formatted(date: .omitted, time: .shortened))
            } else {
                parts.append("quarantined")
            }
        }
        if let h = m.host, h.stale != true {
            let disks = Format.disks(h, state: m.diskState)
            // A disk running out comes first: the line is cut at the menu's width.
            if m.diskState != nil, let d = disks { parts.append(d) }
            if let c = h.cpuPercent { parts.append(String(format: "cpu %.0f%%", c)) }
            if let used = h.memUsed, let total = h.memTotal, total > 0 {
                parts.append(String(format: "mem %.1f/%.0f GiB", Double(used) / 1_073_741_824, Double(total) / 1_073_741_824))
            }
            if m.diskState == nil, let d = disks { parts.append(d) }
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
