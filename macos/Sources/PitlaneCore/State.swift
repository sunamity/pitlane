import Foundation

/// What the app knows about the server: jobs, pending approvals, machines. The monitor fills it
/// from the list endpoints and keeps it current from the event stream; the menu and the icon
/// are functions of it.
public struct MonitorState: Equatable, Sendable {
    public enum Connection: Equatable, Sendable {
        case signedOut
        case connecting
        case live
        /// Not connected; the reason, in plain words. The monitor keeps retrying.
        case offline(String)
    }

    public var connection = Connection.signedOut
    public var server = ""
    public var capabilities: Capabilities?
    /// Recent jobs by id: every active one and the newest finished ones.
    public var jobs: [String: Job] = [:]
    /// Pending approvals by id.
    public var approvals: [String: Approval] = [:]
    public var machines: [String: Machine] = [:]
    /// This Mac's machine name on the server (its agent joined it), if it is one.
    public var thisMachineName: String?
    /// Failures that finished up to here were seen (the menu was opened).
    public var failuresSeenUntil: Date?

    public init() {}

    /// How many finished jobs are kept (all active ones are).
    public static let keepFinished = 60

    // ---- derived ----

    public var host: String { URL(string: server)?.host ?? server }

    public var thisMachine: Machine? { thisMachineName.flatMap { machines[$0] } }

    public func jobs(_ scope: JobScope, _ identity: Identity) -> [Job] {
        jobs.values.filter { identity.includes($0, scope: scope) }
    }

    /// Running jobs first (longest running first), then queued ones (oldest first).
    public func active(_ scope: JobScope, _ identity: Identity) -> [Job] {
        jobs(scope, identity).filter(\.isActive).sorted { a, b in
            if (a.state == JobState.running) != (b.state == JobState.running) { return a.state == JobState.running }
            let ta = a.startedAt ?? a.createdAt, tb = b.startedAt ?? b.createdAt
            return ta != tb ? ta < tb : a.seq < b.seq
        }
    }

    /// Finished jobs, newest first.
    public func recent(_ scope: JobScope, _ identity: Identity, limit: Int = 5) -> [Job] {
        Array(jobs(scope, identity).filter(\.isFinal).sorted(by: MonitorState.newestFinishedFirst).prefix(limit))
    }

    /// Pending approvals, newest request first.
    public var pendingApprovals: [Approval] {
        approvals.values.filter(\.isPending).sorted { ($0.requestedAt ?? $0.updatedAt) > ($1.requestedAt ?? $1.updatedAt) }
    }

    public func icon(_ scope: JobScope, _ identity: Identity) -> IconState {
        let mine = jobs(scope, identity)
        let latest = mine.filter(\.isFinal).sorted(by: MonitorState.newestFinishedFirst).first
        var failed = false
        if let j = latest, j.isFailure {
            let at = j.finishedAt ?? j.latest
            failed = failuresSeenUntil.map { at > $0 } ?? true
        }
        return IconState(approvals: pendingApprovals.count, running: mine.contains { $0.state == JobState.running },
                         failed: failed, online: connection == .live)
    }

    static func newestFinishedFirst(_ a: Job, _ b: Job) -> Bool {
        let ta = a.finishedAt ?? a.latest, tb = b.finishedAt ?? b.latest
        return ta != tb ? ta > tb : a.seq > b.seq
    }

    // ---- changes ----

    /// Takes a job as the server returned it.
    public mutating func upsert(_ job: Job) {
        jobs[job.id] = job
        prune()
    }

    /// Replaces the jobs with a fresh read: the active jobs and the newest ones.
    public mutating func replaceJobs(_ list: [Job]) {
        jobs = Dictionary(list.map { ($0.id, $0) }, uniquingKeysWith: { a, b in a.latest >= b.latest ? a : b })
        prune()
    }

    /// Keeps every active job and the newest keepFinished finished ones.
    mutating func prune() {
        let finished = jobs.values.filter { !$0.isActive }.sorted(by: MonitorState.newestFinishedFirst)
        for j in finished.dropFirst(MonitorState.keepFinished) { jobs[j.id] = nil }
    }

    /// Replaces the pending approvals; returns those whose request is new (not pending before).
    @discardableResult
    public mutating func replaceApprovals(_ list: [Approval]) -> (new: [Approval], gone: [Approval]) {
        let before = approvals
        approvals = Dictionary(list.filter(\.isPending).map { ($0.id, $0) }, uniquingKeysWith: { a, _ in a })
        let beforeKeys = Set(before.values.map(\.requestKey))
        let new = approvals.values.filter { !beforeKeys.contains($0.requestKey) }.sorted { $0.id < $1.id }
        let afterKeys = Set(approvals.values.map(\.requestKey))
        let gone = before.values.filter { !afterKeys.contains($0.requestKey) }.sorted { $0.id < $1.id }
        return (new, gone)
    }

    public mutating func replaceMachines(_ list: [Machine]) {
        machines = Dictionary(list.map { ($0.name, $0) }, uniquingKeysWith: { a, _ in a })
    }
}

/// The menu bar icon: a plain mark when idle, a dot while jobs run, a red mark when the last job
/// failed, and the number of approvals waiting.
public struct IconState: Equatable, Sendable {
    public var approvals: Int
    public var running: Bool
    public var failed: Bool
    public var online: Bool

    public init(approvals: Int = 0, running: Bool = false, failed: Bool = false, online: Bool = true) {
        self.approvals = approvals
        self.running = running
        self.failed = failed
        self.online = online
    }

    /// The badge next to the icon: the approvals waiting, if any.
    public var badge: String? { approvals > 0 ? String(approvals) : nil }

    /// What VoiceOver and the tooltip say.
    public var summary: String {
        var parts = [String]()
        if !online { parts.append("offline") }
        if approvals > 0 { parts.append(approvals == 1 ? "1 approval waiting" : "\(approvals) approvals waiting") }
        if failed { parts.append("last job failed") }
        if running { parts.append("jobs running") }
        return "Pitlane" + (parts.isEmpty ? "" : ": " + parts.joined(separator: ", "))
    }
}

/// What to read again after an event.
public enum Refresh: Hashable, Sendable {
    case job(String)
    case approvals
    case machines
    case work(project: String)
    case me
}

public enum Reducer {
    /// The reads an event calls for. Events carry ids, not the objects (approval events carry no
    /// titles at all), so the app reads what changed.
    public static func refreshes(for ev: Event, thisMachine: String?, watchesWork: Bool) -> [Refresh] {
        var out = [Refresh]()
        let t = ev.type
        if t.hasPrefix("job.") {
            if let id = ev.jobId { out.append(.job(id)) }
            // This Mac's free capacity and running jobs change with its jobs.
            if let m = thisMachine, ev.machine == m, t != EventType.jobQueued { out.append(.machines) }
        } else if t.hasPrefix("machine.") {
            out.append(.machines)
        } else if t.hasPrefix("approval.") {
            out.append(.approvals)
        } else if t.hasPrefix("attachment.") {
            // An issue's attachment is no approval's; an approval's changes its evidence, which a
            // decision names.
            if ev.data?["issue"] == nil { out.append(.approvals) }
        } else if t == EventType.workUpdated {
            // A sync can ask for an approval (vcs.approval_label) or move a subject's head.
            out.append(.approvals)
            if watchesWork, let p = ev.project { out.append(.work(project: p)) }
        } else if t == EventType.tokenRevoked {
            out.append(.me)
        }
        return out
    }
}
