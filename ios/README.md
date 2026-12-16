# DukeCam — native iOS app

Native SwiftUI field-capture app for Thomas Duke Company. The backend is the
Go/Echo DukeCam server in this repository; the default server is
`https://dukecam.thomasduke.io`.

Field crews use it to shoot bursts of construction and property photos on job
sites with poor signal, so the app is built around durable offline capture: every
photo is written to disk the moment it's taken and uploaded when the network allows.

## Onboarding (zero setup)

The endpoints the app uses (capture lists, uploads, inspections) are public, so a
fresh install captures immediately: open → pick a property → shoot → uploads drain.
There's no login or token; the name field is optional and only attributes photos.
Settings → **Advanced** has a base-URL override for a self-hosted or LAN server
(e.g. `http://192.168.1.10:4010`).

## Build

```bash
brew install xcodegen        # if needed
cd ios                       # from the repo root
xcodegen generate            # produces DukeCam.xcodeproj (git-ignored)
open DukeCam.xcodeproj       # run on a device or simulator
```

`project.yml` sets `DEVELOPMENT_TEAM` to the Thomas Duke team and the bundle id
`com.thomasduke.dukecam`. Simulator builds need no signing
(`CODE_SIGNING_ALLOWED=NO`). **Forking:** change `DEVELOPMENT_TEAM` and
`bundleIdPrefix` / `PRODUCT_BUNDLE_IDENTIFIER` in `project.yml` to your own team and
bundle id, and `AppConfig.baseURL` to your server, then regenerate.

The build number is `CURRENT_PROJECT_VERSION` in `project.yml`; see `RELEASE.md`.

## Architecture

| Area | Files | Notes |
|------|-------|-------|
| App shell | `App/` | `DukeCamApp`, `RootView` (Capture / Inspections / Settings tabs, failed-upload list), `AppState` (drain triggers, badge), `AppConfig` |
| Networking | `Networking/` | `DukeCamAPI` actor + `Models` (`Property`, `Unit`) → `GET /api/capture/properties`, `/api/capture/units/:bid`; `UploadHTTP` (retry classification, backoff, multipart) |
| Capture | `Capture/` | `CaptureView`, `BurstCameraView` + `CameraController` (AVFoundation on its own queue, one delegate per shot), `LocationProvider` (GPS into EXIF), `PhotoPicker` (PHPicker, original files), `PropertyStore` (cached property/suite lists) |
| Upload | `Upload/` | `UploadQueue` actor: disk-backed queue of original photo bytes + JSON manifest |
| Inspections | `Inspections/` | `InspectionStore` + views: offline-first inspections with per-suite photo groups |
| Shared | `Shared/` | Image format detection and ImageIO thumbnails, background-task and network monitors, theme |
| Storage | `Storage/` | `Keychain` (optional Cloudflare Access service-token secret; unused by default) |

### Photos

Photos are stored and uploaded as the exact bytes the camera or photo library
produced (usually HEIC; the server converts it), so EXIF capture time and GPS reach
the server. The camera merges the current location into the photo's metadata when
location access is allowed; without it, photos are still captured and uploaded. The
filename extension and MIME type always match the bytes.

### Upload queue

- Each photo is written to Application Support before a manifest row is added; a
  failed write adds nothing and the user sees the error.
- Drains run on enqueue, on app foreground, when the network returns, and on a timer
  for the next retry. A drain loops until nothing is eligible, so photos added
  mid-drain go out in the same run. Each drain runs inside a UIKit background task so
  it can finish if the phone locks.
- Network errors, 408, 429 and 5xx retry with exponential backoff plus jitter,
  honouring `Retry-After`, capped at about 5 minutes. Other 4xx responses are
  permanent: the photo moves to Settings → Failed uploads with the server's message,
  where it can be retried or discarded. Photos are never dropped silently.
- Every upload sends `upload_id` (the queue row's UUID), so a retry after a lost
  response never stores a duplicate.
- Uploads use a foreground `URLSession` (60 s per request, 5 min per resource). If iOS
  suspends the app mid-upload, the request fails and is retried on the next drain.

## Feature status

- [x] Property → suite picker (`/api/capture/*`), cached for offline cold launches
- [x] Photo tagging: `building_id` / `unit_id` / `scope` on every upload
- [x] **Burst camera** ("Take Photos"): live camera stays open between shots; every
      tap is captured and persisted, with a count and a strip of small thumbnails
- [x] "Add from Roll" (PHPicker multi-select), original files with EXIF
- [x] Offline-durable upload queue with retry/backoff and a failed list
- [x] **Offline-first inspections + per-suite groups** (`InspectionStore`): create a
      draft with no signal → shoot per-suite groups → sync creates the server
      inspection (`client_id` = draft UUID, id parsed from `HX-Redirect`) → per-suite
      `quick-bucket` → uploads each photo to `/adhoc/:id/photo` with `upload_id`.
      Idempotent, locked per draft, resumes on launch / foreground / network return.
- [x] App icon, privacy manifest, TestFlight pipeline (`RELEASE.md`)
- [ ] Background `URLSession` so uploads continue after the app is suspended or
      terminated (the queue is already disk-backed)
- [ ] Per-user sign-in for staff-only actions (not needed for capture)

## Backend note

The building-first capture flow uploads with `project_id=0` and a `building_id`; the
server get-or-creates the building's DukeCam project.
