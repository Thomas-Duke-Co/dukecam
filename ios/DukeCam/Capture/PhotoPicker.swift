import SwiftUI
import PhotosUI
import UniformTypeIdentifiers

/// Multi-select camera-roll importer ("Add from Roll"). Wraps PHPickerViewController
/// with selectionLimit 0 (unlimited). Each picked item's original file bytes
/// (EXIF, GPS and original capture date intact) are loaded and handed to `sink`
/// one at a time, in order, on a single task: only one photo is in memory at
/// once and nothing is shared across threads.
struct PhotoPicker: UIViewControllerRepresentable {
    /// Persists one photo. Called sequentially, off the main thread.
    let sink: PhotoSink
    /// Called on the main actor when every item has been processed.
    var onFinish: @MainActor (_ saved: Int, _ errors: [String]) -> Void

    func makeUIViewController(context: Context) -> PHPickerViewController {
        var config = PHPickerConfiguration()
        config.filter = .images
        config.selectionLimit = 0 // unlimited
        config.preferredAssetRepresentationMode = .current
        let vc = PHPickerViewController(configuration: config)
        vc.delegate = context.coordinator
        return vc
    }

    func updateUIViewController(_ vc: PHPickerViewController, context: Context) {}

    func makeCoordinator() -> Coordinator { Coordinator(sink: sink, onFinish: onFinish) }

    final class Coordinator: NSObject, PHPickerViewControllerDelegate {
        let sink: PhotoSink
        let onFinish: @MainActor (Int, [String]) -> Void

        init(sink: PhotoSink, onFinish: @escaping @MainActor (Int, [String]) -> Void) {
            self.sink = sink
            self.onFinish = onFinish
        }

        func picker(_ picker: PHPickerViewController, didFinishPicking results: [PHPickerResult]) {
            picker.dismiss(animated: true)
            let providers = results.map(\.itemProvider)
                .filter { $0.hasItemConformingToTypeIdentifier(UTType.image.identifier) }
            guard !providers.isEmpty else { return }
            let sink = self.sink
            let onFinish = self.onFinish
            let items = ProviderList(providers)
            Task.detached(priority: .userInitiated) {
                var saved = 0
                var errors: [String] = []
                for i in 0..<items.count {
                    do {
                        let photo = try await items.loadPhoto(at: i)
                        try await sink.save(photo)
                        saved += 1
                    } catch {
                        errors.append(error.localizedDescription)
                    }
                }
                let finalSaved = saved, finalErrors = errors
                await MainActor.run { onFinish(finalSaved, finalErrors) }
            }
        }
    }
}

/// The picked item providers, read strictly one at a time by the import task.
/// NSItemProvider is thread-safe for loading but isn't annotated Sendable.
private struct ProviderList: @unchecked Sendable {
    private let providers: [NSItemProvider]
    init(_ providers: [NSItemProvider]) { self.providers = providers }

    var count: Int { providers.count }

    /// Load the original file. The temporary URL is only valid inside the
    /// callback, so its bytes are read there.
    func loadPhoto(at index: Int) async throws -> PhotoFile {
        try await withCheckedThrowingContinuation { cont in
            _ = providers[index].loadFileRepresentation(forTypeIdentifier: UTType.image.identifier) { url, error in
                guard let url else {
                    cont.resume(throwing: error ?? PhotoFileError.unsupported)
                    return
                }
                do {
                    let data = try Data(contentsOf: url)
                    guard let photo = PhotoFile(data: data) else { throw PhotoFileError.unsupported }
                    cont.resume(returning: photo)
                } catch {
                    cont.resume(throwing: error)
                }
            }
        }
    }
}
