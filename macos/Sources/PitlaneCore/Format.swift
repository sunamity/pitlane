import Foundation

/// Short human texts for the menu: durations, ages, sizes.
public enum Format {
    /// A duration as the menu shows it: 42s, 3m, 1h 05m, 2d 3h.
    public static func duration(_ seconds: TimeInterval) -> String {
        let s = max(0, Int(seconds.rounded(.down)))
        if s < 60 { return "\(s)s" }
        let m = s / 60
        if m < 60 { return "\(m)m" }
        let h = m / 60
        if h < 24 { return String(format: "%dh %02dm", h, m % 60) }
        return "\(h / 24)d \(h % 24)h"
    }

    /// How long ago: "just now", "2m ago", "3h ago", "5d ago".
    public static func ago(_ date: Date, now: Date) -> String {
        let s = now.timeIntervalSince(date)
        if s < 45 { return "just now" }
        if s < 3600 { return "\(max(1, Int((s / 60).rounded())))m ago" }
        if s < 86400 { return "\(Int(s / 3600))h ago" }
        return "\(Int(s / 86400))d ago"
    }

    /// A machine's budget: "4 cpu / 8 GiB".
    public static func budget(_ b: Budget) -> String {
        let cpus = b.cpus.rounded() == b.cpus ? String(Int(b.cpus)) : String(format: "%.1f", b.cpus)
        return "\(cpus) cpu / \(memory(b.memory))"
    }

    /// A size string as the server writes it ("8GiB", "512MiB") with a space: "8 GiB".
    public static func memory(_ s: String) -> String {
        guard let i = s.firstIndex(where: { !($0.isNumber || $0 == ".") }), i != s.startIndex else { return s }
        return String(s[..<i]) + " " + String(s[i...])
    }
}
