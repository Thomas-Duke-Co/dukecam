import Foundation
import UIKit

/// Offline-first inspection store: drafts + their photos are persisted to disk
/// immediately, so an inspection created and shot with no signal is durable.
/// sync() reconciles a draft to the server — create inspection → per-suite
/// buckets → upload photos — and is safe to re-run (each step is idempotent by
/// checking the server id it already holds).
@MainActor
final class InspectionStore: ObservableObject {
    static let shared = InspectionStore()

    @Published private(set) var drafts: [InspectionDraft] = []
    @Published var syncing = false

    private let session: URLSession = {
        let c = URLSessionConfiguration.default
        c.waitsForConnectivity = true
        c.timeoutIntervalForResource = 60 * 60 * 24
        return URLSession(configuration: c)
    }()

    init() { drafts = loadManifest() }

    // MARK: Storage

    private var dir: URL {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        let d = base.appendingPathComponent("Inspections", isDirectory: true)
        try? FileManager.default.createDirectory(at: d, withIntermediateDirectories: true)
        return d
    }
    private var manifestURL: URL { dir.appendingPathComponent("drafts.json") }

    private func loadManifest() -> [InspectionDraft] {
        guard let data = try? Data(contentsOf: manifestURL),
              let rows = try? JSONDecoder().decode([InspectionDraft].self, from: data) else { return [] }
        return rows
    }
    private func persist() {
        if let data = try? JSONEncoder().encode(drafts) { try? data.write(to: manifestURL, options: .atomic) }
    }
    private func replace(_ draft: InspectionDraft) {
        if let i = drafts.firstIndex(where: { $0.id == draft.id }) { drafts[i] = draft } else { drafts.append(draft) }
        persist()
    }

    // MARK: Draft lifecycle

    @discardableResult
    func createDraft(property: Property, unit: Unit?, inspector: String) -> InspectionDraft {
        let group = InspectionGroup(id: UUID(), label: unit?.suite ?? "Walk-through Photos",
                                    unitID: unit?.unitID, photos: [], serverBucketID: nil)
        let draft = InspectionDraft(id: UUID(), propertyID: property.id, propertyName: property.name,
                                    unitID: unit?.unitID, suite: unit?.suite,
                                    inspectorName: inspector, createdAt: Date(),
                                    serverInspectionID: nil, groups: [group])
        replace(draft)
        return draft
    }

    func addGroup(to draftID: UUID, label: String, unitID: Int?) {
        guard var draft = drafts.first(where: { $0.id == draftID }) else { return }
        draft.groups.append(InspectionGroup(id: UUID(), label: label, unitID: unitID, photos: [], serverBucketID: nil))
        replace(draft)
    }

    func addPhotos(_ images: [UIImage], to draftID: UUID, group groupID: UUID, caption: String) {
        guard var draft = drafts.first(where: { $0.id == draftID }),
              let gi = draft.groups.firstIndex(where: { $0.id == groupID }) else { return }
        for img in images {
            let photo = LocalPhoto(id: UUID(), caption: caption, createdAt: Date(), uploaded: false)
            if let jpeg = img.jpegData(compressionQuality: 0.85) {
                try? jpeg.write(to: dir.appendingPathComponent(photo.filename), options: .atomic)
                draft.groups[gi].photos.append(photo)
            }
        }
        replace(draft)
    }

    // MARK: Sync

    func syncAll() async { for d in drafts where !d.synced { await sync(d.id) } }

    func sync(_ draftID: UUID) async {
        guard var draft = drafts.first(where: { $0.id == draftID }) else { return }
        syncing = true; defer { syncing = false }
        do {
            if draft.serverInspectionID == nil {
                draft.serverInspectionID = try await createServerInspection(draft)
                replace(draft)
            }
            guard let inspID = draft.serverInspectionID else { return }

            for gi in draft.groups.indices {
                if draft.groups[gi].serverBucketID == nil {
                    draft.groups[gi].serverBucketID = try await createBucket(inspID, label: draft.groups[gi].label)
                    replace(draft)
                }
                guard let bucket = draft.groups[gi].serverBucketID else { continue }
                for pi in draft.groups[gi].photos.indices where !draft.groups[gi].photos[pi].uploaded {
                    let file = dir.appendingPathComponent(draft.groups[gi].photos[pi].filename)
                    guard let jpeg = try? Data(contentsOf: file) else { continue }
                    try await uploadInspectionPhoto(inspID, bucket: bucket, jpeg: jpeg,
                                                    filename: draft.groups[gi].photos[pi].filename)
                    draft.groups[gi].photos[pi].uploaded = true
                    try? FileManager.default.removeItem(at: file)
                    replace(draft)
                }
            }
        } catch {
            // leave the draft as-is; a later syncAll() resumes from where it stopped.
        }
    }

    /// POST /api/inspections/create → the server answers with an HX-Redirect
    /// header to /inspection/<id>; we parse the id from it.
    private func createServerInspection(_ draft: InspectionDraft) async throws -> Int {
        guard let url = URL(string: Auth.baseURL + "/api/inspections/create") else { throw APIError.badURL }
        var fields = [
            "template_id": "0",
            "property_id": String(draft.propertyID),
            "property_name": draft.propertyName,
            "building_id": String(draft.propertyID),
            "inspector_name": draft.inspectorName,
        ]
        if let u = draft.unitID { fields["unit_id"] = String(u) }
        let (_, resp) = try await postForm(url: url, fields: fields)
        if let loc = resp.value(forHTTPHeaderField: "HX-Redirect") ?? resp.value(forHTTPHeaderField: "Location"),
           let id = Int(loc.split(separator: "/").last.map(String.init) ?? "") { return id }
        throw APIError.badStatus(resp.statusCode)
    }

    private func createBucket(_ inspID: Int, label: String) async throws -> Int {
        guard let url = URL(string: Auth.baseURL + "/api/inspections/\(inspID)/quick-bucket") else { throw APIError.badURL }
        let (data, resp) = try await postForm(url: url, fields: ["label": label])
        guard (200..<300).contains(resp.statusCode) else { throw APIError.badStatus(resp.statusCode) }
        struct R: Decodable { let item_id: Int }
        return try JSONDecoder().decode(R.self, from: data).item_id
    }

    private func uploadInspectionPhoto(_ inspID: Int, bucket: Int, jpeg: Data, filename: String) async throws {
        guard let url = URL(string: Auth.baseURL + "/api/inspections/\(inspID)/adhoc/\(bucket)/photo") else { throw APIError.badURL }
        let boundary = "DukeCam-\(UUID().uuidString)"
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        Auth.apply(to: &req)
        let body = MultipartBody.build(fields: [:], fileField: "photo", filename: filename,
                                       mime: "image/jpeg", fileData: jpeg, boundary: boundary)
        let (_, resp) = try await session.upload(for: req, from: body)
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(code) else { throw APIError.badStatus(code) }
    }

    private func postForm(url: URL, fields: [String: String]) async throws -> (Data, HTTPURLResponse) {
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("application/x-www-form-urlencoded", forHTTPHeaderField: "Content-Type")
        req.setValue("true", forHTTPHeaderField: "HX-Request") // ask for the HX-Redirect header
        Auth.apply(to: &req)
        req.httpBody = fields.map { "\($0.key)=\($0.value.addingPercentEncoding(withAllowedCharacters: .urlQueryValueAllowed) ?? $0.value)" }
            .joined(separator: "&").data(using: .utf8)
        let (data, resp) = try await session.data(for: req)
        return (data, resp as? HTTPURLResponse ?? HTTPURLResponse())
    }
}

private extension CharacterSet {
    static let urlQueryValueAllowed: CharacterSet = {
        var cs = CharacterSet.urlQueryAllowed
        cs.remove(charactersIn: "&=+")
        return cs
    }()
}
