/**
 * DukeCam Service Worker v2.4.1
 *
 * Full offline PWA support:
 * - Precaches app shell (JS, CSS, icons, key pages)
 * - Runtime caching with network-first for pages, cache-first for /static and media
 * - Offline fallback page when network unavailable and page not cached
 * - Background Sync API for inspection data + photo uploads. The upload and
 *   sync engines live in sync_core.js, shared with the pages, so background
 *   sync sends the same fields (upload_id, client_photo_id) and follows the
 *   same retry rules (backoff + jitter, Retry-After, other 4xx permanent).
 *   Web Locks keep the SW and open tabs from working the same queue at once.
 */

const SW_VERSION = '2.4.1';
const CACHE_NAME = `dukecam-v${SW_VERSION}`;

// Script URLs carry an explicit version query. The templates use exactly these
// URLs, so the precached copies are what cache-first serves; bumping SW_VERSION
// evicts the previous cache on activate.
const CORE_URL = '/static/js/sync_core.js?v=1';

importScripts(CORE_URL);

// App shell — precached on install. Keep in sync with files that exist in static/.
const PRECACHE_URLS = [
    '/',
    '/static/js/tailwind.js',
    '/static/js/htmx.min.js',
    CORE_URL,
    '/static/js/upload.js?v=10',
    '/static/js/inspection-offline.js?v=2',
    '/static/js/inspection_sync.js?v=2',
    '/static/img/tduke-logo.png',
    '/static/img/tduke-favicon.jpg',
    '/static/img/icon-512.png',
    '/static/manifest.json',
    '/offline',
];

// ─── Install: Precache App Shell ────────────────────────────────

self.addEventListener('install', (event) => {
    console.log(`[SW] Installing v${SW_VERSION}`);
    event.waitUntil(
        caches.open(CACHE_NAME).then((cache) => {
            return cache.addAll(PRECACHE_URLS);
        }).then(() => {
            console.log(`[SW] Precache complete (${PRECACHE_URLS.length} assets)`);
            return self.skipWaiting();
        })
    );
});

// ─── Activate: Clean Old Caches ─────────────────────────────────

self.addEventListener('activate', (event) => {
    console.log(`[SW] Activated v${SW_VERSION}`);
    event.waitUntil(
        caches.keys().then((cacheNames) => {
            return Promise.all(
                cacheNames
                    .filter((name) => name.startsWith('dukecam-') && name !== CACHE_NAME)
                    .map((name) => {
                        console.log(`[SW] Deleting old cache: ${name}`);
                        return caches.delete(name);
                    })
            );
        }).then(() => self.clients.claim())
    );
});

// ─── Fetch: Cache Strategies ────────────────────────────────────

self.addEventListener('fetch', (event) => {
    const { request } = event;
    const url = new URL(request.url);

    // Skip non-GET requests (POST uploads, HTMX mutations, etc.)
    if (request.method !== 'GET') return;

    // Only this site's requests. Anything else (e.g. an analytics script the
    // CDN injects) goes straight to the network: the worker shouldn't cache it,
    // and the worker's own Content-Security-Policy would block the fetch.
    if (url.origin !== self.location.origin) return;

    // Skip API calls — these should always go to network
    // (inspection sync, photo upload, health check, etc.)
    if (url.pathname.startsWith('/api/')) return;

    // Static assets: Cache-first (JS, images, manifest)
    if (url.pathname.startsWith('/static/')) {
        event.respondWith(cacheFirst(request));
        return;
    }

    // Media (photos/thumbs): Cache-first with network fallback
    if (url.pathname.startsWith('/media/')) {
        event.respondWith(cacheFirst(request));
        return;
    }

    // Inspection photos: Cache-first
    if (url.pathname.match(/^\/api\/inspections\/photos\//)) {
        event.respondWith(cacheFirst(request));
        return;
    }

    // HTML pages: Network-first with cache fallback, then offline page
    if (request.headers.get('Accept')?.includes('text/html') ||
        url.pathname === '/' ||
        url.pathname.startsWith('/p/') ||
        url.pathname.startsWith('/share/') ||
        url.pathname.startsWith('/admin') ||
        url.pathname.startsWith('/inspection') ||
        url.pathname === '/why' ||
        url.pathname === '/offline') {
        event.respondWith(networkFirstPage(request));
        return;
    }

    // Everything else: Network-first
    event.respondWith(networkFirst(request));
});

/**
 * Cache-first: return from cache if available, otherwise fetch and cache.
 */
async function cacheFirst(request) {
    const cached = await caches.match(request);
    if (cached) return cached;

    try {
        const response = await fetch(request);
        if (response.ok) {
            const cache = await caches.open(CACHE_NAME);
            cache.put(request, response.clone());
        }
        return response;
    } catch (err) {
        // For images, return a transparent 1x1 pixel as fallback
        if (request.url.match(/\.(jpg|jpeg|png|gif|webp)$/i) ||
            request.url.includes('/media/') ||
            request.url.includes('/photos/')) {
            return new Response(
                'data:image/gif;base64,R0lGODlhAQABAIAAAAAAAP///yH5BAEAAAAALAAAAAABAAEAAAIBRAA7',
                { headers: { 'Content-Type': 'image/gif' } }
            );
        }
        throw err;
    }
}

/**
 * Network-first for pages: try network, cache successful responses,
 * fall back to cache, then offline page.
 */
async function networkFirstPage(request) {
    try {
        const response = await fetch(request);
        if (response.ok) {
            const cache = await caches.open(CACHE_NAME);
            cache.put(request, response.clone());
        }
        return response;
    } catch (err) {
        // Network failed — try cache
        const cached = await caches.match(request);
        if (cached) return cached;

        // Nothing cached — serve offline fallback
        const offlinePage = await caches.match('/offline');
        if (offlinePage) return offlinePage;

        // Last resort
        return new Response('Offline — please reconnect to continue.', {
            status: 503,
            headers: { 'Content-Type': 'text/plain' },
        });
    }
}

/**
 * Network-first for other assets: try network, cache result, fall back to cache.
 */
async function networkFirst(request) {
    try {
        const response = await fetch(request);
        if (response.ok) {
            const cache = await caches.open(CACHE_NAME);
            cache.put(request, response.clone());
        }
        return response;
    } catch (err) {
        const cached = await caches.match(request);
        if (cached) return cached;
        throw err;
    }
}

// ─── Background Sync Handler ────────────────────────────────────

self.addEventListener('sync', (event) => {
    if (event.tag === 'inspection-sync') {
        console.log('[SW] Background sync triggered: inspection-sync');
        event.waitUntil(doBackgroundSync());
    }
    if (event.tag === 'photo-upload-sync') {
        console.log('[SW] Background sync triggered: photo-upload-sync');
        event.waitUntil(doPhotoUploadSync());
    }
});

/**
 * Photo upload queue (upload_queue). If a DukeCam page is open it does the
 * uploading (it shows progress); wake it and let its Web Lock pick one tab.
 * With no page open, upload here with the shared engine, under the same lock.
 * (An older version of this handler read a stale item schema and uploaded
 * the 9 bytes "undefined"; the shared engine reads the page's own schema.)
 */
async function doPhotoUploadSync() {
    const pages = await self.clients.matchAll({ type: 'window', includeUncontrolled: true });
    if (pages.length > 0) {
        for (const page of pages) {
            page.postMessage({ type: 'dukecam-process-queue' });
        }
        console.log(`[SW] photo-upload-sync: woke ${pages.length} page(s)`);
        return;
    }

    const Core = self.DukeCamSync;
    let db;
    try {
        db = await Core.openExistingDB();
    } catch (err) {
        console.error('[SW] Could not open IndexedDB:', err);
        return;
    }
    try {
        const result = await Core.withLock('dukecam-upload-queue', { ifAvailable: true },
            () => Core.processUploadQueueInWorker(db));
        if (result === undefined) {
            console.log('[SW] photo-upload-sync: a page holds the queue lock');
            return;
        }
        if (result.stopped) {
            // Network trouble / server busy: reject so the browser retries later.
            throw new Error('photo uploads incomplete — will retry');
        }
        console.log('[SW] photo-upload-sync complete');
    } finally {
        db.close();
    }
}

/**
 * Inspection drafts + photos, via the shared engine (same logic as the page):
 * /sync only for drafts created offline (one per request, photos chunked),
 * replay against the existing inspection for everything else.
 */
async function doBackgroundSync() {
    const Core = self.DukeCamSync;
    let db;
    try {
        db = await Core.openExistingDB();
    } catch (err) {
        console.error('[SW] Could not open IndexedDB:', err);
        return;
    }

    try {
        const result = await Core.withLock('dukecam-inspection-sync', { ifAvailable: true },
            () => Core.runInspectionSync(db, {}, { force: true }));
        if (result === undefined) {
            console.log('[SW] inspection-sync: a page holds the sync lock');
            return;
        }
        if (result.stopped) {
            throw new Error('inspection sync incomplete — will retry'); // browser retries later
        }
        console.log('[SW] Background sync complete');
    } catch (err) {
        console.error('[SW] Background sync error:', err);
        throw err;
    } finally {
        db.close();
    }
}
