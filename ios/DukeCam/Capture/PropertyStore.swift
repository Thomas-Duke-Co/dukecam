import Foundation
import SwiftUI

/// Loads the property list and per-building units for the capture and
/// inspection pickers. The last good lists are cached as JSON in Application
/// Support and shown first, so a cold launch in a dead zone still has a picker.
/// "Whole property" never depends on units loading.
@MainActor
final class PropertyStore: ObservableObject {
    @Published var properties: [Property] = []
    @Published var units: [Unit] = []
    @Published var loadingProperties = false
    @Published var loadingUnits = false
    @Published var error: String?

    private var unitsFor: Int?

    func loadProperties() async {
        if properties.isEmpty, let cached = PropertyCache.loadProperties() { properties = cached }
        loadingProperties = true; error = nil
        defer { loadingProperties = false }
        do {
            let fresh = try await DukeCamAPI.shared.properties()
            properties = fresh
            PropertyCache.save(properties: fresh)
        } catch {
            let why = (error as? APIError)?.errorDescription ?? error.localizedDescription
            self.error = properties.isEmpty
                ? "Couldn't load properties: \(why)"
                : "Offline — showing the saved property list."
        }
    }

    func loadUnits(for property: Property?) async {
        guard let property else { units = []; unitsFor = nil; return }
        unitsFor = property.id
        units = PropertyCache.loadUnits(buildingID: property.id) ?? []
        loadingUnits = true
        defer { if unitsFor == property.id { loadingUnits = false } }
        do {
            let fresh = try await DukeCamAPI.shared.units(buildingID: property.id)
            PropertyCache.save(units: fresh, buildingID: property.id)
            if unitsFor == property.id { units = fresh }   // ignore a stale reply after switching
        } catch {
            // Keep the cached suites (if any); "Whole property" still works.
        }
    }
}

/// JSON cache of the last property and unit lists.
enum PropertyCache {
    private static var dir: URL { AppDirectories.appSupport("PropertyCache") }

    static func loadProperties() -> [Property]? { read([Property].self, "properties.json") }
    static func save(properties: [Property]) { write(properties, "properties.json") }

    static func loadUnits(buildingID: Int) -> [Unit]? { read([Unit].self, "units-\(buildingID).json") }
    static func save(units: [Unit], buildingID: Int) { write(units, "units-\(buildingID).json") }

    private static func read<T: Decodable>(_ type: T.Type, _ name: String) -> T? {
        guard let data = try? Data(contentsOf: dir.appendingPathComponent(name)) else { return nil }
        return try? JSONDecoder().decode(T.self, from: data)
    }

    private static func write<T: Encodable>(_ value: T, _ name: String) {
        guard let data = try? JSONEncoder().encode(value) else { return }
        try? data.write(to: dir.appendingPathComponent(name), options: .atomic)
    }
}
