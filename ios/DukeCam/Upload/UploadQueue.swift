import Foundation
import UIKit

/// Disk-backed, connectivity-aware photo upload queue.
///
/// enqueue() writes the JPEG + a manifest row to Application Support immediately,
/// so a photo taken with zero signal is durable the instant the shutter fires.
/// A URLSession with `waitsForConnectivity` drains the queue as soon as the
/// network returns; resume() re-attempts everything still pending on launch.
///
/// (Follow-up per the SwiftUI bead: promote to a background URLSession so drains
/// continue after the app is terminated. The disk manifest already makes that a
/// drop-in change — only the session/delegate wiring differs.)
actor UploadQueue {
    static let shared = UploadQueue()

    private let session: URLSession = {
        let c = URLSessionConfiguration.default
        c.waitsForConnectivity = true
        c.timeoutIntervalForRequest = 60
        c.timeoutIntervalForResource = 60 * 60 * 24 // keep trying for a day
        return URLSession(configuration: c)
    }()

    private var draining = false

    // MARK: Storage

    private var dir: URL {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        let d = base.appendingPathComponent("UploadQueue", isDirectory: true)
        try? FileManager.default.createDirectory(at: d, withIntermediateDirectories: true)
        return d
    }
    private var manifestURL: URL { dir.appendingPathComponent("manifest.json") }

    private func load() -> [PendingUpload] {
        guard let data = try? Data(contentsOf: manifestURL),
              let rows = try? JSONDecoder().decode([PendingUpload].self, from: data)
        else { return [] }
        return rows
    }
    private func save(_ rows: [PendingUpload]) {
        if let data = try? JSONEncoder().encode(rows) { try? data.write(to: manifestURL, options: .atomic) }
    }

    func pendingCount() -> Int { load().count }

    // MARK: Enqueue

    /// Persist a photo + its tags, then kick a drain. Returns immediately.
    func enqueue(image: UIImage,
                 projectID: Int,
                 workerName: String,
                 caption: String,
                 tag: String,
                 buildingID: Int?,
                 unitID: Int?,
                 scope: String?) {
        var row = PendingUpload(id: UUID(), projectID: projectID, workerName: workerName,
                                caption: caption, tag: tag, buildingID: buildingID,
                                unitID: unitID, scope: scope, createdAt: Date(), attempts: 0)
        guard let jpeg = image.jpegData(compressionQuality: 0.85) else { return }
        try? jpeg.write(to: dir.appendingPathComponent(row.imageFilename), options: .atomic)
        var rows = load(); rows.append(row); save(rows)
        _ = row // silence unused mutation warning path
        Task { await drain() }
    }

    /// Re-attempt every pending upload (call on launch and on manual retry).
    func resume() async { await drain() }

    // MARK: Drain

    private func drain() async {
        if draining { return }
        draining = true
        defer { draining = false }

        for row in load() {
            let imageURL = dir.appendingPathComponent(row.imageFilename)
            guard let jpeg = try? Data(contentsOf: imageURL) else { remove(row.id); continue }
            do {
                try await upload(row: row, jpeg: jpeg)
                remove(row.id)
                try? FileManager.default.removeItem(at: imageURL)
            } catch {
                bumpAttempts(row.id) // leave it queued; a later resume() retries
            }
        }
    }

    private func remove(_ id: UUID) { save(load().filter { $0.id != id }) }
    private func bumpAttempts(_ id: UUID) {
        var rows = load()
        if let i = rows.firstIndex(where: { $0.id == id }) { rows[i].attempts += 1; save(rows) }
    }

    private func upload(row: PendingUpload, jpeg: Data) async throws {
        guard let url = URL(string: Auth.baseURL + "/api/upload") else { throw APIError.badURL }
        let boundary = "DukeCam-\(UUID().uuidString)"
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        Auth.apply(to: &req)

        var fields: [String: String] = [
            "project_id": String(row.projectID),
            "worker_name": row.workerName,
            "caption": row.caption,
            "tag": row.tag,
            "batch_id": row.id.uuidString,
        ]
        if let b = row.buildingID { fields["building_id"] = String(b) }
        if let u = row.unitID { fields["unit_id"] = String(u) }
        if let s = row.scope { fields["scope"] = s }

        let body = MultipartBody.build(fields: fields, fileField: "file",
                                       filename: row.imageFilename, mime: "image/jpeg",
                                       fileData: jpeg, boundary: boundary)
        let (_, resp) = try await session.upload(for: req, from: body)
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        guard (200..<300).contains(code) else { throw APIError.badStatus(code) }
    }
}

/// Minimal multipart/form-data body builder.
enum MultipartBody {
    static func build(fields: [String: String], fileField: String, filename: String,
                      mime: String, fileData: Data, boundary: String) -> Data {
        var body = Data()
        func append(_ s: String) { body.append(s.data(using: .utf8)!) }
        for (k, v) in fields {
            append("--\(boundary)\r\n")
            append("Content-Disposition: form-data; name=\"\(k)\"\r\n\r\n")
            append("\(v)\r\n")
        }
        append("--\(boundary)\r\n")
        append("Content-Disposition: form-data; name=\"\(fileField)\"; filename=\"\(filename)\"\r\n")
        append("Content-Type: \(mime)\r\n\r\n")
        body.append(fileData)
        append("\r\n--\(boundary)--\r\n")
        return body
    }
}
