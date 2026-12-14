import Foundation

// The owner's say over when this Mac takes jobs: a pause and working hours, kept by the agent in
// availability.yaml next to its config. The app changes them through the pitlane CLI
// (`pitlane availability … --json`), which needs no server token and owns the file's format and
// the schedule grammar: the app parses no schedule of its own. docs/operations.md, "The owner
// decides when".

/// `pitlane availability --json`.
public struct OwnerStatus: Decodable, Equatable, Sendable {
    public var file: String
    /// "" (not paused), "now" or "finish".
    public var paused: String
    public var pausedUntil: String
    /// "" when it takes jobs at any time.
    public var schedule: String
    /// "" or "requeue" (the default), or "finish".
    public var onStop: String
    public var available: Bool
    /// "paused" or "off_schedule" when not available.
    public var reason: String
    public var requeue: Bool
    /// When the state changes by itself (the schedule, or the pause's end).
    public var until: Date?
    /// Nil from a CLI older than the app's owner controls: the grid then edits text only.
    public var windows: [ScheduleWindow]?

    enum CodingKeys: String, CodingKey {
        case file, paused, schedule, available, reason, requeue, until, windows
        case pausedUntil = "paused_until"
        case onStop = "on_stop"
    }

    public init(from decoder: Decoder) throws {
        let c = try decoder.container(keyedBy: CodingKeys.self)
        file = try c.decodeIfPresent(String.self, forKey: .file) ?? ""
        paused = try c.decodeIfPresent(String.self, forKey: .paused) ?? ""
        pausedUntil = try c.decodeIfPresent(String.self, forKey: .pausedUntil) ?? ""
        schedule = try c.decodeIfPresent(String.self, forKey: .schedule) ?? ""
        onStop = try c.decodeIfPresent(String.self, forKey: .onStop) ?? ""
        available = try c.decode(Bool.self, forKey: .available)
        reason = try c.decodeIfPresent(String.self, forKey: .reason) ?? ""
        // An older CLI has no requeue: what File.At would say.
        requeue = try c.decodeIfPresent(Bool.self, forKey: .requeue)
            ?? (reason == "paused" ? paused == "now" : reason == "off_schedule" && onStop != "finish")
        // An older CLI writes Go's zero time ("0001-01-01T00:00:00Z") for "never".
        until = try c.decodeIfPresent(Date.self, forKey: .until).flatMap { $0.timeIntervalSince1970 > 0 ? $0 : nil }
        windows = try c.decodeIfPresent([ScheduleWindow].self, forKey: .windows)
    }

    /// The hours as a grid, when they can be edited as one: no schedule, or one in whole hours
    /// that the CLI listed (never guessed: an older CLI lists none).
    public var hourGrid: HourGrid? {
        if schedule.isEmpty { return HourGrid(all: true) }
        guard let w = windows, !w.isEmpty else { return nil }
        return HourGrid(windows: w)
    }

    public var isPaused: Bool { reason == "paused" }

    /// One line for the menu: "Takes jobs", "Paused until 15:00", "Outside working hours until Mon 18:00".
    public func summary(now: Date, calendar: Calendar = .current) -> String {
        var s: String
        switch reason {
        case "paused": s = "Paused"
        case "off_schedule": s = "Outside working hours"
        default: s = "Takes jobs"
        }
        if let u = until { s += " until " + OwnerFormat.when(u, now: now, calendar: calendar) }
        return s
    }

    /// The second line: what a pause does to running jobs, or the working hours.
    public var detail: String {
        if reason == "paused", !requeue { return "Running jobs finish; no new ones start." }
        if schedule.isEmpty { return "Working hours: any time" }
        if schedule == OwnerPresets.nightsAndWeekends { return "Working hours: nights and weekends" }
        return "Working hours: " + schedule
    }
}

/// A weekly window as the CLI lists it: day 0 is Sunday; start and end are minutes from
/// midnight, an end at or before the start running past midnight into the next day.
public struct ScheduleWindow: Codable, Equatable, Sendable {
    public var day: Int
    public var start: Int
    public var end: Int

    public init(day: Int, start: Int, end: Int) {
        self.day = day
        self.start = start
        self.end = end
    }
}

public enum OwnerPresets {
    public static let nightsAndWeekends = "Sun-Fri 18:00-08:00, Sat-Sun"
    /// Its windows, as the CLI lists them (for the grid; the app parses no schedule).
    public static let nightsAndWeekendsWindows: [ScheduleWindow] =
        (0...5).map { ScheduleWindow(day: $0, start: 18 * 60, end: 8 * 60) }
        + [ScheduleWindow(day: 6, start: 0, end: 24 * 60), ScheduleWindow(day: 0, start: 0, end: 24 * 60)]
}

public enum OwnerFormat {
    /// "15:00" today, "Tue 08:00" otherwise.
    public static func when(_ d: Date, now: Date, calendar: Calendar = .current) -> String {
        let f = DateFormatter()
        f.locale = Locale(identifier: "en_US_POSIX")
        f.timeZone = calendar.timeZone
        f.dateFormat = calendar.isDate(d, inSameDayAs: now) ? "HH:mm" : "EEE HH:mm"
        return f.string(from: d)
    }
}

/// Working hours as a week of hours: rows Monday to Sunday, 24 hours each.
public struct HourGrid: Equatable, Sendable {
    public static let days = ["Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"]
    public var cells: [[Bool]]

    public init(all value: Bool) {
        cells = Array(repeating: Array(repeating: value, count: 24), count: 7)
    }

    public subscript(row: Int, hour: Int) -> Bool {
        get { cells[row][hour] }
        set { cells[row][hour] = newValue }
    }

    /// The grid for a schedule's windows (none: all hours), or nil when a window has minutes:
    /// such a schedule is shown as text, never rounded to hours.
    public init?(windows: [ScheduleWindow]) {
        if windows.contains(where: { $0.start % 60 != 0 || $0.end % 60 != 0 }) { return nil }
        self.init(all: windows.isEmpty)
        for w in windows {
            guard (0...6).contains(w.day) else { return nil }
            let row = (w.day + 6) % 7 // Sunday is the last row
            let a = w.start / 60, b = w.end / 60
            if b > a {
                for h in a..<b { self[row, h] = true }
            } else {
                for h in a..<24 { self[row, h] = true }
                for h in 0..<b { self[(row + 1) % 7, h] = true }
            }
        }
    }

    public var isAll: Bool { cells.allSatisfy { $0.allSatisfy { $0 } } }
    public var isEmpty: Bool { cells.allSatisfy { $0.allSatisfy { !$0 } } }

    /// The schedule text: "" for all hours; else each run of hours on the days that share it,
    /// e.g. "Mon-Fri 00:00-08:00, Mon-Fri 18:00-24:00, Sat-Sun". Nil when no hour is marked.
    public var schedule: String? {
        if isAll { return "" }
        if isEmpty { return nil }
        // run (start, end) -> rows that have it, in the order of start then end
        var runs = [Int: [Int]]()
        for r in 0..<7 {
            var h = 0
            while h < 24 {
                if !self[r, h] { h += 1; continue }
                let a = h
                while h < 24, self[r, h] { h += 1 }
                runs[a * 100 + h, default: []].append(r)
            }
        }
        var parts = [String]()
        for key in runs.keys.sorted() {
            let a = key / 100, b = key % 100
            let time = (a == 0 && b == 24) ? "" : String(format: " %02d:00-%02d:00", a, b)
            let rows = runs[key] ?? []
            var i = 0
            while i < rows.count {
                var j = i
                while j + 1 < rows.count, rows[j + 1] == rows[j] + 1 { j += 1 }
                var days = HourGrid.days[rows[i]]
                if j > i { days += "-" + HourGrid.days[rows[j]] }
                parts.append(days + time)
                i = j + 1
            }
        }
        return parts.joined(separator: ", ")
    }
}

/// The `pitlane availability` arguments for each change (always with --json).
public enum OwnerCommand {
    public enum Pause: Equatable, Sendable {
        case now, finish
        case forSeconds(Int)
    }

    public static let status = ["availability", "--json"]

    public static func pause(_ p: Pause) -> [String] {
        switch p {
        case .now: return ["availability", "pause", "--json"]
        case .finish: return ["availability", "pause", "--finish", "--json"]
        case .forSeconds(let s): return ["availability", "pause", "--for", "\(max(s, 60))s", "--json"]
        }
    }

    public static let resume = ["availability", "resume", "--json"]

    /// Working hours: "" for any time. onStopFinish: running jobs finish when a window ends.
    public static func schedule(_ text: String, onStopFinish: Bool) -> [String] {
        if text.isEmpty { return ["availability", "schedule", "--clear", "--json"] }
        return ["availability", "schedule", text, "--on-stop", onStopFinish ? "finish" : "requeue", "--json"]
    }

    /// Seconds from now to the next 08:00.
    public static func untilMorning(now: Date, calendar: Calendar = .current) -> Int {
        var c = calendar.dateComponents([.year, .month, .day], from: now)
        c.hour = 8
        var m = calendar.date(from: c) ?? now
        if m <= now { m = calendar.date(byAdding: .day, value: 1, to: m) ?? m }
        return Int(m.timeIntervalSince(now).rounded())
    }
}

/// Runs the pitlane CLI.
public protocol OwnerRunner: Sendable {
    func run(_ args: [String]) async throws -> Data
}

public struct OwnerError: LocalizedError, Equatable {
    public var message: String
    public init(_ message: String) { self.message = message }
    public var errorDescription: String? { message }
}

/// Runs the pitlane binary as this user. Its config, and so availability.yaml, is the user's
/// (~/.config/pitlane), where the installer puts a Mac's agent.
public struct ProcessOwnerRunner: OwnerRunner {
    public let binary: URL

    public init(binary: URL) { self.binary = binary }

    /// The installed pitlane binary, where scripts/install.sh puts it.
    public static func locate(home: URL = FileManager.default.homeDirectoryForCurrentUser) -> URL? {
        let candidates = [
            URL(fileURLWithPath: "/usr/local/bin/pitlane"),
            URL(fileURLWithPath: "/opt/homebrew/bin/pitlane"),
            home.appendingPathComponent(".local/bin/pitlane"),
        ]
        return candidates.first { FileManager.default.isExecutableFile(atPath: $0.path) }
    }

    public func run(_ args: [String]) async throws -> Data {
        let binary = self.binary
        return try await withCheckedThrowingContinuation { cont in
            DispatchQueue.global(qos: .userInitiated).async {
                let p = Process()
                p.executableURL = binary
                p.arguments = args
                // No server or token from the environment: these commands need none.
                var env = ProcessInfo.processInfo.environment
                env["PITLANE_SERVER"] = nil
                env["PITLANE_TOKEN"] = nil
                p.environment = env
                let out = Pipe(), err = Pipe()
                p.standardOutput = out
                p.standardError = err
                p.standardInput = FileHandle.nullDevice
                do {
                    try p.run()
                } catch {
                    cont.resume(throwing: OwnerError("Could not run \(binary.path): \(error.localizedDescription)"))
                    return
                }
                // A CLI that hangs must not keep the controls waiting: 20 seconds, then it stops.
                let timeout = DispatchWorkItem { if p.isRunning { p.terminate() } }
                DispatchQueue.global().asyncAfter(deadline: .now() + 20, execute: timeout)
                let o = out.fileHandleForReading.readDataToEndOfFile()
                let e = err.fileHandleForReading.readDataToEndOfFile()
                p.waitUntilExit()
                timeout.cancel()
                if p.terminationReason == .uncaughtSignal {
                    cont.resume(throwing: OwnerError("pitlane availability did not answer within 20 seconds."))
                } else if p.terminationStatus == 0 {
                    cont.resume(returning: o)
                } else {
                    cont.resume(throwing: OwnerError(OwnerControl.describe(stdout: o, stderr: e)))
                }
            }
        }
    }
}

/// Reads and changes this Mac's availability through a runner.
public struct OwnerControl: Sendable {
    public let runner: OwnerRunner

    public init(runner: OwnerRunner) { self.runner = runner }

    public func status() async throws -> OwnerStatus { try await decode(runner.run(OwnerCommand.status)) }
    public func pause(_ p: OwnerCommand.Pause) async throws -> OwnerStatus { try await decode(runner.run(OwnerCommand.pause(p))) }
    public func resume() async throws -> OwnerStatus { try await decode(runner.run(OwnerCommand.resume)) }
    public func schedule(_ text: String, onStopFinish: Bool) async throws -> OwnerStatus {
        try await decode(runner.run(OwnerCommand.schedule(text, onStopFinish: onStopFinish)))
    }

    func decode(_ data: Data) throws -> OwnerStatus {
        do {
            return try PitlaneJSON.decoder().decode(OwnerStatus.self, from: data)
        } catch {
            throw OwnerError("pitlane availability answered something this app cannot read; update Pitlane (re-run the installer).")
        }
    }

    /// Why the CLI failed: with --json its error is {"error": {"message": …}} on stdout; a usage
    /// error is "pitlane: …" on stderr, followed by the usage text.
    public static func describe(stdout: Data, stderr: Data) -> String {
        struct Failure: Decodable {
            struct E: Decodable { var message: String }
            var error: E
        }
        if let f = try? JSONDecoder().decode(Failure.self, from: stdout), !f.error.message.isEmpty {
            return f.error.message
        }
        let text = String(decoding: stderr, as: UTF8.self)
        let line = text.split(separator: "\n").map { $0.trimmingCharacters(in: .whitespaces) }.first { !$0.isEmpty } ?? ""
        for prefix in ["pitlane: ", "error: "] where line.hasPrefix(prefix) {
            return String(line.dropFirst(prefix.count))
        }
        return line.isEmpty ? "pitlane availability failed." : line
    }
}
