import Foundation

/// A building from GET /api/capture/properties (real managed + prospect).
struct Property: Identifiable, Codable, Hashable, Sendable {
    let id: Int
    let name: String
    let city: String
    let address: String
    let prospect: Bool

    var subtitle: String {
        [address, city].filter { !$0.isEmpty }.joined(separator: ", ")
    }
}

/// A suite from GET /api/capture/units/:bid.
struct Unit: Identifiable, Codable, Hashable, Sendable {
    let unitID: Int
    let suite: String
    let tenant: String

    var id: Int { unitID }
    var label: String { tenant.isEmpty ? suite : "\(suite) — \(tenant)" }

    enum CodingKeys: String, CodingKey {
        case unitID = "unit_id"
        case suite, tenant
    }
}

/// Scope stamped on an uploaded photo, matching the server's enum.
enum PhotoScope: String { case property, tenant }
