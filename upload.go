package main

import (
	"context"
	"errors"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/labstack/echo/v4"
)

// ─── Shared upload pipeline ──────────────────────────────────────
//
// Every way a photo enters DukeCam goes through here: the worker upload
// (/api/upload), PropertyOS ingest, the four inspection photo endpoints and the
// offline inspection sync. One path means one set of rules: only real images,
// size and pixel limits, the stored extension taken from the detected format,
// files written atomically under the storage root, thumbnails off the request
// path, and per-photo idempotency via upload_id.

// readUpload reads a multipart file, refusing anything over maxBytes without
// reading the rest.
func readUpload(file *multipart.FileHeader, maxBytes int) ([]byte, *uploadError) {
	if file.Size > int64(maxBytes) {
		return nil, badUpload(http.StatusRequestEntityTooLarge, "file too large (max %dMB)", maxBytes/(1024*1024))
	}
	src, err := file.Open()
	if err != nil {
		return nil, badUpload(http.StatusBadRequest, "cannot open file")
	}
	defer src.Close()
	data, err := io.ReadAll(io.LimitReader(src, int64(maxBytes)+1))
	if err != nil {
		return nil, badUpload(http.StatusBadRequest, "cannot read file")
	}
	if len(data) > maxBytes {
		return nil, badUpload(http.StatusRequestEntityTooLarge, "file too large (max %dMB)", maxBytes/(1024*1024))
	}
	return data, nil
}

var uploadIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{8,64}$`)

// cleanUploadID returns the client's per-photo idempotency key, or nil when it
// is absent or malformed (a malformed key is ignored, not an error).
func cleanUploadID(s string) *string {
	s = strings.TrimSpace(s)
	if !uploadIDPattern.MatchString(s) {
		return nil
	}
	return &s
}

// storedFile is an image saved to disk, not yet recorded in the database.
type storedFile struct {
	Filename    string
	StoragePath string
	ThumbPath   string
	Width       int
	Height      int
	Size        int
	EXIF        EXIFData
}

// saveImage validates data and writes it under relDir (e.g. "<slug>/2026/12/16").
// The thumbnail is queued; if it is lost, the backfill makes it later.
func (a *App) saveImage(ctx context.Context, data []byte, relDir string) (*storedFile, *uploadError) {
	info, uerr := inspectImage(data, a.config.MaxUploadMB*1024*1024)
	if uerr != nil {
		return nil, uerr
	}
	name := strings.ReplaceAll(uuid.New().String(), "-", "") + info.Ext
	photoPath, err := safeJoin(a.config.StoragePath, relDir, name)
	if err != nil {
		return nil, badUpload(http.StatusBadRequest, "invalid storage location")
	}
	thumbPath, err := safeJoin(a.config.ThumbPath, relDir, name)
	if err != nil {
		return nil, badUpload(http.StatusBadRequest, "invalid storage location")
	}

	out := data
	w, h := info.Width, info.Height
	if info.NeedsTranscode {
		tctx, cancel := context.WithTimeout(ctx, 60*time.Second)
		jpg, tw, th, err := transcodeToJPEG(tctx, data, info.Pixels)
		cancel()
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil, badUpload(http.StatusServiceUnavailable, "server busy converting photos — retry shortly")
			}
			log.Printf("HEIC conversion failed: %v", err)
			return nil, badUpload(http.StatusUnsupportedMediaType, "could not read this HEIC photo")
		}
		out, w, h = jpg, tw, th
	}
	if err := SaveRaw(out, photoPath); err != nil {
		log.Printf("save photo error: %v", err)
		return nil, badUpload(http.StatusInternalServerError, "save failed")
	}
	a.thumbs.Enqueue(photoPath, thumbPath, 0)
	return &storedFile{
		Filename:    name,
		StoragePath: photoPath,
		ThumbPath:   thumbPath,
		Width:       w,
		Height:      h,
		Size:        len(out),
		EXIF:        info.EXIF,
	}, nil
}

// removeFiles deletes files best-effort (cleanup after a failed insert or a delete).
func removeFiles(paths ...string) {
	for _, p := range paths {
		if p == "" {
			continue
		}
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			log.Printf("remove file warning: %s: %v", p, err)
		}
	}
}

// removePhotoFiles deletes a project photo's original, thumbnail and any
// rotated display copies.
func removePhotoFiles(storagePath string, thumbPath *string) {
	removeFiles(storagePath)
	if thumbPath != nil && *thumbPath != "" {
		removeFiles(*thumbPath, rotatedPath(*thumbPath, 90), rotatedPath(*thumbPath, 180), rotatedPath(*thumbPath, 270))
	}
}

// dateDir is the per-day storage subdirectory.
func dateDir() string { return time.Now().Format("2006/01/02") }

// isUniqueViolation reports a Postgres unique-constraint error.
func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// failUpload writes a rejected upload: JSON for API callers, plain text for
// htmx. 429/503 carry Retry-After so clients back off.
func failUpload(c echo.Context, uerr *uploadError) error {
	if uerr.Status == http.StatusServiceUnavailable || uerr.Status == http.StatusTooManyRequests {
		c.Response().Header().Set("Retry-After", "10")
	}
	if c.Request().Header.Get("HX-Request") != "" {
		return c.String(uerr.Status, uerr.Msg)
	}
	return c.JSON(uerr.Status, map[string]string{"error": uerr.Msg})
}
