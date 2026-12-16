# DukeCam — native iOS app

Native SwiftUI field-capture app for Thomas Duke Company. Bead: **claudecode-hrjgg**.
Backend is the Go/Echo DukeCam server (`rackyboi-remote:/opt/apps/dukecam`,
`192.168.100.243:4010`), public at `dukecam.thomasduke.io`.

## Onboarding (zero-setup)

The CF Access app on `dukecam.thomasduke.io` is a **"Public bypass"** policy today —
the domain and its `/api/*` are reachable with **no token**. So a fresh TestFlight
install captures immediately: open → pick a property → shoot → uploads drain. No
login, no token, not even a required name (the name field is optional, for photo
attribution). Settings → **Advanced** hides a base-URL override for on-LAN dev only.

Trade-off: "public" means the whole internet can reach the API, not just testers
(bead `claudecode-bbipd`). To lock it back down without adding tester friction,
re-gate `/api/*` with a CF Access **service token** and bake it into the binary as a
default (`Auth` already attaches a token if one is present under its keys); the
"correct" long-term answer is the per-user Access login stubbed below.

This is the native counterpart to the DukeCam PWA — same backend, better camera +
truly reliable offline capture (iOS PWAs have flaky background sync).

## Build

```bash
brew install xcodegen        # if needed
cd ios                       # from the repo root
xcodegen generate            # produces DukeCam.xcodeproj (git-ignored)
open DukeCam.xcodeproj        # set DEVELOPMENT_TEAM, then run on device/sim
```

## Architecture

| Area | Files | Notes |
|------|-------|-------|
| App shell | `App/` | `DukeCamApp`, `RootView` (Capture / Inspections / Settings tabs), `AppState`, `AppConfig` |
| Networking | `Networking/` | `DukeCamAPI` actor + `Models` (`Property`, `Unit`) → `GET /api/capture/properties`, `/api/capture/units/:bid` |
| Capture | `Capture/` | `CaptureView` (property→suite picker, Take Photos, Add from Roll), `PhotoPicker` (PHPicker multi-select), `CameraPicker`, `PropertyStore` |
| Upload | `Upload/` | `UploadQueue` actor — disk-backed, connectivity-aware; JPEG + manifest persisted on capture, drained via `waitsForConnectivity`, resumed on launch |
| Inspections | `Inspections/` | placeholder for the offline-first inspection flow (see below) |
| Storage | `Storage/` | `Keychain` (CF Access token, once auth is wired) |

## Feature parity with the web app (target)

- [x] Property → Unit picker (sourced from the same `/api/capture/*` endpoints — DB-direct
      because PropertyOS `/api/buildings/:id` 401s for the service token; see `claudecode-df5l3`)
- [x] Photo tagging: `building_id` / `unit_id` / `scope` on every upload
- [x] **Burst camera** ("Take Photos"): AVFoundation live camera stays open between
      shots, count + thumbnail strip, each frame streamed to the queue (`BurstCameraView`)
- [x] "Add from Roll" (PHPicker multi-select) — queues offline
- [x] Offline-durable upload queue (photo persisted to disk the instant it's taken)
- [x] **Offline-first inspections + per-suite groups** (`InspectionStore`): create a
      draft with no signal → shoot per-suite groups → `sync()` creates the server
      inspection (parses the `HX-Redirect` id) → per-suite `quick-bucket` → uploads each
      photo to `/adhoc/:id/photo`. Idempotent + resumes on launch.
- [ ] CF Access login flow (mirror PropertyOS `AuthService` — ASWebAuthenticationSession)
- [ ] Background URLSession so uploads drain after app termination (queue is already
      disk-backed, so this is a session/delegate swap)
- [ ] App icon + unlisted-distribution / TestFlight (mirror PropertyOS model)

## Backend note

The building-first capture flow uploads with `project_id=0` + a `building_id`; the server
should get-or-create the building's DukeCam project when `project_id` is absent. Small
`UploadPhoto` tweak tracked alongside this bead.
