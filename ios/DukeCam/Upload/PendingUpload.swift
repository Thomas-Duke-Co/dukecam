import Foundation

/// One queued photo, persisted to disk so it survives app relaunch and offline
/// gaps. The image bytes live alongside as `<id>.jpg`; this is the manifest row.
struct PendingUpload: Codable, Identifiable {
    let id: UUID
    var projectID: Int
    var workerName: String
    var caption: String
    var tag: String
    var buildingID: Int?
    var unitID: Int?
    var scope: String?
    var createdAt: Date
    var attempts: Int

    var imageFilename: String { "\(id.uuidString).jpg" }
}
