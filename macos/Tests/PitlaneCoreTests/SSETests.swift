import XCTest
@testable import PitlaneCore

final class SSETests: XCTestCase {
    func testServerStream() throws {
        // The server's own stream (internal/server/macos_test.go recorded it), fed byte by byte.
        let raw = try fixture("events.sse")
        var p = SSEParser()
        var got = [SSEMessage]()
        for b in raw { got += p.feed([b]) }
        XCTAssertEqual(got.count, 14)
        XCTAssertEqual(got.first?.event, "job.queued")
        XCTAssertEqual(got.first?.id, "10")
        XCTAssertEqual(p.lastEventID, got.last?.id)
        let decoder = PitlaneJSON.decoder()
        for m in got {
            let ev = try decoder.decode(Event.self, from: Data(m.data.utf8))
            XCTAssertEqual(ev.type, m.event)
            XCTAssertEqual(String(ev.seq), m.id)
        }
        let finished = try decoder.decode(Event.self, from: Data(got[2].data.utf8))
        XCTAssertEqual(finished.type, EventType.jobFinished)
        XCTAssertEqual(finished.machine, "studio-mac")
        XCTAssertEqual(finished.data?["exit_code"]?.int, 1)
        XCTAssertEqual(finished.data?["state"]?.string, "failed")
    }

    func testChunksOfAnySize() throws {
        let raw = Array(try fixture("events.sse"))
        var whole = SSEParser()
        let expected = whole.feed(raw)
        for size in [2, 3, 7, 64, 1000] {
            var p = SSEParser()
            var got = [SSEMessage]()
            var i = 0
            while i < raw.count {
                got += p.feed(raw[i..<min(raw.count, i + size)])
                i += size
            }
            XCTAssertEqual(got, expected, "chunks of \(size)")
        }
    }

    func testLineEndings() {
        for nl in ["\n", "\r\n", "\r"] {
            var p = SSEParser()
            let text = ["id: 5", "event: job.started", "data: {\"a\":1}", "", ""].joined(separator: nl)
            XCTAssertEqual(p.feed(text), [SSEMessage(id: "5", event: "job.started", data: "{\"a\":1}")], "line ending \(nl.debugDescription)")
        }
        // A CRLF split across two chunks is one line end, not two.
        var p = SSEParser()
        XCTAssertEqual(p.feed("data: x\r"), [])
        XCTAssertEqual(p.feed("\n\r\n"), [SSEMessage(id: nil, data: "x")])
    }

    func testFields() {
        var p = SSEParser()
        let got = p.feed("""
        : ping
        :ping

        data: one
        data:two
        data

        event: e
        id: 7

        retry: 3000
        id: 8
        data: last
        ignored: field

        """ + "\n")
        XCTAssertEqual(p.comments, 2)
        XCTAssertEqual(got, [SSEMessage(id: nil, data: "one\ntwo\n"), SSEMessage(id: "8", data: "last")])
        // An event without data is not dispatched, but its id stays.
        XCTAssertEqual(p.lastEventID, "8")
        XCTAssertEqual(p.retry, 3000)
    }

    func testByteOrderMarkAndReset() {
        var p = SSEParser(lastEventID: "41")
        XCTAssertEqual(p.feed([0xEF, 0xBB, 0xBF] + Array("data: a\n\n".utf8)), [SSEMessage(id: "41", data: "a")])
        XCTAssertEqual(p.feed("data: half"), [])
        p.reset()
        XCTAssertEqual(p.feed("\ndata: b\n\n"), [SSEMessage(id: "41", data: "b")])
    }

    func testOversizedEvent() {
        // A line, or the data of one event, over the cap: dropped, and the parser stops (the
        // monitor reconnects after the last complete event).
        var p = SSEParser(lastEventID: "4", maxEventBytes: 16)
        XCTAssertEqual(p.feed("id: 5\ndata: small\n\n"), [SSEMessage(id: "5", data: "small")])
        XCTAssertEqual(p.feed("data: " + String(repeating: "x", count: 20)), [])
        XCTAssertTrue(p.overflowed)
        XCTAssertEqual(p.feed("\n\ndata: after\n\n"), [])
        XCTAssertEqual(p.lastEventID, "5")
        p.reset()
        XCTAssertFalse(p.overflowed)
        XCTAssertEqual(p.feed("data: after\n\n"), [SSEMessage(id: "5", data: "after")])

        var many = SSEParser(maxEventBytes: 16)
        XCTAssertEqual(many.feed("data: 0123456\ndata: 0123456\ndata: x\n\n"), [])
        XCTAssertTrue(many.overflowed)
        XCTAssertEqual(SSEParser().maxEventBytes, 1 << 20)
    }

    func testUTF8SplitAcrossChunks() {
        let bytes = Array("data: Café ✓\n\n".utf8)
        var p = SSEParser()
        var got = [SSEMessage]()
        for b in bytes { got += p.feed([b]) }
        XCTAssertEqual(got.map(\.data), ["Café ✓"])
    }

    func testBackoff() {
        var b = Backoff(initial: 1, maximum: 60, jitter: 0.2)
        XCTAssertEqual((0..<8).map { _ in b.next(random: 0) }, [1, 2, 4, 8, 16, 32, 60, 60])
        XCTAssertEqual(b.next(random: 0.5), 66)
        b.reset()
        XCTAssertEqual(b.next(random: 0), 1)
        var big = Backoff()
        for _ in 0..<200 { _ = big.next(random: 0.99) }
        XCTAssertLessThanOrEqual(big.next(random: 0.99), 60 * 1.2)
    }
}
