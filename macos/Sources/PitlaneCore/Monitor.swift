import Foundation

/// Keeps MonitorState current for one server and token: it reads the lists, follows the event
/// stream (reconnecting with backoff and Last-Event-ID), reads again what events change, and
/// says which notifications to post. The app shows `state` and posts what `onNotify` hands it.
@MainActor
public final class PitlaneMonitor {
    public private(set) var state = MonitorState() {
        didSet { if state != oldValue { onChange?(state) } }
    }

    public private(set) var settings: AppSettings
    public private(set) var identity = Identity(names: [])
    public private(set) var links: WebLinks?

    public var onChange: ((MonitorState) -> Void)?
    public var onNotify: ((PlannedNotification) -> Void)?
    /// Notification ids that no longer apply (an approval was decided): withdraw them.
    public var onRetract: (([String]) -> Void)?
    /// Every event the stream delivered, after it was handled (tests and logging).
    public var onEvent: ((Event) -> Void)?

    public var now: () -> Date = { Date() }
    public var readLocal: () -> LocalPitlane = { LocalPitlane.read() }
    /// How often this Mac's machine is read again (online or not: there is no event for that),
    /// and everything else.
    public var machinePoll: TimeInterval = 30
    public var fullPoll: TimeInterval = 300

    private let transport: HTTPTransport
    private var client: PitlaneClient?
    private var token = ""
    private var loginName: String?
    private var runTask: Task<Void, Never>?
    private var pollTask: Task<Void, Never>?
    private var lastSeq: Int64?
    private var backoff = Backoff()
    private var notified = Set<String>()
    private var work = [String: Work]()

    public init(settings: AppSettings, transport: HTTPTransport = URLSessionTransport()) {
        self.settings = settings
        self.transport = transport
    }

    public var isRunning: Bool { client != nil }

    // ---- lifecycle ----

    /// Connects with a token to the server in the settings; any earlier connection ends.
    public func start(token: String) {
        stop()
        let c = PitlaneClient(server: settings.server, token: token, transport: transport)
        client = c
        self.token = token
        var s = MonitorState()
        s.server = normalizeServer(settings.server)
        s.connection = .connecting
        state = s
        links = WebLinks(server: settings.server, override: settings.webURL)
        runTask = Task { [weak self] in await self?.run(c) }
    }

    /// Disconnects and forgets the state.
    public func stop() {
        runTask?.cancel()
        pollTask?.cancel()
        runTask = nil
        pollTask = nil
        if let c = client { Task { await c.endSession() } }
        client = nil
        lastSeq = nil
        loginName = nil
        backoff.reset()
        notified = []
        work = [:]
        state = MonitorState()
    }

    /// Takes new settings. A new server needs start() again; the rest applies at once.
    public func update(settings s: AppSettings) {
        settings = s
        links = WebLinks(server: s.server, override: s.webURL)
        updateIdentity()
    }

    /// The menu was opened: the failures so far were seen, the icon's red mark goes.
    public func markFailuresSeen() {
        state.failuresSeenUntil = now()
    }

    /// Reads everything again now (the menu's Retry).
    public func refresh() {
        guard let c = client else { return }
        if state.connection != .live {
            start(token: token)
            return
        }
        Task { [weak self] in try? await self?.reloadAll(c, notify: true) }
    }

    // ---- actions ----

    /// Approves (or requests changes to) a pending approval, as the person saw it.
    public func decide(approvalID: String, approve: Bool, comment: String? = nil) async throws {
        let c = try current()
        if let blocked = state.capabilities?.decideBlocked { throw APIError(status: 403, code: "forbidden", message: blocked) }
        if !approve, (comment ?? "").trimmingCharacters(in: .whitespacesAndNewlines).isEmpty {
            throw APIError(status: 400, code: "bad_request", message: "Say what should change: requesting changes needs a comment.")
        }
        var a = state.approvals[approvalID]
        if a == nil {
            applyApprovals(try await c.approvals(), notify: false)
            a = state.approvals[approvalID]
        }
        guard let approval = a else {
            throw APIError(status: 409, code: "conflict", message: "This approval is no longer waiting: it was decided, or a new request replaced it.")
        }
        _ = try await c.decide(approval, approve: approve, comment: comment)
        if live(c) { applyApprovals(try await c.approvals(), notify: false) }
    }

    public func cancel(jobID: String) async throws {
        let c = try current()
        if let j = state.jobs[jobID], let blocked = state.capabilities?.cancelBlocked(j) {
            throw APIError(status: 403, code: "forbidden", message: blocked)
        }
        _ = try await c.cancel(job: jobID)
        let j = try await c.job(jobID)
        if live(c) { state.upsert(j) }
    }

    /// Pauses (takes no new jobs; running ones finish) or resumes this Mac's machine.
    public func setThisMachinePaused(_ paused: Bool) async throws {
        let c = try current()
        guard let name = state.thisMachineName else {
            throw APIError(status: 404, code: "not_found", message: "This Mac is not a Pitlane machine of this server.")
        }
        if let blocked = state.capabilities?.machinesBlocked { throw APIError(status: 403, code: "forbidden", message: blocked) }
        let m: Machine
        if paused {
            m = try await c.pause(machine: name)
        } else {
            m = try await c.resume(machine: name)
        }
        if live(c) { state.machines[m.name] = m }
    }

    // ---- the loop ----

    private func current() throws -> PitlaneClient {
        guard let c = client else { throw APIError(status: 0, code: "signed_out", message: "Sign in first (Settings).") }
        return c
    }

    /// Whether c is still the connection (stop() or start() did not replace it).
    private func live(_ c: PitlaneClient) -> Bool { client === c && !Task.isCancelled }

    private func run(_ c: PitlaneClient) async {
        while live(c) {
            do {
                if lastSeq == nil { try await bootstrap(c) }
                try await follow(c)
            } catch {
                if !live(c) { return }
                state.connection = .offline(PitlaneMonitor.describe(error))
            }
            let delay = backoff.next()
            try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
        }
    }

    /// Who the token is, what it may do, and everything to show; the stream starts after the
    /// newest event, read first so nothing between the lists and the stream is missed.
    private func bootstrap(_ c: PitlaneClient) async throws {
        let me = try await c.me()
        let seq = try await c.newestEventSeq()
        var caps = Capabilities(scopes: me.scopes, tokenName: me.name)
        if Scope.allows(me.scopes, .operate), let s = try? await c.webSession() {
            caps.mayDecide = s.people == true ? true : (s.decideHint != nil ? false : nil)
            caps.decideHint = s.decideHint
        }
        let local = readLocal()
        var login: String?
        if let t = local.loginToken(for: settings.server) {
            if t == token {
                login = me.name
            } else {
                login = try? await PitlaneClient(server: settings.server, token: t, transport: transport).me().name
            }
        }
        guard live(c) else { return }
        loginName = login
        state.capabilities = caps
        state.thisMachineName = local.machineName(on: settings.server)
        updateIdentity()
        try await reloadAll(c, notify: false)
        if settings.watchesWork { await baselineWork(c) }
        lastSeq = seq
    }

    private func follow(_ c: PitlaneClient) async throws {
        let req = try c.eventsRequest(since: lastSeq ?? 0)
        // Back from offline: read everything again first (it fails while the server is still
        // away); the stream then resumes after the last event seen, so nothing in between is
        // lost. The server answering is what makes the app online: URLSession hands out a
        // stream's response only with its first bytes, which may be the server's 15 s ping.
        if case .offline = state.connection { try await reloadAll(c, notify: true) }
        guard live(c) else { return }
        state.connection = .live
        startPolling(c)
        let (chunks, resp) = try await transport.stream(for: req)
        guard resp.statusCode == 200 else {
            var body = [UInt8]()
            for try await chunk in chunks {
                body += chunk
                if body.count > 8192 { break }
            }
            throw APIError.from(status: resp.statusCode, body: Data(body))
        }
        guard live(c) else { return }
        backoff.reset()
        var parser = SSEParser(lastEventID: lastSeq.map { String($0) })
        let decoder = PitlaneJSON.decoder()
        for try await chunk in chunks {
            for msg in parser.feed(chunk) {
                guard live(c) else { return }
                guard let ev = try? decoder.decode(Event.self, from: Data(msg.data.utf8)) else { continue }
                await handle(ev, c)
                if let id = msg.id.flatMap({ Int64($0) }) { lastSeq = id }
            }
        }
        throw APIError(status: 0, code: "stream_ended", message: "The event stream ended; reconnecting.")
    }

    private func handle(_ ev: Event, _ c: PitlaneClient) async {
        let fresh = NotificationRules.fresh(ev.at, now: now())
        for r in Reducer.refreshes(for: ev, thisMachine: state.thisMachineName, watchesWork: settings.watchesWork) {
            do {
                switch r {
                case .job(let id):
                    let job = try await c.job(id)
                    guard live(c) else { return }
                    state.upsert(job)
                    if ev.type == EventType.jobFinished, fresh,
                       let n = NotificationRules.jobFinished(job, settings: settings, identity: identity, links: links) {
                        post(n)
                    }
                case .approvals:
                    let list = try await c.approvals()
                    guard live(c) else { return }
                    applyApprovals(list, notify: fresh)
                case .machines:
                    let list = try await c.machines()
                    guard live(c) else { return }
                    applyMachines(list)
                case .work(let project):
                    let w = try await c.work(project: project)
                    guard live(c) else { return }
                    if fresh, let before = work[project] {
                        for n in NotificationRules.workChanges(before: before, after: w, settings: settings, links: links, now: now()) { post(n) }
                    }
                    work[project] = w
                case .me:
                    let me = try await c.me()
                    guard live(c) else { return }
                    state.capabilities?.scopes = me.scopes
                }
            } catch {
                if let e = error as? APIError, e.status == 404, case .job(let id) = r, live(c) {
                    state.jobs[id] = nil // gone (retention)
                }
            }
        }
        onEvent?(ev)
    }

    /// Reads the jobs, approvals and machines again.
    private func reloadAll(_ c: PitlaneClient, notify: Bool) async throws {
        async let active = c.jobs(states: [JobState.queued, JobState.running], limit: 200)
        async let recent = c.jobs(limit: MonitorState.keepFinished)
        async let approvals = c.approvals()
        async let machines = c.machines()
        let (a, r, p, m) = try await (active, recent, approvals, machines)
        guard live(c) else { return }
        state.replaceJobs(a + r)
        applyApprovals(p, notify: notify)
        if state.thisMachineName == nil || !notify {
            state.thisMachineName = readLocal().machineName(on: settings.server)
        }
        applyMachines(m)
    }

    /// The Work view of every project with a VCS, to tell merges and releases from.
    private func baselineWork(_ c: PitlaneClient) async {
        guard let projects = try? await c.projects() else { return }
        for p in projects where p.hasVCS {
            if let w = try? await c.work(project: p.name), live(c) { work[p.name] = w }
        }
    }

    private func startPolling(_ c: PitlaneClient) {
        guard pollTask == nil else { return }
        pollTask = Task { [weak self] in
            var sinceFull: TimeInterval = 0
            while true {
                guard let self, self.live(c) else { return }
                let step = self.machinePoll
                try? await Task.sleep(nanoseconds: UInt64(step * 1_000_000_000))
                guard self.live(c), self.state.connection == .live else { continue }
                sinceFull += step
                if sinceFull >= self.fullPoll {
                    sinceFull = 0
                    try? await self.reloadAll(c, notify: true)
                } else if self.state.thisMachineName != nil, let list = try? await c.machines(), self.live(c) {
                    self.applyMachines(list)
                }
            }
        }
    }

    private func applyApprovals(_ list: [Approval], notify: Bool) {
        let (new, gone) = state.replaceApprovals(list)
        if notify {
            for a in new {
                if let n = NotificationRules.approvalRequested(a, settings: settings, links: links) { post(n) }
            }
        }
        if !gone.isEmpty { onRetract?(gone.map(PlannedNotification.approvalID(for:))) }
    }

    private func applyMachines(_ list: [Machine]) {
        let before = state.thisMachine
        state.replaceMachines(list)
        if let n = NotificationRules.machineStopped(before: before, after: state.thisMachine, settings: settings, links: links, now: now()) {
            post(n)
        }
    }

    private func updateIdentity() {
        identity = Identity(appToken: state.capabilities?.tokenName, cliLogin: loginName, extra: settings.extraNames)
    }

    private func post(_ n: PlannedNotification) {
        if notified.count > 10000 { notified.removeAll() }
        guard notified.insert(n.id).inserted else { return }
        onNotify?(n)
    }

    /// An error in plain words, for the menu.
    public static func describe(_ error: Error) -> String {
        if let e = error as? APIError {
            if e.isUnauthorized { return "The server refused the token: it is unknown or was revoked. Change it in Settings." }
            if e.status == 403 { return e.errorDescription ?? e.message }
            return e.errorDescription ?? e.message
        }
        if let u = error as? URLError {
            switch u.code {
            case .cannotFindHost, .cannotConnectToHost, .dnsLookupFailed:
                return "The server does not answer. Is this Mac on its tailnet?"
            case .notConnectedToInternet, .networkConnectionLost:
                return "No network connection."
            case .timedOut:
                return "The server stopped answering."
            default:
                return u.localizedDescription
            }
        }
        return error.localizedDescription
    }
}
