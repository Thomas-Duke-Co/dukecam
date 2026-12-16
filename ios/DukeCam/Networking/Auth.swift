import Foundation

/// Base URL + optional Cloudflare Access service-token headers.
///
/// dukecam.thomasduke.io is currently a **public CF Access bypass** — no token is
/// required and none is collected in the UI, so `apply(to:)` is a no-op in normal
/// operation. This shim is retained so that if the domain is ever re-gated with a
/// non_identity service-token policy on `/api/*`, a token stored under these keys
/// (Client ID in UserDefaults, Secret in the Keychain) is attached automatically.
/// On the LAN, set the base-URL override (Settings → Advanced) to
/// http://192.168.100.243:4010.
enum Auth {
    static let clientIDKey = "cfClientId"
    static let clientSecretKey = "cfClientSecret"
    static let baseOverrideKey = "baseURLOverride"

    static var baseURL: String {
        let o = UserDefaults.standard.string(forKey: baseOverrideKey) ?? ""
        return o.isEmpty ? AppConfig.baseURL : o
    }

    static func apply(to req: inout URLRequest) {
        guard let id = UserDefaults.standard.string(forKey: clientIDKey), !id.isEmpty,
              let secret = Keychain.get(clientSecretKey), !secret.isEmpty else { return }
        req.setValue(id, forHTTPHeaderField: "CF-Access-Client-Id")
        req.setValue(secret, forHTTPHeaderField: "CF-Access-Client-Secret")
    }
}
