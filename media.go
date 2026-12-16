package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

// Media is served by database lookup, never by matching the URL against the
// filesystem: the URL's slug and filename only select a row, and the file
// served is the row's own storage path. Only image types are served, always
// with an explicit image Content-Type plus nosniff and a sandbox CSP, so an
// uploaded file can never be rendered as a page on this site.

// GET /media/photo/:slug/:filename — full-size photo (the rotated display copy
// when the photo has been rotated; ?original=1 for the untouched original).
func (a *App) ServePhoto(c echo.Context) error {
	m, err := a.lookupPhotoMedia(c)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}
	path := m.StoragePath
	if m.Rotation != 0 && m.ThumbPath != nil && *m.ThumbPath != "" && c.QueryParam("original") == "" {
		if p, err := a.ensureRotatedCopy(c.Request().Context(), m); err == nil {
			path = p
		} else {
			log.Printf("rotated copy unavailable for photo %d: %v", m.ID, err)
		}
	}
	return serveMediaFile(c, path)
}

// GET /media/thumb/:slug/:filename — thumbnail, falling back to the full-size
// photo (and queueing a render) when the thumbnail doesn't exist yet.
func (a *App) ServeThumb(c echo.Context) error {
	m, err := a.lookupPhotoMedia(c)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}
	if m.ThumbPath != nil && *m.ThumbPath != "" {
		if _, err := os.Stat(*m.ThumbPath); err == nil {
			return serveMediaFile(c, *m.ThumbPath)
		}
		a.thumbs.Enqueue(m.StoragePath, *m.ThumbPath, m.Rotation)
	}
	return serveMediaFile(c, m.StoragePath)
}

func (a *App) lookupPhotoMedia(c echo.Context) (*photoMedia, error) {
	m, err := a.db.GetPhotoMedia(c.Request().Context(), c.Param("filename"))
	if err != nil {
		return nil, err
	}
	if m.ProjectSlug != c.Param("slug") {
		return nil, echo.ErrNotFound
	}
	return m, nil
}

// serveMediaFile serves one stored image with the inert-media headers.
// Anything that isn't one of our image types is refused, not downloaded.
func serveMediaFile(c echo.Context, path string) error {
	ct, ok := contentTypeForPath(path)
	if !ok {
		return echo.NewHTTPError(http.StatusNotFound)
	}
	f, err := os.Open(path)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || st.IsDir() {
		return echo.NewHTTPError(http.StatusNotFound)
	}
	setMediaHeaders(c, ct)
	http.ServeContent(c.Response(), c.Request(), "", st.ModTime(), f)
	return nil
}

// rotatedRenders serialises renders of the same display copy, so several
// viewers opening a freshly rotated photo don't each decode it.
var rotatedRenders sync.Map // path → *sync.Mutex

// ensureRotatedCopy returns the rotated display copy, rendering it on first use.
func (a *App) ensureRotatedCopy(ctx context.Context, m *photoMedia) (string, error) {
	dst := rotatedPath(*m.ThumbPath, m.Rotation)
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	muAny, _ := rotatedRenders.LoadOrStore(dst, &sync.Mutex{})
	mu := muAny.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()
	if _, err := os.Stat(dst); err == nil {
		return dst, nil
	}
	rctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	if err := renderRotatedFile(rctx, m.StoragePath, dst, m.Rotation); err != nil {
		return "", err
	}
	return dst, nil
}

// GET /api/inspections/photos/:id — serve the full-size inspection photo.
func (a *App) ServeInspectionPhoto(c echo.Context) error {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid photo id")
	}
	photo, err := a.db.GetInspectionPhotoByID(c.Request().Context(), id)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "photo not found")
	}
	return serveMediaFile(c, photo.StoragePath)
}

// GET /api/inspections/photos/:id/thumb — thumbnail, falling back to full size.
func (a *App) ServeInspectionPhotoThumb(c echo.Context) error {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid photo id")
	}
	photo, err := a.db.GetInspectionPhotoByID(c.Request().Context(), id)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "photo not found")
	}
	if photo.ThumbPath != nil && *photo.ThumbPath != "" {
		if _, err := os.Stat(*photo.ThumbPath); err == nil {
			return serveMediaFile(c, *photo.ThumbPath)
		}
		a.thumbs.Enqueue(photo.StoragePath, *photo.ThumbPath, 0)
	}
	return serveMediaFile(c, photo.StoragePath)
}
