import Foundation

/// How an upload attempt ended, per the server contract's retry rule:
/// network errors, timeouts, 408, 429 and 5xx are retried with backoff; any
/// other 4xx is permanent and shown to the user with the server's message.
enum UploadOutcome: Sendable {
    case success
    /// Retry later. `retryAfter` comes from the server's Retry-After header.
    case transient(message: String, retryAfter: TimeInterval?)
    /// The phone is offline or the server is unreachable. Retry when the network returns.
    case offline(message: String)
    /// Never retry automatically.
    case permanent(message: String)
}

enum UploadHTTP {
    /// Shared session for uploads and inspection sync. No `waitsForConnectivity`
    /// (it can park a request for hours); a request that can't connect fails fast
    /// and the queue backs off and retries when the network returns.
    static let session: URLSession = {
        let c = URLSessionConfiguration.default
        c.waitsForConnectivity = false
        c.timeoutIntervalForRequest = 60
        c.timeoutIntervalForResource = 5 * 60
        c.requestCachePolicy = .reloadIgnoringLocalCacheData
        c.httpMaximumConnectionsPerHost = 2
        return URLSession(configuration: c)
    }()

    /// Classify a transport error.
    static func outcome(for error: Error) -> UploadOutcome {
        if let u = error as? URLError {
            switch u.code {
            case .notConnectedToInternet, .networkConnectionLost, .cannotConnectToHost,
                 .cannotFindHost, .dnsLookupFailed, .dataNotAllowed, .internationalRoamingOff,
                 .callIsActive, .timedOut, .secureConnectionFailed:
                return .offline(message: u.localizedDescription)
            case .badURL, .unsupportedURL:
                return .permanent(message: "The server URL is invalid. Check Settings → Advanced.")
            default:
                return .transient(message: u.localizedDescription, retryAfter: nil)
            }
        }
        return .transient(message: error.localizedDescription, retryAfter: nil)
    }

    /// Classify an HTTP response. `isSuccessBody` lets a caller reject a 2xx that
    /// isn't the expected reply (e.g. a captive Wi-Fi portal's HTML page).
    static func outcome(data: Data, response: URLResponse,
                        isSuccessBody: (Data, HTTPURLResponse) -> Bool = { _, _ in true }) -> UploadOutcome {
        guard let http = response as? HTTPURLResponse else {
            return .transient(message: "No HTTP response", retryAfter: nil)
        }
        let code = http.statusCode
        switch code {
        case 200..<300:
            return isSuccessBody(data, http)
                ? .success
                : .transient(message: "Unexpected reply from the server (a Wi-Fi sign-in page?)", retryAfter: nil)
        case 408, 429, 500...599:
            return .transient(message: message(from: data, response: http) ?? "Server busy (\(code))",
                              retryAfter: retryAfter(http))
        default:
            return .permanent(message: message(from: data, response: http) ?? "Rejected by the server (\(code))")
        }
    }

    /// The server's error text: JSON `{"error"}` / `{"message"}` or a plain-text body.
    static func message(from data: Data, response: HTTPURLResponse) -> String? {
        if let obj = try? JSONSerialization.jsonObject(with: data) as? [String: Any] {
            // Staff-only replies carry a code in "error" and the human text in "message".
            if let e = obj["error"] as? String, e == "staff_login_required", let m = obj["message"] as? String { return m }
            if let e = obj["error"] as? String, !e.isEmpty { return e }
            if let m = obj["message"] as? String, !m.isEmpty { return m }
        }
        let type = response.value(forHTTPHeaderField: "Content-Type") ?? ""
        if type.contains("text/html") { return nil }
        guard let text = String(data: data.prefix(400), encoding: .utf8)?
            .trimmingCharacters(in: .whitespacesAndNewlines), !text.isEmpty else { return nil }
        return text
    }

    /// Retry-After as seconds or an HTTP date.
    static func retryAfter(_ http: HTTPURLResponse) -> TimeInterval? {
        guard let v = http.value(forHTTPHeaderField: "Retry-After")?.trimmingCharacters(in: .whitespaces) else { return nil }
        if let s = TimeInterval(v) { return max(0, s) }
        let f = DateFormatter()
        f.locale = Locale(identifier: "en_US_POSIX")
        f.timeZone = TimeZone(identifier: "GMT")
        f.dateFormat = "EEE, dd MMM yyyy HH:mm:ss zzz"
        return f.date(from: v).map { max(0, $0.timeIntervalSinceNow) }
    }

    /// Exponential backoff with jitter, capped near 5 minutes. `attempts` counts
    /// failures so far (1 after the first failure).
    static func backoff(attempts: Int, retryAfter: TimeInterval?) -> TimeInterval {
        let cap: TimeInterval = 300
        let base = min(cap, 5 * pow(2, Double(max(0, attempts - 1))))
        let jittered = base * Double.random(in: 0.5...1.0)
        return min(cap, max(jittered, retryAfter ?? 0))
    }
}

/// Minimal multipart/form-data body builder.
enum MultipartBody {
    static func build(fields: [(String, String)], fileField: String, filename: String,
                      mime: String, fileData: Data, boundary: String) -> Data {
        var body = Data()
        func append(_ s: String) { body.append(Data(s.utf8)) }
        for (k, v) in fields {
            append("--\(boundary)\r\n")
            append("Content-Disposition: form-data; name=\"\(k)\"\r\n\r\n")
            append("\(v)\r\n")
        }
        append("--\(boundary)\r\n")
        append("Content-Disposition: form-data; name=\"\(fileField)\"; filename=\"\(filename)\"\r\n")
        append("Content-Type: \(mime)\r\n\r\n")
        body.append(fileData)
        append("\r\n--\(boundary)--\r\n")
        return body
    }
}
