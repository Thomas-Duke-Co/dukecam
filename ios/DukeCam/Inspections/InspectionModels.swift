import Foundation

/// A locally-created inspection that lives on-device first and syncs to the
/// server when connectivity returns — so a walk can start in a dead zone.
/// Fields added after build 2 are optional so older drafts still decode.
struct InspectionDraft: Codable, Identifiable, Sendable {
    let id: UUID
    var propertyID: Int
    var propertyName: String
    var unitID: Int?
    var suite: String?
    var inspectorName: String
    var createdAt: Date

    /// Set once the server inspection has been created during sync.
    var serverInspectionID: Int?
    /// Per-suite photo groups (the "+ Group" concept).
    var groups: [InspectionGroup]
    /// Last sync problem, for display. Cleared on a successful sync step.
    var syncError: String?

    /// Everything that can be synced has been. Permanently failed photos don't
    /// block this; they're shown separately with Retry / Discard.
    var synced: Bool {
        serverInspectionID != nil && groups.allSatisfy { $0.synced }
    }
    var photoCount: Int { groups.reduce(0) { $0 + $1.photos.count } }
    var failedCount: Int { groups.reduce(0) { $0 + $1.failedCount } }
}

/// A per-suite group of photos within an inspection. Maps to a server ad-hoc
/// "bucket" (quick-bucket) so its photos attribute to that suite in PropertyOS.
struct InspectionGroup: Codable, Identifiable, Sendable {
    let id: UUID
    var label: String        // "Walk-through Photos" or a suite label
    var unitID: Int?         // the suite this group belongs to (nil = whole property)
    var photos: [LocalPhoto]
    var serverBucketID: Int?

    var synced: Bool {
        serverBucketID != nil && photos.allSatisfy { $0.uploaded || $0.failedMessage != nil }
    }
    var failedCount: Int { photos.filter { $0.failedMessage != nil && !$0.uploaded }.count }
}

/// A photo captured for an inspection group. The original bytes live on disk as
/// `<id>.<ext>` until the server has them.
struct LocalPhoto: Codable, Identifiable, Sendable {
    let id: UUID
    var caption: String
    var createdAt: Date
    var uploaded: Bool
    /// Extension of the stored bytes; nil = legacy `.jpg`.
    var fileExtension: String?
    /// Set when the server permanently rejected the photo.
    var failedMessage: String?

    var format: ImageFormat { ImageFormat(fileExtension: fileExtension) }
    var filename: String { "\(id.uuidString).\(fileExtension ?? "jpg")" }
}
