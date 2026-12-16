package main

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	qrcode "github.com/skip2/go-qrcode"
)

// photoMeta carries the optional, per-upload attributes shared by the worker
// upload path (/api/upload) and the PropertyOS ingest path
// (/api/propertyos/photos). The PropertyOS fields are nil for worker uploads.
type photoMeta struct {
	WorkerID   *int
	WorkerName string // free-text override when WorkerID is nil
	Caption    string
	Tag        string
	BatchID    string
	UploadID   *string // per-photo idempotency key from the client

	// PropertyOS linkage (claudecode-u61f)
	BuildingID *int
	UnitID     *int
	TenantID   *int
	TenantName *string
	Scope      *string
}

// storeUploadedPhoto is the shared save core for project photos: validate the
// image, store it under the project's slug, and insert the photos row. Returns
// the photo and whether it was already stored under the same upload_id, or a
// handled failure with its HTTP status. Used by /api/upload and PropertyOS ingest.
func (a *App) storeUploadedPhoto(c echo.Context, project *Project, file *multipart.FileHeader, meta photoMeta) (*Photo, bool, *uploadError) {
	ctx := c.Request().Context()

	// A retry of an upload that already landed: answer with the stored photo.
	if meta.UploadID != nil {
		if id, fn, err := a.db.GetPhotoIDByUploadID(ctx, *meta.UploadID); err == nil {
			return &Photo{ID: id, Filename: fn, ProjectID: project.ID}, true, nil
		}
	}

	data, uerr := readUpload(file, a.config.MaxUploadMB*1024*1024)
	if uerr != nil {
		return nil, false, uerr
	}
	stored, uerr := a.saveImage(ctx, data, filepath.Join(project.Slug, dateDir()))
	if uerr != nil {
		if uerr.Status == http.StatusUnsupportedMediaType {
			log.Printf("upload rejected: %s (%d bytes, filename=%q, project=%s)", uerr.Msg, len(data), file.Filename, project.Slug)
		}
		return nil, false, uerr
	}

	// Validate tag
	tag := meta.Tag
	if tag != "" && tag != "progress" && tag != "before" && tag != "after" && tag != "issue" {
		tag = ""
	}

	// Nullable fields
	var captionPtr, tagPtr, workerNamePtr, batchPtr, origFilename, thumbPathPtr *string
	if meta.Caption != "" {
		captionPtr = &meta.Caption
	}
	if tag != "" {
		tagPtr = &tag
	}
	if meta.WorkerID == nil && meta.WorkerName != "" {
		workerNamePtr = &meta.WorkerName
	}
	if meta.BatchID != "" {
		b := truncate(meta.BatchID, 50)
		batchPtr = &b
	}
	if file.Filename != "" {
		fn := truncate(file.Filename, 500)
		origFilename = &fn
	}
	thumbPathPtr = &stored.ThumbPath

	fileSize := stored.Size
	w, h := stored.Width, stored.Height

	photo := &Photo{
		ProjectID:          project.ID,
		WorkerID:           meta.WorkerID,
		WorkerNameOverride: workerNamePtr,
		Filename:           stored.Filename,
		OriginalFilename:   origFilename,
		Caption:            captionPtr,
		Tag:                tagPtr,
		Lat:                stored.EXIF.Lat,
		Lng:                stored.EXIF.Lng,
		TakenAt:            stored.EXIF.TakenAt,
		FileSize:           &fileSize,
		Width:              &w,
		Height:             &h,
		StoragePath:        stored.StoragePath,
		ThumbPath:          thumbPathPtr,
		UploadBatch:        batchPtr,
		BuildingID:         meta.BuildingID,
		UnitID:             meta.UnitID,
		TenantID:           meta.TenantID,
		TenantName:         meta.TenantName,
		Scope:              meta.Scope,
		ClientUploadID:     meta.UploadID,
	}

	if err := a.db.InsertPhoto(ctx, photo); err != nil {
		removeFiles(stored.StoragePath, stored.ThumbPath)
		// Two copies of the same upload racing: the other one won, use it.
		if meta.UploadID != nil && isUniqueViolation(err) {
			if id, fn, e2 := a.db.GetPhotoIDByUploadID(ctx, *meta.UploadID); e2 == nil {
				return &Photo{ID: id, Filename: fn, ProjectID: project.ID}, true, nil
			}
		}
		log.Printf("insert photo error: %v", err)
		return nil, false, badUpload(http.StatusInternalServerError, "database error")
	}
	return photo, false, nil
}

// truncate caps a client-supplied string to n bytes (at a rune boundary).
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// ─── Upload API (JSON response — consumed by upload.js) ──────────

func intOrNil(p *int) string {
	if p == nil {
		return "nil"
	}
	return strconv.Itoa(*p)
}

func (a *App) UploadPhoto(c echo.Context) error {
	ctx := c.Request().Context()

	// Parse form fields. project_id=0 (or absent) = building-first upload from the
	// native app; the project is get-or-created from building_id below.
	projectIDStr := c.FormValue("project_id")
	projectID, _ := strconv.Atoi(projectIDStr)

	workerIDStr := c.FormValue("worker_id")
	workerName := truncate(strings.TrimSpace(c.FormValue("worker_name")), 200)
	caption := truncate(c.FormValue("caption"), maxCaptionLen)
	tag := c.FormValue("tag")
	batchID := c.FormValue("batch_id")
	uploadID := cleanUploadID(c.FormValue("upload_id"))

	var workerID *int
	if workerIDStr != "" {
		if wid, err := strconv.Atoi(workerIDStr); err == nil {
			workerID = &wid
		}
	}

	// Resolve project. A positive project_id uses that named project; building-first
	// clients (native app) send 0 and rely on the building block below.
	var project *Project
	if projectID > 0 {
		if p, perr := a.db.GetProjectByID(ctx, projectID); perr == nil {
			project = p
		} else {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid project"})
		}
	}

	// PropertyOS property/unit tagging (from the capture picker). The photo is
	// stamped with building_id/unit_id/scope so PropertyOS surfaces it on the
	// right building/suite (PropertyOS lists photos by building_id, across
	// projects). It stays in the project it was shot in; only building-first
	// uploads (no project_id, native app) are routed to the building's DukeCam
	// project, created on demand.
	var buildingID, unitID *int
	var scope *string
	if bid, e := strconv.Atoi(c.FormValue("building_id")); e == nil && bid > 0 {
		buildingID = &bid
		if uid, e2 := strconv.Atoi(c.FormValue("unit_id")); e2 == nil && uid > 0 {
			unitID = &uid
		}
		sc := "property"
		if unitID != nil {
			sc = "tenant"
		}
		if s := c.FormValue("scope"); s == "property" || s == "tenant" {
			sc = s
		}
		scope = &sc
		if project == nil && a.posDB != nil {
			if name, e3 := a.posDB.PropertyName(ctx, bid); e3 == nil && name != "" {
				if bp, e4 := a.db.GetOrCreateProjectForBuilding(ctx, "", name, nil); e4 == nil {
					project = bp
				}
			}
		}
	}

	if project == nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "project_id or building_id required"})
	}

	// Read uploaded file
	file, err := c.FormFile("file")
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "no file uploaded"})
	}

	log.Printf("upload: project=%s file=%q worker=%v building=%s unit=%s", project.Slug, file.Filename, workerIDStr, intOrNil(buildingID), intOrNil(unitID))

	photo, dup, uerr := a.storeUploadedPhoto(c, project, file, photoMeta{
		WorkerID:   workerID,
		WorkerName: workerName,
		Caption:    caption,
		Tag:        tag,
		BatchID:    batchID,
		UploadID:   uploadID,
		BuildingID: buildingID,
		UnitID:     unitID,
		Scope:      scope,
	})
	if uerr != nil {
		return failUpload(c, uerr)
	}

	resp := map[string]interface{}{
		"id":       photo.ID,
		"filename": photo.Filename,
		"status":   "ok",
	}
	if dup {
		resp["duplicate"] = true
		log.Printf("upload duplicate: id=%d upload_id=%s (already stored)", photo.ID, *uploadID)
	} else {
		log.Printf("upload complete: id=%d file=%s project=%s", photo.ID, photo.Filename, project.Slug)
	}
	return c.JSON(http.StatusOK, resp)
}

// maxCaptionLen bounds free text from contributors.
const maxCaptionLen = 2000

var slugPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,98}[a-z0-9])?$`)

// validSlug: lowercase letters, digits and inner dashes, at most 100 chars.
func validSlug(s string) bool { return slugPattern.MatchString(s) }

// ─── Photos API (JSON) ──────────────────────────────────────────

func (a *App) GetPhotos(c echo.Context) error {
	slug := c.Param("slug")
	ctx := c.Request().Context()

	project, err := a.db.GetProjectBySlug(ctx, slug)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}

	offset, _ := strconv.Atoi(c.QueryParam("offset"))
	limit, _ := strconv.Atoi(c.QueryParam("limit"))
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	photos, err := a.db.GetPhotosForProjectPaginated(ctx, project.ID, offset, limit)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError)
	}

	type photoJSON struct {
		ID         int     `json:"id"`
		Filename   string  `json:"filename"`
		Caption    *string `json:"caption"`
		Tag        *string `json:"tag"`
		Worker     string  `json:"worker"`
		UploadedAt string  `json:"uploaded_at,omitempty"`
		TakenAt    string  `json:"taken_at,omitempty"`
		ThumbURL   string  `json:"thumb_url"`
		FullURL    string  `json:"full_url"`
	}

	var result []photoJSON
	for _, p := range photos {
		pj := photoJSON{
			ID:       p.ID,
			Filename: p.Filename,
			Caption:  p.Caption,
			Tag:      p.Tag,
			Worker:   p.DisplayName(),
			ThumbURL: "/media/thumb/" + slug + "/" + p.Filename,
			FullURL:  "/media/photo/" + slug + "/" + p.Filename,
		}
		pj.UploadedAt = p.UploadedAt.Format(time.RFC3339)
		if p.TakenAt != nil {
			pj.TakenAt = p.TakenAt.Format(time.RFC3339)
		}
		result = append(result, pj)
	}

	return c.JSON(http.StatusOK, result)
}

// ─── Admin API (HTMX — returns HTML fragments) ──────────────────

func (a *App) CreateProject(c echo.Context) error {
	ctx := c.Request().Context()
	name := strings.TrimSpace(c.FormValue("name"))
	slug := strings.TrimSpace(c.FormValue("slug"))
	address := strings.TrimSpace(c.FormValue("address"))
	description := strings.TrimSpace(c.FormValue("description"))

	if name == "" {
		return c.String(http.StatusBadRequest, "Project name is required.")
	}
	// Slug is optional in the form — auto-derive it from the name when blank so
	// users don't have to hand-invent a unique identifier. (DukeCam "add project"
	// used to silently fail on slug collisions — Paul MacVicar, 2026-06-29.)
	if slug == "" {
		slug = slugify(name)
	}
	if slug == "" {
		return c.String(http.StatusBadRequest, "Could not derive a slug from that name — please type one.")
	}
	// The slug becomes a URL segment and a storage directory, so new slugs are
	// held to lowercase letters, digits and dashes. (Older projects keep theirs.)
	if !validSlug(slug) {
		return c.String(http.StatusBadRequest, "Slugs may only use lowercase letters, numbers and dashes (for example \"lakeview-plaza\").")
	}
	if len(name) > 300 || len(address) > 1000 || len(description) > 4000 {
		return c.String(http.StatusBadRequest, "Name, address or description is too long.")
	}

	// The slug column is UNIQUE. Check up front and return a clear, user-facing
	// message instead of a raw 500 that HTMX silently discards on a non-2xx.
	if existing, err := a.db.GetProjectBySlug(ctx, slug); err == nil && existing != nil {
		return c.String(http.StatusConflict,
			fmt.Sprintf("Slug %q is already used by project %q. Enter a different slug.", slug, existing.Name))
	}

	var addrPtr, descPtr *string
	if address != "" {
		addrPtr = &address
	}
	if description != "" {
		descPtr = &description
	}

	project, err := a.db.CreateProject(ctx, name, slug, addrPtr, descPtr)
	if err != nil {
		// Catch a unique-violation race (two adds with the same slug at once).
		if strings.Contains(err.Error(), "23505") || strings.Contains(strings.ToLower(err.Error()), "duplicate") {
			return c.String(http.StatusConflict,
				fmt.Sprintf("Slug %q is already taken — enter a different one.", slug))
		}
		log.Printf("create project error: %v", err)
		return c.String(http.StatusInternalServerError, "Failed to create project.")
	}
	auditLog(c, "project.create", map[string]interface{}{"id": project.ID, "slug": project.Slug})

	// Return HTML fragment for HTMX
	ap := AdminProject{Project: *project, PhotoCount: 0}
	return renderFragment(c, "project-item", ap)
}

// RegisterWorker is called from the project page when a user types a custom name.
// It finds an existing worker with that name (case-insensitive) or creates a new one,
// returning the worker ID so the frontend can switch from the free-text input to a real dropdown entry.
func (a *App) RegisterWorker(c echo.Context) error {
	var body struct {
		Name string `json:"name"`
	}
	if err := c.Bind(&body); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
	}
	name := strings.TrimSpace(body.Name)
	if len(name) < 2 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "name too short"})
	}
	if len(name) > 100 {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "name too long"})
	}

	ctx := c.Request().Context()
	worker, err := a.db.FindWorkerByName(ctx, name)
	if err != nil {
		shortCode := uuid.New().String()[:8]
		worker, err = a.db.CreateWorker(ctx, name, shortCode)
		if err != nil {
			return c.JSON(http.StatusInternalServerError, map[string]string{"error": "failed to register"})
		}
		log.Printf("worker auto-registered: id=%d name=%q", worker.ID, worker.Name)
	}

	return c.JSON(http.StatusOK, map[string]interface{}{
		"id":   worker.ID,
		"name": worker.Name,
	})
}

func (a *App) CreateWorker(c echo.Context) error {
	name := strings.TrimSpace(c.FormValue("name"))
	if name == "" {
		return c.String(http.StatusBadRequest, "Name is required")
	}
	if len(name) > 100 {
		return c.String(http.StatusBadRequest, "Name is too long")
	}

	shortCode := uuid.New().String()[:8]
	worker, err := a.db.CreateWorker(c.Request().Context(), name, shortCode)
	if err != nil {
		log.Printf("create worker error: %v", err)
		return c.String(http.StatusInternalServerError, "Failed to create worker.")
	}
	auditLog(c, "worker.create", map[string]interface{}{"id": worker.ID, "name": worker.Name})

	return renderFragment(c, "worker-item", worker)
}

func (a *App) ToggleProject(c echo.Context) error {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest)
	}

	project, err := a.db.ToggleProjectActive(c.Request().Context(), id)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}

	count := a.db.PhotoCountForProject(c.Request().Context(), id)
	ap := AdminProject{Project: *project, PhotoCount: count}
	return renderFragment(c, "project-item", ap)
}

func (a *App) ToggleWorker(c echo.Context) error {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest)
	}

	worker, err := a.db.ToggleWorkerActive(c.Request().Context(), id)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}

	return renderFragment(c, "worker-item", worker)
}

func (a *App) ProjectQR(c echo.Context) error {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest)
	}

	project, err := a.db.GetProjectByID(c.Request().Context(), id)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}

	url := a.config.BaseURL + "/p/" + project.Slug
	png, err := qrcode.Encode(url, qrcode.Medium, 256)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "QR generation failed")
	}

	c.Response().Header().Set("Content-Disposition",
		fmt.Sprintf(`attachment; filename="qr-%s.png"`, project.Slug))
	return c.Blob(http.StatusOK, "image/png", png)
}

// ─── Update Photo Annotations (JSON) ─────────────────────────────

func (a *App) UpdatePhoto(c echo.Context) error {
	ctx := c.Request().Context()

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid photo id"})
	}

	var body struct {
		Caption *string `json:"caption"`
		Tag     *string `json:"tag"`
	}
	if err := c.Bind(&body); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
	}

	if body.Caption != nil {
		t := truncate(*body.Caption, maxCaptionLen)
		body.Caption = &t
	}

	// Validate tag enum
	if body.Tag != nil && *body.Tag != "" {
		switch *body.Tag {
		case "progress", "before", "after", "issue":
		default:
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid tag value"})
		}
	}

	// Validate photo exists
	if _, err := a.db.GetPhotoByID(ctx, id); err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "photo not found"})
	}

	if err := a.db.UpdatePhotoAnnotations(ctx, id, body.Caption, body.Tag); err != nil {
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "update failed"})
	}

	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// ─── Rotate Photo ────────────────────────────────────────────────

// POST /api/photo/:id/rotate — non-destructive: the rotation is stored and
// applied to the thumbnail and the displayed copy; the original file is never
// rewritten, so rotating can't lose quality or EXIF, and can always be undone.
func (a *App) RotatePhoto(c echo.Context) error {
	ctx := c.Request().Context()

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid photo id"})
	}

	var body struct {
		Direction string `json:"direction"` // "cw", "ccw", or "180"
	}
	if err := c.Bind(&body); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid JSON"})
	}
	delta := map[string]int{"": 90, "cw": 90, "ccw": 270, "180": 180}
	d, ok := delta[body.Direction]
	if !ok {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "direction must be cw, ccw, or 180"})
	}

	photo, err := a.db.GetPhotoByID(ctx, id)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "photo not found"})
	}
	newRot := (photo.Rotation + d) % 360

	w, h := photo.Width, photo.Height
	if d != 180 && w != nil && h != nil {
		w, h = h, w
	}

	// Re-render the thumbnail first, so the UI's cache-busted reload shows the
	// new orientation; only then record it.
	if photo.ThumbPath != nil && *photo.ThumbPath != "" {
		rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		err := renderThumbFile(rctx, photo.StoragePath, *photo.ThumbPath, newRot)
		cancel()
		if err != nil {
			log.Printf("rotate: thumbnail render failed: id=%d err=%v", id, err)
			c.Response().Header().Set("Retry-After", "10")
			return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "rotation failed — try again"})
		}
	}
	if err := a.db.SetPhotoRotation(ctx, id, newRot, w, h); err != nil {
		log.Printf("rotate: db update failed: id=%d err=%v", id, err)
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "rotation failed"})
	}

	log.Printf("rotated photo: id=%d rotation=%d", id, newRot)
	resp := map[string]interface{}{"status": "ok", "rotation": newRot}
	if w != nil && h != nil {
		resp["width"], resp["height"] = *w, *h
	}
	return c.JSON(http.StatusOK, resp)
}

// ─── Delete Photo ────────────────────────────────────────────────

// DELETE /api/photo/:id — staff only. Removes the row, the original, the
// thumbnail and any rotated copies.
func (a *App) DeletePhoto(c echo.Context) error {
	ctx := c.Request().Context()

	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid photo id"})
	}

	photo, err := a.db.GetPhotoByID(ctx, id)
	if err != nil {
		return c.JSON(http.StatusNotFound, map[string]string{"error": "photo not found"})
	}

	if err := a.db.DeletePhoto(ctx, id); err != nil {
		log.Printf("delete photo error: id=%d err=%v", id, err)
		return c.JSON(http.StatusInternalServerError, map[string]string{"error": "delete failed"})
	}
	removePhotoFiles(photo.StoragePath, photo.ThumbPath) // best effort — the row is gone

	auditLog(c, "photo.delete", map[string]interface{}{"id": id, "file": photo.Filename, "project": photo.ProjectID})
	return c.JSON(http.StatusOK, map[string]string{"status": "ok"})
}

// ─── Helpers ─────────────────────────────────────────────────────

func renderFragment(c echo.Context, name string, data interface{}) error {
	renderer := c.Echo().Renderer.(*Renderer)
	var buf bytes.Buffer
	if err := renderer.RenderFragment(&buf, name, data); err != nil {
		return c.String(http.StatusInternalServerError, "render error: "+err.Error())
	}
	return c.HTML(http.StatusOK, buf.String())
}

