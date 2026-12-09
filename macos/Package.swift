// swift-tools-version:5.9
// The Pitlane menu bar app for macOS (docs/macos-app.md).
//
//   PitlaneCore      Foundation only: the API client, the event stream, state, notification
//                    rules, settings. Everything that can be tested without a screen.
//   PitlaneMenuBar   the app: SwiftUI MenuBarExtra, settings window, notifications, Keychain,
//                    launch at login. A thin layer over PitlaneCore.
//
// swift test runs PitlaneCoreTests; macos/build-app.sh builds Pitlane.app.
import PackageDescription

let package = Package(
    name: "PitlaneMac",
    platforms: [.macOS(.v13)],
    products: [
        .library(name: "PitlaneCore", targets: ["PitlaneCore"]),
        .executable(name: "Pitlane", targets: ["PitlaneMenuBar"]),
    ],
    targets: [
        .target(name: "PitlaneCore", path: "Sources/PitlaneCore"),
        .executableTarget(name: "PitlaneMenuBar", dependencies: ["PitlaneCore"], path: "Sources/PitlaneMenuBar"),
        .testTarget(
            name: "PitlaneCoreTests",
            dependencies: ["PitlaneCore"],
            path: "Tests/PitlaneCoreTests",
            resources: [.copy("Fixtures")]
        ),
    ]
)
