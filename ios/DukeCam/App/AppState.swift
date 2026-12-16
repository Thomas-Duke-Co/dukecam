import Foundation
import SwiftUI

/// App-wide state: the current field worker's identity, upload-queue status for
/// the badge and failed list, user-visible errors, and the drain triggers
/// (launch, foreground, network returning).
@MainActor
final class AppState: ObservableObject {
    @Published var workerName: String = UserDefaults.standard.string(forKey: "workerName") ?? ""
    @Published var pendingUploads: Int = 0
    @Published var failedUploads: [PendingUpload] = []
    /// Shown as an alert from RootView.
    @Published var alertMessage: String?

    let uploads = UploadQueue.shared
    private let network = NetworkMonitor()
    private var observer: Task<Void, Never>?
    private var started = false

    /// Called once at launch. Never waits on uploads or inspection sync.
    func bootstrap() async {
        guard !started else { return }
        started = true
        observer = Task { [weak self] in
            for await _ in NotificationCenter.default.notifications(named: .uploadQueueChanged) {
                await self?.refreshPending()
            }
        }
        await refreshPending()
        network.start { [weak self] in self?.networkAvailable() }
        kick()
    }

    /// scenePhase became .active.
    func becameActive() {
        guard started else { return }
        kick()
    }

    private func networkAvailable() {
        Task { await uploads.networkAvailable() }
        Task { await InspectionStore.shared.syncAll() }
    }

    /// Start (or re-pass) the upload drain and inspection sync without awaiting them.
    private func kick() {
        uploads.requestDrain()
        Task { await InspectionStore.shared.syncAll() }
    }

    func setWorker(_ name: String) {
        workerName = name
        UserDefaults.standard.set(name, forKey: "workerName")
    }

    func refreshPending() async {
        let s = await uploads.status()
        pendingUploads = s.pending
        failedUploads = s.failed
    }

    func retryAll() {
        Task { await uploads.retryNow(); await refreshPending() }
    }

    func retry(_ id: UUID) {
        Task { await uploads.retry(id); await refreshPending() }
    }

    func discard(_ id: UUID) {
        Task { await uploads.discard(id); await refreshPending() }
    }

    func report(_ message: String) {
        alertMessage = message
    }
}
