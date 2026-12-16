import SwiftUI
import AVFoundation

/// Live-camera burst capture, matching the web "Take Photos" rapid-shoot: the
/// camera stays open between shots and every capture is persisted by `sink`
/// as soon as the camera delivers it (each tap gets its own capture delegate,
/// so fast tapping never loses a photo). A running count and a strip of the
/// last 12 small thumbnails give feedback without holding full-size images.
struct BurstCameraView: View {
    /// Persists one photo (original bytes). Called off the main thread for every
    /// shot, even if this view has already been dismissed.
    let sink: PhotoSink
    @Environment(\.dismiss) private var dismiss

    @StateObject private var camera = CameraModel()

    var body: some View {
        ZStack {
            Color.black.ignoresSafeArea()
            switch camera.status {
            case .denied:
                permissionDenied
            case .unavailable:
                message("No camera available", detail: "This device has no back camera. Use Add from Roll instead.")
            case .starting, .ready:
                CameraPreview(session: camera.engine.session) { camera.attach($0) }.ignoresSafeArea()
                VStack {
                    topBar
                    Spacer()
                    if let err = camera.lastError {
                        Text(err).font(.footnote).foregroundStyle(.white)
                            .padding(8).background(.red.opacity(0.8), in: RoundedRectangle(cornerRadius: 8))
                            .padding(.horizontal)
                    }
                    thumbnailStrip
                    shutterBar
                }
            }
        }
        .task { await camera.start() }
        .onDisappear { camera.stop() }
        .statusBarHidden()
    }

    private var closeButton: some View {
        Button { dismiss() } label: {
            Image(systemName: "xmark").font(.title3.weight(.bold))
                .foregroundStyle(.white).padding(10)
                .background(.ultraThinMaterial, in: Circle())
        }
        .accessibilityLabel("Close camera")
    }

    private var topBar: some View {
        HStack {
            closeButton
            Spacer()
            Text("\(camera.savedCount) saved")
                .font(.headline).foregroundStyle(.white)
                .padding(.horizontal, 14).padding(.vertical, 8)
                .background(.ultraThinMaterial, in: Capsule())
        }
        .padding()
    }

    private var permissionDenied: some View {
        VStack(spacing: 16) {
            Image(systemName: "camera.fill").font(.system(size: 44)).foregroundStyle(.white.opacity(0.7))
            Text("Camera access is off").font(.title3.bold()).foregroundStyle(.white)
            Text("DukeCam needs the camera to photograph job sites. Turn on Camera for DukeCam in Settings, or use Add from Roll.")
                .multilineTextAlignment(.center).foregroundStyle(.white.opacity(0.8))
            Button("Open Settings") {
                if let url = URL(string: UIApplication.openSettingsURLString) { UIApplication.shared.open(url) }
            }
            .buttonStyle(.borderedProminent).tint(Theme.teal)
            Button("Close") { dismiss() }.foregroundStyle(.white)
        }
        .padding(32)
    }

    private func message(_ title: String, detail: String) -> some View {
        VStack(spacing: 16) {
            Text(title).font(.title3.bold()).foregroundStyle(.white)
            Text(detail).multilineTextAlignment(.center).foregroundStyle(.white.opacity(0.8))
            Button("Close") { dismiss() }.buttonStyle(.borderedProminent).tint(Theme.teal)
        }
        .padding(32)
    }

    private var thumbnailStrip: some View {
        ScrollView(.horizontal, showsIndicators: false) {
            HStack(spacing: 8) {
                ForEach(camera.thumbnails) { t in
                    Image(decorative: t.image, scale: 1)
                        .resizable().scaledToFill()
                        .frame(width: 56, height: 56).clipShape(RoundedRectangle(cornerRadius: 8))
                }
            }
            .padding(.horizontal)
        }
        .frame(height: camera.thumbnails.isEmpty ? 0 : 64)
    }

    private var shutterBar: some View {
        HStack {
            Spacer()
            Button { camera.shoot(sink: sink) } label: {
                ZStack {
                    Circle().stroke(.white, lineWidth: 4).frame(width: 74, height: 74)
                    Circle().fill(.white).frame(width: 60, height: 60)
                }
            }
            .disabled(camera.status != .ready)
            .accessibilityLabel("Take photo")
            Spacer()
        }
        .overlay(alignment: .trailing) {
            Button("Done") { dismiss() }
                .font(.headline).foregroundStyle(.white).padding(.trailing, 28)
        }
        .padding(.bottom, 28)
    }
}

/// AVCaptureVideoPreviewLayer host.
struct CameraPreview: UIViewRepresentable {
    let session: AVCaptureSession
    var onLayer: (AVCaptureVideoPreviewLayer) -> Void

    func makeUIView(context: Context) -> PreviewView {
        let v = PreviewView()
        v.videoPreviewLayer.session = session
        v.videoPreviewLayer.videoGravity = .resizeAspectFill
        onLayer(v.videoPreviewLayer)
        return v
    }
    func updateUIView(_ uiView: PreviewView, context: Context) {}

    final class PreviewView: UIView {
        override class var layerClass: AnyClass { AVCaptureVideoPreviewLayer.self }
        var videoPreviewLayer: AVCaptureVideoPreviewLayer { layer as! AVCaptureVideoPreviewLayer }
    }
}
