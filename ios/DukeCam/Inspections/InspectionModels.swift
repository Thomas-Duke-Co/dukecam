import Foundation

/// A locally-created inspection that lives on-device first and syncs to the
/// server when connectivity returns — so a walk can start in a dead zone.
struct InspectionDraft: Codable, Identifiable {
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

    var synced: Bool {
        serverInspectionID != nil && groups.allSatisfy { $0.synced }
    }
    var photoCount: Int { groups.reduce(0) { $0 + $1.photos.count } }
}

/// A per-suite group of photos within an inspection. Maps to a server ad-hoc
/// "bucket" (quick-bucket) so its photos attribute to that suite in PropertyOS.
struct InspectionGroup: Codable, Identifiable {
    let id: UUID
    var label: String        // "Walk-through Photos" or a suite label
    var unitID: Int?         // the suite this group belongs to (nil = whole property)
    var photos: [LocalPhoto]
    var serverBucketID: Int?

    var synced: Bool {
        serverBucketID != nil && photos.allSatisfy { $0.uploaded }
    }
}

/// A photo captured for an inspection group. Bytes live on disk as `<id>.jpg`.
struct LocalPhoto: Codable, Identifiable {
    let id: UUID
    var caption: String
    var createdAt: Date
    var uploaded: Bool

    var filename: String { "\(id.uuidString).jpg" }
}
