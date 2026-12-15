import Foundation

/// A notification the app should post. The app turns it into a UNNotificationRequest; clicking
/// it (or an approval's Open action) opens `url` in the web UI.
public struct PlannedNotification: Equatable, Sendable {
    public enum Kind: String, CaseIterable, Sendable {
        case approvalRequested
        case jobFailed
        case jobPassed
        case prMerged
        case releasePublished
        case machineStopped
        case diskLow
    }

    /// Unique per thing notified about, so the same thing is never notified twice (and a
    /// decided approval's notification can be withdrawn).
    public var id: String
    public var kind: Kind
    public var title: String
    public var body: String
    public var url: URL?

    public init(id: String, kind: Kind, title: String, body: String, url: URL?) {
        self.id = id
        self.kind = kind
        self.title = title
        self.body = body
        self.url = url
    }

    public static func approvalID(for a: Approval) -> String { "approval:" + a.requestKey }
}

/// Which change gives which notification, under the settings. Pure functions: the monitor
/// calls them with what it read before and after an event.
public enum NotificationRules {
    /// Events older than this (replayed after the Mac slept, say) notify nobody: they are news
    /// no more. The menu still shows their outcome.
    public static let maxAge: TimeInterval = 10 * 60

    public static func fresh(_ at: Date, now: Date) -> Bool { now.timeIntervalSince(at) <= maxAge }

    /// A job finished: "your job failed" (or passed, when that is on). Only final jobs, only
    /// failures and passes (a cancelled or withdrawn job was someone's choice), and under "Only
    /// my jobs" only the identity's.
    public static func jobFinished(_ job: Job, settings: AppSettings, identity: Identity, links: WebLinks?) -> PlannedNotification? {
        guard job.isFinal, identity.includes(job, scope: settings.jobScope) else { return nil }
        let failed = job.isFailure
        guard failed ? settings.notifyJobFailed : (job.state == JobState.passed && settings.notifyJobPassed) else { return nil }
        let what = "\(job.project) \(job.scope)"
        var title: String
        switch job.state {
        case JobState.passed: title = "Passed: \(what)"
        case JobState.lost: title = "Lost: \(what)"
        case JobState.error: title = "Error: \(what)"
        default: title = "Failed: \(what)"
        }
        if !identity.owns(job) { title += " (\(job.submittedBy))" }
        var body = job.ref
        if let t = job.title, !t.isEmpty { body = t + " · " + body }
        if failed {
            if let code = job.exitCode { body += " · exit \(code)" }
            if let r = job.reason, !r.isEmpty { body += " · " + r }
        }
        if let s = job.startedAt, let f = job.finishedAt { body += " · " + Format.duration(f.timeIntervalSince(s)) }
        return PlannedNotification(id: "job:" + job.id, kind: failed ? .jobFailed : .jobPassed, title: title, body: body,
                                   url: links?.job(job.id))
    }

    /// An approval waits for a person: "<agent> wants to <title>". It opens the approval in the
    /// web UI, where the person decides as themselves.
    public static func approvalRequested(_ a: Approval, settings: AppSettings, links: WebLinks?) -> PlannedNotification? {
        guard settings.notifyApprovalRequested, a.isPending else { return nil }
        var body = a.project
        if let n = a.pr, n > 0 { body += " #\(n)" } else if let b = a.branch, !b.isEmpty { body += " " + b }
        if let s = a.agent?.sessionTitle, !s.isEmpty { body += " · " + s }
        return PlannedNotification(id: PlannedNotification.approvalID(for: a), kind: .approvalRequested,
                                   title: "\(a.requester) wants to \(a.displayTitle)", body: body,
                                   url: links?.approval(a))
    }

    /// This Mac's agent stopped: it was online and is not any more.
    public static func machineStopped(before: Machine?, after: Machine?, settings: AppSettings, links: WebLinks?, now: Date) -> PlannedNotification? {
        guard settings.notifyMachineStopped, let b = before, b.online, after?.online != true else { return nil }
        let body = after == nil ? "The server no longer lists \(b.name)." : "The Pitlane agent on this Mac stopped reporting: no jobs run here until it is back."
        return PlannedNotification(id: "machine:\(b.name):\(Int(now.timeIntervalSince1970))", kind: .machineStopped,
                                   title: "This Mac stopped (\(b.name))", body: body, url: links?.machines)
    }

    /// This Mac's disk for jobs fell below the server's min_free_disk (machine.disk_low): it takes
    /// no new jobs until there is room. Once per drop: the server tells it again only after the
    /// disk had room (machine.disk_ok).
    public static func diskLow(_ ev: Event, thisMachine: String?, settings: AppSettings, links: WebLinks?) -> PlannedNotification? {
        guard settings.notifyDiskLow, ev.type == EventType.machineDiskLow, let m = ev.machine, m == thisMachine else { return nil }
        var body = "No new jobs run here until there is room; running ones go on."
        if let free = ev.data?["disk_free"]?.number {
            var what = "\(Format.gib(Int64(free))) GiB free for jobs"
            if let floor = ev.data?["min_free_disk"]?.number { what += ", needs \(Format.gib(Int64(floor))) GiB" }
            body = what + ". " + body
        }
        return PlannedNotification(id: "disk:\(m):\(ev.seq)", kind: .diskLow, title: "This Mac is low on disk (\(m))", body: body,
                                   url: links?.machines)
    }

    /// Pull requests that merged and releases that were published since the earlier read of a
    /// project's Work view. A pull request the earlier read did not have counts only when it
    /// merged within maxAge (not one that scrolled into the sync window).
    public static func workChanges(before: Work, after: Work, settings: AppSettings, links: WebLinks?, now: Date) -> [PlannedNotification] {
        var out = [PlannedNotification]()
        var old = [String: WorkItem]()
        for i in before.items { old[i.key] = i }
        if settings.notifyPRMerged {
            for i in after.items where i.mergedAt != nil {
                let was = old[i.key]
                let newlyMerged = was.map { $0.mergedAt == nil } ?? fresh(i.mergedAt!, now: now)
                guard newlyMerged else { continue }
                let what = i.number.map { "#\($0)" } ?? i.branch ?? i.key
                out.append(PlannedNotification(id: "merged:\(after.project):\(i.key)", kind: .prMerged,
                                               title: "Merged: \(i.title)", body: "\(after.project) \(what)" + (i.author.map { " by \($0)" } ?? ""),
                                               url: i.url.flatMap(URL.init(string:)) ?? links?.work(project: after.project)))
            }
        }
        if settings.notifyReleasePublished {
            let oldTags = Set(before.items.compactMap(\.releasedIn).filter { !$0.isEmpty })
            var shipped = [String: [WorkItem]]()
            for i in after.items {
                guard let tag = i.releasedIn, !tag.isEmpty, !oldTags.contains(tag) else { continue }
                shipped[tag, default: []].append(i)
            }
            for (tag, items) in shipped.sorted(by: { $0.key < $1.key }) {
                let n = items.count
                out.append(PlannedNotification(id: "release:\(after.project):\(tag)", kind: .releasePublished,
                                               title: "Released \(tag) of \(after.project)",
                                               body: n == 1 ? "With \(items[0].title)" : "With \(n) pull requests",
                                               url: links?.work(project: after.project)))
            }
        }
        return out
    }
}
