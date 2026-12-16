import Foundation

/// Base URL + optional Cloudflare Access service-token headers.
///
/// The default server needs no token for the endpoints the app uses, and none is
/// collected in the UI, so `apply(to:)` is a no-op in normal operation. If the
/// API is ever gated with a Cloudflare Access service-token policy, a token
/// stored under these keys (Client ID in UserDefaults, Secret in the Keychain)
/// is attached automatically. For a self-hosted or LAN server, set the base-URL
/// override (Settings → Advanced), e.g. http://192.168.1.10:4010.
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
