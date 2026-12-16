import Foundation
import Network
import UIKit

/// Asks iOS for extra time to finish an upload pass if the phone locks or the
/// user switches apps mid-upload. Main-actor bound because UIApplication is.
@MainActor
final class BackgroundActivity {
    private var id: UIBackgroundTaskIdentifier = .invalid

    static func begin(_ name: String) -> BackgroundActivity {
        let a = BackgroundActivity()
        a.id = UIApplication.shared.beginBackgroundTask(withName: name) { [weak a] in
            // Time's up: release the assertion. Any request still running fails
            // when the app is suspended and is retried on the next drain.
            a?.end()
        }
        return a
    }

    func end() {
        guard id != .invalid else { return }
        UIApplication.shared.endBackgroundTask(id)
        id = .invalid
    }
}

/// Watches reachability and calls `onAvailable` (on the main actor) every time
/// the path becomes satisfied after being unsatisfied, plus once at start if online.
final class NetworkMonitor: @unchecked Sendable {
    private let monitor = NWPathMonitor()
    private let queue = DispatchQueue(label: "dukecam.network")
    private var wasSatisfied = false   // only touched on `queue`

    func start(onAvailable: @escaping @MainActor @Sendable () -> Void) {
        monitor.pathUpdateHandler = { [weak self] path in
            guard let self else { return }
            let ok = path.status == .satisfied
            if ok && !self.wasSatisfied { Task { @MainActor in onAvailable() } }
            self.wasSatisfied = ok
        }
        monitor.start(queue: queue)
    }

    deinit { monitor.cancel() }
}
