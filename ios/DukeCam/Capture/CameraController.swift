import AVFoundation
import CoreLocation
import ImageIO
import SwiftUI

/// One finished capture: the camera's untouched file bytes (HEIC or JPEG, with
/// EXIF capture time and, when available, GPS) plus a ~200 px thumbnail.
struct CapturedPhoto: @unchecked Sendable {
    // CGImage is immutable and thread-safe; it just isn't annotated Sendable.
    let file: PhotoFile
    let thumbnail: CGImage?
}

enum CameraError: LocalizedError {
    case notRunning, noData

    var errorDescription: String? {
        switch self {
        case .notRunning: return "The camera isn't running."
        case .noData: return "The camera returned no image data."
        }
    }
}

// MARK: - Capture engine (session queue)

/// Owns the AVCaptureSession and photo output. Every touch of the session and
/// output happens on `queue`, so the class is safe to share across threads.
/// Each capture gets its own delegate object (keyed by the settings' uniqueID),
/// so rapid taps never overwrite each other and every photo is delivered.
final class CaptureEngine: NSObject, @unchecked Sendable {
    /// Read by the preview layer. Configuration and start/stop run on `queue`.
    let session = AVCaptureSession()
    private let output = AVCapturePhotoOutput()
    private let queue = DispatchQueue(label: "dukecam.camera.session")

    // Session-queue state.
    private var configured = false
    private var hasCamera = false
    private var inFlight: [Int64: PhotoCaptureProcessor] = [:]
    private var stopWhenIdle = false

    /// Configure (once) and start the session. Returns false if there's no camera.
    func start() async -> Bool {
        await withCheckedContinuation { cont in
            queue.async {
                if !self.configured { self.configure() }
                self.stopWhenIdle = false
                if self.hasCamera && !self.session.isRunning { self.session.startRunning() }
                cont.resume(returning: self.hasCamera)
            }
        }
    }

    /// Stop the session once any in-flight captures have been delivered.
    func stop() {
        queue.async {
            if self.inFlight.isEmpty { self.session.stopRunning() } else { self.stopWhenIdle = true }
        }
    }

    private func configure() {
        configured = true
        session.beginConfiguration()
        defer { session.commitConfiguration() }
        session.sessionPreset = .photo
        guard let device = AVCaptureDevice.default(.builtInWideAngleCamera, for: .video, position: .back),
              let input = try? AVCaptureDeviceInput(device: device),
              session.canAddInput(input) else { return }
        session.addInput(input)
        guard session.canAddOutput(output) else { return }
        session.addOutput(output)
        output.maxPhotoQualityPrioritization = .balanced
        hasCamera = true
    }

    /// Capture one photo. `onPhoto` runs on an AVFoundation callback thread, once
    /// per capture, even if the UI that asked for it has gone away.
    func capture(rotationAngle: CGFloat,
                 location: CLLocation?,
                 onPhoto: @escaping @Sendable (Result<CapturedPhoto, Error>) -> Void) {
        queue.async {
            guard self.hasCamera, self.session.isRunning else { onPhoto(.failure(CameraError.notRunning)); return }
            if let conn = self.output.connection(with: .video), conn.isVideoRotationAngleSupported(rotationAngle) {
                conn.videoRotationAngle = rotationAngle
            }
            let settings = self.output.availablePhotoCodecTypes.contains(.hevc)
                ? AVCapturePhotoSettings(format: [AVVideoCodecKey: AVVideoCodecType.hevc])
                : AVCapturePhotoSettings()
            settings.photoQualityPrioritization = .balanced
            let id = settings.uniqueID
            // The processor holds the engine strongly until the capture finishes,
            // so closing the camera mid-capture can't lose the photo.
            let processor = PhotoCaptureProcessor(location: location, onPhoto: onPhoto) { [self] in
                self.queue.async { self.finished(id) }
            }
            self.inFlight[id] = processor
            self.output.capturePhoto(with: settings, delegate: processor)
        }
    }

    private func finished(_ id: Int64) {
        inFlight[id] = nil
        if inFlight.isEmpty && stopWhenIdle {
            stopWhenIdle = false
            session.stopRunning()
        }
    }
}

/// Per-capture delegate. Produces the file bytes with GPS merged into the
/// camera's own metadata via `replacementMetadata`, so EXIF stays intact.
final class PhotoCaptureProcessor: NSObject, AVCapturePhotoCaptureDelegate,
                                   AVCapturePhotoFileDataRepresentationCustomizer, @unchecked Sendable {
    private let location: CLLocation?
    private let onPhoto: @Sendable (Result<CapturedPhoto, Error>) -> Void
    private let onDone: @Sendable () -> Void
    private var delivered = false   // AVFoundation calls a capture's delegate methods serially

    init(location: CLLocation?,
         onPhoto: @escaping @Sendable (Result<CapturedPhoto, Error>) -> Void,
         onDone: @escaping @Sendable () -> Void) {
        self.location = location
        self.onPhoto = onPhoto
        self.onDone = onDone
    }

    func photoOutput(_ output: AVCapturePhotoOutput,
                     didFinishProcessingPhoto photo: AVCapturePhoto,
                     error: Error?) {
        guard !delivered else { return }
        delivered = true
        if let error { onPhoto(.failure(error)); return }
        let data = location == nil ? photo.fileDataRepresentation() : photo.fileDataRepresentation(with: self)
        guard let data, let file = PhotoFile(data: data) else { onPhoto(.failure(CameraError.noData)); return }
        onPhoto(.success(CapturedPhoto(file: file, thumbnail: Thumbnail.make(from: data))))
    }

    func photoOutput(_ output: AVCapturePhotoOutput,
                     didFinishCaptureFor resolvedSettings: AVCaptureResolvedPhotoSettings,
                     error: Error?) {
        if !delivered {
            delivered = true
            onPhoto(.failure(error ?? CameraError.noData))
        }
        onDone()
    }

    func replacementMetadata(for photo: AVCapturePhoto) -> [String: Any]? {
        guard let location else { return nil }
        var metadata = photo.metadata
        metadata[kCGImagePropertyGPSDictionary as String] = LocationProvider.gpsDictionary(for: location)
        return metadata
    }
}

// MARK: - UI model (main actor)

/// Main-actor UI state for the burst camera. Only Sendable values (PhotoFile,
/// CapturedPhoto) cross between the capture queue and the UI.
@MainActor
final class CameraModel: ObservableObject {
    enum Status { case starting, ready, denied, unavailable }

    struct Thumb: Identifiable {
        let id: Int
        let image: CGImage
    }

    @Published private(set) var status: Status = .starting
    @Published private(set) var thumbnails: [Thumb] = []
    @Published private(set) var savedCount = 0
    @Published private(set) var lastError: String?

    let engine = CaptureEngine()
    private var rotation: AVCaptureDevice.RotationCoordinator?
    private var previewObservation: NSKeyValueObservation?
    private weak var previewLayer: AVCaptureVideoPreviewLayer?
    private var nextThumbID = 0
    private var stopped = false
    private static let maxThumbs = 12

    func start() async {
        stopped = false
        guard await Self.authorized() else { status = .denied; return }
        guard await engine.start() else { status = .unavailable; return }
        if stopped { engine.stop(); return }   // the camera was closed while starting
        LocationProvider.shared.start()
        status = .ready
        setUpRotation()
    }

    func stop() {
        stopped = true
        engine.stop()
        LocationProvider.shared.stop()
        previewObservation?.invalidate()
        previewObservation = nil
        rotation = nil
    }

    func attach(_ layer: AVCaptureVideoPreviewLayer) {
        previewLayer = layer
        setUpRotation()
    }

    /// Keep preview and captured photos level in any device orientation.
    private func setUpRotation() {
        guard status == .ready, rotation == nil, let layer = previewLayer,
              let device = AVCaptureDevice.default(.builtInWideAngleCamera, for: .video, position: .back) else { return }
        let rc = AVCaptureDevice.RotationCoordinator(device: device, previewLayer: layer)
        rotation = rc
        previewObservation = rc.observe(\.videoRotationAngleForHorizonLevelPreview, options: [.initial, .new]) { [weak self] rc, _ in
            let angle = rc.videoRotationAngleForHorizonLevelPreview
            Task { @MainActor in self?.applyPreviewAngle(angle) }
        }
    }

    private func applyPreviewAngle(_ angle: CGFloat) {
        guard let conn = previewLayer?.connection, conn.isVideoRotationAngleSupported(angle) else { return }
        conn.videoRotationAngle = angle
    }

    /// Take one photo and hand its bytes to `sink` (which persists it). Safe to
    /// call as fast as the user can tap.
    func shoot(sink: PhotoSink) {
        let angle = rotation?.videoRotationAngleForHorizonLevelCapture ?? 90
        engine.capture(rotationAngle: angle, location: LocationProvider.shared.currentFix()) { [weak self] result in
            Task {
                switch result {
                case .success(let shot):
                    do {
                        try await sink.save(shot.file)
                        await self?.didSave(shot)
                    } catch {
                        await self?.didFail(error.localizedDescription)
                    }
                case .failure(let error):
                    await self?.didFail(error.localizedDescription)
                }
            }
        }
    }

    private func didSave(_ shot: CapturedPhoto) {
        savedCount += 1
        lastError = nil
        guard let img = shot.thumbnail else { return }
        nextThumbID += 1
        thumbnails.append(Thumb(id: nextThumbID, image: img))
        if thumbnails.count > Self.maxThumbs { thumbnails.removeFirst(thumbnails.count - Self.maxThumbs) }
    }

    private func didFail(_ message: String) {
        lastError = message
    }

    private static func authorized() async -> Bool {
        switch AVCaptureDevice.authorizationStatus(for: .video) {
        case .authorized: return true
        case .notDetermined: return await AVCaptureDevice.requestAccess(for: .video)
        default: return false
        }
    }
}
