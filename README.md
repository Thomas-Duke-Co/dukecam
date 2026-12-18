# DukeCam

Self-hosted construction photo documentation. A drop-in replacement for [CompanyCam](https://companycam.com) with **zero per-user fees**.

Built for field crews who need to quickly capture, organize, and share job site photos — without fumbling with logins or paying per seat.

## What It Does

- **Rapid Shoot camera** — open the viewfinder and snap photos as fast as you can tap. All photos queue and upload in the background, even on flaky cell signal.
- **Offline-first uploads** — photos persist in an IndexedDB queue that survives browser closes, signal drops, and page refreshes. Auto-retries with exponential backoff.
- **No logins to contribute** — workers pick their name from a dropdown. A cookie remembers it. Uploading, inspections, captions and rotation need no account. Deleting, admin pages and work orders need a staff sign-in (see [Security model](#security-model)).
- **Project QR codes** — print a QR code, tape it to the job trailer. Anyone with a phone can start documenting.
- **Day-grouped timeline** — photos organized by date with worker initials on each tile.
- **Photo tagging** — tag photos as Progress, Before, After, or Issue. Edit tags and captions after upload.
- **Shareable gallery links** — send `/share/{project}` to clients or stakeholders. OG meta tags generate rich previews in iMessage, Slack, etc.
- **EXIF extraction** — GPS coordinates and timestamps pulled from photo metadata automatically.
- **Image auto-orientation** — EXIF orientation is applied server-side so photos always display correctly.
- **Lightbox with rotation** — browse photos with arrow keys or swipe on mobile. Rotate incorrectly-oriented photos with one tap. Rotation is stored, not burned in: originals are never modified.
- **PWA installable** — add to home screen on iOS/Android for a native app feel.
- **Leaderboard** — the footer of the home and project pages ranks who uploaded the most photos (project + inspection photos), for the last 30 days or all time, and highlights you. A typed-in name only counts if it matches someone on the Workers list, and switching a worker off in `/admin` hides that name (to hide any other name, add it as a worker and switch it off). It never appears on client-facing share pages.

## iPhone app

[`ios/`](ios/) is a native SwiftUI app (iOS 17+) that talks to the same server: a burst camera that stays open between shots, camera-roll import, a disk-backed upload queue, and offline-first inspections. Build it on a Mac with Xcode and [XcodeGen](https://github.com/yonaskolb/XcodeGen); see [ios/README.md](ios/README.md). For your own build, change the bundle id and team in `ios/project.yml` and `ios/ExportOptions.plist`, and the server URL in `ios/DukeCam/App/AppConfig.swift`.

## Development

```bash
# Build and run locally (requires Go 1.26+ and a C compiler for HEIC support)
cp .env.example .env    # set DATABASE_URL; DISABLE_STAFF_AUTH=true for local admin
go run .

# Tests, vet and lint
go test ./... && go vet ./...

# Or use Docker
docker compose up --build
```

## Deployment

The app directory on the server is a git checkout of this repository, so a
deploy is always exactly `main`:

```bash
cd /opt/apps/dukecam
git pull --ff-only
docker compose up -d --build
```

`.env` and `data/` are not in git. Database migrations run on start and are
idempotent. Roll back with `git checkout <previous-commit> && docker compose up -d --build`.

## Security model

DukeCam is built to be open for contributing and closed for destroying.

| Who | Can |
|-----|-----|
| Anyone with the link | Upload photos, run inspections, edit captions and tags, rotate photos, view galleries and share links |
| Signed-in staff | Also delete photos and inspection items, use `/admin` (projects, workers, inspection templates), create FYXT work orders |

- **Staff sign-in** is a [Cloudflare Access](https://developers.cloudflare.com/cloudflare-one/policies/access/) application covering `/admin`, `/api/admin` and `/staff`. The server also verifies the Access JWT itself (signature, issuer, audience, expiry) on every staff action, so requests that skip Cloudflare, e.g. straight to the LAN port, can't act as staff. Set `CF_ACCESS_TEAM_DOMAIN` and `CF_ACCESS_AUD`; without them, staff actions are refused for everyone. Every staff action is written to the log as an `AUDIT` line with the signed-in email.
- **Only real images are stored**: JPEG, PNG, WebP, GIF and HEIC (converted to JPEG). Files are checked by content, not name; the stored extension comes from the detected format; uploads are capped at 50 MB and 100 megapixels, so a small file that claims huge dimensions is rejected before decoding.
- **Media is served inert**: looked up in the database (never by matching the URL against the disk), with an explicit image `Content-Type`, `X-Content-Type-Options: nosniff` and a sandboxing `Content-Security-Policy`. Pages carry a CSP that blocks loading or sending data to other sites (add your analytics host with `CSP_EXTRA_ORIGINS`), and everything is marked `noindex` so galleries stay out of search results.
- **Bounded resources**: a fixed number of uploads are processed at once (`UPLOAD_CONCURRENCY`), image decoding shares a megapixel budget (`DECODE_BUDGET_MP`), thumbnails render off the request path, and the container has a hard memory limit. State-changing requests are rate limited per client IP.
- **Idempotent uploads**: clients send an `upload_id` per photo, so a retry after a lost response never stores a second copy.

## Architecture

Single Go binary + PostgreSQL. No JavaScript build step. Templates are server-rendered HTML with Tailwind CSS (CDN) and vanilla JS.

```
dukecam (Go binary)
├── Echo HTTP server (:4010)
├── PostgreSQL (photos, projects, workers)
├── /data/photos/{slug}/{YYYY}/{MM}/{DD}/  ← full-size images
└── /data/thumbs/{slug}/{YYYY}/{MM}/{DD}/  ← 400×400 thumbnails
```

**Upload pipeline:**

```
Phone camera → IndexedDB queue → XHR upload (2 concurrent, backoff, upload_id)
    ↓ server
Check the bytes are an allowed image (header only) → Extract GPS/timestamp
    → Store the original byte-for-byte (HEIC: convert to JPEG)
    → Insert the row (a repeated upload_id returns the stored photo)
    → Queue a 400×400 thumbnail (rendered off the request path;
      a periodic backfill re-creates any that go missing)
```

## Quick Start

### Docker Compose (recommended)

```yaml
services:
  dukecam:
    build: .
    container_name: dukecam
    restart: unless-stopped
    user: "1000:1000"
    mem_limit: 1536m
    ports:
      - "4010:4010"
    environment:
      - DATABASE_URL=postgres://user:pass@db:5432/dukecam
      - BASE_URL=https://photos.example.com
      - GOMEMLIMIT=1100MiB
      # Staff sign-in: set these for a Cloudflare Access app on /admin, /api/admin, /staff
      - CF_ACCESS_TEAM_DOMAIN=yourteam.cloudflareaccess.com
      - CF_ACCESS_AUD=your-access-app-aud-tag
      # ...or, for a private local trial only:
      # - DISABLE_STAFF_AUTH=true
    volumes:
      - photo-data:/data

  db:
    image: postgres:18-alpine
    restart: unless-stopped
    environment:
      - POSTGRES_USER=user
      - POSTGRES_PASSWORD=pass
      - POSTGRES_DB=dukecam
    volumes:
      - pg-data:/var/lib/postgresql

volumes:
  photo-data:
  pg-data:
```

```bash
docker compose up -d
# Open http://localhost:4010
# Go to /admin (staff) to create your first project
```

### From source

```bash
# Requires Go 1.26+, a C compiler (HEIC support) and a PostgreSQL database
export DATABASE_URL="postgres://user:pass@localhost:5432/dukecam"
go build -o dukecam .
./dukecam
```

## Configuration

All configuration is via environment variables (see [`.env.example`](.env.example)):

| Variable | Default | Description |
|----------|---------|-------------|
| `DATABASE_URL` | — | PostgreSQL connection string (required) |
| `BASE_URL` | `https://dukecam.thomasduke.io` | Public URL (QR codes, share links, staff sign-in) |
| `STORAGE_PATH` | `/data/photos` | Where originals are stored |
| `THUMB_PATH` | `/data/thumbs` | Where thumbnails and rotated display copies are stored |
| `MAX_UPLOAD_MB` | `50` | Maximum upload size per file |
| `PORT` | `4010` | HTTP server port |
| `CF_ACCESS_TEAM_DOMAIN` | — | Cloudflare Access team domain, e.g. `myteam.cloudflareaccess.com` |
| `CF_ACCESS_AUD` | — | AUD tag(s) of the staff Access application (comma-separated) |
| `STAFF_EMAILS` | — | Optional extra allowlist of staff emails or `@domains` |
| `DISABLE_STAFF_AUTH` | `false` | `true` treats every visitor as staff — local development only |
| `TRUSTED_PROXIES` | — | Tunnel host address(es) whose `CF-Connecting-IP` header is trusted |
| `CSP_EXTRA_ORIGINS` | — | Extra origins pages may load scripts from and send data to, e.g. an analytics script your CDN injects (`https://analytics.example.com`) |
| `UPLOAD_CONCURRENCY` | `4` | Uploads processed at once |
| `DECODE_BUDGET_MP` | `64` | Megapixels decoded at once across the process |
| `THUMB_WORKERS` | `2` | Thumbnail render workers |
| `GOMEMLIMIT` | `1100MiB` (compose) | Go soft memory limit, below the container's `mem_limit` |
| `PROPERTYOS_URL`, `PROPERTYOS_TOKEN`, `POS_DB_URL`, `DUKECAM_INGEST_TOKEN` | — | Optional PropertyOS integration (property picker, photo ingest) |
| `FYXT_URL`, `FYXT_SCHEMA`, `FYXT_API_KEY`, `FYXT_WEB_USER`, `FYXT_WEB_PASS` | — | Optional FYXT integration (inspector list, work orders) |

Tables and migrations are applied automatically on start.

## API

| Method | Endpoint | Who | Description |
|--------|----------|-----|-------------|
| `POST` | `/api/upload` | anyone | Upload a photo (multipart; optional `upload_id` makes retries safe) |
| `GET` | `/api/photos/:slug` | anyone | List photos for a project (JSON, paginated) |
| `PATCH` | `/api/photo/:id` | anyone | Update caption and tag |
| `POST` | `/api/photo/:id/rotate` | anyone | Rotate a photo (`{"direction": "cw"/"ccw"/"180"}`), non-destructive |
| `DELETE` | `/api/photo/:id` | staff | Delete a photo |
| `GET` | `/api/leaderboard?period=30d\|all&me=<name>` | anyone | Who uploaded the most photos (JSON; an HTML fragment for htmx) |
| `GET` | `/api/session` | anyone | `{"staff": true, "email": ...}` or `{"staff": false}` |
| `GET` | `/staff/login?next=/p/x` | — | Staff sign-in, then back to `next` |
| `POST` | `/api/admin/project` | staff | Create a project |
| `POST` | `/api/admin/worker` | staff | Create a worker |
| `GET` | `/api/admin/project/:id/qr` | staff | Download project QR code (PNG) |
| `POST` | `/api/inspections/:id/work-order` | staff | Create a FYXT work order from an inspection |

Staff-only endpoints answer non-staff callers with `403` and an `X-Staff-Login` header pointing at the sign-in. Upload errors: `400` bad request, `413` too large, `415` not a supported image, `429`/`503` slow down (with `Retry-After`).

## Pages

| Path | Description |
|------|-------------|
| `/` | Project list with photo counts and team bubbles |
| `/p/:slug` | Project page — upload photos + browse gallery |
| `/share/:slug` | Public share page — read-only gallery with OG tags |
| `/admin` | Admin panel — manage projects and workers (staff) |
| `/why` | CompanyCam cost comparison page |

## Project Structure

```
├── main.go          # Entry point, config, router
├── api.go           # Upload, CRUD, rotate, QR code endpoints
├── db.go            # PostgreSQL schema + queries (pgx)
├── pages.go         # Page handlers (home, project, share, admin)
├── media.go         # Photo/thumbnail serving
├── imaging.go       # EXIF extraction, auto-orientation, thumbnails, rotation
├── render.go        # Go template renderer
├── Dockerfile       # Multi-stage build (~15MB final image)
├── docker-compose.yml
├── ios/             # Native SwiftUI iPhone app (see ios/README.md)
├── static/
│   ├── js/upload.js # IndexedDB upload engine with offline support
│   ├── img/         # Logo, favicon
│   └── manifest.json
└── templates/
    ├── base.html    # Layout (Tailwind CDN + HTMX)
    ├── home.html    # Project list
    ├── project.html # Upload + gallery + rapid shoot camera
    ├── share.html   # Read-only gallery with OG meta
    ├── admin.html   # HTMX-powered admin panel
    └── fragments.html
```

## Tech Stack

- **[Go](https://go.dev)** with **[Echo](https://echo.labstack.com/)** — HTTP server, ~15MB Docker image
- **[PostgreSQL](https://postgresql.org)** via **[pgx](https://github.com/jackc/pgx)** — metadata storage
- **[disintegration/imaging](https://github.com/disintegration/imaging)** — image processing, auto-orientation, thumbnails
- **[rwcarlsen/goexif](https://github.com/rwcarlsen/goexif)** — GPS and timestamp extraction
- **[Tailwind CSS](https://tailwindcss.com)** (CDN) — styling with no build step
- **[HTMX](https://htmx.org)** — admin panel interactivity
- **Vanilla JS** — upload engine with IndexedDB queue

## Why Not CompanyCam?

CompanyCam charges **$37/user/month**. For a 14-person team, that's **$6,276/year** for features you can self-host for free.

DukeCam matches the core workflow — upload, organize, share — without the SaaS tax. No per-user fees means your team can grow without the bill growing with it.

## License

MIT
