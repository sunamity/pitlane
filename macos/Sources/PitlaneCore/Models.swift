import Foundation

// The server's wire types (internal/api in the Go code), as far as the app reads them. Unknown
// keys are ignored, and every field the server may leave out (omitempty) is optional, so a newer
// server does not break the app.

public enum JobState {
    public static let queued = "queued"
    public static let running = "running"
    public static let passed = "passed"
    public static let failed = "failed"
    public static let cancelled = "cancelled"
    public static let withdrawn = "withdrawn"
    public static let lost = "lost"
    public static let error = "error"

    /// A terminal state (api.Final).
    public static func isFinal(_ s: String) -> Bool {
        [passed, failed, cancelled, withdrawn, lost, error].contains(s)
    }

    /// A failure: failed, error or lost (api.Failed).
    public static func isFailure(_ s: String) -> Bool {
        [failed, error, lost].contains(s)
    }

    public static func isActive(_ s: String) -> Bool { s == queued || s == running }
}

public struct Job: Codable, Equatable, Identifiable, Sendable {
    public var id: String
    public var seq: Int64
    public var project: String
    public var scope: String
    public var commit: String
    public var labels: [String: String]?
    public var title: String?
    public var branch: String?
    public var repo: String?
    public var state: String
    public var attempt: Int?
    public var machine: String?
    public var exitCode: Int?
    public var reason: String?
    public var submittedBy: String
    public var createdAt: Date
    public var startedAt: Date?
    public var finishedAt: Date?
    public var cancelRequested: Bool?
    public var phase: String?

    enum CodingKeys: String, CodingKey {
        case id, seq, project, scope, commit, labels, title, branch, repo, state, attempt, machine, reason, phase
        case exitCode = "exit_code"
        case submittedBy = "submitted_by"
        case createdAt = "created_at"
        case startedAt = "started_at"
        case finishedAt = "finished_at"
        case cancelRequested = "cancel_requested"
    }

    public init(id: String, seq: Int64 = 0, project: String, scope: String, commit: String = "", labels: [String: String]? = nil,
                title: String? = nil, branch: String? = nil, state: String, machine: String? = nil, exitCode: Int? = nil,
                reason: String? = nil, submittedBy: String, createdAt: Date, startedAt: Date? = nil, finishedAt: Date? = nil) {
        self.id = id
        self.seq = seq
        self.project = project
        self.scope = scope
        self.commit = commit
        self.labels = labels
        self.title = title
        self.branch = branch
        self.state = state
        self.machine = machine
        self.exitCode = exitCode
        self.reason = reason
        self.submittedBy = submittedBy
        self.createdAt = createdAt
        self.startedAt = startedAt
        self.finishedAt = finishedAt
    }

    /// What the job ran on: its branch (or branch label), else a short commit.
    public var ref: String {
        if let b = branch, !b.isEmpty { return b }
        if let b = labels?["branch"], !b.isEmpty { return b }
        return String(commit.prefix(8))
    }

    /// The latest of its created, started and finished times.
    public var latest: Date {
        [createdAt, startedAt, finishedAt].compactMap { $0 }.max() ?? createdAt
    }

    public var isActive: Bool { JobState.isActive(state) }
    public var isFinal: Bool { JobState.isFinal(state) }
    public var isFailure: Bool { JobState.isFailure(state) }
}

public struct Budget: Codable, Equatable, Sendable {
    public var cpus: Double
    public var memory: String

    public init(cpus: Double, memory: String) {
        self.cpus = cpus
        self.memory = memory
    }
}

public struct HostStats: Codable, Equatable, Sendable {
    public var stale: Bool?
    public var cpuPercent: Double?
    public var cpus: Int?
    public var memTotal: Int64?
    public var memUsed: Int64?
    /// The disk jobs fill: Docker's data disk, its VM's on a Mac. Absent from older agents.
    public var diskTotal: Int64?
    public var diskFree: Int64?
    /// The Mac's own disk, when it is not the one jobs fill (the runtime is a VM); on a Windows
    /// PC (WSL2) the Windows drive, named by hostDiskName.
    public var hostDiskTotal: Int64?
    public var hostDiskFree: Int64?
    public var hostDiskName: String?

    enum CodingKeys: String, CodingKey {
        case stale, cpus
        case cpuPercent = "cpu_percent"
        case memTotal = "mem_total"
        case memUsed = "mem_used"
        case diskTotal = "disk_total"
        case diskFree = "disk_free"
        case hostDiskTotal = "host_disk_total"
        case hostDiskFree = "host_disk_free"
        case hostDiskName = "host_disk_name"
    }

    public init(stale: Bool? = nil, cpuPercent: Double? = nil, cpus: Int? = nil, memTotal: Int64? = nil, memUsed: Int64? = nil,
                diskTotal: Int64? = nil, diskFree: Int64? = nil, hostDiskTotal: Int64? = nil, hostDiskFree: Int64? = nil,
                hostDiskName: String? = nil) {
        self.stale = stale
        self.cpuPercent = cpuPercent
        self.cpus = cpus
        self.memTotal = memTotal
        self.memUsed = memUsed
        self.diskTotal = diskTotal
        self.diskFree = diskFree
        self.hostDiskTotal = hostDiskTotal
        self.hostDiskFree = hostDiskFree
        self.hostDiskName = hostDiskName
    }
}

/// A machine's disk for jobs against the server's min_free_disk (Machine.diskState).
public enum DiskState {
    /// Below twice the floor: it still takes jobs.
    public static let low = "low"
    /// Below the floor: it takes no new jobs; running ones go on.
    public static let critical = "critical"
}

public enum MachineState {
    public static let active = "active"
    public static let draining = "draining"
    public static let paused = "paused"
}

public struct Machine: Codable, Equatable, Identifiable, Sendable {
    public var name: String
    public var budget: Budget
    public var labels: [String]?
    public var platform: String?
    public var version: String?
    public var state: String
    public var online: Bool
    public var waiting: Bool?
    public var jobs: [String]?
    public var freeCpus: Double?
    public var freeMemory: Int64?
    public var lastSeen: Date?
    public var host: HostStats?
    /// The server's min_free_disk, bytes, and the disk jobs fill against it (DiskState). Absent
    /// from older servers, when the floor is off, and while there is room.
    public var minFreeDisk: Int64?
    public var diskState: String?
    /// Why the machine takes no jobs while its container runtime does not answer ("Docker not
    /// responding: …"). Absent while healthy and from older servers.
    public var unhealthy: String?
    /// Infrastructure errors in a row, and the quarantine they put the machine in.
    public var infraErrors: Int?
    public var quarantine: Quarantine?
    /// Who last paused, drained or resumed the machine, and when.
    public var stateBy: String?
    public var stateAt: Date?

    public var id: String { name }

    enum CodingKeys: String, CodingKey {
        case name, budget, labels, platform, version, state, online, waiting, jobs, host
        case freeCpus = "free_cpus"
        case freeMemory = "free_memory"
        case lastSeen = "last_seen"
        case minFreeDisk = "min_free_disk"
        case diskState = "disk_state"
        case unhealthy, quarantine
        case infraErrors = "infra_errors"
        case stateBy = "state_by"
        case stateAt = "state_at"
    }

    public init(name: String, budget: Budget, state: String, online: Bool, jobs: [String]? = nil) {
        self.name = name
        self.budget = budget
        self.state = state
        self.online = online
        self.jobs = jobs
    }

    /// Takes no new jobs: paused or draining.
    public var isPaused: Bool { state == MachineState.paused || state == MachineState.draining }
}

/// A machine held back after infrastructure errors in a row. Until it, the machine takes no
/// jobs; after it, one trial job (trial), which lifts the quarantine once its command starts.
public struct Quarantine: Codable, Equatable, Sendable {
    public var reason: String?
    public var since: Date?
    public var until: Date?
    public var wait: String?
    public var trial: Bool?

    public init(reason: String? = nil, until: Date? = nil, trial: Bool? = nil) {
        self.reason = reason
        self.until = until
        self.trial = trial
    }
}

public struct WorkAgent: Codable, Equatable, Sendable {
    public var agent: String?
    public var session: String?
    public var sessionTitle: String?
    public var model: String?
    public var link: String?

    enum CodingKeys: String, CodingKey {
        case agent, session, model, link
        case sessionTitle = "session_title"
    }

    public init(agent: String? = nil, session: String? = nil, sessionTitle: String? = nil) {
        self.agent = agent
        self.session = session
        self.sessionTitle = sessionTitle
    }
}

public enum ApprovalState {
    public static let draft = "draft"
    public static let pending = "pending"
    public static let approved = "approved"
    public static let changesRequested = "changes_requested"
}

public struct ApprovalDecision: Codable, Equatable, Sendable {
    public var decision: String
    public var by: String
    public var at: Date
    public var comment: String?
}

public struct Approval: Codable, Equatable, Identifiable, Sendable {
    public var id: String
    public var project: String
    public var subject: String
    public var pr: Int?
    public var branch: String?
    public var title: String?
    public var url: String?
    public var prState: String?
    public var agent: WorkAgent?
    public var state: String
    public var round: Int
    public var request: Int?
    public var evidence: Int
    public var summary: String?
    public var requestedBy: String?
    public var requestedAt: Date?
    public var requestSha: String?
    public var decision: ApprovalDecision?
    public var headSha: String?
    public var stale: Bool?
    public var updatedAt: Date

    enum CodingKeys: String, CodingKey {
        case id, project, subject, pr, branch, title, url, agent, state, round, request, evidence, summary, decision, stale
        case prState = "pr_state"
        case requestedBy = "requested_by"
        case requestedAt = "requested_at"
        case requestSha = "request_sha"
        case headSha = "head_sha"
        case updatedAt = "updated_at"
    }

    public init(id: String, project: String, subject: String, title: String? = nil, agent: WorkAgent? = nil, state: String,
                round: Int = 1, request: Int? = 1, evidence: Int = 0, requestedBy: String? = nil, requestedAt: Date? = nil,
                headSha: String? = nil, updatedAt: Date) {
        self.id = id
        self.project = project
        self.subject = subject
        self.title = title
        self.agent = agent
        self.state = state
        self.round = round
        self.request = request
        self.evidence = evidence
        self.requestedBy = requestedBy
        self.requestedAt = requestedAt
        self.headSha = headSha
        self.updatedAt = updatedAt
    }

    public var isPending: Bool { state == ApprovalState.pending }

    /// What it is about, for people: its title, else the pull request or branch.
    public var displayTitle: String {
        if let t = title, !t.isEmpty { return t }
        if let n = pr, n > 0 { return "#\(n)" }
        if let b = branch, !b.isEmpty { return b }
        return subject
    }

    /// Who asked: the agent of the request, else the token that requested it.
    public var requester: String {
        if let a = agent?.agent, !a.isEmpty { return a }
        if let r = requestedBy, !r.isEmpty { return r }
        return "An agent"
    }

    /// A unique key of this request: a new request (or round) of the same subject is another.
    public var requestKey: String { "\(id)/\(round)/\(request ?? 0)" }
}

public struct Event: Codable, Equatable, Sendable {
    public var seq: Int64
    public var type: String
    public var at: Date
    public var actor: String?
    public var jobId: String?
    public var machine: String?
    public var project: String?
    public var labels: [String: String]?
    public var data: [String: JSONValue]?

    enum CodingKeys: String, CodingKey {
        case seq, type, at, actor, machine, project, labels, data
        case jobId = "job_id"
    }

    public init(seq: Int64, type: String, at: Date, actor: String? = nil, jobId: String? = nil, machine: String? = nil,
                project: String? = nil, data: [String: JSONValue]? = nil) {
        self.seq = seq
        self.type = type
        self.at = at
        self.actor = actor
        self.jobId = jobId
        self.machine = machine
        self.project = project
        self.data = data
    }
}

/// Event types the app follows (api.Ev*).
public enum EventType {
    public static let jobQueued = "job.queued"
    public static let jobStarted = "job.started"
    public static let jobRequeued = "job.requeued"
    public static let jobFinished = "job.finished"
    public static let jobCancelRequested = "job.cancel_requested"
    public static let jobPreempted = "job.preempted"
    public static let machineJoined = "machine.joined"
    public static let machineState = "machine.state"
    public static let machineRemoved = "machine.removed"
    public static let machineBudget = "machine.budget"
    public static let machineDiskLow = "machine.disk_low"
    public static let machineDiskOK = "machine.disk_ok"
    public static let machineUnhealthy = "machine.unhealthy"
    public static let machineHealthy = "machine.healthy"
    public static let machineQuarantined = "machine.quarantined"
    public static let machineUnquarantined = "machine.unquarantined"
    public static let approvalRequested = "approval.requested"
    public static let approvalWithdrawn = "approval.withdrawn"
    public static let approvalDecided = "approval.decided"
    public static let attachmentAdded = "attachment.added"
    public static let attachmentDeleted = "attachment.deleted"
    public static let workUpdated = "work.updated"
    public static let tokenRevoked = "token.revoked"

    /// What the app asks the stream for (the types query parameter).
    public static let followed = [
        jobQueued, jobStarted, jobRequeued, jobFinished, jobCancelRequested, jobPreempted,
        machineJoined, machineState, machineRemoved, machineBudget, machineDiskLow, machineDiskOK,
        machineUnhealthy, machineHealthy, machineQuarantined, machineUnquarantined,
        approvalRequested, approvalWithdrawn, approvalDecided, attachmentAdded, attachmentDeleted,
        workUpdated, tokenRevoked,
    ]
}

/// session.me: who the token is.
public struct Me: Codable, Equatable, Sendable {
    public var name: String
    public var scopes: [String]
    public var kind: String
    public var machine: String?
    public var auth: String?

    public init(name: String, scopes: [String], kind: String = "token") {
        self.name = name
        self.scopes = scopes
        self.kind = kind
    }
}

public struct CancelResult: Codable, Equatable, Sendable {
    public var cancelled: [String]?
    public var stopping: [String]?
}

/// A project, as far as the app needs it: its name and whether it has a Work view.
public struct Project: Codable, Equatable, Sendable {
    public struct Spec: Codable, Equatable, Sendable {
        public struct VCS: Codable, Equatable, Sendable {
            public var repo: String?
        }

        public var vcs: VCS?
    }

    public var name: String
    public var spec: Spec?

    public var hasVCS: Bool { spec?.vcs != nil }
}

// ---- work (pull requests by stage) ----

public enum WorkStageName {
    public static let merged = "merged"
    public static let released = "released"
}

public struct WorkItem: Codable, Equatable, Sendable {
    public var key: String
    public var stage: String
    public var number: Int?
    public var title: String
    public var author: String?
    public var url: String?
    public var branch: String?
    public var mergedAt: Date?
    public var releasedIn: String?

    enum CodingKeys: String, CodingKey {
        case key, stage, number, title, author, url, branch
        case mergedAt = "merged_at"
        case releasedIn = "released_in"
    }

    public init(key: String, stage: String, number: Int? = nil, title: String, mergedAt: Date? = nil, releasedIn: String? = nil) {
        self.key = key
        self.stage = stage
        self.number = number
        self.title = title
        self.mergedAt = mergedAt
        self.releasedIn = releasedIn
    }
}

public struct WorkStage: Codable, Equatable, Sendable {
    public var stage: String
    public var items: [WorkItem]

    public init(stage: String, items: [WorkItem]) {
        self.stage = stage
        self.items = items
    }
}

public struct Work: Codable, Equatable, Sendable {
    public var project: String
    public var stages: [WorkStage]

    public init(project: String, stages: [WorkStage]) {
        self.project = project
        self.stages = stages
    }

    public var items: [WorkItem] { stages.flatMap(\.items) }
}

/// The server's error body (api.Error).
public struct APIErrorBody: Codable, Equatable, Sendable {
    public var code: String
    public var message: String
    public var next: String?
}
