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

/// What the app may do from the menu with its token, and why not. The app never decides
/// approvals: their rows and notifications open the approval in the web UI, where a person
/// decides as themselves.
public struct Capabilities: Equatable, Sendable {
    public var scopes: [String]
    /// The token's name (session.me).
    public var tokenName: String

    public init(scopes: [String], tokenName: String) {
        self.scopes = scopes
        self.tokenName = tokenName
    }

    public var canRead: Bool { Scope.allows(scopes, .read) }

    /// machines.pause / machines.resume: operate.
    public var canOperateMachines: Bool { Scope.allows(scopes, .operate) }

    /// jobs.cancel: operate for any job; submit for the token's own (the app's token submits
    /// none, so in practice operate).
    public func canCancel(_ job: Job) -> Bool {
        Scope.allows(scopes, .operate) || Scope.allows(scopes, .submit) && job.submittedBy.caseInsensitiveCompare(tokenName) == .orderedSame
    }

    public var machinesBlocked: String? {
        canOperateMachines ? nil : "Pausing a machine needs the operate scope; this token has \(Capabilities.describe(scopes))."
    }

    public func cancelBlocked(_ job: Job) -> String? {
        canCancel(job) ? nil : "Cancelling needs the operate scope; this token has \(Capabilities.describe(scopes))."
    }

    public static func describe(_ scopes: [String]) -> String {
        scopes.isEmpty ? "no scope" : scopes.joined(separator: ", ")
    }
}
