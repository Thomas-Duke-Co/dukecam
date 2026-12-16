import Foundation

enum InspectionError: LocalizedError {
    case draftGone

    var errorDescription: String? {
        switch self {
        case .draftGone: return "That inspection or group no longer exists."
        }
    }
}

/// Offline-first inspection store: drafts and their photos are persisted to disk
/// immediately, so an inspection created and shot with no signal is durable.
///
/// `sync` reconciles one draft to the server — create inspection → per-suite
/// buckets → upload photos — and is safe to re-run: create sends `client_id`
/// (the draft UUID), quick-bucket is get-or-create by label, and each photo
/// upload sends `upload_id` (the photo UUID). A per-draft lock stops the launch
/// sync and a manual Sync from interleaving. After every network step the
/// current draft is re-read and only the specific field is updated, so photos
/// or groups added during a sync are kept (and picked up by the same pass).
@MainActor
final class InspectionStore: ObservableObject {
    static let shared = InspectionStore()

    @Published private(set) var drafts: [InspectionDraft] = []
    @Published private(set) var syncingIDs: Set<UUID> = []

    var syncing: Bool { !syncingIDs.isEmpty }
    func isSyncing(_ id: UUID) -> Bool { syncingIDs.contains(id) }

    private var inFlight: Set<UUID> = []
    /// Drafts whose last failure was permanent; automatic syncs skip them until
    /// the user taps Sync.
    private var blocked: Set<UUID> = []
    private var retryTask: Task<Void, Never>?

    nonisolated static let photoDir = AppDirectories.appSupport("Inspections")
    private var manifestURL: URL { Self.photoDir.appendingPathComponent("drafts.json") }

    init() {
        let url = Self.photoDir.appendingPathComponent("drafts.json")
        if let data = try? Data(contentsOf: url),
           let rows = try? JSONDecoder().decode([InspectionDraft].self, from: data) {
            drafts = rows
        }
    }

    // MARK: Storage

    private func persist() {
        if let data = try? JSONEncoder().encode(drafts) { try? data.write(to: manifestURL, options: .atomic) }
    }

    private func draft(_ id: UUID) -> InspectionDraft? { drafts.first { $0.id == id } }

    /// Apply a change to the *current* copy of a draft. Returns false if it's gone.
    @discardableResult
    private func mutate(_ id: UUID, _ change: (inout InspectionDraft) -> Void) -> Bool {
        guard let i = drafts.firstIndex(where: { $0.id == id }) else { return false }
        change(&drafts[i])
        persist()
        return true
    }

    private func mutatePhoto(_ draftID: UUID, group: UUID, photo: UUID, _ change: (inout LocalPhoto) -> Void) {
        mutate(draftID) { d in
            guard let gi = d.groups.firstIndex(where: { $0.id == group }),
                  let pi = d.groups[gi].photos.firstIndex(where: { $0.id == photo }) else { return }
            change(&d.groups[gi].photos[pi])
        }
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
        drafts.append(draft)
        persist()
        return draft
    }

    func addGroup(to draftID: UUID, label: String, unitID: Int?) {
        mutate(draftID) {
            $0.groups.append(InspectionGroup(id: UUID(), label: label, unitID: unitID, photos: [], serverBucketID: nil))
        }
    }

    /// Only fully synced drafts with no failed photos can be deleted, so a photo
    /// is never thrown away without the user choosing to.
    func canDelete(_ draft: InspectionDraft) -> Bool { draft.synced && draft.failedCount == 0 && !isSyncing(draft.id) }

    func deleteDraft(_ id: UUID) {
        guard let d = draft(id), canDelete(d) else { return }
        for g in d.groups { for p in g.photos { try? FileManager.default.removeItem(at: Self.photoDir.appendingPathComponent(p.filename)) } }
        drafts.removeAll { $0.id == id }
        persist()
    }

    // MARK: Photos

    /// Persist one photo (original bytes) into a group. The file is written on
    /// the caller's thread first; if that fails nothing is added and the error
    /// is thrown. Safe to call from any thread.
    nonisolated func save(_ photo: PhotoFile, to draftID: UUID, group groupID: UUID) async throws {
        let local = LocalPhoto(id: UUID(), caption: "", createdAt: Date(), uploaded: false,
                               fileExtension: photo.format.fileExtension)
        let url = Self.photoDir.appendingPathComponent(local.filename)
        do {
            try photo.data.write(to: url, options: .atomic)
        } catch {
            throw PhotoFileError.writeFailed(error.localizedDescription)
        }
        guard await attach(local, to: draftID, group: groupID) else {
            try? FileManager.default.removeItem(at: url)
            throw InspectionError.draftGone
        }
    }

    private func attach(_ photo: LocalPhoto, to draftID: UUID, group groupID: UUID) -> Bool {
        var attached = false
        mutate(draftID) { d in
            guard let gi = d.groups.firstIndex(where: { $0.id == groupID }) else { return }
            d.groups[gi].photos.append(photo)
            attached = true
        }
        return attached
    }

    /// Put a draft's permanently failed photos back in line and sync now.
    func retryFailed(_ draftID: UUID) {
        mutate(draftID) { d in
            for gi in d.groups.indices {
                for pi in d.groups[gi].photos.indices { d.groups[gi].photos[pi].failedMessage = nil }
            }
        }
        Task { await sync(draftID, manual: true) }
    }

    /// Delete a draft's permanently failed photos (user-confirmed).
    func discardFailed(_ draftID: UUID) {
        mutate(draftID) { d in
            for gi in d.groups.indices {
                let failed = d.groups[gi].photos.filter { $0.failedMessage != nil && !$0.uploaded }
                for p in failed { try? FileManager.default.removeItem(at: Self.photoDir.appendingPathComponent(p.filename)) }
                d.groups[gi].photos.removeAll { p in failed.contains { $0.id == p.id } }
            }
        }
    }

    // MARK: Sync

    /// Sync every unsynced draft (launch, foreground, network back).
    func syncAll() async {
        for id in drafts.filter({ !$0.synced && !blocked.contains($0.id) }).map(\.id) {
            await sync(id)
        }
    }

    func sync(_ draftID: UUID, manual: Bool = false) async {
        if manual { blocked.remove(draftID) }
        guard !blocked.contains(draftID), !inFlight.contains(draftID), let start = draft(draftID) else { return }
        inFlight.insert(draftID); syncingIDs = inFlight
        let activity = BackgroundActivity.begin("DukeCam inspection sync")
        defer {
            inFlight.remove(draftID); syncingIDs = inFlight
            activity.end()
        }

        // 1. The server inspection (client_id makes a repeat return the same one).
        let inspectionID: Int
        if let existing = start.serverInspectionID {
            inspectionID = existing
        } else {
            let (outcome, id) = await Self.createServerInspection(start)
            guard case .success = outcome, let id else { fail(draftID, outcome); return }
            inspectionID = id
            guard mutate(draftID, { $0.serverInspectionID = id; $0.syncError = nil }) else { return }
        }

        // 2. Buckets and photos. Re-read the draft every step.
        var tried = Set<UUID>()
        while let current = draft(draftID) {
            if let g = current.groups.first(where: { $0.serverBucketID == nil }) {
                let (outcome, bucket) = await Self.createBucket(inspectionID, label: g.label)
                guard case .success = outcome, let bucket else { fail(draftID, outcome); return }
                mutate(draftID) { d in
                    if let gi = d.groups.firstIndex(where: { $0.id == g.id }) { d.groups[gi].serverBucketID = bucket }
                }
                continue
            }

            var next: (group: InspectionGroup, photo: LocalPhoto)?
            outer: for g in current.groups {
                for p in g.photos where !p.uploaded && p.failedMessage == nil && !tried.contains(p.id) {
                    next = (g, p); break outer
                }
            }
            guard let (group, photo) = next, let bucket = group.serverBucketID else { break }
            tried.insert(photo.id)

            let outcome = await Self.uploadPhoto(inspectionID, bucket: bucket, photo: photo)
            switch outcome {
            case .success:
                mutatePhoto(draftID, group: group.id, photo: photo.id) { $0.uploaded = true }
                try? FileManager.default.removeItem(at: Self.photoDir.appendingPathComponent(photo.filename))
            case .permanent(let message):
                mutatePhoto(draftID, group: group.id, photo: photo.id) { $0.failedMessage = message }
            case .transient, .offline:
                fail(draftID, outcome); return
            }
        }
        mutate(draftID) { $0.syncError = nil }
    }

    /// Record a failed step. Permanent failures wait for a manual Sync; transient
    /// ones retry shortly (and on foreground / network return).
    private func fail(_ draftID: UUID, _ outcome: UploadOutcome) {
        let message: String
        switch outcome {
        case .success: return
        case .permanent(let m): message = m; blocked.insert(draftID)
        case .transient(let m, _), .offline(let m): message = m; scheduleRetry(outcome)
        }
        mutate(draftID) { $0.syncError = message }
    }

    private func scheduleRetry(_ outcome: UploadOutcome) {
        guard retryTask == nil else { return }
        var retryAfter: TimeInterval?
        if case .transient(_, let ra) = outcome { retryAfter = ra }
        let delay = UploadHTTP.backoff(attempts: 4, retryAfter: retryAfter)   // ~20-40 s
        retryTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            guard let self else { return }
            self.retryTask = nil
            await self.syncAll()
        }
    }

    // MARK: Requests (run off the main actor)

    /// POST /api/inspections/create → the server answers with an HX-Redirect
    /// header to /inspection/<id>; we parse the id from it.
    private nonisolated static func createServerInspection(_ draft: InspectionDraft) async -> (UploadOutcome, Int?) {
        guard let url = URL(string: Auth.baseURL + "/api/inspections/create") else {
            return (.permanent(message: "The server URL is invalid."), nil)
        }
        var fields = [
            "template_id": "0",
            "property_id": String(draft.propertyID),
            "property_name": draft.propertyName,
            "building_id": String(draft.propertyID),
            "inspector_name": draft.inspectorName,
            "client_id": draft.id.uuidString,
        ]
        if let u = draft.unitID { fields["unit_id"] = String(u) }
        do {
            let (data, resp) = try await postForm(url: url, fields: fields)
            var id: Int?
            let outcome = UploadHTTP.outcome(data: data, response: resp) { _, http in
                let loc = http.value(forHTTPHeaderField: "HX-Redirect") ?? http.value(forHTTPHeaderField: "Location") ?? ""
                id = Int(loc.split(separator: "/").last.map(String.init) ?? "")
                return id != nil
            }
            return (outcome, id)
        } catch {
            return (UploadHTTP.outcome(for: error), nil)
        }
    }

    /// POST /api/inspections/:id/quick-bucket (get-or-create by label).
    private nonisolated static func createBucket(_ inspectionID: Int, label: String) async -> (UploadOutcome, Int?) {
        guard let url = URL(string: Auth.baseURL + "/api/inspections/\(inspectionID)/quick-bucket") else {
            return (.permanent(message: "The server URL is invalid."), nil)
        }
        struct R: Decodable { let item_id: Int }
        do {
            let (data, resp) = try await postForm(url: url, fields: ["label": label])
            var id: Int?
            let outcome = UploadHTTP.outcome(data: data, response: resp) { data, _ in
                id = (try? JSONDecoder().decode(R.self, from: data))?.item_id
                return id != nil
            }
            return (outcome, id)
        } catch {
            return (UploadHTTP.outcome(for: error), nil)
        }
    }

    /// POST /api/inspections/:id/adhoc/:adhocId/photo (multipart "photo",
    /// `upload_id` = the photo UUID so a retry never stores it twice).
    private nonisolated static func uploadPhoto(_ inspectionID: Int, bucket: Int, photo: LocalPhoto) async -> UploadOutcome {
        guard let url = URL(string: Auth.baseURL + "/api/inspections/\(inspectionID)/adhoc/\(bucket)/photo") else {
            return .permanent(message: "The server URL is invalid.")
        }
        guard let bytes = try? Data(contentsOf: photoDir.appendingPathComponent(photo.filename), options: .mappedIfSafe) else {
            return .permanent(message: "The photo file is missing on this phone.")
        }
        let boundary = "DukeCam-\(UUID().uuidString)"
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        req.setValue("true", forHTTPHeaderField: "HX-Request")
        Auth.apply(to: &req)
        var fields: [(String, String)] = [("upload_id", photo.id.uuidString)]
        if !photo.caption.isEmpty { fields.append(("caption", photo.caption)) }
        let body = MultipartBody.build(fields: fields, fileField: "photo", filename: photo.filename,
                                       mime: photo.format.mimeType, fileData: bytes, boundary: boundary)
        do {
            let (data, resp) = try await UploadHTTP.session.upload(for: req, from: body)
            return UploadHTTP.outcome(data: data, response: resp)
        } catch {
            return UploadHTTP.outcome(for: error)
        }
    }

    private nonisolated static func postForm(url: URL, fields: [String: String]) async throws -> (Data, URLResponse) {
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("application/x-www-form-urlencoded", forHTTPHeaderField: "Content-Type")
        req.setValue("true", forHTTPHeaderField: "HX-Request") // ask for the HX-Redirect header
        Auth.apply(to: &req)
        req.httpBody = fields.map { "\($0.key)=\($0.value.addingPercentEncoding(withAllowedCharacters: .urlQueryValueAllowed) ?? $0.value)" }
            .joined(separator: "&").data(using: .utf8)
        return try await UploadHTTP.session.data(for: req)
    }
}

private extension CharacterSet {
    static let urlQueryValueAllowed: CharacterSet = {
        var cs = CharacterSet.urlQueryAllowed
        cs.remove(charactersIn: "&=+")
        return cs
    }()
}
