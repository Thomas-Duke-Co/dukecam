import Foundation
import SwiftUI

/// Loads the property list and per-building units for the capture picker.
@MainActor
final class PropertyStore: ObservableObject {
    @Published var properties: [Property] = []
    @Published var units: [Unit] = []
    @Published var loadingProperties = false
    @Published var loadingUnits = false
    @Published var error: String?

    func loadProperties() async {
        loadingProperties = true; error = nil
        defer { loadingProperties = false }
        do { properties = try await DukeCamAPI.shared.properties() }
        catch { self.error = (error as? APIError)?.errorDescription ?? "Couldn't load properties" }
    }

    func loadUnits(for property: Property?) async {
        guard let property else { units = []; return }
        loadingUnits = true
        defer { loadingUnits = false }
        do { units = try await DukeCamAPI.shared.units(buildingID: property.id) }
        catch { units = [] }
    }
}
