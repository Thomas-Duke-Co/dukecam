import Foundation

/// Static configuration for the DukeCam field-capture app.
///
/// The backend is the Go/Echo DukeCam server (rackyboi-remote:/opt/apps/dukecam,
/// 192.168.100.243:4010), fronted publicly by the thomasduke.io Cloudflare tunnel
/// at dukecam.thomasduke.io.
///
/// Auth posture (2026-07): the CF Access app on dukecam.thomasduke.io is a
/// "Public bypass" policy — the domain and its /api/* are reachable with **no
/// token**, so the app needs zero setup (a fresh install captures right away).
/// The cfAccess* fields below are retained for a future re-gate: if a service-token
/// or per-user Access policy is re-applied, wire Auth (service token) or an
/// ASWebAuthenticationSession identity flow (mirror the PropertyOS app). Until
/// then they are unused.
enum AppConfig {
    /// Base URL. Public today (see posture note above). For on-LAN dev, override in
    /// Settings → Advanced with http://192.168.100.243:4010.
    static let baseURL = "https://dukecam.thomasduke.io"

    /// CF Access Zero Trust team, shared with PropertyOS. Unused while the domain
    /// is a public bypass; kept for a future re-gate.
    static let cfAccessTeamDomain = "trevoratlas.cloudflareaccess.com"
    static let callbackURLScheme = "dukecam"
    static let callbackPath = "auth/callback"

    /// Photo-tag categories, matching the web capture UI.
    static let photoTags = ["progress", "before", "after", "issue"]
}
