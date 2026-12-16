/**
 * DukeCam sync core
 *
 * Shared by the pages (upload.js, inspection_sync.js) and the service worker
 * (sw.js, via importScripts), so the page and background-sync paths send the
 * same fields and follow the same retry rules. No DOM access in here.
 *
 * Retry rule (server contract, Dec 2026):
 *   - network errors, timeouts, 408, 429 and 5xx are retried with exponential
 *     backoff plus jitter, honouring Retry-After, capped at 5 minutes;
 *   - any other 4xx is permanent: stop, keep the data, show the server's message.
 *
 * Exposes a single global: DukeCamSync.
 */
(function (root) {
    'use strict';

    const DB_NAME = 'dukecam';
    const DB_VERSION = 3;
    const UPLOAD_STORE = 'upload_queue';
    const DRAFT_STORE = 'inspection_drafts';
    const PHOTO_STORE = 'inspection_photos';

    const BASE_BACKOFF_MS = 2000;
    const MAX_BACKOFF_MS = 5 * 60 * 1000;
    const STALE_UPLOADING_MS = 3 * 60 * 1000;
    const MAX_UPLOAD_ATTEMPTS = 15;
    const MAX_PHOTO_ATTEMPTS = 15;
    // Keep each /api/inspections/sync body under ~30 MB of base64.
    const SYNC_BASE64_BUDGET = 30 * 1024 * 1024;
    const SYNC_PHOTO_OVERHEAD = 1024; // JSON keys, filename, caption, ...
    const UPLOAD_ID_RE = /^[A-Za-z0-9_-]{1,64}$/;

    // ─── IDs ─────────────────────────────────────────────────────

    function uuid() {
        const c = root.crypto;
        if (c && typeof c.randomUUID === 'function') return c.randomUUID();
        const b = new Uint8Array(16);
        if (c && typeof c.getRandomValues === 'function') {
            c.getRandomValues(b);
        } else {
            for (let i = 0; i < 16; i++) b[i] = Math.floor(Math.random() * 256);
        }
        b[6] = (b[6] & 0x0f) | 0x40;
        b[8] = (b[8] & 0x3f) | 0x80;
        const h = Array.from(b, (x) => x.toString(16).padStart(2, '0')).join('');
        return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
    }

    function isValidUploadId(id) {
        return typeof id === 'string' && UPLOAD_ID_RE.test(id);
    }

    /** Stable upload_id for an upload_queue item. Caller persists item.uploadId. */
    function ensureUploadId(item) {
        if (isValidUploadId(item.uploadId)) return item.uploadId;
        item.uploadId = isValidUploadId(item.id) ? item.id : uuid();
        return item.uploadId;
    }

    /** Stable client_photo_id (UUID) for an inspection photo. Caller persists. */
    function ensureClientPhotoId(photo) {
        if (!isValidUploadId(photo.clientPhotoId)) photo.clientPhotoId = uuid();
        return photo.clientPhotoId;
    }

    // ─── Retry policy ────────────────────────────────────────────

    function parseRetryAfter(value) {
        if (value == null || value === '') return 0;
        const secs = Number(value);
        if (Number.isFinite(secs) && secs >= 0) return secs * 1000;
        const at = Date.parse(value);
        if (!Number.isNaN(at)) return Math.max(0, at - Date.now());
        return 0;
    }

    /** Exponential backoff with "equal jitter", honouring Retry-After, capped at 5 min. */
    function backoffDelay(attempts, retryAfterMs) {
        const n = Math.max(0, (attempts || 1) - 1);
        const exp = Math.min(MAX_BACKOFF_MS, BASE_BACKOFF_MS * Math.pow(2, Math.min(n, 20)));
        const jittered = exp / 2 + Math.random() * (exp / 2);
        return Math.min(MAX_BACKOFF_MS, Math.max(jittered, retryAfterMs || 0));
    }

    function isRetryableStatus(status) {
        return status === 0 || status === 408 || status === 429 || status >= 500;
    }

    /** 'ok' | 'retry' | 'permanent' */
    function classifyStatus(status) {
        if (status >= 200 && status < 300) return 'ok';
        return isRetryableStatus(status) ? 'retry' : 'permanent';
    }

    /** Pull a human message out of a JSON {"error"} / {"message"} body or plain text. */
    function errorMessageFromBody(text, status) {
        const t = (text || '').trim();
        if (t) {
            try {
                const j = JSON.parse(t);
                if (j && typeof j === 'object') {
                    if (j.error === 'staff_login_required' && j.message) return String(j.message);
                    if (j.error) return String(j.error);
                    if (j.message) return String(j.message);
                }
            } catch { /* not JSON */ }
            if (t.length <= 300 && t[0] !== '<') return t;
        }
        return status ? `HTTP ${status}` : 'Network error';
    }

    /**
     * fetch with a timeout. Resolves to an outcome object instead of throwing:
     * { kind: 'ok'|'retry'|'permanent', status, text, data, message, retryAfterMs, network }
     */
    async function fetchOutcome(url, options, timeoutMs) {
        const ctrl = typeof AbortController === 'function' ? new AbortController() : null;
        let timer = null;
        if (ctrl && timeoutMs) timer = setTimeout(() => ctrl.abort(), timeoutMs);
        let resp;
        try {
            resp = await fetch(url, Object.assign({ credentials: 'same-origin' }, options, ctrl ? { signal: ctrl.signal } : {}));
        } catch (err) {
            if (timer) clearTimeout(timer);
            const timedOut = err && err.name === 'AbortError';
            return {
                kind: 'retry', status: 0, network: true, timedOut,
                message: timedOut ? 'Timed out' : 'Network error', retryAfterMs: 0,
            };
        }
        let text = '';
        try { text = await resp.text(); } catch { text = ''; }
        if (timer) clearTimeout(timer);
        const kind = classifyStatus(resp.status);
        const out = {
            kind, status: resp.status, text, network: false,
            retryAfterMs: parseRetryAfter(resp.headers.get('Retry-After')),
            message: '', data: null,
        };
        if (kind === 'ok') {
            try { out.data = text ? JSON.parse(text) : null; } catch { out.data = null; }
        } else {
            out.message = errorMessageFromBody(text, resp.status);
        }
        return out;
    }

    /** Timeout that scales with body size: >= 2 min, plus ~50 KB/s. */
    function timeoutForBytes(bytes) {
        return Math.max(120000, Math.ceil((bytes || 0) / 50000) * 1000 + 60000);
    }

    function base64Length(byteLength) {
        return Math.ceil((byteLength || 0) / 3) * 4;
    }

    function arrayBufferToBase64(buffer) {
        let binary = '';
        const bytes = new Uint8Array(buffer);
        const chunkSize = 8192;
        for (let i = 0; i < bytes.length; i += chunkSize) {
            binary += String.fromCharCode.apply(null, bytes.subarray(i, Math.min(i + chunkSize, bytes.length)));
        }
        return btoa(binary);
    }

    function toBlob(data, type) {
        if (typeof Blob !== 'undefined' && data instanceof Blob) return data;
        return new Blob([data], { type: type || 'image/jpeg' });
    }

    function byteLengthOf(data) {
        if (!data) return 0;
        if (typeof data.byteLength === 'number') return data.byteLength;
        if (typeof data.size === 'number') return data.size;
        return 0;
    }

    // ─── Locks ───────────────────────────────────────────────────

    function locksApi() {
        const nav = root.navigator;
        return nav && nav.locks && typeof nav.locks.request === 'function' ? nav.locks : null;
    }

    /**
     * Run fn under a Web Lock. With ifAvailable, resolves to undefined (fn not run)
     * when someone else holds it. Falls back to just running fn when the browser
     * has no Web Locks API.
     */
    function withLock(name, opts, fn) {
        const locks = locksApi();
        if (!locks) return Promise.resolve().then(fn);
        return locks.request(name, opts || {}, (lock) => (lock ? fn() : undefined));
    }

    // ─── IndexedDB (explicit db handle; works in window and SW) ──

    function openExistingDB() {
        return new Promise((resolve, reject) => {
            const req = indexedDB.open(DB_NAME, DB_VERSION);
            req.onsuccess = () => resolve(req.result);
            req.onerror = () => reject(req.error);
            req.onupgradeneeded = (e) => {
                // The pages own schema upgrades; the SW only uses an existing DB.
                e.target.transaction.abort();
                reject(new Error('DB needs upgrade — deferring to page'));
            };
        });
    }

    function hasStore(db, store) {
        return db && db.objectStoreNames && db.objectStoreNames.contains(store);
    }

    function idbGetAll(db, store) {
        if (!hasStore(db, store)) return Promise.resolve([]);
        return new Promise((resolve, reject) => {
            const tx = db.transaction(store, 'readonly');
            const req = tx.objectStore(store).getAll();
            req.onsuccess = () => resolve(req.result || []);
            req.onerror = () => reject(req.error);
        });
    }

    function idbGet(db, store, key) {
        if (!hasStore(db, store)) return Promise.resolve(null);
        return new Promise((resolve, reject) => {
            const tx = db.transaction(store, 'readonly');
            const req = tx.objectStore(store).get(key);
            req.onsuccess = () => resolve(req.result || null);
            req.onerror = () => reject(req.error);
        });
    }

    function idbPut(db, store, value) {
        return new Promise((resolve, reject) => {
            const tx = db.transaction(store, 'readwrite');
            tx.objectStore(store).put(value);
            tx.oncomplete = () => resolve();
            tx.onerror = () => reject(tx.error);
            tx.onabort = () => reject(tx.error || new Error('transaction aborted'));
        });
    }

    function idbDelete(db, store, key) {
        return new Promise((resolve, reject) => {
            const tx = db.transaction(store, 'readwrite');
            tx.objectStore(store).delete(key);
            tx.oncomplete = () => resolve();
            tx.onerror = () => reject(tx.error);
            tx.onabort = () => reject(tx.error || new Error('transaction aborted'));
        });
    }

    /**
     * Atomic read-modify-write of one record. mutator(record) may return
     * false (no write) or 'delete'. Resolves to the stored record (or null).
     */
    function idbUpdate(db, store, key, mutator) {
        return new Promise((resolve, reject) => {
            let result = null;
            const tx = db.transaction(store, 'readwrite');
            const os = tx.objectStore(store);
            const req = os.get(key);
            req.onsuccess = () => {
                const rec = req.result;
                if (!rec) return;
                const r = mutator(rec);
                if (r === 'delete') {
                    os.delete(key);
                    result = null;
                } else if (r === false) {
                    result = rec;
                } else {
                    os.put(rec);
                    result = rec;
                }
            };
            tx.oncomplete = () => resolve(result);
            tx.onerror = () => reject(tx.error);
            tx.onabort = () => reject(tx.error || new Error('transaction aborted'));
        });
    }

    // ─── Photo upload queue (POST /api/upload) ───────────────────
    //
    // Record layout in the upload_queue store:
    //   { id, status: 'queued'|'uploading'|'failed', ...metadata }   (no bytes)
    //   { id: 'blob:<id>', status: 'blob', parentId: id, blob }       (the photo)
    // Keeping the bytes in a separate record lets the picker read the status
    // index without deserialising every queued photo. Items queued by older
    // code ('pending', blob inline) are still picked up and uploaded.
    // 'queued' (not 'pending') also keeps a stale tab running the old
    // upload.js from grabbing a new-format item it can't read.

    const PENDING_UPLOAD_STATES = ['queued', 'pending'];
    const BLOB_PREFIX = 'blob:';

    function blobKey(id) {
        return BLOB_PREFIX + id;
    }

    function isPendingUpload(it) {
        return PENDING_UPLOAD_STATES.indexOf(it.status) !== -1;
    }

    function idbGetAllByIndex(db, store, index, value) {
        if (!hasStore(db, store)) return Promise.resolve([]);
        return new Promise((resolve, reject) => {
            const tx = db.transaction(store, 'readonly');
            const os = tx.objectStore(store);
            if (!os.indexNames.contains(index)) {
                resolve([]);
                return;
            }
            const req = os.index(index).getAll(value);
            req.onsuccess = () => resolve(req.result || []);
            req.onerror = () => reject(req.error);
        });
    }

    function idbGetAllKeysByIndex(db, store, index, value) {
        if (!hasStore(db, store)) return Promise.resolve([]);
        return new Promise((resolve, reject) => {
            const tx = db.transaction(store, 'readonly');
            const os = tx.objectStore(store);
            if (!os.indexNames.contains(index)) {
                resolve([]);
                return;
            }
            const req = os.index(index).getAllKeys(value);
            req.onsuccess = () => resolve(req.result || []);
            req.onerror = () => reject(req.error);
        });
    }

    /** Pending + uploading + failed queue items (metadata only for new-format items). */
    async function listUploadItems(db, states) {
        const out = [];
        for (const s of states || PENDING_UPLOAD_STATES) {
            out.push(...await idbGetAllByIndex(db, UPLOAD_STORE, 'status', s));
        }
        return out;
    }

    /** Store a new queue item: metadata + bytes in one transaction. */
    function putNewUploadItem(db, meta, bytes) {
        return new Promise((resolve, reject) => {
            const tx = db.transaction(UPLOAD_STORE, 'readwrite');
            const os = tx.objectStore(UPLOAD_STORE);
            os.put({ id: blobKey(meta.id), status: 'blob', parentId: meta.id, blob: bytes });
            os.put(meta);
            tx.oncomplete = () => resolve();
            tx.onerror = () => reject(tx.error);
            tx.onabort = () => reject(tx.error || new Error('transaction aborted'));
        });
    }

    async function loadUploadBlob(db, item) {
        if (item.blob && byteLengthOf(item.blob) > 0) return item.blob; // legacy inline
        const rec = await idbGet(db, UPLOAD_STORE, blobKey(item.id));
        return rec && rec.blob ? rec.blob : null;
    }

    /** Delete an item and its bytes. */
    function deleteUploadItem(db, id) {
        return new Promise((resolve, reject) => {
            const tx = db.transaction(UPLOAD_STORE, 'readwrite');
            const os = tx.objectStore(UPLOAD_STORE);
            os.delete(id);
            os.delete(blobKey(id));
            tx.oncomplete = () => resolve();
            tx.onerror = () => reject(tx.error);
            tx.onabort = () => reject(tx.error || new Error('transaction aborted'));
        });
    }

    /** Remove finished leftovers ('done'/'uploaded') and orphaned blob records. */
    async function cleanupUploadStore(db) {
        let removed = 0;
        for (const s of ['done', 'uploaded']) {
            for (const key of await idbGetAllKeysByIndex(db, UPLOAD_STORE, 'status', s)) {
                await deleteUploadItem(db, key);
                removed++;
            }
        }
        for (const key of await idbGetAllKeysByIndex(db, UPLOAD_STORE, 'status', 'blob')) {
            const parentId = String(key).slice(BLOB_PREFIX.length);
            const parent = await idbGet(db, UPLOAD_STORE, parentId);
            if (!parent) {
                await idbDelete(db, UPLOAD_STORE, key);
                removed++;
            }
        }
        return removed;
    }

    function buildUploadForm(item, blob) {
        const fd = new FormData();
        fd.append('file', toBlob(blob || item.blob, item.mimeType), item.fileName || 'photo.jpg');
        fd.append('project_id', item.projectId);
        if (item.workerId) fd.append('worker_id', item.workerId);
        if (item.workerName) fd.append('worker_name', item.workerName);
        if (item.caption) fd.append('caption', item.caption);
        if (item.tag) fd.append('tag', item.tag);
        // Property / suite picked in the capture picker: the server stamps the photo so
        // PropertyOS shows it on that building (and suite). It stays in this project.
        if (item.buildingId) fd.append('building_id', item.buildingId);
        if (item.unitId) fd.append('unit_id', item.unitId);
        if (item.scope) fd.append('scope', item.scope);
        fd.append('batch_id', item.batchId || 'direct');
        fd.append('upload_id', ensureUploadId(item));
        return fd;
    }

    function isDue(rec, now) {
        return !rec.nextAttemptAt || rec.nextAttemptAt <= now;
    }

    function isStaleUploading(item, now) {
        const last = item.lastProgressAt || item.startedAt || item.lastAttemptAt || item.addedAt || 0;
        return now - last > STALE_UPLOADING_MS;
    }

    /** Oldest pending item whose backoff has expired, excluding ids in `skip`. */
    function pickNextUploadItem(items, now, skip) {
        let best = null;
        for (const it of items) {
            if (!isPendingUpload(it) || !isDue(it, now)) continue;
            if (skip && skip.has(it.id)) continue;
            if (!best || (it.addedAt || 0) < (best.addedAt || 0)) best = it;
        }
        return best;
    }

    /** Earliest time any of `records` is due (0 if the list is empty). */
    function nextDueAt(records, now) {
        let min = 0;
        for (const it of records) {
            const at = Math.max(now, it.nextAttemptAt || 0);
            if (!min || at < min) min = at;
        }
        return min;
    }

    /**
     * Apply an upload outcome to a queue item (mutates it).
     * Returns 'done' | 'retry' | 'failed'.
     */
    function applyUploadOutcome(item, outcome, now) {
        now = now || Date.now();
        if (outcome.kind === 'ok') return 'done';
        item.lastError = outcome.message || 'Upload failed';
        if (outcome.kind === 'permanent') {
            item.status = 'failed';
            item.permanent = true;
            item.errorMessage = item.lastError;
            item.nextAttemptAt = 0;
            return 'failed';
        }
        item.attempts = (item.attempts || 0) + 1;
        item.retries = item.attempts; // legacy field
        if (item.attempts >= MAX_UPLOAD_ATTEMPTS) {
            item.status = 'failed';
            item.permanent = false;
            item.errorMessage = `Failed after ${item.attempts} attempts: ${item.lastError}`;
            item.nextAttemptAt = 0;
            return 'failed';
        }
        item.status = 'queued';
        item.nextAttemptAt = now + backoffDelay(item.attempts, outcome.retryAfterMs);
        return 'retry';
    }

    /** Claim a due pending item for upload (atomic). Resolves to the item or null. */
    function claimUploadItem(db, id, now) {
        let claimed = false;
        return idbUpdate(db, UPLOAD_STORE, id, (rec) => {
            if (!isPendingUpload(rec) || !isDue(rec, now)) return false;
            rec.status = 'uploading';
            rec.startedAt = now;
            rec.lastProgressAt = now;
            rec.lastAttemptAt = now;
            ensureUploadId(rec);
            claimed = true;
        }).then((rec) => (claimed ? rec : null));
    }

    /** Persist the outcome; deletes the item and its bytes on success. */
    async function storeUploadResult(db, item, result) {
        if (result === 'done') {
            await deleteUploadItem(db, item.id);
            return;
        }
        await idbUpdate(db, UPLOAD_STORE, item.id, (rec) => {
            rec.status = item.status;
            rec.attempts = item.attempts || 0;
            rec.retries = rec.attempts;
            rec.nextAttemptAt = item.nextAttemptAt || 0;
            rec.lastError = item.lastError || null;
            rec.errorMessage = item.errorMessage || null;
            rec.permanent = !!item.permanent;
            rec.uploadId = item.uploadId;
        });
    }

    /** Reset 'uploading' items that made no progress for > 3 minutes. */
    async function resetStaleUploads(db, now, inFlight) {
        const items = await idbGetAllByIndex(db, UPLOAD_STORE, 'status', 'uploading');
        let n = 0;
        for (const it of items) {
            if (inFlight && inFlight.has(it.id)) continue;
            if (!isStaleUploading(it, now)) continue;
            await idbUpdate(db, UPLOAD_STORE, it.id, (rec) => {
                if (rec.status !== 'uploading' || !isStaleUploading(rec, now)) return false;
                rec.status = 'queued';
            });
            n++;
        }
        return n;
    }

    /** Service-worker uploader (fetch, sequential). Call under the upload-queue lock. */
    async function processUploadQueueInWorker(db) {
        await cleanupUploadStore(db);
        await resetStaleUploads(db, Date.now());
        for (;;) {
            const now = Date.now();
            const items = await listUploadItems(db);
            const next = pickNextUploadItem(items, now);
            if (!next) {
                const at = nextDueAt(items, now);
                return { hasPending: !!at, nextWakeAt: at };
            }
            const item = await claimUploadItem(db, next.id, now);
            if (!item) continue;
            const blob = await loadUploadBlob(db, item);
            if (!blob || byteLengthOf(blob) === 0) {
                applyUploadOutcome(item, { kind: 'permanent', message: 'Photo data missing on this device' });
                await storeUploadResult(db, item, 'failed');
                continue;
            }
            const outcome = await fetchOutcome('/api/upload', { method: 'POST', body: buildUploadForm(item, blob) },
                timeoutForBytes(byteLengthOf(blob)));
            if (outcome.kind === 'ok' && !outcome.data) {
                // 2xx but not our JSON (captive portal, proxy page): retry; upload_id makes it safe.
                outcome.kind = 'retry';
                outcome.message = 'Unexpected server response';
            }
            const result = applyUploadOutcome(item, outcome);
            await storeUploadResult(db, item, result);
            if (outcome.kind === 'retry') {
                // Network trouble or server busy: stop; the browser retries the sync later.
                return { hasPending: true, stopped: true, nextWakeAt: item.nextAttemptAt || Date.now() };
            }
        }
    }

    // ─── Inspection sync ─────────────────────────────────────────

    // In-memory pause after network errors / server busy, per JS context.
    const inspState = { pausedUntil: 0, failStreak: 0 };

    /** Drafts that still need POST /api/inspections/sync (created offline). */
    function draftNeedsSyncEndpoint(draft) {
        return !draft.serverId || draft.initialSyncDone === false;
    }

    function responseNeedsReplay(resp) {
        if (!resp || !resp.status) return false;
        return resp.syncedVersion === undefined || resp.syncedVersion !== (resp.updatedAt || 0);
    }

    function draftHasReplayWork(draft) {
        for (const a of draft.adhocItems || []) {
            if (!a.serverCreated && !a.serverId) return true;
        }
        for (const [key, resp] of Object.entries(draft.responses || {})) {
            if (/^(item|adhoc)_\d+$/.test(key) && responseNeedsReplay(resp)) return true;
        }
        return false;
    }

    function photoIsActive(p) {
        // Still has work to do: not synced, not failed.
        return p.syncStatus === 'pending' || p.syncStatus === 'uploading';
    }

    function buildSyncInspection(draft) {
        const s = {
            client_id: draft.localId,
            template_id: draft.templateId || undefined,
            property_id: draft.propertyId || 0,
            property_name: draft.propertyName,
            building_id: draft.buildingId || undefined,
            unit_id: draft.unitId || undefined,
            inspector_id: draft.inspectorId || undefined,
            inspector_name: draft.inspectorName,
            notes: draft.notes || undefined,
            complete: draft.status === 'completed',
            responses: [],
            adhoc_items: [],
            photos: [],
        };
        for (const [key, resp] of Object.entries(draft.responses || {})) {
            const m = /^item_(\d+)$/.exec(key);
            if (m && resp && resp.status) {
                s.responses.push({ item_id: parseInt(m[1], 10), status: resp.status, notes: resp.notes || undefined });
            }
        }
        for (const a of draft.adhocItems || []) {
            s.adhoc_items.push({ label: a.label, category_name: a.categoryName || 'Ad-hoc Items', status: a.status || undefined });
        }
        return s;
    }

    function toSyncPhoto(p) {
        const sp = {
            client_photo_id: p.clientPhotoId,
            filename: p.fileName,
            content_type: p.mimeType || 'image/jpeg',
            data_base64: arrayBufferToBase64(p.blob),
            caption: p.caption || undefined,
            lat: p.lat || undefined,
            lng: p.lng || undefined,
        };
        if (p.itemId) sp.item_id = p.itemId;
        if (p.adhocItemId != null) sp.adhoc_index = p.adhocItemId;
        return sp;
    }

    /** UI hooks must never break the sync engine. */
    function callHook(ctx, name, ...args) {
        const fn = ctx.hooks && ctx.hooks[name];
        if (typeof fn !== 'function') return;
        try {
            fn(...args);
        } catch (err) {
            console.warn(`[SyncCore] hook ${name} failed:`, err);
        }
    }

    // Photo state transitions (atomic, re-read from IDB).

    async function photoSynced(ctx, photo, data) {
        // Acked: the photo is on the server. Drop the record and its blob.
        await idbDelete(ctx.db, PHOTO_STORE, photo.id);
        callHook(ctx, 'onPhotoSynced', photo, data || {});
    }

    async function photoFailedPermanent(ctx, photo, message) {
        const rec = await idbUpdate(ctx.db, PHOTO_STORE, photo.id, (r) => {
            r.syncStatus = 'error';
            r.permanent = true;
            r.errorMessage = message || 'Upload rejected';
            r.nextAttemptAt = 0;
        });
        if (rec) callHook(ctx, 'onPhotoFailed', rec);
    }

    async function photoRetryLater(ctx, photo, message, retryAfterMs) {
        const rec = await idbUpdate(ctx.db, PHOTO_STORE, photo.id, (r) => {
            r.attempts = (r.attempts || 0) + 1;
            r.retries = r.attempts;
            r.errorMessage = message || null;
            r.permanent = false;
            if (r.attempts >= MAX_PHOTO_ATTEMPTS) {
                r.syncStatus = 'error';
                r.errorMessage = `Failed after ${r.attempts} attempts: ${message || 'upload error'}`;
                r.nextAttemptAt = 0;
            } else {
                r.syncStatus = 'pending';
                r.nextAttemptAt = Date.now() + backoffDelay(r.attempts, retryAfterMs);
            }
        });
        if (rec && rec.syncStatus === 'error') callHook(ctx, 'onPhotoFailed', rec);
    }

    function photoBackToPending(ctx, photo) {
        return idbUpdate(ctx.db, PHOTO_STORE, photo.id, (r) => {
            if (r.syncStatus !== 'uploading') return false;
            r.syncStatus = 'pending';
        });
    }

    function photosMarkUploading(ctx, photos) {
        const now = Date.now();
        return Promise.all(photos.map((p) => idbUpdate(ctx.db, PHOTO_STORE, p.id, (r) => {
            r.syncStatus = 'uploading';
            r.lastAttemptAt = now;
        })));
    }

    // Draft state transitions.

    function draftRetryLater(ctx, draft, message, retryAfterMs) {
        return idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (r) => {
            r.syncAttempts = (r.syncAttempts || 0) + 1;
            r.nextAttemptAt = Date.now() + backoffDelay(r.syncAttempts, retryAfterMs);
            r.lastSyncError = message || null;
            if (r.syncStatus !== 'error') r.syncStatus = 'pending';
        });
    }

    async function draftFailPermanent(ctx, draft, message) {
        const rec = await idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (r) => {
            r.syncStatus = 'error';
            r.syncError = message || 'Sync rejected by server';
            r.lastSyncError = r.syncError;
            r.nextAttemptAt = 0;
        });
        if (rec) callHook(ctx, 'onDraftError', rec, rec.syncError);
    }

    /** Record a transport-level failure that should pause the whole cycle. */
    function pauseCycle(ctx, outcome) {
        inspState.failStreak++;
        inspState.pausedUntil = Date.now() + backoffDelay(inspState.failStreak, outcome.retryAfterMs);
        ctx.stop = true;
        if (outcome.network) ctx.offline = true;
    }

    function noteSuccess() {
        inspState.failStreak = 0;
        inspState.pausedUntil = 0;
    }

    async function photosForDraft(ctx, localId) {
        const all = await idbGetAll(ctx.db, PHOTO_STORE);
        return all.filter((p) => p.inspectionLocalId === localId);
    }

    /**
     * Created-offline draft → POST /api/inspections/sync, one draft per request,
     * photos split so each request stays under ~30 MB of base64.
     */
    async function syncDraftViaSyncEndpoint(ctx, draft) {
        const base = buildSyncInspection(draft);
        const baseLen = JSON.stringify({ inspections: [base] }).length + 512;
        let maxPhotos = Infinity;
        let budget = SYNC_BASE64_BUDGET;
        let fieldsSent = false;

        for (let guard = 0; guard < 1000 && !ctx.stop; guard++) {
            const now = Date.now();
            const candidates = (await photosForDraft(ctx, draft.localId))
                .filter((p) => p.syncStatus === 'pending' && isDue(p, now) && !p.permanent)
                .sort((a, b) => (a.queuedAt || 0) - (b.queuedAt || 0));

            // Photos with no bytes can never upload; surface them as failed.
            const usable = [];
            for (const p of candidates) {
                if (!p.blob || byteLengthOf(p.blob) === 0) await photoFailedPermanent(ctx, p, 'Photo data missing on this device');
                else usable.push(p);
            }
            if (fieldsSent && usable.length === 0) break;

            // Greedy packing under the byte budget (a lone oversize photo still goes alone).
            const chunk = [];
            let size = baseLen;
            for (const p of usable) {
                if (chunk.length >= maxPhotos) break;
                const len = base64Length(byteLengthOf(p.blob)) + SYNC_PHOTO_OVERHEAD + (p.caption ? p.caption.length : 0);
                if (chunk.length === 0 || size + len <= budget) {
                    chunk.push(p);
                    size += len;
                }
            }

            for (const p of chunk) ensureClientPhotoId(p);
            const body = JSON.stringify({ inspections: [Object.assign({}, base, { photos: chunk.map(toSyncPhoto) })] });
            await photosMarkUploading(ctx, chunk);

            const outcome = await ctxFetch(ctx, '/api/inspections/sync', {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body,
            }, timeoutForBytes(body.length));

            if (outcome.status === 413) {
                for (const p of chunk) await photoBackToPending(ctx, p);
                if (chunk.length > 1) {
                    // Split smaller and try again straight away.
                    maxPhotos = Math.max(1, Math.floor(chunk.length / 2));
                    budget = Math.max(1, Math.floor((size - baseLen) / 2) + baseLen);
                    continue;
                }
                if (chunk.length === 1) {
                    await photoFailedPermanent(ctx, chunk[0], `Photo too large to upload (${outcome.message})`);
                    continue;
                }
                await draftFailPermanent(ctx, draft, outcome.message);
                return;
            }

            if (outcome.kind === 'retry') {
                for (const p of chunk) await photoBackToPending(ctx, p);
                await draftRetryLater(ctx, draft, outcome.message, outcome.retryAfterMs);
                pauseCycle(ctx, outcome);
                return;
            }

            if (outcome.kind === 'permanent') {
                for (const p of chunk) await photoBackToPending(ctx, p);
                await draftFailPermanent(ctx, draft, outcome.message);
                return;
            }

            const data = outcome.data || {};
            const results = Array.isArray(data.results) ? data.results : [];
            const r = results.find((x) => x && x.client_id === draft.localId) || results[0];
            if (!r) {
                for (const p of chunk) await photoBackToPending(ctx, p);
                await draftRetryLater(ctx, draft, 'Unexpected sync response');
                pauseCycle(ctx, { retryAfterMs: 0 });
                return;
            }
            noteSuccess();

            if (r.status === 'error') {
                for (const p of chunk) await photoBackToPending(ctx, p);
                await draftFailPermanent(ctx, draft, r.error || 'Inspection rejected by server');
                return;
            }

            // created | duplicate | partial: the inspection exists on the server.
            fieldsSent = true;
            const serverId = r.inspection_id || null;
            await idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (rec) => {
                if (serverId) {
                    if (!rec.serverId) rec.serverId = serverId;
                    else if (rec.serverId !== serverId) {
                        console.warn(`[SyncCore] draft ${rec.localId}: server returned inspection ${serverId}, keeping ${rec.serverId}`);
                    }
                }
                rec.initialSyncDone = false;
                rec.syncAttempts = 0;
                rec.lastSyncError = null;
            });

            const acked = new Set(Array.isArray(r.photos_acked) ? r.photos_acked : []);
            const errs = new Map();
            for (const e of Array.isArray(r.photo_errors) ? r.photo_errors : []) {
                if (e && e.client_photo_id) errs.set(e.client_photo_id, e);
            }
            const chunkIds = new Set(chunk.map((p) => p.clientPhotoId));
            for (const p of chunk) {
                const cpid = p.clientPhotoId;
                if (acked.has(cpid)) {
                    await photoSynced(ctx, p, null);
                } else if (errs.has(cpid) && errs.get(cpid).permanent) {
                    await photoFailedPermanent(ctx, p, errs.get(cpid).error);
                } else {
                    const msg = errs.has(cpid) ? errs.get(cpid).error : 'Not acknowledged by server';
                    await photoRetryLater(ctx, p, msg);
                }
            }
            // Acks for photos sent earlier whose response got lost.
            if (acked.size) {
                for (const p of await photosForDraft(ctx, draft.localId)) {
                    if (!chunkIds.has(p.clientPhotoId) && acked.has(p.clientPhotoId)) await photoSynced(ctx, p, null);
                }
            }
        }

        if (ctx.stop) return;

        // Fully synced only when every photo is acked or permanently failed.
        const remaining = (await photosForDraft(ctx, draft.localId)).filter((p) => photoIsActive(p) && !p.permanent);
        await idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (rec) => {
            if (rec.syncStatus === 'error') return false;
            if (remaining.length === 0 && rec.serverId) {
                rec.syncStatus = 'synced';
                rec.initialSyncDone = true;
                rec.syncError = null;
                rec.nextAttemptAt = 0;
            } else {
                rec.syncStatus = 'pending';
                let min = 0;
                for (const p of remaining) {
                    const at = p.nextAttemptAt || 0;
                    if (!min || at < min) min = at;
                }
                rec.nextAttemptAt = min;
            }
            rec.updatedAt = Date.now();
        });
    }

    function ctxFetch(ctx, url, options, timeoutMs) {
        ctx.didWork = true;
        return fetchOutcome(url, options, timeoutMs);
    }

    function postForm(ctx, url, fields) {
        const fd = new FormData();
        for (const [k, v] of Object.entries(fields)) {
            if (v !== undefined && v !== null && v !== '') fd.append(k, v);
        }
        return ctxFetch(ctx, url, { method: 'POST', body: fd, headers: { 'HX-Request': 'true' } }, 60000);
    }

    /**
     * Offline edits to an inspection that already exists on the server:
     * replay them against that inspection. Never /sync, never touch serverId.
     */
    async function replayDraft(ctx, draft) {
        const sid = draft.serverId;

        for (const a of draft.adhocItems || []) {
            if (ctx.stop) return;
            if (a.serverCreated || a.serverId) continue;
            const outcome = await postForm(ctx, `/api/inspections/${sid}/adhoc`, {
                label: a.label,
                description: a.notes || '',
                category_name: a.categoryName || '',
                client_id: a.localId, // server dedupes a replay whose response was lost
            });
            if (outcome.kind === 'ok') {
                noteSuccess();
                await idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (rec) => {
                    const it = (rec.adhocItems || []).find((x) => x.localId === a.localId);
                    if (!it) return false;
                    it.serverCreated = true;
                });
            } else if (outcome.kind === 'retry') {
                await draftRetryLater(ctx, draft, outcome.message, outcome.retryAfterMs);
                pauseCycle(ctx, outcome);
                return;
            } else {
                await draftFailPermanent(ctx, draft, `Could not add "${a.label}": ${outcome.message}`);
                return;
            }
        }

        for (const [key, resp] of Object.entries(draft.responses || {})) {
            if (ctx.stop) return;
            if (!responseNeedsReplay(resp)) continue;
            let url = null;
            let m = /^item_(\d+)$/.exec(key);
            if (m) url = `/api/inspections/${sid}/item/${m[1]}/status`;
            m = /^adhoc_(\d+)$/.exec(key);
            if (m) url = `/api/inspections/${sid}/adhoc/${m[1]}/status`;
            const sentVersion = resp.updatedAt || 0;
            if (!url) {
                // Local-only key (e.g. an ad-hoc item created offline): nothing to replay.
                await idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (rec) => {
                    if (!rec.responses || !rec.responses[key]) return false;
                    rec.responses[key].syncedVersion = sentVersion;
                });
                continue;
            }
            const outcome = await postForm(ctx, url, { status: resp.status, notes: resp.notes || '' });
            if (outcome.kind === 'ok') {
                noteSuccess();
                await idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (rec) => {
                    if (!rec.responses || !rec.responses[key]) return false;
                    rec.responses[key].syncedVersion = sentVersion;
                });
            } else if (outcome.kind === 'retry') {
                await draftRetryLater(ctx, draft, outcome.message, outcome.retryAfterMs);
                pauseCycle(ctx, outcome);
                return;
            } else {
                await draftFailPermanent(ctx, draft, `Could not save ${key.replace('_', ' ')}: ${outcome.message}`);
                return;
            }
        }

        await idbUpdate(ctx.db, DRAFT_STORE, draft.localId, (rec) => {
            if (rec.syncStatus === 'error') return false;
            if (draftHasReplayWork(rec)) return false; // edited meanwhile: next cycle
            rec.syncStatus = 'synced';
            rec.syncAttempts = 0;
            rec.syncError = null;
            rec.lastSyncError = null;
            rec.nextAttemptAt = 0;
        });
    }

    /** Photo for an inspection that exists on the server → POST /api/inspections/:id/photos. */
    async function uploadInspectionPhoto(ctx, photo, serverId) {
        ensureClientPhotoId(photo);
        await idbUpdate(ctx.db, PHOTO_STORE, photo.id, (r) => {
            r.syncStatus = 'uploading';
            r.lastAttemptAt = Date.now();
            r.clientPhotoId = photo.clientPhotoId;
        });
        callHook(ctx, 'onPhotoUploading', photo);
        const fd = new FormData();
        fd.append('file', toBlob(photo.blob, photo.mimeType), photo.fileName || 'photo.jpg');
        if (photo.itemId) fd.append('item_id', photo.itemId);
        else if (photo.adhocItemId) fd.append('adhoc_item_id', photo.adhocItemId);
        if (photo.caption) fd.append('caption', photo.caption);
        fd.append('upload_id', photo.clientPhotoId);

        const outcome = await ctxFetch(ctx, `/api/inspections/${serverId}/photos`, { method: 'POST', body: fd },
            timeoutForBytes(byteLengthOf(photo.blob)));
        if (outcome.kind === 'ok') {
            noteSuccess();
            await photoSynced(ctx, photo, outcome.data);
        } else if (outcome.kind === 'permanent') {
            noteSuccess();
            await photoFailedPermanent(ctx, photo, outcome.message);
        } else {
            await photoRetryLater(ctx, photo, outcome.message, outcome.retryAfterMs);
            pauseCycle(ctx, outcome);
        }
    }

    /**
     * One inspection sync cycle. Call under the 'dukecam-inspection-sync' lock.
     * hooks: onPhotoSynced(photo, data), onPhotoFailed(photo), onPhotoUploading(photo),
     *        onDraftError(draft, message)
     * Resolves to { hasPending, nextWakeAt, stopped, offline, paused }.
     */
    async function runInspectionSync(db, hooks, opts) {
        hooks = hooks || {};
        opts = opts || {};
        const ctx = { db, hooks, stop: false, offline: false, didWork: false };
        const start = Date.now();

        if (!opts.force && inspState.pausedUntil > start) {
            return { hasPending: true, nextWakeAt: inspState.pausedUntil, paused: true };
        }
        if (opts.force) {
            inspState.pausedUntil = 0;
        }

        // Housekeeping: stable photo ids, stale 'uploading' rows, leftover synced rows.
        for (const p of await idbGetAll(db, PHOTO_STORE)) {
            if (p.syncStatus === 'synced') {
                await idbDelete(db, PHOTO_STORE, p.id);
                continue;
            }
            const needsId = !isValidUploadId(p.clientPhotoId);
            const stale = p.syncStatus === 'uploading' && start - (p.lastAttemptAt || p.queuedAt || 0) > STALE_UPLOADING_MS;
            if (needsId || stale) {
                const newId = uuid();
                await idbUpdate(db, PHOTO_STORE, p.id, (r) => {
                    if (!isValidUploadId(r.clientPhotoId)) r.clientPhotoId = newId;
                    if (r.syncStatus === 'uploading' && start - (r.lastAttemptAt || r.queuedAt || 0) > STALE_UPLOADING_MS) {
                        r.syncStatus = 'pending';
                    }
                });
            }
        }

        // Phase 1: drafts.
        const drafts = (await idbGetAll(db, DRAFT_STORE)).filter((d) => d.status !== 'template_cache');
        const draftsById = new Map(drafts.map((d) => [d.localId, d]));
        const photosNow = await idbGetAll(db, PHOTO_STORE);
        const syncDraftIdsWithPhotos = new Set(photosNow
            .filter((p) => p.syncStatus === 'pending' && isDue(p, start) && p.inspectionLocalId)
            .map((p) => p.inspectionLocalId));

        const work = drafts.filter((d) => {
            if (d.syncStatus === 'error') return false;
            if (!isDue(d, start)) return false;
            if (d.syncStatus === 'pending') return true;
            return draftNeedsSyncEndpoint(d) && syncDraftIdsWithPhotos.has(d.localId);
        }).sort((a, b) => (a.updatedAt || 0) - (b.updatedAt || 0));

        for (const d of work) {
            if (ctx.stop) break;
            const fresh = await idbGet(db, DRAFT_STORE, d.localId);
            if (!fresh || fresh.syncStatus === 'error') continue;
            if (draftNeedsSyncEndpoint(fresh)) await syncDraftViaSyncEndpoint(ctx, fresh);
            else await replayDraft(ctx, fresh);
        }

        // Phase 2: photos for inspections that exist on the server.
        if (!ctx.stop) {
            const photos = (await idbGetAll(db, PHOTO_STORE))
                .filter((p) => p.syncStatus === 'pending' && !p.permanent && isDue(p, Date.now()))
                .sort((a, b) => (a.queuedAt || 0) - (b.queuedAt || 0));
            for (const p of photos) {
                if (ctx.stop) break;
                const draft = p.inspectionLocalId ? (await idbGet(db, DRAFT_STORE, p.inspectionLocalId)) || draftsById.get(p.inspectionLocalId) : null;
                if (draft && draftNeedsSyncEndpoint(draft)) continue; // goes with /sync
                const serverId = p.inspectionServerId || (draft && draft.serverId) || null;
                if (!serverId) {
                    await photoFailedPermanent(ctx, p, 'No inspection to attach this photo to');
                    continue;
                }
                if (!p.blob || byteLengthOf(p.blob) === 0) {
                    await photoFailedPermanent(ctx, p, 'Photo data missing on this device');
                    continue;
                }
                await uploadInspectionPhoto(ctx, p, serverId);
            }
        }

        // When is the next piece of work due?
        const now = Date.now();
        const allDrafts = (await idbGetAll(db, DRAFT_STORE)).filter((d) => d.status !== 'template_cache');
        const allPhotos = await idbGetAll(db, PHOTO_STORE);
        let next = nextDueAt(allDrafts.filter((d) => d.syncStatus === 'pending'), now);
        const pNext = nextDueAt(allPhotos.filter((p) => p.syncStatus === 'pending' && !p.permanent), now);
        if (pNext && (!next || pNext < next)) next = pNext;
        if (next && inspState.pausedUntil > next) next = inspState.pausedUntil;
        return { hasPending: !!next, nextWakeAt: next, stopped: ctx.stop, offline: ctx.offline, didWork: ctx.didWork };
    }

    root.DukeCamSync = {
        DB_NAME, DB_VERSION, UPLOAD_STORE, DRAFT_STORE, PHOTO_STORE,
        MAX_BACKOFF_MS, STALE_UPLOADING_MS, MAX_UPLOAD_ATTEMPTS, MAX_PHOTO_ATTEMPTS, SYNC_BASE64_BUDGET,
        uuid, isValidUploadId, ensureUploadId, ensureClientPhotoId,
        parseRetryAfter, backoffDelay, isRetryableStatus, classifyStatus, errorMessageFromBody,
        fetchOutcome, timeoutForBytes, base64Length, arrayBufferToBase64, byteLengthOf, toBlob,
        withLock, openExistingDB, idbGetAll, idbGet, idbPut, idbDelete, idbUpdate,
        PENDING_UPLOAD_STATES, blobKey, isPendingUpload, idbGetAllByIndex, idbGetAllKeysByIndex,
        listUploadItems, putNewUploadItem, loadUploadBlob, deleteUploadItem, cleanupUploadStore,
        buildUploadForm, isDue, isStaleUploading, pickNextUploadItem, nextDueAt,
        applyUploadOutcome, claimUploadItem, storeUploadResult, resetStaleUploads, processUploadQueueInWorker,
        draftNeedsSyncEndpoint, responseNeedsReplay, draftHasReplayWork, buildSyncInspection,
        runInspectionSync,
    };
})(typeof self !== 'undefined' ? self : this);
