package main

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// backfillThumbnails compares every photo's thumbnail with the disk and queues
// the missing ones, up to max per pass. Thumbnails go missing when the queue was
// full, when the container restarted with renders pending, or (inspection
// photos from the old offline sync) when none was ever made; those get a
// thumbnail path assigned here.
func (a *App) backfillThumbnails(ctx context.Context, max int) (queued, checked int, err error) {
	cands, err := a.db.ListThumbCandidates(ctx)
	if err != nil {
		return 0, 0, err
	}
	for _, t := range cands {
		if queued >= max || ctx.Err() != nil {
			break
		}
		checked++
		if _, ok := contentTypeForPath(t.StoragePath); !ok {
			continue // not an image type we serve; nothing to thumbnail
		}
		if _, err := os.Stat(t.StoragePath); err != nil {
			continue // original missing
		}
		thumb := ""
		switch {
		case t.ThumbPath != nil && *t.ThumbPath != "":
			thumb = *t.ThumbPath
			if _, err := os.Stat(thumb); err == nil {
				continue
			}
		case t.Inspection:
			rel, err := filepath.Rel(a.config.StoragePath, t.StoragePath)
			if err != nil || strings.HasPrefix(rel, "..") {
				continue
			}
			thumb = filepath.Join(a.config.ThumbPath, rel)
			if err := a.db.SetInspectionPhotoThumb(ctx, t.ID, thumb); err != nil {
				log.Printf("backfill: set thumb path for inspection photo %d: %v", t.ID, err)
				continue
			}
		default:
			continue
		}
		if a.thumbs.Enqueue(t.StoragePath, thumb, t.Rotation) {
			queued++
		}
	}
	return queued, checked, nil
}

// runThumbBackfill runs a pass shortly after start, then every interval.
func (a *App) runThumbBackfill(ctx context.Context, interval time.Duration) {
	timer := time.NewTimer(2 * time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		queued, checked, err := a.backfillThumbnails(ctx, 500)
		switch {
		case err != nil:
			log.Printf("thumbnail backfill failed: %v", err)
		case queued > 0:
			log.Printf("thumbnail backfill: queued %d missing thumbnail(s) after checking %d photos", queued, checked)
		}
		next := interval
		if queued >= 500 {
			next = 5 * time.Minute // more to do: come back soon
		}
		timer.Reset(next)
	}
}
