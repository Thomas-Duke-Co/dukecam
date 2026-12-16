/**
 * DukeCam Inspection Sync Engine
 *
 * Background sync processor for offline-queued inspection data.
 * Builds on inspection-offline.js (IndexedDB storage layer) and syncs
 * to the server via POST /api/inspections/sync (batch) and individual
 * HTMX endpoints for live inspection status updates.
 *
 * Features:
 * - Online/offline detection with periodic heartbeat
 * - Background sync with exponential backoff retry
 * - Conflict handling via server idempotency keys
 * - Sync panel UI updates
 * - HTMX request interception when offline
 */

// ─── State ───────────────────────────────────────────────────────

let _syncIsOnline = navigator.onLine;
let _syncProcessing = false;
let _syncWakeTimer = null;
let _syncForceNext = false;
const _SYNC_LOCK = 'dukecam-inspection-sync';
const _SYNC_CORE_SRC = '/static/js/sync_core.js?v=1';
const _SYNC_HEARTBEAT_INTERVAL = 30000; // 30s

// sync_core.js is normally loaded by a <script> tag before this file.
let _syncCorePromise = null;
function ensureSyncCore() {
    if (self.DukeCamSync) return Promise.resolve(self.DukeCamSync);
    if (_syncCorePromise) return _syncCorePromise;
    _syncCorePromise = new Promise((resolve, reject) => {
        const s = document.createElement('script');
        s.src = _SYNC_CORE_SRC;
        s.onload = () => (self.DukeCamSync ? resolve(self.DukeCamSync) : reject(new Error('sync core missing')));
        s.onerror = () => { _syncCorePromise = null; reject(new Error('could not load sync core')); };
        document.head.appendChild(s);
    });
    return _syncCorePromise;
}

// ─── Connectivity Detection ──────────────────────────────────────

/**
 * Periodic heartbeat to detect real connectivity (navigator.onLine
 * can be stale — it only detects NIC status, not actual server reach).
 */
let _heartbeatTimer = null;

function startHeartbeat() {
    if (_heartbeatTimer) return;
    _heartbeatTimer = setInterval(checkConnectivity, _SYNC_HEARTBEAT_INTERVAL);
}

async function checkConnectivity() {
    if (!navigator.onLine) {
        if (_syncIsOnline) setSyncOnline(false);
        return;
    }
    try {
        const resp = await fetch('/api/health', {
            method: 'HEAD',
            cache: 'no-store',
            signal: AbortSignal.timeout ? AbortSignal.timeout(5000) : undefined,
        });
        if (resp.ok) {
            if (!_syncIsOnline) {
                // Transitioning from offline → online (setSyncOnline triggers sync)
                setSyncOnline(true);
            } else {
                // Already online — periodic retry for any pending work that may have
                // failed due to server errors (not connectivity issues)
                retryPendingIfNeeded();
            }
        }
    } catch {
        if (_syncIsOnline) {
            setSyncOnline(false);
        }
    }
}

/**
 * Periodic retry: if we're online and there's pending work in the queue,
 * trigger a sync cycle. This catches items that failed due to transient
 * server errors (500s, timeouts) rather than connectivity loss.
 */
async function retryPendingIfNeeded() {
    if (_syncProcessing) return; // Already syncing
    if (typeof getSyncQueueStatus !== 'function') return;

    try {
        const status = await getSyncQueueStatus();
        if (status.hasWork) {
            console.log('[InspSync] Periodic retry: found pending work while online');
            triggerSync();
        }
    } catch (err) {
        // Silently ignore — next heartbeat will try again
    }
}

function setSyncOnline(online) {
    const wasOffline = !_syncIsOnline;
    _syncIsOnline = online;

    // Update the inspection conduct page's inline status elements
    updateInspectionSyncUI(online);

    if (online && wasOffline) {
        console.log('[InspSync] Connectivity restored — starting sync');
        triggerSync({ force: true });
    }
}

window.addEventListener('online', () => {
    console.log('[InspSync] Browser: online');
    setSyncOnline(true);
});

window.addEventListener('offline', () => {
    console.log('[InspSync] Browser: offline');
    setSyncOnline(false);
});

// Also listen for dukecam custom events from base.html
window.addEventListener('dukecam:online', () => setSyncOnline(true));
window.addEventListener('dukecam:offline', () => setSyncOnline(false));

// ─── Sync Panel UI ───────────────────────────────────────────────

function updateInspectionSyncUI(online) {
    const statusBar = document.getElementById('sync-status-bar');
    const statusDot = document.getElementById('sync-status-dot');
    const statusText = document.getElementById('sync-status-text');
    const headerDot = document.getElementById('header-online-dot');
    const headerBadge = document.getElementById('header-sync-badge');
    const syncPanel = document.getElementById('inspection-sync-panel');

    if (online) {
        if (statusBar) {
            statusBar.className = 'flex items-center gap-2 px-3 py-2 rounded-lg text-xs font-medium transition-all duration-300 bg-green-50 text-green-700 border border-green-200';
        }
        if (statusDot) statusDot.className = 'w-2 h-2 rounded-full bg-green-500 flex-shrink-0';
        if (statusText) statusText.textContent = 'Online';
        if (headerDot) {
            headerDot.className = 'inline-block w-1.5 h-1.5 rounded-full bg-green-500 flex-shrink-0';
            headerDot.title = 'Online';
        }
    } else {
        if (statusBar) {
            statusBar.className = 'flex items-center gap-2 px-3 py-2 rounded-lg text-xs font-medium transition-all duration-300 bg-red-50 text-red-700 border border-red-200';
        }
        if (statusDot) statusDot.className = 'w-2 h-2 rounded-full bg-red-500 animate-pulse flex-shrink-0';
        if (statusText) statusText.textContent = 'Offline — changes saved locally';
        if (headerDot) {
            headerDot.className = 'inline-block w-1.5 h-1.5 rounded-full bg-red-500 animate-pulse flex-shrink-0';
            headerDot.title = 'Offline';
        }
        // Show sync panel when offline
        if (syncPanel) syncPanel.classList.remove('hidden');
    }

    // Update pending count badge
    updateSyncBadges();
}

async function updateSyncBadges() {
    if (typeof getSyncQueueStatus !== 'function') return;

    try {
        const status = await getSyncQueueStatus();
        const total = status.pendingDrafts + status.pendingPhotos + status.errorDrafts + status.errorPhotos;

        // Header badge
        const headerBadge = document.getElementById('header-sync-badge');
        if (headerBadge) {
            if (total > 0) {
                headerBadge.textContent = total;
                headerBadge.classList.remove('hidden');
                if (status.errorDrafts + status.errorPhotos > 0) {
                    headerBadge.className = 'hidden text-[10px] font-bold text-red-600 bg-red-50 rounded-full px-1.5 py-0 leading-4';
                    headerBadge.classList.remove('hidden');
                } else {
                    headerBadge.className = 'hidden text-[10px] font-bold text-amber-600 bg-amber-50 rounded-full px-1.5 py-0 leading-4';
                    headerBadge.classList.remove('hidden');
                }
            } else {
                headerBadge.classList.add('hidden');
            }
        }

        // Sync panel pending count
        const pendingCount = document.getElementById('sync-pending-count');
        if (pendingCount) {
            if (total > 0) {
                pendingCount.textContent = total + ' pending';
                pendingCount.classList.remove('hidden');
            } else {
                pendingCount.classList.add('hidden');
            }
        }

        // Show/hide sync panel (show if anything pending or has errors)
        const syncPanel = document.getElementById('inspection-sync-panel');
        if (syncPanel) {
            if (total > 0 || !_syncIsOnline) {
                syncPanel.classList.remove('hidden');
            } else {
                syncPanel.classList.add('hidden');
            }
        }

        // Toggle button and retry all button
        const toggleBtn = document.getElementById('sync-toggle-btn');
        if (toggleBtn) {
            if (total > 0) toggleBtn.classList.remove('hidden');
            else toggleBtn.classList.add('hidden');
        }

        const retryBtn = document.getElementById('sync-retry-all-btn');
        if (retryBtn) {
            if (status.errorDrafts + status.errorPhotos > 0) retryBtn.classList.remove('hidden');
            else retryBtn.classList.add('hidden');
        }

        // Sync items list
        await updateSyncItemsList(status);

        // Update base template's pending count
        if (typeof window.dukecamUpdatePendingCount === 'function') {
            window.dukecamUpdatePendingCount();
        }
    } catch (err) {
        console.error('[InspSync] updateSyncBadges error:', err);
    }
}

let _syncThumbUrls = [];

async function updateSyncItemsList(status) {
    const list = document.getElementById('sync-items-list');
    if (!list) return;
    bindSyncItemActions(list);

    const total = status.pendingDrafts + status.pendingPhotos + status.errorDrafts + status.errorPhotos;

    _syncThumbUrls.forEach((u) => URL.revokeObjectURL(u));
    _syncThumbUrls = [];

    if (total === 0 && !status.uploadingPhotos) {
        list.innerHTML = '<div id="sync-empty-state" class="px-3 py-4 text-center text-xs text-gray-400">All synced — nothing pending</div>';
        return;
    }

    let html = '';
    if (status.pendingDrafts > 0) {
        html += syncItemHTML('inspection', status.pendingDrafts + ' checklist update' + (status.pendingDrafts !== 1 ? 's' : '') + ' waiting', 'pending');
    }
    if (status.pendingPhotos > 0) {
        html += syncItemHTML('photo', status.pendingPhotos + ' photo' + (status.pendingPhotos !== 1 ? 's' : '') + ' queued', 'pending');
    }
    if (status.uploadingPhotos > 0) {
        html += syncItemHTML('upload', status.uploadingPhotos + ' uploading...', 'syncing');
    }

    // Failed items, one row each, with the server's message and Retry / Discard.
    if (status.errorDrafts + status.errorPhotos > 0 && typeof idbGetAll === 'function') {
        const drafts = (await idbGetAll(DRAFT_STORE)).filter((d) => d.syncStatus === 'error');
        const photos = (await idbGetAll(PHOTO_QUEUE_STORE)).filter((p) => p.syncStatus === 'error');
        for (const d of drafts) {
            html += failedRowHTML('draft', d.localId, null,
                'Checklist changes' + (d.propertyName && d.propertyName !== 'Unknown (offline)' ? ' · ' + d.propertyName : ''),
                d.syncError || d.lastSyncError || 'Sync failed');
        }
        for (const p of photos) {
            const url = typeof createPhotoThumbnail === 'function' ? createPhotoThumbnail(p) : null;
            if (url) _syncThumbUrls.push(url);
            html += failedRowHTML('photo', p.id, url, p.fileName || 'Photo', p.errorMessage || 'Upload failed');
        }
    }

    list.innerHTML = html;
}

function failedRowHTML(kind, id, thumbUrl, title, message) {
    const thumb = thumbUrl
        ? `<img src="${thumbUrl}" alt="" class="w-9 h-9 rounded object-cover flex-shrink-0" />`
        : '<span class="w-9 h-9 rounded bg-red-50 flex items-center justify-center flex-shrink-0 text-red-500">!</span>';
    const safeId = escapeHtmlForSync(String(id));
    return `<div class="px-3 py-2 flex items-center gap-2 text-xs">
        ${thumb}
        <div class="flex-1 min-w-0">
            <div class="font-medium text-gray-700 truncate">${escapeHtmlForSync(title)}</div>
            <div class="text-red-600 break-words">${escapeHtmlForSync(message)}</div>
        </div>
        <button type="button" data-sync-action="retry" data-sync-kind="${kind}" data-sync-id="${safeId}" class="px-2 py-1 rounded bg-duke-teal text-white font-semibold flex-shrink-0">Retry</button>
        <button type="button" data-sync-action="discard" data-sync-kind="${kind}" data-sync-id="${safeId}" class="px-2 py-1 rounded bg-gray-100 text-gray-600 font-semibold flex-shrink-0">Discard</button>
    </div>`;
}

function bindSyncItemActions(list) {
    if (list.dataset.syncActionsBound) return;
    list.dataset.syncActionsBound = '1';
    list.addEventListener('click', (e) => {
        const btn = e.target.closest('[data-sync-action]');
        if (!btn) return;
        const { syncAction, syncKind, syncId } = btn.dataset;
        if (syncAction === 'retry') {
            if (syncKind === 'photo') retrySyncPhoto(syncId);
            else retrySyncDraft(syncId);
        } else if (syncAction === 'discard') {
            if (syncKind === 'photo') discardSyncPhoto(syncId);
            else discardSyncDraft(syncId);
        }
    });
}

async function retrySyncPhoto(id) {
    if (typeof retryPhoto === 'function') await retryPhoto(id);
    await updateSyncBadges();
    triggerSync({ force: true });
}

async function discardSyncPhoto(id) {
    if (!confirm('Discard this photo? It has not been uploaded and will be removed from this device.')) return;
    if (typeof deleteQueuedPhoto === 'function') await deleteQueuedPhoto(id);
    const el = document.getElementById(`queued-photo-${id}`);
    if (el) el.remove();
    await updateSyncBadges();
}

async function retrySyncDraft(localId) {
    if (typeof idbUpdateRecord !== 'function') return;
    await idbUpdateRecord(DRAFT_STORE, localId, (d) => {
        d.syncStatus = 'pending';
        d.syncError = null;
        d.syncAttempts = 0;
        d.nextAttemptAt = 0;
    });
    await updateSyncBadges();
    triggerSync({ force: true });
}

async function discardSyncDraft(localId) {
    if (!confirm('Discard these unsynced checklist changes? They will be removed from this device.')) return;
    if (typeof deleteInspectionDraft === 'function') await deleteInspectionDraft(localId);
    if (window._currentDraftLocalId === localId) window._currentDraftLocalId = null;
    await updateSyncBadges();
}

function syncItemHTML(icon, text, status) {
    const icons = {
        inspection: '<svg class="w-3.5 h-3.5" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M9 5H7a2 2 0 00-2 2v12a2 2 0 002 2h10a2 2 0 002-2V7a2 2 0 00-2-2h-2M9 5a2 2 0 002 2h2a2 2 0 002-2M9 5a2 2 0 012-2h2a2 2 0 012 2"/></svg>',
        photo: '<svg class="w-3.5 h-3.5" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M4 16l4.586-4.586a2 2 0 012.828 0L16 16m-2-2l1.586-1.586a2 2 0 012.828 0L20 14m-6-6h.01M6 20h12a2 2 0 002-2V6a2 2 0 00-2-2H6a2 2 0 00-2 2v12a2 2 0 002 2z"/></svg>',
        upload: '<svg class="w-3.5 h-3.5 animate-spin" fill="none" viewBox="0 0 24 24"><circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle><path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8v4a4 4 0 00-4 4H4z"></path></svg>',
        error: '<svg class="w-3.5 h-3.5" fill="none" stroke="currentColor" viewBox="0 0 24 24"><path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M12 9v2m0 4h.01m-6.938 4h13.856c1.54 0 2.502-1.667 1.732-2.5L13.732 4c-.77-.833-1.964-.833-2.732 0L4.082 16.5c-.77.833.192 2.5 1.732 2.5z"/></svg>',
    };
    const colors = {
        pending: 'text-amber-600',
        syncing: 'text-duke-teal',
        error: 'text-red-600',
    };
    return `<div class="px-3 py-2 flex items-center gap-2 text-xs ${colors[status] || 'text-gray-500'}">
        ${icons[icon] || icons.inspection}
        <span>${text}</span>
    </div>`;
}

// Toggle sync details panel
function toggleSyncDetails() {
    const details = document.getElementById('sync-details');
    const chevron = document.getElementById('sync-chevron');
    if (details) {
        details.classList.toggle('hidden');
        if (chevron) {
            chevron.style.transform = details.classList.contains('hidden') ? '' : 'rotate(180deg)';
        }
    }
}

// Retry all failed sync items (including permanently rejected ones: the user asked)
async function retrySyncAll() {
    if (typeof idbGetAll !== 'function') return;

    try {
        const drafts = await idbGetAll(DRAFT_STORE);
        for (const draft of drafts) {
            if (draft.syncStatus === 'error') {
                await idbUpdateRecord(DRAFT_STORE, draft.localId, (d) => {
                    d.syncStatus = 'pending';
                    d.syncError = null;
                    d.syncAttempts = 0;
                    d.nextAttemptAt = 0;
                });
            }
        }

        const photos = await idbGetAll(PHOTO_QUEUE_STORE);
        for (const photo of photos) {
            if (photo.syncStatus === 'error') await retryPhoto(photo.id);
        }

        showSyncNotification('Retrying failed items...', 'success');
        await updateSyncBadges();
        triggerSync({ force: true });
    } catch (err) {
        console.error('[InspSync] retrySyncAll error:', err);
    }
}

// ─── Background Sync Processor ───────────────────────────────────
// The actual engine lives in sync_core.js (shared with the service worker):
//   - drafts created offline → POST /api/inspections/sync, one draft per request,
//     photos split to stay under ~30 MB of base64, deduped by client_photo_id;
//   - offline edits to an inspection that exists on the server → replayed
//     against /api/inspections/:id/... (never /sync, serverId never replaced);
//   - photos → POST /api/inspections/:id/photos with upload_id.
// Retries back off exponentially (Retry-After honoured, 5 min cap); other 4xx
// are permanent and shown with Retry / Discard. One tab (or the SW) at a time.

/**
 * Main entry point — triggers a sync cycle.
 * Safe to call multiple times. opts.force skips the post-error pause
 * (used when connectivity returns or the user taps Retry).
 */
function triggerSync(opts) {
    if (opts && opts.force) _syncForceNext = true;
    if (!_syncIsOnline) {
        console.log('[InspSync] Offline — skipping sync');
        return;
    }
    if (_syncProcessing) {
        console.log('[InspSync] Sync already in progress');
        return;
    }
    if (typeof inspectionDBReady === 'undefined' || !inspectionDBReady) {
        console.warn('[InspSync] Storage layer not ready (inspection-offline.js missing?)');
        return;
    }
    _syncProcessing = true;
    if (_syncWakeTimer) { clearTimeout(_syncWakeTimer); _syncWakeTimer = null; }
    const force = _syncForceNext;
    _syncForceNext = false;

    ensureSyncCore()
        .then((Core) => Core.withLock(_SYNC_LOCK, {}, () => processSyncQueue(Core, force)))
        .catch((err) => console.error('[InspSync] Sync cycle failed:', err))
        .finally(() => {
            _syncProcessing = false;
            if (_syncForceNext) triggerSync();
        });
}

const _syncHooks = {
    onPhotoUploading() {
        updateSyncBadges();
    },
    onPhotoSynced(photo, data) {
        console.log(`[InspSync] Photo ${photo.id} synced${data && data.id ? ' → server ID ' + data.id : ''}`);
        // Replace the queued thumbnail with the real one
        const queuedEl = document.getElementById(`queued-photo-${photo.id}`);
        if (!queuedEl) return;
        const thumbUrl = (data && data.thumb_url) || (data && data.id ? `/api/inspections/photos/${data.id}/thumb` : null);
        if (thumbUrl) {
            queuedEl.className = 'flex-shrink-0 rounded-lg overflow-hidden border border-gray-200';
            queuedEl.innerHTML = `<img src="${escapeHtmlForSync(thumbUrl)}" alt="Photo" loading="lazy" class="w-16 h-16 object-cover" />`;
            if (data.id && typeof openLightbox === 'function') {
                queuedEl.onclick = function() { openLightbox(data.id); };
                queuedEl.style.cursor = 'pointer';
            }
        } else {
            queuedEl.className = 'flex-shrink-0 rounded-lg overflow-hidden border border-gray-200 relative';
            const overlay = queuedEl.querySelector('.absolute');
            if (overlay) overlay.remove();
        }
    },
    onPhotoFailed(photo) {
        markQueuedThumbFailed(photo);
        showSyncNotification(`Photo not uploaded: ${photo.errorMessage || 'upload failed'}`, 'error');
    },
    onDraftError(draft, message) {
        showSyncNotification(`Checklist changes not synced: ${message}`, 'error');
    },
};

/** Keep a failed photo visible on the item, with its error and a discard button. */
function markQueuedThumbFailed(photo) {
    const el = document.getElementById(`queued-photo-${photo.id}`);
    if (!el) return;
    el.className = 'flex-shrink-0 rounded-lg overflow-hidden border-2 border-red-400 relative';
    el.title = photo.errorMessage || 'Upload failed';
    const overlay = el.querySelector('.absolute');
    if (overlay) overlay.remove();
    const img = el.querySelector('img');
    if (img) img.classList.remove('opacity-75');
    const btn = document.createElement('button');
    btn.type = 'button';
    btn.className = 'absolute top-0 right-0 w-5 h-5 bg-red-600 text-white text-[11px] leading-5 text-center rounded-bl';
    btn.title = 'Discard failed photo';
    btn.textContent = '×';
    btn.addEventListener('click', (e) => {
        e.stopPropagation();
        discardSyncPhoto(photo.id);
    });
    el.appendChild(btn);
}

async function processSyncQueue(Core, force) {
    console.log('[InspSync] Processing sync queue...');
    const result = await Core.runInspectionSync(inspectionDB, _syncHooks, { force });
    await updateSyncBadges();

    if (result.offline) {
        setSyncOnline(false);
        setTimeout(checkConnectivity, 5000);
    }
    scheduleNextSync(result);

    if (!result.hasPending && !result.paused) {
        console.log('[InspSync] Sync queue empty');
        const status = await getSyncQueueStatus();
        if (!status.hasErrors && result.didWork) {
            showSyncNotification('All changes synced ✓', 'success');
        }
    } else {
        console.log(`[InspSync] Work remaining — next attempt in ${Math.round(((result.nextWakeAt || Date.now()) - Date.now()) / 1000)}s`);
    }
}

/** Wake up when the earliest backoff expires (no fixed 1-second retry loop). */
function scheduleNextSync(result) {
    if (_syncWakeTimer) { clearTimeout(_syncWakeTimer); _syncWakeTimer = null; }
    if (!result || !result.hasPending) return;
    const delay = Math.min(5 * 60 * 1000 + 1000, Math.max(1000, (result.nextWakeAt || 0) - Date.now()));
    _syncWakeTimer = setTimeout(() => { _syncWakeTimer = null; triggerSync(); }, delay);
}

// ─── HTMX Offline Interceptor ────────────────────────────────────
// When offline, intercept HTMX POST requests for inspection mutations
// and queue them in IndexedDB for later sync.

document.addEventListener('htmx:beforeRequest', function(evt) {
    if (_syncIsOnline) return; // Let HTMX proceed normally when online

    const el = evt.detail.elt;
    const path = evt.detail.pathInfo?.requestPath || evt.detail.requestConfig?.path || '';
    const method = (evt.detail.requestConfig?.verb || 'GET').toUpperCase();

    if (method !== 'POST') return;

    // Match item status updates: /api/inspections/{id}/item/{itemId}/status
    const statusMatch = path.match(/\/api\/inspections\/(\d+)\/item\/(\d+)\/status/);
    if (statusMatch) {
        evt.preventDefault();
        handleOfflineStatusUpdate(parseInt(statusMatch[1]), parseInt(statusMatch[2]), false, el);
        return;
    }

    // Match adhoc item status: /api/inspections/{id}/adhoc/{adhocId}/status
    const adhocStatusMatch = path.match(/\/api\/inspections\/(\d+)\/adhoc\/(\d+)\/status/);
    if (adhocStatusMatch) {
        evt.preventDefault();
        handleOfflineStatusUpdate(parseInt(adhocStatusMatch[1]), parseInt(adhocStatusMatch[2]), true, el);
        return;
    }

    // Match adhoc item creation: /api/inspections/{id}/adhoc
    const adhocMatch = path.match(/\/api\/inspections\/(\d+)\/adhoc$/);
    if (adhocMatch) {
        evt.preventDefault();
        handleOfflineAdhocCreate(parseInt(adhocMatch[1]), el);
        return;
    }

    // Match inspection complete: /api/inspections/{id}/complete
    const completeMatch = path.match(/\/api\/inspections\/(\d+)\/complete/);
    if (completeMatch) {
        evt.preventDefault();
        showSyncNotification('Cannot complete inspection while offline', 'error');
        return;
    }
});

// ─── Fetch-Failure Fallback ─────────────────────────────────────
// When navigator.onLine is true but the fetch actually fails (flaky
// mobile networks, server unreachable), catch the error and queue
// the submission to IndexedDB so no data is lost.

document.addEventListener('htmx:sendError', function(evt) {
    console.warn('[InspSync] HTMX sendError — network failure, routing to offline queue');
    // Tell the global error handler in base.html not to toast this one too.
    if (handleFetchFailureFallback(evt)) evt.detail.dukecamHandled = true;
});

document.addEventListener('htmx:responseError', function(evt) {
    const status = evt.detail.xhr?.status || 0;
    // Only intercept network-level failures (0) and server errors (5xx)
    // Don't intercept 4xx — those are client errors that should surface normally
    if (status === 0 || status >= 500) {
        console.warn('[InspSync] HTMX responseError (status=' + status + ') — routing to offline queue');
        if (handleFetchFailureFallback(evt)) evt.detail.dukecamHandled = true;
    }
});

/** Returns true when the failed request was routed to the offline queue. */
function handleFetchFailureFallback(evt) {
    const el = evt.detail.elt;
    const path = evt.detail.pathInfo?.requestPath || evt.detail.requestConfig?.path || '';
    const method = (evt.detail.requestConfig?.verb || 'GET').toUpperCase();
    const status = evt.detail.xhr?.status || 0;

    if (method !== 'POST') return false;

    const statusMatch = path.match(/\/api\/inspections\/(\d+)\/item\/(\d+)\/status/);
    const adhocStatusMatch = path.match(/\/api\/inspections\/(\d+)\/adhoc\/(\d+)\/status/);
    const adhocMatch = path.match(/\/api\/inspections\/(\d+)\/adhoc$/);
    const completeMatch = path.match(/\/api\/inspections\/(\d+)\/complete/);
    if (!statusMatch && !adhocStatusMatch && !adhocMatch && !completeMatch) return false;

    // Network-level failure: mark connectivity as degraded so subsequent
    // requests go offline immediately. (A 5xx means the server is reachable.)
    if (status === 0 && _syncIsOnline) {
        setSyncOnline(false);
        // Schedule a connectivity check to recover once server is reachable
        setTimeout(checkConnectivity, 5000);
    }

    // Route to the same offline handlers used by the beforeRequest interceptor
    if (statusMatch) {
        handleOfflineStatusUpdate(parseInt(statusMatch[1]), parseInt(statusMatch[2]), false, el);
    } else if (adhocStatusMatch) {
        handleOfflineStatusUpdate(parseInt(adhocStatusMatch[1]), parseInt(adhocStatusMatch[2]), true, el);
    } else if (adhocMatch) {
        handleOfflineAdhocCreate(parseInt(adhocMatch[1]), el);
    } else {
        showSyncNotification('Server unreachable — cannot complete inspection. Will retry when connected.', 'error');
    }
    return true;
}

async function handleOfflineStatusUpdate(inspectionId, itemId, isAdhoc, el) {
    // Extract status from the element
    let statusValue = '';
    if (el.value) statusValue = el.value;
    else if (el.dataset && el.dataset.status) statusValue = el.dataset.status;
    else if (el.name === 'status') statusValue = el.value;

    // Try to find status from form data
    if (!statusValue) {
        const form = el.closest('form');
        if (form) {
            const fd = new FormData(form);
            statusValue = fd.get('status') || '';
        }
    }

    if (!statusValue) {
        console.warn('[InspSync] Could not determine status value for offline update');
        return;
    }

    // Find or create a draft for this inspection
    if (typeof getInspectionDraftByServerId === 'function') {
        let draft = await getInspectionDraftByServerId(inspectionId);
        if (!draft) {
            // Create a minimal draft to track this response
            draft = await createInspectionDraft({
                serverId: inspectionId,
                propertyId: 0,
                propertyName: 'Unknown (offline)',
                inspectorName: 'Unknown (offline)',
            });
        }

        const itemKey = (isAdhoc ? 'adhoc_' : 'item_') + itemId;
        await updateDraftResponse(draft.localId, itemKey, { status: statusValue });
    }

    // Optimistic UI update
    applyOptimisticStatusUI(itemId, isAdhoc, statusValue);
    showSyncNotification('Saved offline — will sync when connected', 'warning');
    await updateSyncBadges();

    // Request background sync so the browser can retry even if tab is closed
    requestBackgroundSync();
}

async function handleOfflineAdhocCreate(inspectionId, el) {
    const form = el.closest('form') || el;
    const fd = new FormData(form);
    const label = fd.get('label') || '';
    const description = fd.get('description') || '';
    const categoryName = fd.get('category_name') || 'Ad-hoc Items';

    if (!label) return;

    // Find or create a draft
    if (typeof getInspectionDraftByServerId === 'function') {
        let draft = await getInspectionDraftByServerId(inspectionId);
        if (!draft) {
            draft = await createInspectionDraft({
                serverId: inspectionId,
                propertyId: 0,
                propertyName: 'Unknown (offline)',
                inspectorName: 'Unknown (offline)',
            });
        }
        await addDraftAdhocItem(draft.localId, { label, categoryName, notes: description });
    }

    // Optimistic UI: show the item as queued
    const list = document.getElementById('adhoc-items-list');
    if (list) {
        const tempId = 'pending-' + Date.now();
        const escapedLabel = escapeHtmlForSync(label);
        const escapedDesc = description ? escapeHtmlForSync(description) : '';
        list.insertAdjacentHTML('beforeend', `
            <div id="${tempId}" class="bg-white rounded-xl border border-amber-200 p-4 opacity-80">
                <div class="flex items-start gap-3">
                    <div class="flex-1 min-w-0">
                        <p class="text-sm font-medium text-duke-dark">${escapedLabel}</p>
                        ${escapedDesc ? `<p class="text-xs text-gray-400 mt-0.5">${escapedDesc}</p>` : ''}
                        <span class="inline-flex items-center gap-1 mt-1 text-[10px] text-amber-600 font-medium">
                            <svg class="w-3 h-3 animate-pulse" fill="currentColor" viewBox="0 0 20 20"><circle cx="10" cy="10" r="5"/></svg>
                            Queued — will sync when online
                        </span>
                    </div>
                </div>
            </div>
        `);
    }

    // Reset form
    if (form.reset) form.reset();
    const toggleBtn = document.getElementById('adhoc-toggle-btn');
    if (toggleBtn) toggleBtn.classList.remove('hidden');
    if (form.classList) form.classList.add('hidden');

    showSyncNotification('Item saved offline', 'warning');
    await updateSyncBadges();

    // Request background sync
    requestBackgroundSync();
}

// ─── Optimistic UI ───────────────────────────────────────────────

function applyOptimisticStatusUI(itemId, isAdhoc, status) {
    const prefix = isAdhoc ? 'adhoc' : 'item';
    const el = document.getElementById(`${prefix}-${itemId}`);
    if (!el) return;

    // Update status button visual states
    const buttons = el.querySelectorAll('button[data-status]');
    buttons.forEach(btn => {
        const s = btn.dataset.status;
        // Reset all buttons to default
        btn.classList.remove('bg-green-100', 'text-green-700', 'border-green-300',
                            'bg-red-100', 'text-red-700', 'border-red-300',
                            'bg-amber-100', 'text-amber-700', 'border-amber-300',
                            'ring-2', 'ring-offset-1');
        // Highlight the selected one
        if (s === status) {
            if (s === 'pass') btn.classList.add('bg-green-100', 'text-green-700', 'border-green-300', 'ring-2', 'ring-offset-1');
            else if (s === 'fail') btn.classList.add('bg-red-100', 'text-red-700', 'border-red-300', 'ring-2', 'ring-offset-1');
            else if (s === 'needs_attention') btn.classList.add('bg-amber-100', 'text-amber-700', 'border-amber-300', 'ring-2', 'ring-offset-1');
        }
    });

    // Add queued indicator
    let indicator = el.querySelector('.offline-sync-indicator');
    if (!indicator) {
        indicator = document.createElement('span');
        indicator.className = 'offline-sync-indicator inline-flex items-center gap-1 text-[10px] text-amber-600 ml-2';
        indicator.innerHTML = '<svg class="w-3 h-3 animate-pulse" fill="currentColor" viewBox="0 0 20 20"><circle cx="10" cy="10" r="5"/></svg> queued';
        const nameEl = el.querySelector('.text-sm.font-medium, p.text-sm');
        if (nameEl) nameEl.appendChild(indicator);
    }
}

// ─── Offline Photo Upload ────────────────────────────────────────
// Wraps the existing photo capture flow with offline queuing.

/**
 * Upload an inspection photo with offline fallback.
 * If online, attempts a direct upload (with upload_id, so a retry after a lost
 * response can't duplicate it). Network/server trouble queues it in IndexedDB
 * for background sync; a permanent rejection (e.g. 413/415) is kept as a failed
 * photo with the server's message so the user can see and discard it.
 *
 * @param {number} inspectionId - Server inspection ID
 * @param {number} itemId - Item/adhoc item ID
 * @param {boolean} isAdhoc - Whether this is an adhoc item
 * @param {File} file - The photo file
 * @returns {Promise<Object|null>} Server response or null if queued / failed
 */
async function uploadInspectionPhotoOffline(inspectionId, itemId, isAdhoc, file) {
    const itemPrefix = isAdhoc ? 'adhoc' : 'item';
    const itemEl = document.getElementById(`${itemPrefix}-${itemId}`);
    const clientPhotoId = typeof inspectionUuid === 'function' ? inspectionUuid() : (crypto.randomUUID ? crypto.randomUUID() : null);
    let failure = null; // { message, permanent }

    if (_syncIsOnline) {
        try {
            const Core = await ensureSyncCore();
            const formData = new FormData();
            formData.append('file', file);
            if (isAdhoc) {
                formData.append('adhoc_item_id', itemId);
            } else {
                formData.append('item_id', itemId);
            }
            if (clientPhotoId) formData.append('upload_id', clientPhotoId);

            const outcome = await Core.fetchOutcome(`/api/inspections/${inspectionId}/photos`, {
                method: 'POST',
                body: formData,
            }, Core.timeoutForBytes(file.size));

            if (outcome.kind === 'ok') return outcome.data || {};
            failure = { message: outcome.message, permanent: outcome.kind === 'permanent' };
            console.warn(`[InspSync] Direct photo upload failed (${outcome.status}): ${outcome.message}`);
        } catch (err) {
            console.warn('[InspSync] Direct photo upload failed, queuing:', err.message);
        }
    }

    // Queue for offline sync
    if (typeof queueInspectionPhoto !== 'function') {
        showSyncNotification('Photo upload failed — offline storage unavailable', 'error');
        return null;
    }

    let queuedPhoto;
    try {
        queuedPhoto = await queueInspectionPhoto({
            inspectionLocalId: null,
            inspectionServerId: inspectionId,
            itemKey: `${itemPrefix}_${itemId}`,
            itemId: isAdhoc ? null : itemId,
            adhocItemId: isAdhoc ? itemId : null,
            file: file,
            clientPhotoId,
            syncStatus: failure && failure.permanent ? 'error' : 'pending',
            permanent: !!(failure && failure.permanent),
            errorMessage: failure ? failure.message : null,
        });
    } catch (err) {
        console.error('[InspSync] Could not queue photo:', err);
        showSyncNotification(`Photo not saved: ${failure ? failure.message : err.message}`, 'error');
        return null;
    }

    if (queuedPhoto) {
        // Show offline thumbnail preview
        if (itemEl) {
            let strip = itemEl.querySelector('.photo-strip');
            if (!strip) {
                strip = document.createElement('div');
                strip.className = 'photo-strip flex gap-2 mt-2 overflow-x-auto pb-1 -mx-1 px-1';
                const btnRow = itemEl.querySelector('.flex.items-center.gap-2');
                if (btnRow) {
                    itemEl.insertBefore(strip, btnRow);
                } else {
                    itemEl.appendChild(strip);
                }
            }
            const thumbUrl = createPhotoThumbnail(queuedPhoto);
            if (thumbUrl) {
                const thumb = document.createElement('div');
                thumb.id = `queued-photo-${queuedPhoto.id}`;
                thumb.className = 'flex-shrink-0 rounded-lg overflow-hidden border-2 border-dashed border-amber-300 relative';
                thumb.innerHTML = `
                    <img src="${thumbUrl}" alt="Queued" class="w-16 h-16 object-cover opacity-75" />
                    <div class="absolute inset-0 flex items-center justify-center bg-black/20">
                        <svg class="w-4 h-4 text-white animate-pulse" fill="currentColor" viewBox="0 0 20 20"><circle cx="10" cy="10" r="5"/></svg>
                    </div>
                `;
                strip.appendChild(thumb);
            }
        }

        if (failure && failure.permanent) {
            markQueuedThumbFailed(queuedPhoto);
            showSyncNotification(`Photo not uploaded: ${failure.message}`, 'error');
            await updateSyncBadges();
            return null;
        }

        showSyncNotification(failure ? `Upload failed (${failure.message}) — will retry` : 'Photo saved offline — will upload when connected', 'warning');
        await updateSyncBadges();

        // Request background sync, and retry from this page after the usual backoff
        requestBackgroundSync();
        if (_syncIsOnline) setTimeout(triggerSync, 5000);
    }

    return null;
}

// ─── Helpers ─────────────────────────────────────────────────────

function escapeHtmlForSync(str) {
    const div = document.createElement('div');
    div.textContent = str || '';
    return div.innerHTML;
}

function showSyncNotification(message, type) {
    // Use existing toast if available
    if (typeof showToast === 'function') {
        showToast(message, type);
        return;
    }
    // Fallback
    let container = document.getElementById('toast-container');
    if (!container) return;

    const colors = { success: 'bg-green-600', error: 'bg-red-600', warning: 'bg-amber-600' };
    const toast = document.createElement('div');
    toast.className = `toast px-4 py-2.5 rounded-lg text-white text-sm font-medium shadow-lg pointer-events-auto ${colors[type] || 'bg-gray-800'}`;
    toast.textContent = message;
    container.appendChild(toast);
    requestAnimationFrame(() => toast.classList.add('show'));
    setTimeout(() => {
        toast.classList.remove('show');
        setTimeout(() => toast.remove(), 300);
    }, 3500);
}

// ─── Synced Entry Cleanup ────────────────────────────────────────

/**
 * Remove fully-synced drafts from IndexedDB after a grace period.
 * Keeps synced drafts for 1 hour (in case user navigates back to review),
 * then purges to free storage. Photos are cleaned up separately by
 * cleanupSyncedPhotos() in inspection-offline.js.
 */
async function cleanupSyncedDrafts() {
    if (typeof idbGetAll !== 'function') return 0;

    try {
        const drafts = await idbGetAll(DRAFT_STORE);
        const now = Date.now();
        const GRACE_PERIOD_MS = 60 * 60 * 1000; // 1 hour
        let cleaned = 0;

        for (const draft of drafts) {
            if (draft.syncStatus === 'synced' && draft.updatedAt && (now - draft.updatedAt) > GRACE_PERIOD_MS) {
                // Also clean up any leftover synced photos for this draft
                if (typeof getPhotosForInspection === 'function') {
                    const photos = await getPhotosForInspection(draft.localId);
                    for (const photo of photos) {
                        if (photo.syncStatus === 'synced') {
                            await idbDelete(PHOTO_QUEUE_STORE, photo.id);
                        }
                    }
                }
                await idbDelete(DRAFT_STORE, draft.localId);
                cleaned++;
            }
        }

        if (cleaned > 0) {
            console.log(`[InspSync] Cleaned up ${cleaned} synced draft(s) past grace period`);
        }
        return cleaned;
    } catch (err) {
        console.error('[InspSync] cleanupSyncedDrafts error:', err);
        return 0;
    }
}

// ─── Visibility Change Handler ──────────────────────────────────

/**
 * When the user returns to the tab (e.g., switches back from another app
 * on mobile), re-check connectivity and trigger sync if needed.
 * This is critical for mobile inspectors who frequently switch between
 * the camera app and DukeCam.
 */
document.addEventListener('visibilitychange', () => {
    if (document.visibilityState === 'visible') {
        console.log('[InspSync] Tab became visible — checking connectivity');
        // Immediate connectivity check (don't wait for next heartbeat)
        checkConnectivity();
    }
});

// ─── Background Sync API Registration ───────────────────────────

/**
 * Register for the Background Sync API when available.
 * This allows the browser to wake up the service worker and sync
 * even when the tab is closed. Falls back gracefully to heartbeat-only
 * when Background Sync is not supported.
 */
async function registerBackgroundSync() {
    if (!('serviceWorker' in navigator) || !('SyncManager' in window)) {
        console.log('[InspSync] Background Sync API not available — using heartbeat only');
        return;
    }

    try {
        const reg = await navigator.serviceWorker.ready;
        await reg.sync.register('inspection-sync');
        console.log('[InspSync] Background Sync registered: inspection-sync');
    } catch (err) {
        console.warn('[InspSync] Background Sync registration failed:', err.message);
    }
}

/**
 * Request a background sync after queuing new offline data.
 * Called internally when items are added to the queue while offline.
 */
async function requestBackgroundSync() {
    if (!('serviceWorker' in navigator) || !('SyncManager' in window)) return;

    try {
        const reg = await navigator.serviceWorker.ready;
        await reg.sync.register('inspection-sync');
    } catch {
        // Silently fail — heartbeat will handle it
    }
}

// ─── Initialize ──────────────────────────────────────────────────

console.log('[InspSync] Sync engine loading');
startHeartbeat();

// Wait for inspection-offline.js to initialize, then check for pending work
window.addEventListener('load', async () => {
    // Give inspection-offline.js time to initialize
    await new Promise(r => setTimeout(r, 500));

    if (typeof getSyncQueueStatus === 'function') {
        const status = await getSyncQueueStatus();
        updateSyncBadges();

        if (status.hasWork && _syncIsOnline) {
            console.log('[InspSync] Found pending sync items — starting sync');
            triggerSync();
        }
        if (status.hasErrors) {
            console.log(`[InspSync] ${status.errorDrafts + status.errorPhotos} failed items in queue`);
        }

        // Clean up old synced entries to free IndexedDB storage
        await cleanupSyncedDrafts();
    }

    // Register for Background Sync API (progressive enhancement)
    registerBackgroundSync();
});
