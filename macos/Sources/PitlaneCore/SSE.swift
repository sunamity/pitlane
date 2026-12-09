import Foundation

/// One server-sent event.
public struct SSEMessage: Equatable, Sendable {
    public var id: String?
    public var event: String
    public var data: String

    public init(id: String?, event: String = "message", data: String) {
        self.id = id
        self.event = event
        self.data = data
    }
}

/// An incremental parser of a text/event-stream (the HTML Living Standard's rules): feed it bytes
/// as they arrive, in chunks of any size, and it returns the events completed so far.
///
/// - Lines end in LF, CRLF or CR, also split across chunks.
/// - `data:` lines of one event join with LF; one space after the colon is dropped.
/// - A line starting with a colon is a comment (the server's `: ping`): `comments` counts them.
/// - `id:` sets the last event id, which persists across events (and reconnects): send it back
///   as Last-Event-ID.
/// - An event without data is not dispatched.
/// - An event (or a line) larger than `maxEventBytes` is dropped and the parser stops:
///   `overflowed` says so, and the reader reconnects (after the last complete event).
public struct SSEParser: Sendable {
    /// The largest event the app takes: the server's events are a few KiB.
    public static let defaultMaxEventBytes = 1 << 20

    public private(set) var lastEventID: String?
    public private(set) var retry: Int?
    public private(set) var comments = 0
    public private(set) var overflowed = false
    public let maxEventBytes: Int

    private var line = [UInt8]()
    private var afterCR = false
    private var started = false
    private var data = ""
    private var hasData = false
    private var eventType = ""

    public init(lastEventID: String? = nil, maxEventBytes: Int = SSEParser.defaultMaxEventBytes) {
        self.lastEventID = lastEventID
        self.maxEventBytes = maxEventBytes
    }

    public mutating func feed<S: Sequence>(_ bytes: S) -> [SSEMessage] where S.Element == UInt8 {
        var out = [SSEMessage]()
        for b in bytes {
            if overflowed { break }
            if afterCR {
                afterCR = false
                if b == 0x0A { continue } // the LF of a CRLF
            }
            switch b {
            case 0x0A:
                endLine(&out)
            case 0x0D:
                endLine(&out)
                afterCR = true
            default:
                line.append(b)
                if line.count > maxEventBytes { overflow() }
            }
        }
        return out
    }

    private mutating func overflow() {
        reset()
        overflowed = true
    }

    public mutating func feed(_ text: String) -> [SSEMessage] { feed(Array(text.utf8)) }

    /// Forgets a half-received event, as after a dropped connection; the last event id stays.
    public mutating func reset() {
        line.removeAll()
        afterCR = false
        data = ""
        hasData = false
        eventType = ""
        overflowed = false
    }

    private mutating func endLine(_ out: inout [SSEMessage]) {
        var bytes = line
        line.removeAll(keepingCapacity: true)
        if !started {
            started = true
            if bytes.starts(with: [0xEF, 0xBB, 0xBF]) { bytes.removeFirst(3) } // a byte order mark
        }
        if bytes.isEmpty {
            dispatch(&out)
            return
        }
        let text = String(decoding: bytes, as: UTF8.self)
        if text.hasPrefix(":") {
            comments += 1
            return
        }
        var field = text
        var value = ""
        if let colon = text.firstIndex(of: ":") {
            field = String(text[..<colon])
            value = String(text[text.index(after: colon)...])
            if value.hasPrefix(" ") { value.removeFirst() }
        }
        switch field {
        case "data":
            if hasData { data += "\n" }
            data += value
            hasData = true
            if data.utf8.count > maxEventBytes { overflow() }
        case "event":
            eventType = value
        case "id":
            if !value.contains("\0") { lastEventID = value }
        case "retry":
            if !value.isEmpty, value.allSatisfy({ $0.isASCII && $0.isNumber }) { retry = Int(value) }
        default:
            break
        }
    }

    private mutating func dispatch(_ out: inout [SSEMessage]) {
        defer {
            data = ""
            hasData = false
            eventType = ""
        }
        guard hasData else { return }
        out.append(SSEMessage(id: lastEventID, event: eventType.isEmpty ? "message" : eventType, data: data))
    }
}

/// Reconnect delays: doubling from `initial` up to `maximum`, with up to `jitter` of each delay
/// added at random. `reset()` after a connection that worked.
public struct Backoff: Sendable {
    public var initial: TimeInterval
    public var maximum: TimeInterval
    public var jitter: Double
    public private(set) var attempt = 0

    public init(initial: TimeInterval = 1, maximum: TimeInterval = 60, jitter: Double = 0.2) {
        self.initial = initial
        self.maximum = maximum
        self.jitter = jitter
    }

    /// The delay before the next attempt; `random` is in 0..<1.
    public mutating func next(random: Double = Double.random(in: 0..<1)) -> TimeInterval {
        let base = min(maximum, initial * pow(2, Double(min(attempt, 30))))
        attempt += 1
        return base + base * jitter * random
    }

    public mutating func reset() { attempt = 0 }
}
