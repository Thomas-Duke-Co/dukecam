import CoreLocation
import Foundation
import ImageIO

/// When-in-use location for stamping GPS into captured photos. Runs only while
/// the camera is open. If permission is denied or no fix is available, photos
/// are still captured and uploaded, just without GPS.
final class LocationProvider: NSObject, CLLocationManagerDelegate, @unchecked Sendable {
    static let shared = LocationProvider()

    private let manager = CLLocationManager()          // main thread only
    private let lock = NSLock()
    private var latest: CLLocation?                   // guarded by `lock`

    override init() {
        super.init()
        manager.delegate = self
        manager.desiredAccuracy = kCLLocationAccuracyBest
        manager.distanceFilter = 5
    }

    /// Call on the main thread when the camera opens.
    func start() {
        switch manager.authorizationStatus {
        case .notDetermined: manager.requestWhenInUseAuthorization()
        case .authorizedWhenInUse, .authorizedAlways: manager.startUpdatingLocation()
        default: break
        }
    }

    /// Call on the main thread when the camera closes.
    func stop() { manager.stopUpdatingLocation() }

    /// The latest fix if it's recent enough to describe where the photo was taken.
    /// Safe from any thread.
    func currentFix() -> CLLocation? {
        lock.lock(); defer { lock.unlock() }
        guard let l = latest, abs(l.timestamp.timeIntervalSinceNow) < 120, l.horizontalAccuracy >= 0 else { return nil }
        return l
    }

    func locationManagerDidChangeAuthorization(_ manager: CLLocationManager) {
        switch manager.authorizationStatus {
        case .authorizedWhenInUse, .authorizedAlways: manager.startUpdatingLocation()
        default: manager.stopUpdatingLocation()
        }
    }

    func locationManager(_ manager: CLLocationManager, didUpdateLocations locations: [CLLocation]) {
        guard let l = locations.last else { return }
        lock.lock(); latest = l; lock.unlock()
    }

    func locationManager(_ manager: CLLocationManager, didFailWithError error: Error) {
        // No fix: photos go out without GPS.
    }

    /// EXIF GPS dictionary (kCGImagePropertyGPSDictionary) for a location.
    static func gpsDictionary(for l: CLLocation) -> [String: Any] {
        let utc = TimeZone(identifier: "UTC")!
        let dateF = DateFormatter()
        dateF.locale = Locale(identifier: "en_US_POSIX"); dateF.timeZone = utc
        dateF.dateFormat = "yyyy:MM:dd"
        let timeF = DateFormatter()
        timeF.locale = Locale(identifier: "en_US_POSIX"); timeF.timeZone = utc
        timeF.dateFormat = "HH:mm:ss.SS"

        let c = l.coordinate
        var gps: [String: Any] = [
            kCGImagePropertyGPSLatitude as String: abs(c.latitude),
            kCGImagePropertyGPSLatitudeRef as String: c.latitude >= 0 ? "N" : "S",
            kCGImagePropertyGPSLongitude as String: abs(c.longitude),
            kCGImagePropertyGPSLongitudeRef as String: c.longitude >= 0 ? "E" : "W",
            kCGImagePropertyGPSHPositioningError as String: l.horizontalAccuracy,
            kCGImagePropertyGPSDateStamp as String: dateF.string(from: l.timestamp),
            kCGImagePropertyGPSTimeStamp as String: timeF.string(from: l.timestamp),
        ]
        if l.verticalAccuracy >= 0 {
            gps[kCGImagePropertyGPSAltitude as String] = abs(l.altitude)
            gps[kCGImagePropertyGPSAltitudeRef as String] = l.altitude < 0 ? 1 : 0
        }
        return gps
    }
}
