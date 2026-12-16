import Foundation

enum APIError: Error, LocalizedError {
    case badURL, badStatus(Int), decode(Error), unauthorized

    var errorDescription: String? {
        switch self {
        case .badURL: return "Bad URL"
        case .badStatus(let c): return "Server error (\(c))"
        case .decode: return "Couldn't read the server response"
        case .unauthorized: return "Sign-in required"
        }
    }
}

/// Read-side client for the DukeCam capture endpoints. Photo uploads go through
/// UploadQueue (a disk-backed queue with retry/backoff) rather than here, so a
/// photo survives offline gaps and app relaunches.
actor DukeCamAPI {
    static let shared = DukeCamAPI()

    private let session: URLSession = {
        let c = URLSessionConfiguration.default
        c.timeoutIntervalForRequest = 20
        c.requestCachePolicy = .reloadIgnoringLocalCacheData
        return URLSession(configuration: c)
    }()

    private let decoder = JSONDecoder()

    private func get<T: Decodable>(_ path: String, as type: T.Type) async throws -> T {
        guard let url = URL(string: Auth.baseURL + path) else { throw APIError.badURL }
        var req = URLRequest(url: url)
        req.setValue("application/json", forHTTPHeaderField: "Accept")
        Auth.apply(to: &req)
        let (data, resp) = try await session.data(for: req)
        let code = (resp as? HTTPURLResponse)?.statusCode ?? 0
        // A 2xx HTML body is a CF Access interstitial, not our JSON.
        if let mime = (resp as? HTTPURLResponse)?.value(forHTTPHeaderField: "Content-Type"),
           mime.contains("text/html") { throw APIError.unauthorized }
        guard (200..<300).contains(code) else {
            throw code == 401 || code == 403 ? APIError.unauthorized : APIError.badStatus(code)
        }
        do { return try decoder.decode(T.self, from: data) }
        catch { throw APIError.decode(error) }
    }

    func properties() async throws -> [Property] {
        try await get("/api/capture/properties", as: [Property].self)
    }

    func units(buildingID: Int) async throws -> [Unit] {
        try await get("/api/capture/units/\(buildingID)", as: [Unit].self)
    }
}
