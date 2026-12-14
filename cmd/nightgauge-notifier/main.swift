// nightgauge-notifier posts one macOS banner under the Nightgauge bundle
// identity (com.nightgauge.notifier), so Notification Center credits
// Nightgauge rather than Script Editor (#3249).
//
// Usage: nightgauge-notifier --title T --message M
//
// Exit codes: 0 posted; 2 bad arguments; 3 notifications not authorized;
// 4 timed out waiting for Notification Center; 5 the post failed.
//
// Launched with no arguments (LaunchServices relaunches the app when its
// banner is clicked) it handles the response and exits: a click opens nothing.
import Foundation
import UserNotifications

enum ExitCode: Int32 {
    case usage = 2, notAuthorized = 3, timedOut = 4, postFailed = 5
}

/// How long to wait for Notification Center to accept the banner, counted
/// from the moment authorization is settled.
let postTimeout: TimeInterval = 10
/// How long the first run waits for the user to answer the permission prompt.
/// The hook waits on this process, so it stays bounded, under the 60 s hook
/// timeout; the post timeout starts only once the user has answered.
let authorizationWindow: TimeInterval = 50
/// How long a click relaunch waits for its response before exiting.
let clickResponseWindow: TimeInterval = 5

final class NotificationDelegate: NSObject, UNUserNotificationCenterDelegate {
    func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        didReceive response: UNNotificationResponse,
        withCompletionHandler completionHandler: @escaping () -> Void
    ) {
        completionHandler()
        exit(0)
    }

    func userNotificationCenter(
        _ center: UNUserNotificationCenter,
        willPresent notification: UNNotification,
        withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void
    ) {
        completionHandler([.banner, .sound])
    }
}

func fail(_ code: ExitCode, _ message: String) -> Never {
    FileHandle.standardError.write((message + "\n").data(using: .utf8)!)
    exit(code.rawValue)
}

func value(after flag: String, in args: [String]) -> String? {
    guard let i = args.firstIndex(of: flag), i + 1 < args.count else { return nil }
    return args[i + 1]
}

let args = Array(CommandLine.arguments.dropFirst())
let delegate = NotificationDelegate()
let center = UNUserNotificationCenter.current()
center.delegate = delegate

if args.isEmpty {
    // A banner click relaunched us: let the delegate receive the response,
    // then exit regardless.
    RunLoop.main.run(until: Date(timeIntervalSinceNow: clickResponseWindow))
    exit(0)
}

guard let title = value(after: "--title", in: args),
      let message = value(after: "--message", in: args) else {
    fail(.usage, "usage: nightgauge-notifier --title T --message M")
}

/// Set on the main queue once the permission question is settled, so the
/// post timeout runs from that moment rather than from launch.
var postDeadline: Date?

center.requestAuthorization(options: [.alert, .sound]) { granted, error in
    DispatchQueue.main.async { postDeadline = Date(timeIntervalSinceNow: postTimeout) }
    guard granted else {
        let reason = error.map { ": \($0.localizedDescription)" } ?? ""
        fail(.notAuthorized, "notifications not authorized for Nightgauge" + reason)
    }
    let content = UNMutableNotificationContent()
    content.title = title
    content.body = message
    content.threadIdentifier = "nightgauge"
    let request = UNNotificationRequest(identifier: UUID().uuidString, content: content, trigger: nil)
    center.add(request) { error in
        if let error = error { fail(.postFailed, "notification failed: \(error.localizedDescription)") }
        exit(0)
    }
}

// Wait for the permission answer (first run only; later runs settle at once),
// then give the post itself postTimeout.
let authorizationDeadline = Date(timeIntervalSinceNow: authorizationWindow)
while Date() < (postDeadline ?? authorizationDeadline) {
    RunLoop.main.run(until: Date(timeIntervalSinceNow: 0.1))
}
if postDeadline == nil {
    fail(.timedOut, "timed out waiting for an answer to the notification permission prompt")
}
fail(.timedOut, "timed out waiting for Notification Center")
