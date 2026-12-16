import Foundation

/// Static configuration for the DukeCam field-capture app.
///
/// The backend is the Go/Echo DukeCam server in this repository. The default
/// base URL is the Thomas Duke production server; if you fork the app, change
/// `baseURL` here (or use Settings → Advanced at runtime, e.g.
/// http://192.168.1.10:4010 for a server on your LAN).
///
/// Uploads, inspections and the capture lists are public endpoints, so the app
/// needs no sign-in. Staff-only actions (deleting photos, work orders) are not
/// used by the app.
enum AppConfig {
    /// Default server.
    static let baseURL = "https://dukecam.thomasduke.io"

    /// Photo-tag categories, matching the web capture UI.
    static let photoTags = ["progress", "before", "after", "issue"]
}
