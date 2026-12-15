import AppKit
import PitlaneCore
import SwiftUI

/// The working hours window, opened from the menu's This Mac section.
@MainActor
enum HoursWindow {
    private static var window: NSWindow?

    static func show(_ model: AppModel) {
        // A fresh view each time: it starts from the settings as they are now.
        let root = HoursView(initial: model.owner).environmentObject(model)
        if let w = window {
            w.contentViewController = NSHostingController(rootView: root)
        } else {
            let w = NSWindow(contentViewController: NSHostingController(rootView: root))
            w.title = "Pitlane: working hours"
            w.styleMask = [.titled, .closable]
            w.isReleasedWhenClosed = false
            window = w
        }
        window?.center()
        NSApp.activate(ignoringOtherApps: true)
        window?.makeKeyAndOrderFront(nil)
    }

    static func close() {
        window?.close()
    }
}

@MainActor
struct HoursView: View {
    enum Choice: Hashable { case any, nights, custom }

    @EnvironmentObject var model: AppModel
    @State private var choice: Choice
    @State private var grid: HourGrid
    @State private var text: String
    @State private var finish: Bool
    @State private var error: String?
    @State private var saving = false
    /// False when the hours have minutes: they are edited as text, never rounded.
    private let gridEditable: Bool

    init(initial: OwnerStatus?) {
        let schedule = initial?.schedule ?? ""
        let choice: Choice = schedule.isEmpty ? .any : (schedule == OwnerPresets.nightsAndWeekends ? .nights : .custom)
        let g: HourGrid?
        if let i = initial { g = i.hourGrid } else { g = HourGrid(all: true) }
        gridEditable = g != nil
        _choice = State(initialValue: choice)
        _grid = State(initialValue: g ?? HourGrid(all: false))
        _text = State(initialValue: schedule)
        _finish = State(initialValue: initial?.onStop == "finish")
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("When may Pitlane use this Mac? Times are this Mac's local time.")
            Picker("", selection: $choice) {
                Text("Any time").tag(Choice.any)
                Text("Nights and weekends (weekdays 18:00 to 08:00, all of Saturday and Sunday)").tag(Choice.nights)
                Text(gridEditable ? "Only the hours marked below (click or drag)" : "Only these hours:").tag(Choice.custom)
            }
            .pickerStyle(.radioGroup)
            .labelsHidden()
            .onChange(of: choice) { c in
                // A preset shows its hours in the grid, to start a custom one from.
                guard gridEditable else { return }
                switch c {
                case .any: grid = HourGrid(all: true)
                case .nights: grid = HourGrid(windows: OwnerPresets.nightsAndWeekendsWindows) ?? grid
                case .custom: break
                }
            }
            if gridEditable {
                HourGridEditor(grid: $grid, active: choice == .custom) { choice = .custom }
            } else {
                TextField("e.g. Mon-Fri 18:30-07:30, Sat-Sun", text: $text)
                    .textFieldStyle(.roundedBorder)
                    .onChange(of: text) { _ in choice = .custom }
                Text("These hours have minutes, so they are shown as text (as for `pitlane availability schedule`).")
                    .font(.caption).foregroundStyle(.secondary)
            }
            Picker("When working hours end, jobs still running", selection: $finish) {
                Text("go back to the queue (the Mac is free on time)").tag(false)
                Text("finish first").tag(true)
            }
            .disabled(choice == .any)
            Text("A pause (from the menu) always comes first. Changes reach Pitlane within 15 seconds.")
                .font(.caption).foregroundStyle(.secondary)
            if let e = error {
                Text(e).foregroundStyle(.red).fixedSize(horizontal: false, vertical: true)
            }
            HStack {
                Spacer()
                if saving { ProgressView().controlSize(.small) }
                Button("Cancel") { HoursWindow.close() }
                    .keyboardShortcut(.cancelAction)
                Button("Save") { save() }
                    .keyboardShortcut(.defaultAction)
                    .disabled(saving || model.ownerBusy)
            }
        }
        .padding(20)
        .frame(width: 620)
    }

    private func save() {
        let schedule: String
        switch choice {
        case .any:
            schedule = ""
        case .nights:
            schedule = OwnerPresets.nightsAndWeekends
        case .custom:
            if gridEditable {
                guard let s = grid.schedule else {
                    error = "No hours are marked: to take no jobs at all, use Pause."
                    return
                }
                // Drawn like the preset: saved as the preset, which reads better.
                let preset = HourGrid(windows: OwnerPresets.nightsAndWeekendsWindows)?.schedule
                schedule = s == preset ? OwnerPresets.nightsAndWeekends : s
            } else {
                schedule = text.trimmingCharacters(in: .whitespacesAndNewlines)
                if schedule.isEmpty {
                    error = "Enter the hours (e.g. Mon-Fri 18:00-08:00), or choose Any time."
                    return
                }
            }
        }
        saving = true
        error = nil
        Task { @MainActor in
            defer { saving = false }
            do {
                try await model.ownerSchedule(schedule, onStopFinish: finish)
                HoursWindow.close()
            } catch {
                self.error = error.localizedDescription
            }
        }
    }
}

/// A week of hours to mark: rows Monday to Sunday, 24 columns; a drag marks (or clears, when it
/// starts on a marked hour) every hour it passes.
@MainActor
struct HourGridEditor: View {
    @Binding var grid: HourGrid
    /// Dimmed while a preset is chosen.
    let active: Bool
    let onEdit: () -> Void
    @State private var paint: Bool?

    private let cellW: CGFloat = 22
    private let cellH: CGFloat = 22
    private let labelW: CGFloat = 38
    private static let on = Color(red: 0.18, green: 0.62, blue: 0.36)

    var body: some View {
        VStack(alignment: .leading, spacing: 3) {
            HStack(spacing: 0) {
                Color.clear.frame(width: labelW, height: 1)
                ForEach(0..<8, id: \.self) { i in
                    Text(String(format: "%02d", i * 3))
                        .font(.caption2.monospacedDigit())
                        .foregroundStyle(.secondary)
                        .frame(width: cellW * 3, alignment: .leading)
                }
            }
            HStack(alignment: .top, spacing: 0) {
                VStack(spacing: 0) {
                    ForEach(0..<7, id: \.self) { r in
                        Text(HourGrid.days[r])
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .frame(width: labelW, height: cellH, alignment: .leading)
                    }
                }
                VStack(spacing: 0) {
                    ForEach(0..<7, id: \.self) { r in
                        HStack(spacing: 0) {
                            ForEach(0..<24, id: \.self) { h in
                                Rectangle()
                                    .fill(grid[r, h] ? HourGridEditor.on.opacity(active ? 1 : 0.4) : Color.secondary.opacity(0.12))
                                    .frame(width: cellW, height: cellH)
                                    .overlay(Rectangle().stroke(Color(nsColor: .windowBackgroundColor), lineWidth: 1))
                            }
                        }
                    }
                }
                .contentShape(Rectangle())
                .gesture(
                    DragGesture(minimumDistance: 0)
                        .onChanged { v in mark(at: v.location) }
                        .onEnded { _ in paint = nil }
                )
            }
        }
        .accessibilityLabel("Working hours, Monday to Sunday, by hour")
    }

    private func mark(at p: CGPoint) {
        guard p.x >= 0, p.y >= 0 else { return }
        let h = Int(p.x / cellW), r = Int(p.y / cellH)
        guard (0..<24).contains(h), (0..<7).contains(r) else { return }
        if paint == nil {
            paint = !grid[r, h]
            onEdit()
        }
        if let v = paint, grid[r, h] != v {
            grid[r, h] = v
        }
    }
}
