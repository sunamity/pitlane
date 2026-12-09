// Draws the app icon (the Pitlane mark of the web UI's favicon) into an .iconset directory, for
// iconutil. Run by build-app.sh: swift make-icon.swift <out.iconset>
import AppKit

let out = URL(fileURLWithPath: CommandLine.arguments.count > 1 ? CommandLine.arguments[1] : "AppIcon.iconset")
try FileManager.default.createDirectory(at: out, withIntermediateDirectories: true)

func png(_ px: Int) -> Data {
    let rep = NSBitmapImageRep(bitmapDataPlanes: nil, pixelsWide: px, pixelsHigh: px, bitsPerSample: 8, samplesPerPixel: 4,
                               hasAlpha: true, isPlanar: false, colorSpaceName: .deviceRGB, bytesPerRow: 0, bitsPerPixel: 0)!
    NSGraphicsContext.saveGraphicsState()
    let ctx = NSGraphicsContext(bitmapImageRep: rep)!
    NSGraphicsContext.current = ctx
    let s = CGFloat(px) / 32
    let cg = ctx.cgContext
    // SVG coordinates (y down) on a 32 grid, with the macOS icon margin.
    cg.translateBy(x: 0, y: CGFloat(px))
    cg.scaleBy(x: s, y: -s)
    cg.translateBy(x: 16, y: 16)
    cg.scaleBy(x: 0.82, y: 0.82)
    cg.translateBy(x: -16, y: -16)

    NSColor(srgbRed: 0x18 / 255, green: 0x18 / 255, blue: 0x1b / 255, alpha: 1).setFill()
    NSBezierPath(roundedRect: NSRect(x: 0, y: 0, width: 32, height: 32), xRadius: 7, yRadius: 7).fill()

    let p = NSBezierPath()
    p.move(to: NSPoint(x: 9, y: 23))
    p.line(to: NSPoint(x: 9, y: 9))
    p.line(to: NSPoint(x: 16.5, y: 9))
    p.appendArc(withCenter: NSPoint(x: 16.5, y: 13.5), radius: 4.5, startAngle: -90, endAngle: 90, clockwise: false)
    p.line(to: NSPoint(x: 13, y: 18))
    p.lineWidth = 2.6
    p.lineCapStyle = .round
    p.lineJoinStyle = .round
    NSColor(srgbRed: 0xfa / 255, green: 0xfa / 255, blue: 0xfa / 255, alpha: 1).setStroke()
    p.stroke()

    NSColor(srgbRed: 0x81 / 255, green: 0x8c / 255, blue: 0xf8 / 255, alpha: 1).setFill()
    NSBezierPath(ovalIn: NSRect(x: 19.5, y: 20.5, width: 4, height: 4)).fill()

    NSGraphicsContext.restoreGraphicsState()
    return rep.representation(using: .png, properties: [:])!
}

for size in [16, 32, 128, 256, 512] {
    try png(size).write(to: out.appendingPathComponent("icon_\(size)x\(size).png"))
    try png(size * 2).write(to: out.appendingPathComponent("icon_\(size)x\(size)@2x.png"))
}
