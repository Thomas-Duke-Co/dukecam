import Foundation
import SwiftUI

/// App-wide state: the current field worker's identity and a handle to the
/// offline upload queue so the pending-count badge is visible everywhere.
@MainActor
final class AppState: ObservableObject {
    @Published var workerName: String = UserDefaults.standard.string(forKey: "workerName") ?? ""
    @Published var pendingUploads: Int = 0

    let uploads = UploadQueue.shared

    func bootstrap() async {
        // Resume any uploads + inspection drafts queued in a previous session.
        await uploads.resume()
        await InspectionStore.shared.syncAll()
        await refreshPending()
    }

    func setWorker(_ name: String) {
        workerName = name
        UserDefaults.standard.set(name, forKey: "workerName")
    }

    func refreshPending() async {
        pendingUploads = await uploads.pendingCount()
    }
}
