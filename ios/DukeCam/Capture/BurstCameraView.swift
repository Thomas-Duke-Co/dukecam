import SwiftUI
import AVFoundation

/// Live-camera burst capture, matching the web "Take Photos" rapid-shoot: the
/// camera stays open between shots, each capture is handed back immediately
/// (the caller queues it), and a running count + thumbnail strip give feedback.
struct BurstCameraView: View {
    /// Called for every captured frame — the caller enqueues it to UploadQueue.
    var onShot: (UIImage) -> Void
    @Environment(\.dismiss) private var dismiss

    @StateObject private var camera = CameraController()
    @State private var count = 0
    @State private var thumbnails: [UIImage] = []

    var body: some View {
        ZStack {
            Color.black.ignoresSafeArea()
            CameraPreview(session: camera.session).ignoresSafeArea()

            VStack {
                topBar
                Spacer()
                thumbnailStrip
                shutterBar
            }
        }
        .task { await camera.start() }
        .onDisappear { camera.stop() }
        .statusBarHidden()
    }

    private var topBar: some View {
        HStack {
            Button { dismiss() } label: {
                Image(systemName: "xmark").font(.title3.weight(.bold))
                    .foregroundStyle(.white).padding(10)
                    .background(.ultraThinMaterial, in: Circle())
            }
            Spacer()
            Text("\(count) shot\(count == 1 ? "" : "s")")
                .font(.headline).foregroundStyle(.white)
                .padding(.horizontal, 14).padding(.vertical, 8)
                .background(.ultraThinMaterial, in: Capsule())
        }
        .padding()
    }

    private var thumbnailStrip: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 8) {
                ForEach(Array(thumbnails.suffix(12).enumerated()), id: \.offset) { _, img in
                    Image(uiImage: img).resizable().scaledToFill()
                        .frame(width: 56, height: 56).clipShape(RoundedRectangle(cornerRadius: 8))
                }
            }
            .padding(.horizontal)
        }
        .frame(height: thumbnails.isEmpty ? 0 : 64)
    }

    private var shutterBar: some View {
        HStack {
            Spacer()
            Button { shoot() } label: {
                ZStack {
                    Circle().stroke(.white, lineWidth: 4).frame(width: 74, height: 74)
                    Circle().fill(.white).frame(width: 60, height: 60)
                }
            }
            .disabled(!camera.isReady)
            Spacer()
        }
        .overlay(alignment: .trailing) {
            Button("Done") { dismiss() }
                .font(.headline).foregroundStyle(.white).padding(.trailing, 28)
        }
        .padding(.bottom, 28)
    }

    private func shoot() {
        camera.capture { image in
            guard let image else { return }
            count += 1
            thumbnails.append(image)
            onShot(image)
        }
    }
}

/// AVCaptureVideoPreviewLayer host.
struct CameraPreview: UIViewRepresentable {
    let session: AVCaptureSession

    func makeUIView(context: Context) -> PreviewView {
        let v = PreviewView()
        v.videoPreviewLayer.session = session
        v.videoPreviewLayer.videoGravity = .resizeAspectFill
        return v
    }
    func updateUIView(_ uiView: PreviewView, context: Context) {}

    final class PreviewView: UIView {
        override class var layerClass: AnyClass { AVCaptureVideoPreviewLayer.self }
        var videoPreviewLayer: AVCaptureVideoPreviewLayer { layer as! AVCaptureVideoPreviewLayer }
    }
}

/// Owns the capture session + photo output. Session work stays off the main thread.
@MainActor
final class CameraController: NSObject, ObservableObject {
    let session = AVCaptureSession()
    @Published var isReady = false

    private let output = AVCapturePhotoOutput()
    private let queue = DispatchQueue(label: "dukecam.camera")
    private var completion: ((UIImage?) -> Void)?

    func start() async {
        guard await authorized() else { return }
        queue.async { [weak self] in
            guard let self else { return }
            self.session.beginConfiguration()
            self.session.sessionPreset = .photo
            if let device = AVCaptureDevice.default(.builtInWideAngleCamera, for: .video, position: .back),
               let input = try? AVCaptureDeviceInput(device: device),
               self.session.canAddInput(input) {
                self.session.addInput(input)
            }
            if self.session.canAddOutput(self.output) { self.session.addOutput(self.output) }
            self.session.commitConfiguration()
            self.session.startRunning()
            Task { @MainActor in self.isReady = true }
        }
    }

    func stop() {
        queue.async { [weak self] in self?.session.stopRunning() }
    }

    func capture(_ completion: @escaping (UIImage?) -> Void) {
        self.completion = completion
        let settings = AVCapturePhotoSettings()
        output.capturePhoto(with: settings, delegate: self)
    }

    private func authorized() async -> Bool {
        switch AVCaptureDevice.authorizationStatus(for: .video) {
        case .authorized: return true
        case .notDetermined: return await AVCaptureDevice.requestAccess(for: .video)
        default: return false
        }
    }
}

extension CameraController: AVCapturePhotoCaptureDelegate {
    nonisolated func photoOutput(_ output: AVCapturePhotoOutput,
                                 didFinishProcessingPhoto photo: AVCapturePhoto,
                                 error: Error?) {
        let image = photo.fileDataRepresentation().flatMap(UIImage.init(data:))
        Task { @MainActor in
            self.completion?(image)
            self.completion = nil
        }
    }
}
