package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
)

// ─── Shared inspection photo storage ────────────────────────────

// storeInspectionPhoto validates and stores one inspection photo through the
// shared pipeline. p carries the linkage (inspection, item/adhoc item, caption,
// client upload id). Returns the stored photo, whether it was already stored
// under the same upload id, or a handled failure.
func (a *App) storeInspectionPhoto(ctx context.Context, data []byte, p InspectionPhoto) (*InspectionPhoto, bool, *uploadError) {
	if p.ClientUploadID != nil {
		if id, err := a.db.GetInspectionPhotoIDByUploadID(ctx, *p.ClientUploadID); err == nil {
			if existing, err := a.db.GetInspectionPhotoByID(ctx, id); err == nil {
				return existing, true, nil
			}
		}
	}
	stored, uerr := a.saveImage(ctx, data, filepath.Join("inspections", dateDir()))
	if uerr != nil {
		return nil, false, uerr
	}
	p.Filename = stored.Filename
	p.StoragePath = stored.StoragePath
	thumb := stored.ThumbPath
	p.ThumbPath = &thumb
	size, w, h := stored.Size, stored.Width, stored.Height
	p.FileSize, p.Width, p.Height = &size, &w, &h
	if p.Lat == nil || p.Lng == nil {
		p.Lat, p.Lng = stored.EXIF.Lat, stored.EXIF.Lng
	}
	if p.Caption != nil {
		cp := truncate(*p.Caption, maxCaptionLen)
		p.Caption = &cp
	}
	if err := a.db.InsertInspectionPhoto(ctx, &p); err != nil {
		removeFiles(stored.StoragePath, stored.ThumbPath)
		if p.ClientUploadID != nil && isUniqueViolation(err) {
			if id, e2 := a.db.GetInspectionPhotoIDByUploadID(ctx, *p.ClientUploadID); e2 == nil {
				if existing, e3 := a.db.GetInspectionPhotoByID(ctx, id); e3 == nil {
					return existing, true, nil
				}
			}
		}
		log.Printf("insert inspection photo error: %v", err)
		return nil, false, badUpload(http.StatusInternalServerError, "database error")
	}
	return &p, false, nil
}

// readFormImage reads an uploaded image field. noFile is true when the field is
// absent (an htmx form submitted with nothing picked).
func (a *App) readFormImage(c echo.Context, field string) (data []byte, noFile bool, uerr *uploadError) {
	file, err := c.FormFile(field)
	if err != nil {
		return nil, true, badUpload(http.StatusBadRequest, "no file uploaded")
	}
	data, uerr = readUpload(file, a.config.MaxUploadMB*1024*1024)
	return data, false, uerr
}

func optionalCaption(c echo.Context) *string {
	if s := strings.TrimSpace(c.FormValue("caption")); s != "" {
		return &s
	}
	return nil
}

func inspectionPhotoJSON(p *InspectionPhoto, dup bool) map[string]interface{} {
	out := map[string]interface{}{
		"id":            p.ID,
		"inspection_id": p.InspectionID,
		"filename":      p.Filename,
		"thumb_url":     fmt.Sprintf("/api/inspections/photos/%d/thumb", p.ID),
		"full_url":      fmt.Sprintf("/api/inspections/photos/%d", p.ID),
		"file_size":     p.FileSize,
		"width":         p.Width,
		"height":        p.Height,
		"status":        "ok",
	}
	if p.ItemID != nil {
		out["item_id"] = *p.ItemID
	}
	if p.AdhocItemID != nil {
		out["adhoc_item_id"] = *p.AdhocItemID
	}
	if dup {
		out["duplicate"] = true
	}
	return out
}

// ─── Upload Inspection Item Photo (JSON) ────────────────────────

// POST /api/inspections/:id/items/:itemId/photos — upload a photo for a checklist
// item. Multipart "file" (+ optional caption, upload_id). JSON response.
func (a *App) UploadInspectionItemPhoto(c echo.Context) error {
	ctx := c.Request().Context()
	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid inspection id"})
	}
	itemID, err := strconv.Atoi(c.Param("itemId"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid item id"})
	}
	insp, err := a.db.GetInspectionByID(ctx, inspectionID)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "inspection not found"})
	}
	if insp.Status == "completed" {
		return c.JSON(http.StatusConflict, map[string]string{"error": "cannot add photos to a completed inspection"})
	}
	data, _, uerr := a.readFormImage(c, "file")
	if uerr != nil {
		return failUpload(c, uerr)
	}
	photo, dup, uerr := a.storeInspectionPhoto(ctx, data, InspectionPhoto{
		InspectionID:   inspectionID,
		ItemID:         &itemID,
		Caption:        optionalCaption(c),
		ClientUploadID: cleanUploadID(c.FormValue("upload_id")),
	})
	if uerr != nil {
		return failUpload(c, uerr)
	}
	log.Printf("inspection photo uploaded: id=%d inspection=%d item=%d dup=%v", photo.ID, inspectionID, itemID, dup)
	return c.JSON(http.StatusOK, inspectionPhotoJSON(photo, dup))
}

// ─── Upload General Inspection Photo (JSON) ─────────────────────

// POST /api/inspections/:id/photos — multipart "file" with optional item_id /
// adhoc_item_id / caption / upload_id. JSON response.
func (a *App) UploadInspectionPhoto(c echo.Context) error {
	ctx := c.Request().Context()
	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid inspection id"})
	}
	if _, err := a.db.GetInspectionByID(ctx, inspectionID); err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "inspection not found"})
	}
	data, _, uerr := a.readFormImage(c, "file")
	if uerr != nil {
		return failUpload(c, uerr)
	}
	photo, dup, uerr := a.storeInspectionPhoto(ctx, data, InspectionPhoto{
		InspectionID:   inspectionID,
		ItemID:         optionalPositiveInt(c.FormValue("item_id")),
		AdhocItemID:    optionalPositiveInt(c.FormValue("adhoc_item_id")),
		Caption:        optionalCaption(c),
		ClientUploadID: cleanUploadID(c.FormValue("upload_id")),
	})
	if uerr != nil {
		return failUpload(c, uerr)
	}
	log.Printf("inspection photo uploaded: id=%d inspection=%d dup=%v", photo.ID, inspectionID, dup)
	return c.JSON(http.StatusOK, inspectionPhotoJSON(photo, dup))
}

func optionalPositiveInt(s string) *int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil && n > 0 {
		return &n
	}
	return nil
}

// ─── Delete Inspection Photo (JSON) ─────────────────────────────

// DELETE /api/inspections/:id/photos/:photoId — staff only.
func (a *App) DeleteInspectionPhotoHandler(c echo.Context) error {
	ctx := c.Request().Context()
	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid inspection id"})
	}
	photoID, err := strconv.Atoi(c.Param("photoId"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid photo id"})
	}
	photo, err := a.db.GetInspectionPhotoByID(ctx, photoID)
	if err != nil || photo.InspectionID != inspectionID {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "photo not found"})
	}
	if err := a.db.DeleteInspectionPhoto(ctx, inspectionID, photoID); err != nil {
		log.Printf("delete inspection photo error: %v", err)
		return c.JSON(http.StatusNotFound, map[string]string{"error": "photo not found"})
	}
	removePhotoFiles(photo.StoragePath, photo.ThumbPath)
	auditLog(c, "inspection_photo.delete", map[string]interface{}{"id": photoID, "inspection": inspectionID})
	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// ─── Get Photos for Item (JSON) ──────────────────────────────────

// GET /api/inspections/:id/items/:itemId/photos — list photos for a checklist item.
func (a *App) GetInspectionItemPhotos(c echo.Context) error {
	ctx := c.Request().Context()

	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid inspection id"})
	}

	itemID, err := strconv.Atoi(c.Param("itemId"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid item id"})
	}

	photos, err := a.db.GetInspectionPhotosByItem(ctx, inspectionID, itemID)
	if err != nil {
		log.Printf("get inspection item photos error: %v", err)
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to load photos"})
	}

	type photoResponse struct {
		ID       int     `json:"id"`
		Filename string  `json:"filename"`
		Caption  *string `json:"caption,omitempty"`
		ThumbURL string  `json:"thumb_url"`
		FullURL  string  `json:"full_url"`
		FileSize *int    `json:"file_size,omitempty"`
		Width    *int    `json:"width,omitempty"`
		Height   *int    `json:"height,omitempty"`
	}

	result := make([]photoResponse, 0, len(photos))
	for _, p := range photos {
		result = append(result, photoResponse{
			ID:       p.ID,
			Filename: p.Filename,
			Caption:  p.Caption,
			ThumbURL: fmt.Sprintf("/api/inspections/photos/%d/thumb", p.ID),
			FullURL:  fmt.Sprintf("/api/inspections/photos/%d", p.ID),
			FileSize: p.FileSize,
			Width:    p.Width,
			Height:   p.Height,
		})
	}

	return c.JSON(http.StatusOK, result)
}

// ─── Get Photos for Item (HTMX fragment) ─────────────────────────

// GET /api/inspections/:id/item/:itemId/photos — returns the complete HTMX photo gallery for a checklist item.
func (a *App) GetItemPhotosHTML(c echo.Context) error {
	ctx := c.Request().Context()

	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid inspection id")
	}

	itemID, err := strconv.Atoi(c.Param("itemId"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid item id")
	}

	photos, err := a.db.GetInspectionPhotosByItem(ctx, inspectionID, itemID)
	if err != nil {
		log.Printf("get item photos error: %v", err)
		return c.HTML(http.StatusOK, renderPhotoGalleryHTML(inspectionID, itemID, nil))
	}

	return c.HTML(http.StatusOK, renderPhotoGalleryHTML(inspectionID, itemID, photos))
}

// ─── HTMX Photo Handlers (return HTML gallery fragments) ─────────

// POST /api/inspections/:id/item/:itemId/photo — htmx multipart upload, field
// "photo" (+ optional upload_id). Returns the item's gallery fragment; a bad
// file gets a 4xx with a plain-text reason.
func (a *App) UploadInspectionItemPhotoHTMX(c echo.Context) error {
	ctx := c.Request().Context()
	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid inspection id")
	}
	itemID, err := strconv.Atoi(c.Param("itemId"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid item id")
	}
	data, noFile, uerr := a.readFormImage(c, "photo")
	if noFile && c.Request().Header.Get("HX-Request") != "" {
		photos, _ := a.db.GetInspectionPhotosByItem(ctx, inspectionID, itemID)
		return c.HTML(http.StatusOK, renderPhotoGalleryHTML(inspectionID, itemID, photos))
	}
	if uerr != nil {
		return failUpload(c, uerr)
	}
	photo, dup, uerr := a.storeInspectionPhoto(ctx, data, InspectionPhoto{
		InspectionID:   inspectionID,
		ItemID:         &itemID,
		ClientUploadID: cleanUploadID(c.FormValue("upload_id")),
	})
	if uerr != nil {
		return failUpload(c, uerr)
	}
	log.Printf("inspection photo uploaded (htmx): id=%d inspection=%d item=%d dup=%v", photo.ID, inspectionID, itemID, dup)
	photos, _ := a.db.GetInspectionPhotosByItem(ctx, inspectionID, itemID)
	return c.HTML(http.StatusOK, renderPhotoGalleryHTML(inspectionID, itemID, photos))
}

// DELETE /api/inspections/:id/photo/:photoId — staff only (htmx, hx-confirm).
// Returns the updated gallery for the item the photo belonged to.
func (a *App) DeleteInspectionItemPhotoHTMX(c echo.Context) error {
	ctx := c.Request().Context()
	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid inspection id")
	}
	photoID, err := strconv.Atoi(c.Param("photoId"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid photo id")
	}
	photo, err := a.db.GetInspectionPhotoByID(ctx, photoID)
	if err != nil || photo.InspectionID != inspectionID {
		return echo.NewHTTPError(http.StatusNotFound, "photo not found")
	}
	if err := a.db.DeleteInspectionPhoto(ctx, inspectionID, photoID); err != nil {
		log.Printf("delete inspection photo error: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "Failed to delete photo")
	}
	removePhotoFiles(photo.StoragePath, photo.ThumbPath)
	auditLog(c, "inspection_photo.delete", map[string]interface{}{"id": photoID, "inspection": inspectionID})

	if photo.ItemID != nil && *photo.ItemID > 0 {
		photos, _ := a.db.GetInspectionPhotosByItem(ctx, inspectionID, *photo.ItemID)
		return c.HTML(http.StatusOK, renderPhotoGalleryHTML(inspectionID, *photo.ItemID, photos))
	}
	if photo.AdhocItemID != nil && *photo.AdhocItemID > 0 {
		photos, _ := a.db.GetInspectionPhotosByAdhocItem(ctx, inspectionID, *photo.AdhocItemID)
		return c.HTML(http.StatusOK, renderAdhocPhotoGalleryHTML(inspectionID, *photo.AdhocItemID, photos))
	}
	return c.HTML(http.StatusOK, "")
}

// ─── HTMX Photo Gallery Renderer ─────────────────────────────────

// renderPhotoGalleryHTML generates the complete HTMX-driven photo section for a checklist item.
// Includes:
//   - Thumbnail previews with links to full-size images (opens in new tab)
//   - Delete button per photo with hx-confirm prompt
//   - Hidden file input with capture="environment" (triggers mobile camera)
//   - HTMX upload trigger on file change
//   - Loading spinner during upload
//   - Photo count badge
//
// The entire gallery is wrapped in a single div with id="photos-{itemId}" so that
// HTMX upload/delete responses can swap it atomically.
func renderPhotoGalleryHTML(inspectionID, itemID int, photos []InspectionPhoto) string {
	galleryID := fmt.Sprintf("photos-%d", itemID)
	inputID := fmt.Sprintf("photo-input-%d", itemID)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`<div id="%s" class="mt-2">`, galleryID))

	// ── Thumbnail strip with per-photo delete buttons ──
	if len(photos) > 0 {
		sb.WriteString(`<div class="flex flex-wrap gap-2 mb-2">`)
		for _, p := range photos {
			thumbURL := fmt.Sprintf("/api/inspections/photos/%d/thumb", p.ID)

			sb.WriteString(fmt.Sprintf(`
				<div class="relative group">
					<button type="button" onclick="openLightbox(%d, '%s')" data-photo-id="%d" class="block focus:outline-none focus:ring-2 focus:ring-duke-teal/50 rounded-lg">
						<img src="%s" alt="Inspection photo"
							class="w-16 h-16 rounded-lg object-cover border border-gray-200 shadow-sm hover:shadow-md transition-shadow"
							loading="lazy"/>
					</button>
					<button type="button"
						hx-delete="/api/inspections/%d/photo/%d"
						hx-target="#%s"
						hx-swap="outerHTML"
						hx-confirm="Delete this photo?"
						class="absolute -top-1.5 -right-1.5 w-5 h-5 bg-red-500 hover:bg-red-600 text-white rounded-full text-[10px] font-bold leading-none flex items-center justify-center shadow opacity-0 group-hover:opacity-100 active:opacity-100 focus:opacity-100 transition-opacity active:scale-90"
						title="Delete photo">&times;</button>
				</div>`,
				p.ID, galleryID, p.ID, thumbURL,
				inspectionID, p.ID,
				galleryID,
			))
		}
		sb.WriteString(`</div>`)
	}

	// ── Upload button (input INSIDE label + file-input-ios so iOS opens picker) + rapid shoot ──
	sb.WriteString(fmt.Sprintf(`
		<div class="flex items-center gap-2">
			<label class="inline-flex items-center gap-1.5 px-3 py-2.5 text-xs font-semibold text-duke-teal bg-duke-teal/5 hover:bg-duke-teal/10 border border-duke-teal/30 border-dashed rounded-lg cursor-pointer transition-colors active:scale-95">
				<svg class="w-3.5 h-3.5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
					<path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M3 9a2 2 0 012-2h.93a2 2 0 001.664-.89l.812-1.22A2 2 0 0110.07 4h3.86a2 2 0 011.664.89l.812 1.22A2 2 0 0018.07 7H19a2 2 0 012 2v9a2 2 0 01-2 2H5a2 2 0 01-2-2V9z"/>
					<path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 13a3 3 0 11-6 0 3 3 0 016 0z"/>
				</svg>
				<span>Add Photo</span>
				<input type="file" id="%s" name="photo" accept="image/*" capture="environment"
					class="file-input-ios"
					hx-post="/api/inspections/%d/item/%d/photo"
					hx-target="#%s"
					hx-swap="outerHTML"
					hx-encoding="multipart/form-data"
					hx-trigger="change"
					hx-indicator="#upload-spinner-%d"/>
			</label>
			<button type="button" onclick="startRapidShoot(%d, %d, false)"
				class="inline-flex items-center gap-1 px-2.5 py-2.5 text-xs font-semibold text-duke-teal bg-white hover:bg-duke-teal/5 border border-duke-teal/30 rounded-lg cursor-pointer transition-colors active:scale-95"
				title="Rapid Shoot: keep camera open between shots">
				<svg class="w-3.5 h-3.5" fill="currentColor" viewBox="0 0 20 20">
					<path d="M11.983 1.907a.75.75 0 00-1.292-.657l-8.5 9.5A.75.75 0 002.75 12h6.572l-1.305 6.093a.75.75 0 001.292.657l8.5-9.5A.75.75 0 0017.25 8h-6.572l1.305-6.093z"/>
				</svg>
				Rapid
			</button>
			<div id="upload-spinner-%d" class="htmx-indicator">
				<svg class="animate-spin w-4 h-4 text-duke-teal" fill="none" viewBox="0 0 24 24">
					<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
					<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
				</svg>
			</div>`,
		inputID,
		inspectionID, itemID, galleryID,
		itemID,
		inspectionID, itemID,
		itemID,
	))

	// Photo count badge
	if len(photos) > 0 {
		sb.WriteString(fmt.Sprintf(
			`<span class="text-[10px] text-gray-400">%d photo%s</span>`,
			len(photos), pluralS(len(photos)),
		))
	}

	sb.WriteString(`</div>`)  // close upload row
	sb.WriteString(`</div>`)  // close gallery container

	return sb.String()
}

// renderAdhocPhotoGalleryHTML generates the HTMX photo gallery for an ad-hoc checklist item.
// Same visual treatment as template item galleries but uses adhoc-specific endpoints and IDs.
func renderAdhocPhotoGalleryHTML(inspectionID, adhocItemID int, photos []InspectionPhoto) string {
	galleryID := fmt.Sprintf("photos-adhoc-%d", adhocItemID)
	inputID := fmt.Sprintf("photo-input-adhoc-%d", adhocItemID)

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf(`<div id="%s" class="mt-2">`, galleryID))

	// ── Thumbnail strip with per-photo delete buttons ──
	if len(photos) > 0 {
		sb.WriteString(`<div class="flex flex-wrap gap-2 mb-2">`)
		for _, p := range photos {
			thumbURL := fmt.Sprintf("/api/inspections/photos/%d/thumb", p.ID)

			sb.WriteString(fmt.Sprintf(`
				<div class="relative group">
					<button type="button" onclick="openLightbox(%d, '%s')" data-photo-id="%d" class="block focus:outline-none focus:ring-2 focus:ring-duke-teal/50 rounded-lg">
						<img src="%s" alt="Inspection photo"
							class="w-16 h-16 rounded-lg object-cover border border-gray-200 shadow-sm hover:shadow-md transition-shadow"
							loading="lazy"/>
					</button>
					<button type="button"
						hx-delete="/api/inspections/%d/photo/%d"
						hx-target="#%s"
						hx-swap="outerHTML"
						hx-confirm="Delete this photo?"
						class="absolute -top-1.5 -right-1.5 w-5 h-5 bg-red-500 hover:bg-red-600 text-white rounded-full text-[10px] font-bold leading-none flex items-center justify-center shadow opacity-0 group-hover:opacity-100 active:opacity-100 focus:opacity-100 transition-opacity active:scale-90"
						title="Delete photo">&times;</button>
				</div>`,
				p.ID, galleryID, p.ID, thumbURL,
				inspectionID, p.ID,
				galleryID,
			))
		}
		sb.WriteString(`</div>`)
	}

	// ── Upload button (input INSIDE label + file-input-ios so iOS opens picker) + rapid shoot ──
	sb.WriteString(fmt.Sprintf(`
		<div class="flex items-center gap-2">
			<label class="inline-flex items-center gap-1.5 px-3 py-2.5 text-xs font-semibold text-duke-teal bg-duke-teal/5 hover:bg-duke-teal/10 border border-duke-teal/30 border-dashed rounded-lg cursor-pointer transition-colors active:scale-95">
				<svg class="w-3.5 h-3.5" fill="none" stroke="currentColor" viewBox="0 0 24 24">
					<path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M3 9a2 2 0 012-2h.93a2 2 0 001.664-.89l.812-1.22A2 2 0 0110.07 4h3.86a2 2 0 011.664.89l.812 1.22A2 2 0 0018.07 7H19a2 2 0 012 2v9a2 2 0 01-2 2H5a2 2 0 01-2-2V9z"/>
					<path stroke-linecap="round" stroke-linejoin="round" stroke-width="2" d="M15 13a3 3 0 11-6 0 3 3 0 016 0z"/>
				</svg>
				<span>Add Photo</span>
				<input type="file" id="%s" name="photo" accept="image/*" capture="environment"
					class="file-input-ios"
					hx-post="/api/inspections/%d/adhoc/%d/photo"
					hx-target="#%s"
					hx-swap="outerHTML"
					hx-encoding="multipart/form-data"
					hx-trigger="change"
					hx-indicator="#upload-spinner-adhoc-%d"/>
			</label>
			<button type="button" onclick="startRapidShoot(%d, %d, true)"
				class="inline-flex items-center gap-1 px-2.5 py-2.5 text-xs font-semibold text-duke-teal bg-white hover:bg-duke-teal/5 border border-duke-teal/30 rounded-lg cursor-pointer transition-colors active:scale-95"
				title="Rapid Shoot: keep camera open between shots">
				<svg class="w-3.5 h-3.5" fill="currentColor" viewBox="0 0 20 20">
					<path d="M11.983 1.907a.75.75 0 00-1.292-.657l-8.5 9.5A.75.75 0 002.75 12h6.572l-1.305 6.093a.75.75 0 001.292.657l8.5-9.5A.75.75 0 0017.25 8h-6.572l1.305-6.093z"/>
				</svg>
				Rapid
			</button>
			<div id="upload-spinner-adhoc-%d" class="htmx-indicator">
				<svg class="animate-spin w-4 h-4 text-duke-teal" fill="none" viewBox="0 0 24 24">
					<circle class="opacity-25" cx="12" cy="12" r="10" stroke="currentColor" stroke-width="4"></circle>
					<path class="opacity-75" fill="currentColor" d="M4 12a8 8 0 018-8V0C5.373 0 0 5.373 0 12h4z"></path>
				</svg>
			</div>`,
		inputID,
		inspectionID, adhocItemID, galleryID,
		adhocItemID,
		inspectionID, adhocItemID,
		adhocItemID,
	))

	// Photo count badge
	if len(photos) > 0 {
		sb.WriteString(fmt.Sprintf(
			`<span class="text-[10px] text-gray-400">%d photo%s</span>`,
			len(photos), pluralS(len(photos)),
		))
	}

	sb.WriteString(`</div>`)  // close upload row
	sb.WriteString(`</div>`)  // close gallery container

	return sb.String()
}

// GET /api/inspections/:id/adhoc/:adhocId/photos — returns the HTMX photo gallery for an ad-hoc item.
// Used by rapid shoot to refresh the gallery after a burst session ends.
func (a *App) GetAdhocItemPhotosHTML(c echo.Context) error {
	ctx := c.Request().Context()

	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid inspection id")
	}

	adhocItemID, err := strconv.Atoi(c.Param("adhocId"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid adhoc item id")
	}

	photos, err := a.db.GetInspectionPhotosByAdhocItem(ctx, inspectionID, adhocItemID)
	if err != nil {
		log.Printf("get adhoc item photos error: %v", err)
		return c.HTML(http.StatusOK, renderAdhocPhotoGalleryHTML(inspectionID, adhocItemID, nil))
	}

	return c.HTML(http.StatusOK, renderAdhocPhotoGalleryHTML(inspectionID, adhocItemID, photos))
}

// pluralS returns "s" if count != 1, for simple English pluralization.
func pluralS(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// ─── HTMX Ad-hoc Photo Upload ────────────────────────────────────

// POST /api/inspections/:id/adhoc/:adhocId/photo — multipart field "photo"
// (+ optional upload_id). Used by the web UI (htmx) and the iPhone app.
// Returns the ad-hoc item's gallery fragment; a bad file gets a 4xx.
func (a *App) UploadAdhocItemPhotoHTMX(c echo.Context) error {
	ctx := c.Request().Context()
	inspectionID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid inspection id")
	}
	adhocItemID, err := strconv.Atoi(c.Param("adhocId"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid adhoc item id")
	}
	data, noFile, uerr := a.readFormImage(c, "photo")
	if noFile && c.Request().Header.Get("HX-Request") != "" {
		photos, _ := a.db.GetInspectionPhotosByAdhocItem(ctx, inspectionID, adhocItemID)
		return c.HTML(http.StatusOK, renderAdhocPhotoGalleryHTML(inspectionID, adhocItemID, photos))
	}
	if uerr != nil {
		return failUpload(c, uerr)
	}
	photo, dup, uerr := a.storeInspectionPhoto(ctx, data, InspectionPhoto{
		InspectionID:   inspectionID,
		AdhocItemID:    &adhocItemID,
		ClientUploadID: cleanUploadID(c.FormValue("upload_id")),
	})
	if uerr != nil {
		return failUpload(c, uerr)
	}
	log.Printf("adhoc inspection photo uploaded: id=%d inspection=%d adhoc_item=%d dup=%v", photo.ID, inspectionID, adhocItemID, dup)
	photos, _ := a.db.GetInspectionPhotosByAdhocItem(ctx, inspectionID, adhocItemID)
	return c.HTML(http.StatusOK, renderAdhocPhotoGalleryHTML(inspectionID, adhocItemID, photos))
}
