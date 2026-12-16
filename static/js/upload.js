/**
 * DukeCam Upload Engine v3
 *
 * - IndexedDB queue (survives browser close); direct upload if IndexedDB is unavailable
 * - Every POST /api/upload carries a stable upload_id, so retries never duplicate
 * - Retries network errors, timeouts, 408, 429 and 5xx with exponential backoff +
 *   jitter (honours Retry-After, capped at 5 min). Backoff is persisted
 *   (nextAttemptAt) and the picker skips items that aren't due yet.
 * - Any other 4xx is permanent: the item is marked failed with the server's
 *   message and gets Retry / Discard buttons. Nothing is ever silently dropped.
 * - One tab at a time: the queue runs under the 'dukecam-upload-queue' Web Lock.
 *   'uploading' items are only reset when stale (no progress for > 3 min).
 * - Finished items (and their bytes) are deleted; Discard deletes a failed item.
 *
 * Shared retry/IndexedDB helpers live in sync_core.js (also used by sw.js).
 */

const DB_NAME = 'dukecam';
const DB_VERSION = 3;
const STORE_NAME = 'upload_queue';
const MAX_CONCURRENT = 2;
const UPLOAD_LOCK = 'dukecam-upload-queue';
const CORE_SRC = '/static/js/sync_core.js?v=1';
const STALL_TIMEOUT_MS = 90000;       // abort an upload that makes no progress for 90s
const PROGRESS_PERSIST_MS = 20000;    // write lastProgressAt at most every 20s

let db = null;
let dbAvailable = false;

const inFlight = new Set();     // queue ids uploading in THIS tab
let lockRequested = false;      // this tab has a pending/held lock request
let kickPending = false;        // something changed since the loop last looked
let loopKick = null;            // wakes the running loop
let wakeTimer = null;           // next backoff expiry
let queuePausedUntil = 0;       // queue-wide pause after network errors / server busy
let queueFailStreak = 0;
const previewUrls = new Map();  // queue id -> object URL

// sync_core.js is normally loaded by a <script> tag before this file; load it
// on demand if a cached page didn't include it.
let _corePromise = null;
function ensureCore() {
    if (self.DukeCamSync) return Promise.resolve(self.DukeCamSync);
    if (_corePromise) return _corePromise;
    _corePromise = new Promise((resolve, reject) => {
        const s = document.createElement('script');
        s.src = CORE_SRC;
        s.onload = () => (self.DukeCamSync ? resolve(self.DukeCamSync) : reject(new Error('sync core missing')));
        s.onerror = () => { _corePromise = null; reject(new Error('could not load sync core')); };
        document.head.appendChild(s);
    });
    return _corePromise;
}

// ─── Batch progress tracker ──────────────────────────────────────
// Tracks per-batch counts (selected/queued/uploaded/failed) and renders
// a sticky banner so users see live progress on 100+ photo batches.

const batchTracker = (function() {
    const batches = new Map();

    function get(id) {
        let b = batches.get(id);
        if (!b) {
            b = { id, total: 0, queued: 0, uploaded: 0, failed: 0 };
            batches.set(id, b);
        }
        return b;
    }

    function render() {
        const container = document.getElementById('upload-queue');
        if (!container) return;
        let banner = document.getElementById('batch-progress-banner');

        // Aggregate across all active batches.
        let total = 0, queued = 0, uploaded = 0, failed = 0;
        for (const b of batches.values()) {
            total += b.total;
            queued += b.queued;
            uploaded += b.uploaded;
            failed += b.failed;
        }

        const pending = queued - uploaded - failed;
        const done = total > 0 && (uploaded + failed >= total) && pending <= 0;

        if (total === 0) {
            if (banner) banner.remove();
            return;
        }

        if (!banner) {
            banner = document.createElement('div');
            banner.id = 'batch-progress-banner';
            banner.style.cssText = 'position:sticky;top:0;z-index:50;background:#0f766e;color:#fff;padding:10px 14px;border-radius:10px;font-weight:600;font-size:14px;margin-bottom:8px;box-shadow:0 2px 8px rgba(0,0,0,.15);display:flex;align-items:center;gap:10px;';
            container.style.display = 'block';
            container.prepend(banner);
        }

        const processed = uploaded + failed;
        const pctNum = total > 0 ? Math.round((processed / total) * 100) : 0;
        const failedTxt = failed > 0 ? ` · <span style="color:#fecaca">${failed} failed</span>` : '';
        const icon = done ? (failed > 0 ? '⚠️' : '✅') : '📤';
        const label = done
            ? (failed > 0 ? `Done with ${failed} failed of ${total}` : `Uploaded ${uploaded} of ${total}`)
            : `Uploading ${uploaded} of ${total}${failedTxt}`;

        banner.innerHTML = `
            <span style="font-size:18px">${icon}</span>
            <div style="flex:1">
                <div>${label}</div>
                <div style="height:6px;background:rgba(255,255,255,.25);border-radius:3px;margin-top:6px;overflow:hidden">
                    <div style="height:100%;width:${pctNum}%;background:#fff;transition:width .3s"></div>
                </div>
            </div>
            <span style="font-variant-numeric:tabular-nums;font-size:13px;opacity:.9">${pctNum}%</span>
        `;

        if (done) {
            setTimeout(() => {
                // Clear completed batches after a moment.
                for (const [id, b] of batches) {
                    if (b.uploaded + b.failed >= b.total) batches.delete(id);
                }
                render();
            }, 4000);
        }
    }

    return {
        start(id, total) {
            const b = get(id);
            b.total += total;
            render();
        },
        recordQueued(id) { if (id && batches.has(id)) { get(id).queued++; render(); } },
        recordUploaded(id) { if (id && batches.has(id)) { get(id).uploaded++; render(); } },
        recordFailed(id) { if (id && batches.has(id)) { get(id).failed++; render(); } },
    };
})();

// ─── IndexedDB Setup ─────────────────────────────────────────────

async function openDB() {
    try {
        return await new Promise((resolve, reject) => {
            const req = indexedDB.open(DB_NAME, DB_VERSION);
            req.onupgradeneeded = (e) => {
                const database = e.target.result;
                if (!database.objectStoreNames.contains(STORE_NAME)) {
                    const store = database.createObjectStore(STORE_NAME, { keyPath: 'id' });
                    store.createIndex('status', 'status', { unique: false });
                }
                // v3: Inspection offline stores (also created by inspection-offline.js)
                if (!database.objectStoreNames.contains('inspection_drafts')) {
                    const draftStore = database.createObjectStore('inspection_drafts', { keyPath: 'localId' });
                    draftStore.createIndex('serverId', 'serverId', { unique: false });
                    draftStore.createIndex('status', 'status', { unique: false });
                    draftStore.createIndex('syncStatus', 'syncStatus', { unique: false });
                    draftStore.createIndex('updatedAt', 'updatedAt', { unique: false });
                }
                if (!database.objectStoreNames.contains('inspection_photos')) {
                    const photoStore = database.createObjectStore('inspection_photos', { keyPath: 'id' });
                    photoStore.createIndex('inspectionLocalId', 'inspectionLocalId', { unique: false });
                    photoStore.createIndex('syncStatus', 'syncStatus', { unique: false });
                    photoStore.createIndex('itemKey', 'itemKey', { unique: false });
                    photoStore.createIndex('queuedAt', 'queuedAt', { unique: false });
                }
            };
            req.onsuccess = (e) => {
                db = e.target.result;
                dbAvailable = true;
                console.log('[DukeCam] IndexedDB ready');
                resolve(db);
            };
            req.onerror = (e) => {
                console.error('[DukeCam] IndexedDB failed to open:', e.target.error);
                reject(e.target.error);
            };
        });
    } catch (err) {
        console.error('[DukeCam] IndexedDB unavailable, using direct upload fallback');
        dbAvailable = false;
        return null;
    }
}

// ─── Queue Management ────────────────────────────────────────────

async function enqueueFiles(files, projectId, workerId, workerName, caption, tag, buildingId, unitId, scope) {
    const total = files.length;
    console.log(`[DukeCam] enqueueFiles: ${total} files, project=${projectId}, worker=${workerId || workerName || 'none'}, tag=${tag}`);
    let Core = null;
    try {
        Core = await ensureCore();
    } catch (err) {
        console.error('[DukeCam] sync core unavailable:', err);
    }
    const newId = () => (Core ? Core.uuid() : (crypto.randomUUID ? crypto.randomUUID() : Date.now().toString(36) + Math.random().toString(36).slice(2)));
    const batchId = newId();
    let readFailures = 0;
    let quotaFailures = 0;
    let enqueued = 0;

    batchTracker.start(batchId, total);

    // Process one file at a time, reading its bytes into an ArrayBuffer
    // and immediately persisting to IndexedDB so the queued item is
    // INDEPENDENT of the source <input> element (iOS Safari invalidates
    // File refs the moment input.value is cleared — that's why earlier
    // versions silently lost everything past the first concurrent batch).
    //
    // We yield between files so a 100+ photo batch:
    //   (a) never holds more than ONE photo's bytes in the JS heap at once
    //       (the local `buffer` var is replaced + GC'd each iteration), and
    //   (b) lets iOS repaint and keeps the script-too-long watchdog at bay.
    const fileArr = Array.from(files);
    for (let i = 0; i < fileArr.length; i++) {
        const file = fileArr[i];
        const sizeMB = (file && file.size ? (file.size / 1024 / 1024).toFixed(1) : '?');
        console.log(`[DukeCam] Enqueue ${i + 1}/${total}: ${file && file.name} (${sizeMB}MB, ${file && file.type || 'unknown'})`);

        if (!file || file.size === 0) {
            console.warn(`[DukeCam] Empty/unreadable file ${file && file.name} — skipping`);
            readFailures++;
            batchTracker.recordFailed(batchId);
            continue;
        }

        let buffer;
        try {
            buffer = await file.arrayBuffer();
        } catch (err) {
            console.error(`[DukeCam] Failed to read ${file.name}:`, err);
            readFailures++;
            batchTracker.recordFailed(batchId);
            continue;
        }

        if (!buffer || buffer.byteLength === 0) {
            console.warn(`[DukeCam] Zero-byte read on ${file.name} — iCloud placeholder?`);
            readFailures++;
            batchTracker.recordFailed(batchId);
            buffer = null;
            continue;
        }

        // The queue id doubles as the upload_id: a UUID, unique and stable.
        const id = newId();
        const item = {
            id,
            uploadId: id,
            fileName: file.name || `photo-${Date.now()}.jpg`,
            fileSize: buffer.byteLength,
            mimeType: file.type || 'image/jpeg',
            projectId,
            workerId: workerId || null,
            workerName: workerName || null,
            caption: caption || null,
            tag: tag || null,
            buildingId: buildingId || null,
            unitId: unitId || null,
            scope: scope || null,
            batchId,
            status: 'queued',
            attempts: 0,
            retries: 0,
            nextAttemptAt: 0,
            addedAt: Date.now(),
        };

        try {
            if (dbAvailable && Core) {
                await Core.putNewUploadItem(db, item, buffer);
                renderQueueItem(item, file);
                enqueued++;
                batchTracker.recordQueued(batchId);
            } else {
                renderQueueItem(item, file);
                enqueued++;
                batchTracker.recordQueued(batchId);
                directUpload(Object.assign({}, item, { blob: buffer }));
            }
        } catch (err) {
            const name = (err && err.name) || '';
            const msg = (err && err.message) || String(err);
            console.error(`[DukeCam] Enqueue failed for ${file.name}: ${name} ${msg}`);
            if (name === 'QuotaExceededError' || /quota/i.test(msg)) {
                quotaFailures++;
            } else {
                readFailures++;
            }
            removeQueueItem(item.id);
            batchTracker.recordFailed(batchId);
        }

        // Drop the JS-heap reference so the GC can reclaim this photo's
        // bytes before we read the next one.
        buffer = null;

        // Yield between every file so iOS Safari stays responsive and
        // the GC has a chance to run.
        if ((i & 3) === 3) {
            // Every 4th file, yield via rAF (heavier, lets paint happen).
            await new Promise(r => (window.requestAnimationFrame || setTimeout)(r, 0));
        } else {
            // Otherwise, just a microtask yield.
            await Promise.resolve();
        }

        // Kick the uploader as soon as 2 items are queued so uploads run
        // concurrently with enqueueing (don't wait for all 110 to read).
        if (i === 1 && dbAvailable) processQueue();
    }

    if (quotaFailures > 0) {
        showToast(`Storage full — ${quotaFailures} photo${quotaFailures > 1 ? 's' : ''} not saved. Upload current batch first, then add more.`, 'error');
        console.warn(`[DukeCam] ${quotaFailures} file(s) rejected by IndexedDB quota`);
    }
    if (readFailures > 0) {
        const msg = readFailures === total
            ? `Could not read ${readFailures} photo${readFailures > 1 ? 's' : ''} — photos may not be downloaded from cloud yet`
            : `${readFailures} of ${total} photos could not be read — they may not be downloaded from cloud yet`;
        showToast(msg, 'error');
        console.warn(`[DukeCam] ${readFailures} file(s) failed to read`);
    }

    console.log(`[DukeCam] Enqueue complete: ${enqueued}/${total} queued (${readFailures} unreadable, ${quotaFailures} quota)`);

    if (dbAvailable) {
        registerPhotoSync();
        processQueue();
    }
}

async function registerPhotoSync() {
    if ('serviceWorker' in navigator && 'SyncManager' in window) {
        try {
            const reg = await navigator.serviceWorker.ready;
            await reg.sync.register('photo-upload-sync');
            console.log('[DukeCam] Background Sync registered: photo-upload-sync');
        } catch (err) {
            console.warn('[DukeCam] Background Sync registration failed:', err);
        }
    }
}

/**
 * Kick the queue. Safe to call any time, from anywhere: only one tab runs the
 * queue (Web Lock); in this tab, a running loop is simply woken up.
 */
function processQueue() {
    if (!dbAvailable) return;
    kickPending = true;
    if (loopKick) loopKick();
    if (lockRequested) return;
    lockRequested = true;
    ensureCore()
        .then((Core) => Core.withLock(UPLOAD_LOCK, {}, () => runQueueLoop(Core)))
        .catch((err) => console.error('[DukeCam] processQueue error:', err))
        .finally(() => {
            lockRequested = false;
            if (kickPending) setTimeout(processQueue, 0);
        });
}

async function runQueueLoop(Core) {
    if (wakeTimer) { clearTimeout(wakeTimer); wakeTimer = null; }
    try {
        const reset = await Core.resetStaleUploads(db, Date.now(), inFlight);
        if (reset) console.log(`[DukeCam] Reset ${reset} stale upload(s) to queued`);

        for (;;) {
            kickPending = false;
            const now = Date.now();
            const online = navigator.onLine !== false;
            let items = [];

            if (online && now >= queuePausedUntil) {
                items = await Core.listUploadItems(db);
                while (inFlight.size < MAX_CONCURRENT) {
                    const next = Core.pickNextUploadItem(items, Date.now(), inFlight);
                    if (!next) break;
                    items = items.filter((it) => it.id !== next.id);
                    const item = await Core.claimUploadItem(db, next.id, Date.now());
                    if (!item) continue; // someone else got it, or it changed
                    inFlight.add(item.id);
                    uploadItem(Core, item).catch((err) => {
                        console.error(`[DukeCam] uploadItem crashed for ${item.id}:`, err);
                    }).finally(() => {
                        inFlight.delete(item.id);
                        if (loopKick) loopKick();
                    });
                }
            }

            if (inFlight.size === 0) {
                // Nothing running here. Leave the lock and wake up when the next item is due.
                if (kickPending) continue;
                const pending = await Core.listUploadItems(db);
                let at = 0;
                if (pending.length && online) {
                    at = Math.max(Core.nextDueAt(pending, Date.now()), queuePausedUntil);
                }
                // 'uploading' rows owned by a closed/crashed tab: look again once they go stale.
                for (const it of await Core.listUploadItems(db, ['uploading'])) {
                    const last = it.lastProgressAt || it.startedAt || it.addedAt || 0;
                    const staleAt = last + Core.STALE_UPLOADING_MS + 1000;
                    if (!at || staleAt < at) at = staleAt;
                }
                if (at) scheduleWake(Math.max(1000, at - Date.now()));
                return;
            }

            // Wait for an upload to finish or for new work.
            await new Promise((resolve) => {
                loopKick = resolve;
                if (kickPending) resolve();
            });
            loopKick = null;
        }
    } finally {
        loopKick = null;
    }
}

function scheduleWake(ms) {
    if (wakeTimer) clearTimeout(wakeTimer);
    const delay = Math.min(Math.max(ms, 500), 5 * 60 * 1000 + 1000);
    wakeTimer = setTimeout(() => { wakeTimer = null; processQueue(); }, delay);
}

// ─── Upload (queued) ─────────────────────────────────────────────

async function uploadItem(Core, item) {
    renderQueueItem(item);
    updateQueueItem(item.id, 'uploading', 'Uploading...');

    const blob = await Core.loadUploadBlob(db, item);
    if (!blob || Core.byteLengthOf(blob) === 0) {
        Core.applyUploadOutcome(item, { kind: 'permanent', message: 'Photo data is missing on this device' });
        await Core.storeUploadResult(db, item, 'failed');
        showFailed(item);
        return;
    }
    console.log(`[DukeCam] uploadItem: ${item.id} (${item.fileName}, ${Core.byteLengthOf(blob)} bytes, attempt ${(item.attempts || 0) + 1})`);

    let lastPersist = Date.now();
    const outcome = await xhrUpload(Core, item, blob, (pct) => {
        updateQueueProgress(item.id, pct);
        const now = Date.now();
        if (now - lastPersist > PROGRESS_PERSIST_MS) {
            lastPersist = now;
            Core.idbUpdate(db, STORE_NAME, item.id, (rec) => {
                if (rec.status !== 'uploading') return false;
                rec.lastProgressAt = now;
            }).catch(() => {});
        }
    });

    const result = Core.applyUploadOutcome(item, outcome);
    try {
        await Core.storeUploadResult(db, item, result);
    } catch (err) {
        console.error('[DukeCam] Could not save upload result:', err);
    }

    if (result === 'done') {
        queueFailStreak = 0;
        console.log(`[DukeCam] Upload success: ${item.fileName} → id=${outcome.data && outcome.data.id}${outcome.data && outcome.data.duplicate ? ' (duplicate)' : ''}`);
        updateQueueItem(item.id, 'done', '✓ Uploaded');
        batchTracker.recordUploaded(item.batchId);
        fadeOutQueueItem(item.id);
        return;
    }

    if (result === 'failed') {
        console.error(`[DukeCam] Upload failed: ${item.fileName}: ${item.errorMessage}`);
        showFailed(item);
        batchTracker.recordFailed(item.batchId);
        showToast(`Upload failed: ${item.fileName} — ${item.errorMessage}`, 'error');
        return;
    }

    // Retryable. Network trouble / server busy pauses the whole queue so the
    // other items don't burn their attempts against the same outage.
    console.warn(`[DukeCam] Upload retry: ${item.fileName}: ${outcome.message}`);
    if (outcome.network || outcome.status === 429 || outcome.status === 503) {
        queueFailStreak++;
        queuePausedUntil = Math.max(queuePausedUntil, Date.now() + Core.backoffDelay(queueFailStreak, outcome.retryAfterMs));
    }
    const secs = Math.max(1, Math.round((item.nextAttemptAt - Date.now()) / 1000));
    updateQueueItem(item.id, 'retrying', `${outcome.message} — retry ${item.attempts}/${Core.MAX_UPLOAD_ATTEMPTS} in ${formatDelay(secs)}`);
}

function formatDelay(secs) {
    return secs >= 90 ? `${Math.round(secs / 60)} min` : `${secs}s`;
}

function showFailed(item) {
    renderQueueItem(item);
    updateQueueItem(item.id, 'error', item.errorMessage || 'Upload failed');
}

// ─── Upload (direct fallback, no IndexedDB) ──────────────────────

async function directUpload(item) {
    let Core;
    try {
        Core = await ensureCore();
    } catch {
        updateQueueItem(item.id, 'error', 'Upload engine failed to load — reload the page');
        return;
    }
    console.log(`[DukeCam] directUpload: ${item.fileName}`);
    item.uploadId = Core.ensureUploadId(item);
    for (;;) {
        updateQueueItem(item.id, 'uploading', 'Uploading...');
        const outcome = await xhrUpload(Core, item, item.blob, (pct) => updateQueueProgress(item.id, pct));
        const result = Core.applyUploadOutcome(item, outcome);
        if (result === 'done') {
            updateQueueItem(item.id, 'done', '✓ Uploaded');
            batchTracker.recordUploaded(item.batchId);
            fadeOutQueueItem(item.id);
            item.blob = null;
            return;
        }
        if (result === 'failed') {
            // No IndexedDB: the photo only lives in this tab. Keep it for a manual retry.
            updateQueueItem(item.id, 'error', item.errorMessage);
            batchTracker.recordFailed(item.batchId);
            showToast(`Upload failed: ${item.fileName} — ${item.errorMessage}`, 'error');
            directItems.set(item.id, item);
            return;
        }
        const wait = Math.max(0, item.nextAttemptAt - Date.now());
        updateQueueItem(item.id, 'retrying', `${outcome.message} — retry ${item.attempts}/${Core.MAX_UPLOAD_ATTEMPTS} in ${formatDelay(Math.round(wait / 1000))}`);
        await sleep(wait);
    }
}
const directItems = new Map(); // failed direct-mode items (no IndexedDB)

// ─── Shared upload logic (XHR, for progress events) ──────────────

/**
 * POST /api/upload. Resolves (never rejects) to an outcome:
 * { kind: 'ok'|'retry'|'permanent', status, data, message, retryAfterMs, network }
 */
function xhrUpload(Core, item, blob, onProgress) {
    return new Promise((resolve) => {
        const xhr = new XMLHttpRequest();
        let settled = false;
        let watchdog = null;
        const finish = (o) => {
            if (settled) return;
            settled = true;
            clearTimeout(watchdog);
            resolve(o);
        };
        const netFail = (message, timedOut) => ({
            kind: 'retry', status: 0, network: true, timedOut: !!timedOut, message, retryAfterMs: 0, data: null,
        });
        // Stall watchdog instead of a fixed total timeout: a 12 MB photo on a
        // weak signal can legitimately take minutes, as long as bytes move.
        const arm = () => {
            clearTimeout(watchdog);
            watchdog = setTimeout(() => {
                finish(netFail('Timed out', true));
                try { xhr.abort(); } catch { /* already done */ }
            }, STALL_TIMEOUT_MS);
        };

        xhr.open('POST', '/api/upload');
        xhr.upload.onprogress = (e) => {
            arm();
            if (e.lengthComputable && onProgress) onProgress(Math.round((e.loaded / e.total) * 100));
        };
        xhr.upload.onload = () => arm(); // body sent; now waiting for the server
        xhr.onload = () => {
            const status = xhr.status;
            const text = xhr.responseText || '';
            const o = {
                kind: Core.classifyStatus(status), status, network: false, message: '', data: null,
                retryAfterMs: Core.parseRetryAfter(xhr.getResponseHeader('Retry-After')),
            };
            if (o.kind === 'ok') {
                try {
                    o.data = JSON.parse(text);
                } catch {
                    // 2xx but not our JSON (captive portal, proxy page): retry; upload_id makes it safe.
                    o.kind = 'retry';
                    o.message = 'Unexpected server response';
                }
            } else {
                o.message = Core.errorMessageFromBody(text, status);
            }
            console.log(`[DukeCam] XHR response: ${status} ${text.substring(0, 200)}`);
            finish(o);
        };
        xhr.onerror = () => finish(netFail('Network error'));
        xhr.onabort = () => finish(netFail('Upload interrupted'));
        xhr.ontimeout = () => finish(netFail('Timed out', true));

        arm();
        try {
            xhr.send(Core.buildUploadForm(item, blob));
        } catch (err) {
            finish(netFail(err && err.message ? err.message : 'Upload could not start'));
        }
    });
}

function sleep(ms) {
    return new Promise(r => setTimeout(r, ms));
}

// ─── Resume on page load ─────────────────────────────────────────

async function resumePendingUploads() {
    if (!dbAvailable) return;
    let Core;
    try {
        Core = await ensureCore();
    } catch (err) {
        console.error('[DukeCam] resumePendingUploads: sync core unavailable', err);
        return;
    }
    try {
        const removed = await Core.cleanupUploadStore(db);
        if (removed) console.log(`[DukeCam] Removed ${removed} finished/orphaned queue record(s)`);

        const items = await Core.listUploadItems(db, ['queued', 'pending', 'uploading', 'failed']);
        items.sort((a, b) => (a.addedAt || 0) - (b.addedAt || 0));
        let hasPending = false;
        let previews = 0;
        for (const item of items) {
            // Thumbnails cost a full read of the photo; cap them on big queues.
            let previewSrc = null;
            if (previews < 24) {
                const bytes = await Core.loadUploadBlob(db, item);
                if (bytes) { previewSrc = Core.toBlob(bytes, item.mimeType); previews++; }
            }
            renderQueueItem(item, previewSrc);
            if (item.status === 'failed') {
                updateQueueItem(item.id, 'error', item.errorMessage || 'Failed — tap Retry');
            } else if (item.status === 'uploading') {
                updateQueueItem(item.id, 'uploading', 'Uploading...');
                hasPending = true;
            } else {
                const wait = Math.round(((item.nextAttemptAt || 0) - Date.now()) / 1000);
                updateQueueItem(item.id, '', wait > 0 ? `Waiting — retry in ${formatDelay(wait)}` : 'Queued...');
                hasPending = true;
            }
        }
        if (hasPending) {
            showToast('Resuming uploads...', '');
            processQueue();
        }
    } catch (err) {
        console.error('[DukeCam] resumePendingUploads error:', err);
    }
}

// Items that failed only because of repeated transient errors get another go
// when the connection comes back. Permanently rejected ones stay failed.
async function reviveTransientFailures() {
    if (!dbAvailable) return;
    try {
        const Core = await ensureCore();
        for (const it of await Core.listUploadItems(db, ['failed'])) {
            if (it.permanent) continue;
            await Core.idbUpdate(db, STORE_NAME, it.id, (rec) => {
                if (rec.status !== 'failed' || rec.permanent) return false;
                rec.status = 'queued';
                rec.attempts = 0;
                rec.nextAttemptAt = 0;
                rec.errorMessage = null;
            });
            updateQueueItem(it.id, '', 'Queued...');
        }
    } catch (err) {
        console.warn('[DukeCam] reviveTransientFailures:', err);
    }
}

// ─── Online/Offline detection ────────────────────────────────────

window.addEventListener('online', () => {
    console.log('[DukeCam] Back online');
    showToast('Back online — resuming uploads', 'success');
    queuePausedUntil = 0;
    queueFailStreak = 0;
    reviveTransientFailures().then(processQueue);
});

window.addEventListener('offline', () => {
    console.log('[DukeCam] Went offline');
    showToast('Offline — photos will upload when connected', 'error');
});

// Timers can be frozen while a phone tab is in the background.
document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') processQueue();
});

// The service worker's 'photo-upload-sync' wakes open pages; the Web Lock
// makes sure only one of them actually runs the queue.
if ('serviceWorker' in navigator) {
    navigator.serviceWorker.addEventListener('message', (event) => {
        if (event.data && event.data.type === 'dukecam-process-queue') {
            console.log('[DukeCam] Woken by service worker sync');
            processQueue();
        }
    });
}

// ─── Camera return detection ─────────────────────────────────────
// Some Android browsers don't fire onchange after camera capture.
// We detect the return via visibilitychange and check for new files.

let cameraInputPending = null;

function watchCameraInput(inputEl) {
    cameraInputPending = inputEl;
    console.log('[DukeCam] Watching for camera return on:', inputEl.id);
}

document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible' && cameraInputPending) {
        console.log('[DukeCam] Page became visible, checking camera input');
        // Small delay — browser needs time to populate the input
        setTimeout(() => {
            const input = cameraInputPending;
            if (input && input.files && input.files.length > 0) {
                console.log(`[DukeCam] visibilitychange: found ${input.files.length} files in ${input.id}`);
                // Only fire if handleFiles exists (set by project page)
                if (typeof handleFiles === 'function') {
                    handleFiles(input.files);
                }
            } else {
                console.log('[DukeCam] visibilitychange: no files found in camera input');
            }
            cameraInputPending = null;
        }, 500);
    }
});

// ─── UI Helpers ──────────────────────────────────────────────────

function ensureQueueStyles() {
    if (document.getElementById('dukecam-queue-style')) return;
    const style = document.createElement('style');
    style.id = 'dukecam-queue-style';
    style.textContent = `
        .queue-item { display:flex; align-items:center; gap:10px; padding:8px; border:1px solid #e5e7eb; border-radius:10px; background:#fff; }
        .queue-item img { width:48px; height:48px; object-fit:cover; border-radius:6px; background:#e5e7eb; flex-shrink:0; }
        .queue-item .info { flex:1; min-width:0; }
        .queue-item .name { font-size:13px; font-weight:600; color:#023645; overflow:hidden; text-overflow:ellipsis; white-space:nowrap; }
        .queue-item .status { font-size:12px; color:#6b7280; overflow-wrap:anywhere; }
        .queue-item .progress-bar { height:4px; background:#e5e7eb; border-radius:2px; margin-top:4px; overflow:hidden; }
        .queue-item .fill { height:100%; background:#006778; transition:width .3s; }
        .queue-item .actions { display:flex; gap:6px; flex-shrink:0; }
        .queue-item .actions button { display:none; padding:6px 10px; border-radius:8px; font-size:12px; font-weight:600; }
        .queue-item .retry-btn { background:#006778; color:#fff; }
        .queue-item .discard-btn { background:#f3f4f6; color:#4b5563; }
        .queue-item.error { border-color:#fca5a5; background:#fef2f2; }
        .queue-item.error .status { color:#b91c1c; }
        .queue-item.error .progress-bar { display:none; }
        .queue-item.done .status { color:#15803d; }
    `;
    document.head.appendChild(style);
}

/**
 * Render a queue row (idempotent). `preview` is an optional File/Blob for the
 * thumbnail; the row works without one.
 */
function renderQueueItem(item, preview) {
    const container = document.getElementById('upload-queue');
    if (!container) return;

    // Show the queue section
    container.style.display = 'block';

    // Don't duplicate
    if (document.getElementById(`queue-${item.id}`)) return;
    ensureQueueStyles();

    const div = document.createElement('div');
    div.id = `queue-${item.id}`;
    div.className = 'queue-item';
    div.innerHTML = `
        <img alt="" />
        <div class="info">
            <div class="name"></div>
            <div class="status">Queued...</div>
            <div class="progress-bar"><div class="fill" style="width: 0%"></div></div>
        </div>
        <div class="actions">
            <button type="button" class="retry-btn">Retry</button>
            <button type="button" class="discard-btn">Discard</button>
        </div>
    `;
    div.querySelector('.name').textContent = item.fileName || 'Photo';
    div.querySelector('.retry-btn').addEventListener('click', () => retryItem(item.id));
    div.querySelector('.discard-btn').addEventListener('click', () => discardItem(item.id));

    if (preview) {
        try {
            const url = URL.createObjectURL(preview);
            previewUrls.set(item.id, url);
            div.querySelector('img').src = url;
        } catch (e) {
            console.warn('[DukeCam] Could not create preview:', e);
        }
    }

    // Keep the batch banner on top.
    const banner = document.getElementById('batch-progress-banner');
    if (banner && banner.parentElement === container) banner.after(div);
    else container.prepend(div);
}

function updateQueueItem(id, status, text) {
    const el = document.getElementById(`queue-${id}`);
    if (!el) return;

    el.className = 'queue-item ' + (status === 'done' ? 'done' : status === 'error' ? 'error' : '');
    const statusEl = el.querySelector('.status');
    if (statusEl) statusEl.textContent = text;

    // Retry / Discard only for failed items
    el.querySelectorAll('.actions button').forEach((b) => {
        b.style.display = (status === 'error') ? 'inline-block' : 'none';
    });
}

function updateQueueProgress(id, pct) {
    const el = document.getElementById(`queue-${id}`);
    if (!el) return;

    const fill = el.querySelector('.fill');
    if (fill) fill.style.width = pct + '%';

    const statusEl = el.querySelector('.status');
    if (statusEl) statusEl.textContent = `Uploading ${pct}%`;
}

function removeQueueItem(id) {
    const el = document.getElementById(`queue-${id}`);
    if (el) el.remove();
    const url = previewUrls.get(id);
    if (url) {
        URL.revokeObjectURL(url);
        previewUrls.delete(id);
    }
}

function fadeOutQueueItem(id) {
    setTimeout(() => {
        const el = document.getElementById(`queue-${id}`);
        if (el) {
            el.style.transition = 'opacity 0.5s, max-height 0.5s';
            el.style.opacity = '0';
            el.style.maxHeight = '0';
            el.style.overflow = 'hidden';
            setTimeout(() => removeQueueItem(id), 600);
        }
    }, 3000);
}

async function retryItem(id) {
    const direct = directItems.get(id);
    if (direct) {
        directItems.delete(id);
        direct.attempts = 0;
        direct.permanent = false;
        directUpload(direct);
        return;
    }
    if (!dbAvailable) return;
    try {
        const Core = await ensureCore();
        const rec = await Core.idbUpdate(db, STORE_NAME, id, (r) => {
            r.status = 'queued';
            r.attempts = 0;
            r.retries = 0;
            r.nextAttemptAt = 0;
            r.permanent = false;
            r.errorMessage = null;
        });
        if (rec) {
            updateQueueItem(id, '', 'Retrying...');
            queuePausedUntil = 0;
            processQueue();
        } else {
            removeQueueItem(id);
        }
    } catch (err) {
        console.error('[DukeCam] retryItem error:', err);
    }
}

async function discardItem(id) {
    if (!confirm('Discard this photo? It has not been uploaded and will be removed from this device.')) return;
    directItems.delete(id);
    if (dbAvailable) {
        try {
            const Core = await ensureCore();
            await Core.deleteUploadItem(db, id);
        } catch (err) {
            console.error('[DukeCam] discardItem error:', err);
            showToast('Could not discard: ' + err.message, 'error');
            return;
        }
    }
    removeQueueItem(id);
}

function showToast(message, type) {
    console.log(`[DukeCam] Toast: ${message} (${type})`);
    // Prefer the styled global toast from base.html.
    if (typeof window.dukecamToast === 'function') {
        window.dukecamToast(message, type);
        return;
    }
    let container = document.getElementById('toast-container');
    if (!container) {
        container = document.createElement('div');
        container.id = 'toast-container';
        container.className = 'toast-container';
        document.body.appendChild(container);
    }

    const toast = document.createElement('div');
    toast.className = 'toast ' + (type || '');
    toast.textContent = message;
    container.appendChild(toast);

    // Animate in
    requestAnimationFrame(() => toast.classList.add('show'));

    setTimeout(() => {
        toast.classList.remove('show');
        setTimeout(() => toast.remove(), 300);
    }, 3500);
}

// ─── Initialize ──────────────────────────────────────────────────

console.log('[DukeCam] Upload engine v3 loading');
openDB().then(() => {
    console.log(`[DukeCam] DB ready (available=${dbAvailable})`);
    resumePendingUploads();
}).catch((err) => {
    console.warn('[DukeCam] DB init failed, direct upload mode:', err);
});
