import Foundation

/// Which jobs the menu, the icon and the job notifications are about.
public enum JobScope: String, Codable, CaseIterable, Sendable {
    /// Jobs submitted by one of "your" tokens (Identity).
    case mine
    case all
}

/// The app's settings (the token itself is in the Keychain, never here). Every field has a
/// default, and a stored copy missing a field (an older version wrote it) takes the default.
public struct AppSettings: Codable, Equatable, Sendable {
    /// The server, e.g. http://pitlane.example.ts.net:7420.
    public var server = ""
    /// The web UI's address when it is not the server's (a tunnel's https address); empty: the
    /// server's.
    public var webURL = ""
    public var jobScope = JobScope.mine
    /// More token names whose jobs are yours, besides the app's token and the CLI login's.
    public var extraNames: [String] = []

    public var notifyApprovalRequested = true
    public var notifyJobFailed = true
    public var notifyJobPassed = false
    public var notifyPRMerged = true
    public var notifyReleasePublished = true
    public var notifyMachineStopped = false
    public var notifyDiskLow = true

    public init() {}

    enum CodingKeys: String, CodingKey {
        case server, webURL, jobScope, extraNames
        case notifyApprovalRequested, notifyJobFailed, notifyJobPassed, notifyPRMerged, notifyReleasePublished, notifyMachineStopped
        case notifyDiskLow
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        let d = AppSettings()
        server = try c.decodeIfPresent(String.self, forKey: .server) ?? d.server
        webURL = try c.decodeIfPresent(String.self, forKey: .webURL) ?? d.webURL
        jobScope = (try? c.decodeIfPresent(JobScope.self, forKey: .jobScope)) ?? d.jobScope
        extraNames = try c.decodeIfPresent([String].self, forKey: .extraNames) ?? d.extraNames
        notifyApprovalRequested = try c.decodeIfPresent(Bool.self, forKey: .notifyApprovalRequested) ?? d.notifyApprovalRequested
        notifyJobFailed = try c.decodeIfPresent(Bool.self, forKey: .notifyJobFailed) ?? d.notifyJobFailed
        notifyJobPassed = try c.decodeIfPresent(Bool.self, forKey: .notifyJobPassed) ?? d.notifyJobPassed
        notifyPRMerged = try c.decodeIfPresent(Bool.self, forKey: .notifyPRMerged) ?? d.notifyPRMerged
        notifyReleasePublished = try c.decodeIfPresent(Bool.self, forKey: .notifyReleasePublished) ?? d.notifyReleasePublished
        notifyMachineStopped = try c.decodeIfPresent(Bool.self, forKey: .notifyMachineStopped) ?? d.notifyMachineStopped
        notifyDiskLow = try c.decodeIfPresent(Bool.self, forKey: .notifyDiskLow) ?? d.notifyDiskLow
    }

    /// The extra names as typed in Settings: comma- or space-separated.
    public static func parseNames(_ text: String) -> [String] {
        var seen = Set<String>()
        return text.split(whereSeparator: { $0 == "," || $0 == " " || $0 == "\n" })
            .map { $0.trimmingCharacters(in: .whitespaces) }
            .filter { !$0.isEmpty && seen.insert($0.lowercased()).inserted }
    }

    public var watchesWork: Bool { notifyPRMerged || notifyReleasePublished }
}

/// Who "you" are, for "your jobs": the token names whose jobs are yours. A job records the name
/// of the token that submitted it (submitted_by) and nothing about a person, so the app counts
/// as yours the jobs of the app's own token, of the pitlane CLI's login on this Mac (what your
/// shell and the agents you start from it submit with) and of any names added in Settings.
/// Names compare without regard to case, as the server compares submitters.
public struct Identity: Equatable, Sendable {
    public private(set) var names: [String]

    public init(names: [String]) {
        var seen = Set<String>()
        self.names = names.filter { !$0.isEmpty && seen.insert($0.lowercased()).inserted }
    }

    public init(appToken: String?, cliLogin: String?, extra: [String]) {
        self.init(names: [appToken, cliLogin].compactMap { $0 } + extra)
    }

    public func owns(_ job: Job) -> Bool {
        names.contains { $0.caseInsensitiveCompare(job.submittedBy) == .orderedSame }
    }

    /// Whether a job counts under the scope.
    public func includes(_ job: Job, scope: JobScope) -> Bool {
        scope == .all || owns(job)
    }
}
