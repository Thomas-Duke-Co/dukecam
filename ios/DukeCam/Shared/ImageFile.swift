import Foundation
import ImageIO
import UniformTypeIdentifiers

/// Image-format helpers. Photos are stored and uploaded as the exact bytes the
/// camera or the photo library produced (EXIF, GPS and capture time intact), so
/// the filename extension and MIME type are derived from those bytes.
enum ImageFormat: String, Codable, Sendable {
    case jpeg, heic, png, webp, gif

    var fileExtension: String {
        switch self {
        case .jpeg: return "jpg"
        case .heic: return "heic"
        case .png: return "png"
        case .webp: return "webp"
        case .gif: return "gif"
        }
    }

    var mimeType: String {
        switch self {
        case .jpeg: return "image/jpeg"
        case .heic: return "image/heic"
        case .png: return "image/png"
        case .webp: return "image/webp"
        case .gif: return "image/gif"
        }
    }

    /// Map a stored file extension back to a format (older queue rows were all `.jpg`).
    init(fileExtension ext: String?) {
        switch (ext ?? "jpg").lowercased() {
        case "heic", "heif": self = .heic
        case "png": self = .png
        case "webp": self = .webp
        case "gif": self = .gif
        default: self = .jpeg
        }
    }

    /// Sniff the format from the file's magic bytes. Returns nil for anything the
    /// server would reject (it accepts JPEG, PNG, WebP, GIF and HEIC/HEIF).
    static func detect(_ data: Data) -> ImageFormat? {
        let b = [UInt8](data.prefix(16))
        guard b.count >= 12 else { return nil }
        if b[0] == 0xFF, b[1] == 0xD8, b[2] == 0xFF { return .jpeg }
        if b[0] == 0x89, b[1] == 0x50, b[2] == 0x4E, b[3] == 0x47 { return .png }
        if b[0] == 0x47, b[1] == 0x49, b[2] == 0x46 { return .gif }
        if b[0...3] == [0x52, 0x49, 0x46, 0x46], b[8...11] == [0x57, 0x45, 0x42, 0x50] { return .webp }
        // ISO-BMFF: "ftyp" at offset 4, then a brand.
        if b[4...7] == [0x66, 0x74, 0x79, 0x70] {
            let brand = String(bytes: b[8...11], encoding: .ascii) ?? ""
            if ["heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1", "heif"].contains(brand) { return .heic }
        }
        return nil
    }
}

/// A photo's bytes plus their detected format. Data is Sendable, so this is what
/// crosses actor and thread boundaries (never UIImage).
struct PhotoFile: Sendable {
    let data: Data
    let format: ImageFormat

    /// Nil when the bytes are not an image the server accepts.
    init?(data: Data) {
        guard let f = ImageFormat.detect(data) else { return nil }
        self.data = data
        self.format = f
    }
}

/// Where a capture flow persists each photo (upload queue or an inspection
/// group). A Sendable wrapper so the camera and picker can call it from their
/// own threads.
struct PhotoSink: Sendable {
    let save: @Sendable (PhotoFile) async throws -> Void
}

enum PhotoFileError: LocalizedError {
    case unsupported
    case writeFailed(String)

    var errorDescription: String? {
        switch self {
        case .unsupported: return "That file isn't a supported image (JPEG, HEIC, PNG, WebP or GIF)."
        case .writeFailed(let why): return "Couldn't save the photo on this phone: \(why)"
        }
    }
}

enum Thumbnail {
    /// A small, orientation-corrected thumbnail decoded with ImageIO. Uses the
    /// embedded EXIF thumbnail when present, so it never decodes the full image.
    static func make(from data: Data, maxPixel: Int = 200) -> CGImage? {
        guard let src = CGImageSourceCreateWithData(data as CFData, [kCGImageSourceShouldCache: false] as CFDictionary) else { return nil }
        return make(src, maxPixel: maxPixel)
    }

    static func make(from url: URL, maxPixel: Int = 200) -> CGImage? {
        guard let src = CGImageSourceCreateWithURL(url as CFURL, [kCGImageSourceShouldCache: false] as CFDictionary) else { return nil }
        return make(src, maxPixel: maxPixel)
    }

    private static func make(_ src: CGImageSource, maxPixel: Int) -> CGImage? {
        let opts: [CFString: Any] = [
            kCGImageSourceCreateThumbnailFromImageIfAbsent: true,
            kCGImageSourceCreateThumbnailWithTransform: true,
            kCGImageSourceShouldCacheImmediately: true,
            kCGImageSourceThumbnailMaxPixelSize: maxPixel,
        ]
        return CGImageSourceCreateThumbnailAtIndex(src, 0, opts as CFDictionary)
    }
}

enum AppDirectories {
    /// Application Support/<name>, created on demand.
    static func appSupport(_ name: String) -> URL {
        let base = FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
        let d = base.appendingPathComponent(name, isDirectory: true)
        if !FileManager.default.fileExists(atPath: d.path) {
            try? FileManager.default.createDirectory(at: d, withIntermediateDirectories: true)
        }
        return d
    }
}
