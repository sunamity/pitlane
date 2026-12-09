import Foundation

/// Token scopes, lowest first: each implies the ones before it (api.PersonScopes).
public enum Scope: String, CaseIterable, Comparable, Sendable {
    case read, submit, operate, admin

    public static func < (a: Scope, b: Scope) -> Bool {
        allCases.firstIndex(of: a)! < allCases.firstIndex(of: b)!
    }

    /// Whether a token with these scopes holds `need` (api.ScopeAllows).
    public static func allows(_ scopes: [String], _ need: Scope) -> Bool {
        scopes.compactMap(Scope.init(rawValue:)).contains { $0 >= need }
    }

    /// The highest person scope of a token, if any.
    public static func highest(_ scopes: [String]) -> Scope? {
        scopes.compactMap(Scope.init(rawValue:)).max()
    }
}

/// What the app may do from the menu with its token, and why not.
public struct Capabilities: Equatable, Sendable {
    public var scopes: [String]
    /// The token's name (session.me).
    public var tokenName: String
    /// Whether a web session opened with this token may decide approvals (session.get people).
    /// nil: not known yet.
    public var mayDecide: Bool?
    /// Where to decide instead, when this login may not (session.get decide_hint).
    public var decideHint: String?

    public init(scopes: [String], tokenName: String, mayDecide: Bool? = nil, decideHint: String? = nil) {
        self.scopes = scopes
        self.tokenName = tokenName
        self.mayDecide = mayDecide
        self.decideHint = decideHint
    }

    public var canRead: Bool { Scope.allows(scopes, .read) }

    /// approvals.decide: operate, and a login the server lets decide.
    public var canDecide: Bool { Scope.allows(scopes, .operate) && mayDecide != false }

    /// machines.pause / machines.resume: operate.
    public var canOperateMachines: Bool { Scope.allows(scopes, .operate) }

    /// jobs.cancel: operate for any job; submit for the token's own.
    public func canCancel(_ job: Job) -> Bool {
        Scope.allows(scopes, .operate) || Scope.allows(scopes, .submit) && job.submittedBy.caseInsensitiveCompare(tokenName) == .orderedSame
    }

    /// The reason a decision button is off, in plain words; nil when it is on.
    public var decideBlocked: String? {
        if !Scope.allows(scopes, .operate) {
            return "Approving needs a token with the operate scope; this token has \(Capabilities.describe(scopes))."
        }
        if mayDecide == false {
            return "This server lets only a person signed in to its web UI decide approvals" + (decideHint.map { ": \($0)" } ?? ".")
        }
        return nil
    }

    public var machinesBlocked: String? {
        canOperateMachines ? nil : "Pausing a machine needs the operate scope; this token has \(Capabilities.describe(scopes))."
    }

    public func cancelBlocked(_ job: Job) -> String? {
        if canCancel(job) { return nil }
        if Scope.allows(scopes, .submit) {
            return "This token may cancel only its own jobs; cancelling others' needs the operate scope."
        }
        return "Cancelling needs the submit scope (own jobs) or operate (any job); this token has \(Capabilities.describe(scopes))."
    }

    public static func describe(_ scopes: [String]) -> String {
        scopes.isEmpty ? "no scope" : scopes.joined(separator: ", ")
    }
}
