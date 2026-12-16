import Foundation

/// One queued photo, persisted to disk so it survives app relaunch and offline
/// gaps. The photo's original bytes live alongside as `<id>.<ext>`; this is the
/// manifest row. New fields are optional so manifests written by older builds
/// still decode.
struct PendingUpload: Codable, Identifiable, Sendable {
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

    /// File extension of the stored bytes ("heic", "jpg", ...). Nil = legacy `.jpg`.
    var fileExtension: String?
    /// Earliest time the next automatic attempt may run (backoff).
    var nextAttemptAt: Date?
    /// Last error, transient or permanent, for display.
    var lastError: String?
    /// Set when the server rejected the photo permanently. The row stays on disk
    /// in the visible "failed" list until the user retries or discards it.
    var failedAt: Date?

    var format: ImageFormat { ImageFormat(fileExtension: fileExtension) }
    var imageFilename: String { "\(id.uuidString).\(fileExtension ?? "jpg")" }
    var isFailed: Bool { failedAt != nil }
}

/// What the UI shows: pending count and the permanently failed rows.
struct UploadQueueStatus: Sendable {
    var pending: Int
    var failed: [PendingUpload]
}

/// The tags stamped on a capture-flow photo.
struct UploadMetadata: Sendable {
    var projectID: Int
    var workerName: String
    var caption: String
    var tag: String
    var buildingID: Int?
    var unitID: Int?
    var scope: String?
}
