package main

import (
	"context"
	"time"
)

// ApplyHardeningMigrations adds the columns, indexes and tables the Dec 2026
// hardening needs. Every statement is idempotent, like the rest of the schema
// setup, so it is safe on every start.
func (db *DB) ApplyHardeningMigrations(ctx context.Context) error {
	_, err := db.pool.Exec(ctx, `
	-- Per-photo idempotency key sent by clients (upload_id): a retried upload
	-- whose first attempt already landed returns the stored photo instead of a
	-- second copy.
	ALTER TABLE photos ADD COLUMN IF NOT EXISTS client_upload_id VARCHAR(64);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_photos_client_upload_id
		ON photos(client_upload_id) WHERE client_upload_id IS NOT NULL;

	-- Rotation is stored, not burned into the original: clockwise degrees
	-- (0/90/180/270) applied to the thumbnail and the displayed copy.
	ALTER TABLE photos ADD COLUMN IF NOT EXISTS rotation SMALLINT NOT NULL DEFAULT 0;

	-- The project page lists a project's photos newest-first.
	CREATE INDEX IF NOT EXISTS idx_photos_project_uploaded ON photos(project_id, uploaded_at DESC);

	ALTER TABLE inspection_photos ADD COLUMN IF NOT EXISTS client_upload_id VARCHAR(64);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_insp_photos_client_upload_id
		ON inspection_photos(client_upload_id) WHERE client_upload_id IS NOT NULL;

	-- Ad-hoc items added offline carry the client's id, so a replay whose
	-- response was lost doesn't add the item twice.
	ALTER TABLE inspection_adhoc_items ADD COLUMN IF NOT EXISTS client_id VARCHAR(64);
	CREATE UNIQUE INDEX IF NOT EXISTS idx_adhoc_items_client_id
		ON inspection_adhoc_items(inspection_id, client_id) WHERE client_id IS NOT NULL;

	-- PropertyOS lists completed inspections by building.
	CREATE INDEX IF NOT EXISTS idx_inspections_building ON inspections(building_id);

	-- FYXT work orders created from inspections: who asked, and the job it made.
	-- request_hash dedupes a double-submit or a retry after a slow response.
	CREATE TABLE IF NOT EXISTS work_orders (
		id SERIAL PRIMARY KEY,
		inspection_id INTEGER NOT NULL REFERENCES inspections(id) ON DELETE CASCADE,
		request_hash VARCHAR(64) NOT NULL,
		fyxt_job_id BIGINT,
		fyxt_url TEXT,
		created_by VARCHAR(320),
		created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
	);
	CREATE INDEX IF NOT EXISTS idx_work_orders_inspection ON work_orders(inspection_id, request_hash);
	`)
	return err
}

// ─── Photos ──────────────────────────────────────────────────────

// GetPhotoIDByUploadID finds a photo already stored under a client upload_id.
func (db *DB) GetPhotoIDByUploadID(ctx context.Context, uploadID string) (int, string, error) {
	var id int
	var filename string
	err := db.pool.QueryRow(ctx,
		`SELECT id, filename FROM photos WHERE client_upload_id = $1`, uploadID).Scan(&id, &filename)
	return id, filename, err
}

// photoMedia is what the media routes need to serve a project photo.
type photoMedia struct {
	ID          int
	ProjectSlug string
	StoragePath string
	ThumbPath   *string
	Rotation    int
}

// GetPhotoMedia looks a photo up by its stored filename (unique per photo).
func (db *DB) GetPhotoMedia(ctx context.Context, filename string) (*photoMedia, error) {
	var m photoMedia
	err := db.pool.QueryRow(ctx, `
		SELECT ph.id, pr.slug, ph.storage_path, ph.thumb_path, ph.rotation
		FROM photos ph JOIN projects pr ON pr.id = ph.project_id
		WHERE ph.filename = $1
		ORDER BY ph.id LIMIT 1`, filename).Scan(&m.ID, &m.ProjectSlug, &m.StoragePath, &m.ThumbPath, &m.Rotation)
	if err != nil {
		return nil, err
	}
	return &m, nil
}

// SetPhotoRotation stores a photo's rotation and its displayed dimensions.
func (db *DB) SetPhotoRotation(ctx context.Context, id, rotation int, width, height *int) error {
	_, err := db.pool.Exec(ctx,
		`UPDATE photos SET rotation = $2, width = COALESCE($3, width), height = COALESCE($4, height) WHERE id = $1`,
		id, rotation, width, height)
	return err
}

// ─── Inspection photos ───────────────────────────────────────────

// GetInspectionPhotoIDByUploadID finds an inspection photo stored under upload_id.
func (db *DB) GetInspectionPhotoIDByUploadID(ctx context.Context, uploadID string) (int, error) {
	var id int
	err := db.pool.QueryRow(ctx,
		`SELECT id FROM inspection_photos WHERE client_upload_id = $1`, uploadID).Scan(&id)
	return id, err
}

// SetInspectionPhotoThumb records a thumbnail made after the fact (backfill).
func (db *DB) SetInspectionPhotoThumb(ctx context.Context, id int, thumbPath string) error {
	_, err := db.pool.Exec(ctx, `UPDATE inspection_photos SET thumb_path = $2 WHERE id = $1`, id, thumbPath)
	return err
}

// ─── Thumbnail backfill ──────────────────────────────────────────

type thumbCandidate struct {
	ID          int
	Inspection  bool
	StoragePath string
	ThumbPath   *string
	Rotation    int
}

// ListThumbCandidates returns every photo with its expected thumbnail, newest
// first, for the backfill to check against the disk.
func (db *DB) ListThumbCandidates(ctx context.Context) ([]thumbCandidate, error) {
	rows, err := db.pool.Query(ctx, `
		SELECT id, false, storage_path, thumb_path, rotation, uploaded_at FROM photos
		UNION ALL
		SELECT id, true, storage_path, thumb_path, 0, created_at FROM inspection_photos
		ORDER BY 6 DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []thumbCandidate
	for rows.Next() {
		var t thumbCandidate
		var at time.Time
		if err := rows.Scan(&t.ID, &t.Inspection, &t.StoragePath, &t.ThumbPath, &t.Rotation, &at); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// ─── Inspection templates: protect history ───────────────────────

// CountResponsesUsing reports how many recorded inspection answers reference a
// template, category or item. Deleting those would cascade into past
// inspections, so the admin delete refuses while this is non-zero.
func (db *DB) CountResponsesUsing(ctx context.Context, kind string, id int) (int, error) {
	var q string
	switch kind {
	case "template":
		q = `SELECT COUNT(*) FROM inspection_responses r
		     JOIN inspection_template_items i ON i.id = r.item_id
		     JOIN inspection_template_categories c ON c.id = i.category_id
		     WHERE c.template_id = $1`
	case "category":
		q = `SELECT COUNT(*) FROM inspection_responses r
		     JOIN inspection_template_items i ON i.id = r.item_id
		     WHERE i.category_id = $1`
	default:
		q = `SELECT COUNT(*) FROM inspection_responses WHERE item_id = $1`
	}
	var n int
	err := db.pool.QueryRow(ctx, q, id).Scan(&n)
	return n, err
}

// ─── Work orders ─────────────────────────────────────────────────

type workOrderRecord struct {
	FyxtJobID int64
	FyxtURL   string
	CreatedAt time.Time
}

// FindRecentWorkOrder returns a work order created for the same inspection and
// request within the window (a double-submit or a retry), if any.
func (db *DB) FindRecentWorkOrder(ctx context.Context, inspectionID int, requestHash string, within time.Duration) (*workOrderRecord, error) {
	var r workOrderRecord
	var url *string
	var job *int64
	err := db.pool.QueryRow(ctx, `
		SELECT fyxt_job_id, fyxt_url, created_at FROM work_orders
		WHERE inspection_id = $1 AND request_hash = $2 AND created_at > NOW() - $3::interval
		  AND fyxt_job_id IS NOT NULL
		ORDER BY created_at DESC LIMIT 1`,
		inspectionID, requestHash, within.String()).Scan(&job, &url, &r.CreatedAt)
	if err != nil {
		return nil, err
	}
	if job != nil {
		r.FyxtJobID = *job
	}
	if url != nil {
		r.FyxtURL = *url
	}
	return &r, nil
}

// InsertWorkOrder records a created FYXT job.
func (db *DB) InsertWorkOrder(ctx context.Context, inspectionID int, requestHash string, jobID int64, url, createdBy string) error {
	_, err := db.pool.Exec(ctx, `
		INSERT INTO work_orders (inspection_id, request_hash, fyxt_job_id, fyxt_url, created_by)
		VALUES ($1, $2, $3, $4, $5)`, inspectionID, requestHash, jobID, url, createdBy)
	return err
}

// GetAdhocItemIDByClientID finds an ad-hoc item created earlier with this client id.
func (db *DB) GetAdhocItemIDByClientID(ctx context.Context, inspectionID int, clientID string) (int, error) {
	var id int
	err := db.pool.QueryRow(ctx,
		`SELECT id FROM inspection_adhoc_items WHERE inspection_id = $1 AND client_id = $2`,
		inspectionID, clientID).Scan(&id)
	return id, err
}
