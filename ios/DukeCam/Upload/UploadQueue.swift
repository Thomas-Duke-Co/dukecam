import Foundation

extension Notification.Name {
    /// Posted (from any thread) whenever the upload manifest changes.
    static let uploadQueueChanged = Notification.Name("DukeCamUploadQueueChanged")
}

/// Disk-backed photo upload queue.
///
/// `enqueue` writes the photo's original bytes and then a manifest row to
/// Application Support, so a photo taken with zero signal is durable as soon as
/// it is captured. If the file write fails nothing is added and the caller gets
/// the error.
///
/// `drain` uploads eligible rows one at a time, re-reading the in-memory manifest
/// after every upload so photos added mid-drain go out in the same run. A drain
/// requested while one is running causes another pass. Transient failures back
/// off (exponential + jitter, Retry-After honoured, capped at about 5 minutes);
/// permanent 4xx rejections move the row to the failed list. Drains are
/// triggered by enqueue, app foreground, the network returning, and a timer for
/// the next backoff deadline, and each drain runs inside a UIKit background task.
///
/// This uses a foreground URLSession: if iOS suspends the app mid-upload, the
/// request fails and is retried on the next drain (uploads are idempotent via
/// `upload_id`). A background URLSession is future work.
actor UploadQueue {
    static let shared = UploadQueue()

    private let dir = AppDirectories.appSupport("UploadQueue")
    private var manifestURL: URL { dir.appendingPathComponent("manifest.json") }

    private var rows: [PendingUpload]
    private var draining = false
    private var drainRequested = false
    /// After a connectivity error, don't try any row before this time.
    private var offlineUntil: Date?
    private var wakeTask: Task<Void, Never>?

    init() {
        let url = AppDirectories.appSupport("UploadQueue").appendingPathComponent("manifest.json")
        if let data = try? Data(contentsOf: url),
           let decoded = try? JSONDecoder().decode([PendingUpload].self, from: data) {
            rows = decoded
        } else {
            rows = []
        }
    }

    // MARK: Manifest

    private func save() {
        do {
            let data = try JSONEncoder().encode(rows)
            try data.write(to: manifestURL, options: .atomic)
        } catch {
            // The in-memory copy is still authoritative for this run.
        }
        NotificationCenter.default.post(name: .uploadQueueChanged, object: nil)
    }

    private func update(_ id: UUID, _ change: (inout PendingUpload) -> Void) {
        guard let i = rows.firstIndex(where: { $0.id == id }) else { return }
        change(&rows[i])
        save()
    }

    func status() -> UploadQueueStatus {
        UploadQueueStatus(pending: rows.filter { !$0.isFailed }.count,
                          failed: rows.filter(\.isFailed))
    }

    // MARK: Enqueue

    /// Persist a photo + its tags, then kick a drain. Throws (and queues nothing)
    /// if the photo can't be written to disk.
    func enqueue(_ photo: PhotoFile, metadata m: UploadMetadata) throws {
        let row = PendingUpload(id: UUID(), projectID: m.projectID, workerName: m.workerName,
                                caption: m.caption, tag: m.tag, buildingID: m.buildingID,
                                unitID: m.unitID, scope: m.scope, createdAt: Date(), attempts: 0,
                                fileExtension: photo.format.fileExtension)
        do {
            try photo.data.write(to: dir.appendingPathComponent(row.imageFilename), options: .atomic)
        } catch {
            throw PhotoFileError.writeFailed(error.localizedDescription)
        }
        rows.append(row)
        save()
        requestDrain()
    }

    // MARK: User actions

    /// Retry everything now: clears backoff on pending rows (failed rows stay failed).
    func retryNow() {
        for i in rows.indices where !rows[i].isFailed { rows[i].nextAttemptAt = nil }
        offlineUntil = nil
        save()
        requestDrain()
    }

    /// Move a failed row back into the queue.
    func retry(_ id: UUID) {
        update(id) { $0.failedAt = nil; $0.attempts = 0; $0.nextAttemptAt = nil; $0.lastError = nil }
        requestDrain()
    }

    /// Delete a failed row and its photo.
    func discard(_ id: UUID) {
        guard let row = rows.first(where: { $0.id == id }) else { return }
        try? FileManager.default.removeItem(at: dir.appendingPathComponent(row.imageFilename))
        rows.removeAll { $0.id == id }
        save()
    }

    /// The network came back: connectivity backoff no longer applies.
    func networkAvailable() {
        offlineUntil = nil
        for i in rows.indices where !rows[i].isFailed { rows[i].nextAttemptAt = nil }
        requestDrain()
    }

    // MARK: Drain

    /// Fire-and-forget drain request; never blocks the caller on uploads.
    nonisolated func requestDrain() {
        Task { await self.drain() }
    }

    private func nextEligible(now: Date) -> PendingUpload? {
        if let o = offlineUntil, o > now { return nil }
        return rows.first { !$0.isFailed && ($0.nextAttemptAt ?? .distantPast) <= now }
    }

    func drain() async {
        drainRequested = true
        guard !draining else { return }
        draining = true
        wakeTask?.cancel(); wakeTask = nil
        let activity = await BackgroundActivity.begin("DukeCam uploads")

        while drainRequested {
            drainRequested = false
            while let row = nextEligible(now: Date()) {
                await attempt(row)
            }
        }

        draining = false
        await activity.end()
        scheduleWake()
    }

    /// Sleep until the earliest backoff deadline, then drain again.
    private func scheduleWake() {
        wakeTask?.cancel()
        let pending = rows.filter { !$0.isFailed }
        guard !pending.isEmpty else { wakeTask = nil; return }
        var at = pending.map { $0.nextAttemptAt ?? .distantPast }.min() ?? Date()
        if let o = offlineUntil, o > at { at = o }
        let delay = max(1, at.timeIntervalSinceNow)
        wakeTask = Task { [weak self] in
            try? await Task.sleep(nanoseconds: UInt64(delay * 1_000_000_000))
            guard !Task.isCancelled else { return }
            // Drain in a fresh task: cancelling this sleeper must never cancel uploads.
            self?.requestDrain()
        }
    }

    private func attempt(_ row: PendingUpload) async {
        let fileURL = dir.appendingPathComponent(row.imageFilename)
        guard let bytes = try? Data(contentsOf: fileURL, options: .mappedIfSafe) else {
            // Never drop a photo silently: surface the missing file as a failure.
            update(row.id) { $0.failedAt = Date(); $0.lastError = "The photo file is missing on this phone." }
            return
        }
        let outcome = await upload(row: row, bytes: bytes)
        switch outcome {
        case .success:
            rows.removeAll { $0.id == row.id }
            try? FileManager.default.removeItem(at: fileURL)
            save()
        case .permanent(let message):
            update(row.id) { $0.failedAt = Date(); $0.lastError = message; $0.attempts += 1 }
        case .transient(let message, let retryAfter):
            update(row.id) {
                $0.attempts += 1
                $0.lastError = message
                $0.nextAttemptAt = Date().addingTimeInterval(UploadHTTP.backoff(attempts: $0.attempts, retryAfter: retryAfter))
            }
        case .offline(let message):
            update(row.id) {
                $0.attempts += 1
                $0.lastError = message
                let next = Date().addingTimeInterval(UploadHTTP.backoff(attempts: $0.attempts, retryAfter: nil))
                $0.nextAttemptAt = next
                offlineUntil = next   // no point trying the rest right now
            }
        }
    }

    private func upload(row: PendingUpload, bytes: Data) async -> UploadOutcome {
        guard let url = URL(string: Auth.baseURL + "/api/upload") else {
            return .permanent(message: "The server URL is invalid. Check Settings → Advanced.")
        }
        let boundary = "DukeCam-\(UUID().uuidString)"
        var req = URLRequest(url: url)
        req.httpMethod = "POST"
        req.setValue("multipart/form-data; boundary=\(boundary)", forHTTPHeaderField: "Content-Type")
        req.setValue("application/json", forHTTPHeaderField: "Accept")
        Auth.apply(to: &req)

        var fields: [(String, String)] = [
            ("project_id", String(row.projectID)),
            ("worker_name", row.workerName),
            ("caption", row.caption),
            ("tag", row.tag),
            ("batch_id", row.id.uuidString),
            ("upload_id", row.id.uuidString),
        ]
        if let b = row.buildingID { fields.append(("building_id", String(b))) }
        if let u = row.unitID { fields.append(("unit_id", String(u))) }
        if let s = row.scope { fields.append(("scope", s)) }

        let body = MultipartBody.build(fields: fields, fileField: "file",
                                       filename: row.imageFilename, mime: row.format.mimeType,
                                       fileData: bytes, boundary: boundary)
        do {
            let (data, resp) = try await UploadHTTP.session.upload(for: req, from: body)
            return UploadHTTP.outcome(data: data, response: resp) { data, _ in
                // /api/upload answers JSON with an id; anything else (an HTML Wi-Fi
                // portal page) means the photo didn't reach us.
                guard let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] else { return false }
                return obj["id"] != nil || obj["status"] != nil
            }
        } catch {
            return UploadHTTP.outcome(for: error)
        }
    }
}
