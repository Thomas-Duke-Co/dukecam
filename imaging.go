package main

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/adrium/goheif" // registers the HEIC/HEIF decoder via image.RegisterFormat
	"github.com/disintegration/imaging"
	"github.com/rwcarlsen/goexif/exif"
	_ "golang.org/x/image/webp" // registers the WebP decoder (thumbnails for WebP uploads)
	"golang.org/x/sync/semaphore"
)

// EXIFData holds extracted GPS and timestamp from image EXIF.
type EXIFData struct {
	Lat     *float64
	Lng     *float64
	TakenAt *time.Time
}

// ExtractEXIF reads GPS and DateTime from EXIF data.
func ExtractEXIF(data []byte) EXIFData {
	result := EXIFData{}

	x, err := exif.Decode(bytes.NewReader(data))
	if err != nil {
		return result
	}
	if dt, err := x.DateTime(); err == nil {
		result.TakenAt = &dt
	}
	if lat, lng, err := x.LatLong(); err == nil {
		result.Lat = &lat
		result.Lng = &lng
	}
	return result
}

// LooksLikeImage reports whether data starts with the signature of an image
// format a phone or camera uploads (JPEG, PNG, GIF, WebP, BMP, TIFF, or an
// ISO-BMFF image: HEIC/HEIF/AVIF). It only reads magic bytes, so it is cheap.
// inspectImage applies the stricter allowlist; this is the first, cheap gate.
//
// Guard against clients that post placeholder text as the file: from Aug to
// Oct 2026 the service worker's background sync read a renamed queue field
// and uploaded new Blob([undefined]) - the 9 bytes "undefined" - which was
// then stored raw as a "photo" (12 junk rows).
func LooksLikeImage(data []byte) bool {
	if len(data) < 12 {
		return false
	}
	switch http.DetectContentType(data) {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/bmp", "image/avif":
		return true
	}
	if bytes.HasPrefix(data, []byte("II*\x00")) || bytes.HasPrefix(data, []byte("MM\x00*")) {
		return true // TIFF
	}
	if string(data[4:8]) == "ftyp" {
		switch string(data[8:12]) {
		case "heic", "heix", "hevc", "hevx", "heim", "heis", "mif1", "msf1", "avif", "avis":
			return true
		}
	}
	return false
}

// ─── What we accept ──────────────────────────────────────────────

// imageFormats is the allowlist: decoder format name → stored extension.
// HEIC/HEIF can't be shown by most browsers, so they are converted to JPEG.
var imageFormats = map[string]string{
	"jpeg": ".jpg",
	"png":  ".png",
	"gif":  ".gif",
	"webp": ".webp",
	"heic": ".jpg",
	"heif": ".jpg",
}

// mediaTypes maps a stored extension to the Content-Type it is served with.
// Files with any other extension are never served inline.
var mediaTypes = map[string]string{
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".png":  "image/png",
	".gif":  "image/gif",
	".webp": "image/webp",
}

func contentTypeForPath(path string) (string, bool) {
	ct, ok := mediaTypes[strings.ToLower(filepath.Ext(path))]
	return ct, ok
}

// Limits for uploads. maxImagePixels stops "pixel bombs": a small file that
// declares enormous dimensions and would need gigabytes to decode. Real photos
// top out around 50 MP (phones) to 100 MP (medium-format cameras).
var (
	maxImagePixels int64 = 100_000_000
	maxImageSide         = 30000
)

// uploadError is a handled rejection with the HTTP status to answer with.
type uploadError struct {
	Status int
	Msg    string
}

func (e *uploadError) Error() string { return e.Msg }

func badUpload(status int, format string, args ...interface{}) *uploadError {
	return &uploadError{Status: status, Msg: fmt.Sprintf(format, args...)}
}

// imageInfo describes an accepted upload. Nothing here required decoding pixels.
type imageInfo struct {
	Format         string // decoder name: jpeg, png, gif, webp, heic, heif
	Ext            string // extension the stored file gets (from the format, never the client)
	Width, Height  int    // as displayed (EXIF orientation applied)
	Pixels         int64
	NeedsTranscode bool // HEIC/HEIF → JPEG
	EXIF           EXIFData
}

const supportedFormats = "JPEG, PNG, WebP, GIF or HEIC"

// inspectImage is the one gate every upload path goes through. It checks the
// bytes really are an image we accept, within the size and pixel limits, using
// only the file header.
func inspectImage(data []byte, maxBytes int) (*imageInfo, *uploadError) {
	if len(data) == 0 {
		return nil, badUpload(http.StatusBadRequest, "empty file")
	}
	if len(data) > maxBytes {
		return nil, badUpload(http.StatusRequestEntityTooLarge, "file too large (max %dMB)", maxBytes/(1024*1024))
	}
	if !LooksLikeImage(data) {
		return nil, badUpload(http.StatusUnsupportedMediaType, "file is not an image (%s only)", supportedFormats)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, badUpload(http.StatusUnsupportedMediaType, "unreadable or unsupported image (%s only)", supportedFormats)
	}
	ext, ok := imageFormats[format]
	if !ok {
		return nil, badUpload(http.StatusUnsupportedMediaType, "%s images aren't accepted (%s only)", strings.ToUpper(format), supportedFormats)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 {
		return nil, badUpload(http.StatusUnsupportedMediaType, "image has no dimensions")
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > maxImagePixels || cfg.Width > maxImageSide || cfg.Height > maxImageSide {
		return nil, badUpload(http.StatusRequestEntityTooLarge, "image too large: %dx%d (%.0f megapixels; max %d)",
			cfg.Width, cfg.Height, float64(pixels)/1e6, maxImagePixels/1_000_000)
	}
	w, h := cfg.Width, cfg.Height
	// EXIF orientations 5-8 transpose the image, so the displayed dimensions
	// are the reverse of the stored ones.
	if o := exifOrientation(data); o >= 5 && o <= 8 {
		w, h = h, w
	}
	return &imageInfo{
		Format:         format,
		Ext:            ext,
		Width:          w,
		Height:         h,
		Pixels:         pixels,
		NeedsTranscode: format == "heic" || format == "heif",
		EXIF:           ExtractEXIF(data),
	}, nil
}

// exifOrientation returns the EXIF orientation tag, defaulting to 1 (normal)
// when absent or unreadable.
func exifOrientation(data []byte) int {
	x, err := exif.Decode(bytes.NewReader(data))
	if err != nil {
		return 1
	}
	t, err := x.Get(exif.Orientation)
	if err != nil {
		return 1
	}
	v, err := t.Int(0)
	if err != nil {
		return 1
	}
	return v
}

// ─── Decoding under a memory budget ──────────────────────────────

// decodeBudget caps how many megapixels are being decoded at once across the
// whole process (thumbnails, HEIC conversion, rotated copies). A decoded image
// costs roughly 4-6 bytes per pixel, so 64 MP ≈ 400 MB.
var (
	decodeBudgetMP int64 = 64
	decodeBudget         = semaphore.NewWeighted(64)
)

// setDecodeBudgetMP resizes the budget. Call once at startup, before any decode.
func setDecodeBudgetMP(mp int64) {
	if mp < 8 {
		mp = 8
	}
	decodeBudgetMP = mp
	decodeBudget = semaphore.NewWeighted(mp)
}

// acquireDecode reserves budget for an image of the given size and returns the
// release func. An image bigger than the whole budget takes all of it.
func acquireDecode(ctx context.Context, pixels int64) (func(), error) {
	mp := (pixels + 999_999) / 1_000_000
	if mp < 1 {
		mp = 1
	}
	if mp > decodeBudgetMP {
		mp = decodeBudgetMP
	}
	if err := decodeBudget.Acquire(ctx, mp); err != nil {
		return nil, fmt.Errorf("waiting for decode budget: %w", err)
	}
	return func() { decodeBudget.Release(mp) }, nil
}

// decodeImageFile decodes a stored image with EXIF orientation applied, inside
// the decode budget. The caller must call release once done with the image.
func decodeImageFile(ctx context.Context, path string) (image.Image, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		return nil, nil, fmt.Errorf("read header: %w", err)
	}
	pixels := int64(cfg.Width) * int64(cfg.Height)
	if pixels > maxImagePixels {
		return nil, nil, fmt.Errorf("image too large to decode (%dx%d)", cfg.Width, cfg.Height)
	}
	release, err := acquireDecode(ctx, pixels)
	if err != nil {
		return nil, nil, err
	}
	if _, err := f.Seek(0, 0); err != nil {
		release()
		return nil, nil, err
	}
	img, err := imaging.Decode(f, imaging.AutoOrientation(true))
	if err != nil {
		release()
		return nil, nil, fmt.Errorf("decode: %w", err)
	}
	return img, release, nil
}

// rotateCW turns an image clockwise by 0/90/180/270 degrees.
func rotateCW(img image.Image, degrees int) image.Image {
	switch ((degrees % 360) + 360) % 360 {
	case 90:
		return imaging.Rotate270(img) // imaging rotates counter-clockwise
	case 180:
		return imaging.Rotate180(img)
	case 270:
		return imaging.Rotate90(img)
	}
	return img
}

// thumbQualityFor picks JPEG quality by destination; PNG thumbs stay lossless.
func thumbQualityFor(path string) int {
	if strings.ToLower(filepath.Ext(path)) == ".png" {
		return 0
	}
	return 80
}

// renderThumbFile writes the 400x400-bounded thumbnail for a stored original,
// with EXIF orientation and any user rotation applied.
func renderThumbFile(ctx context.Context, src, dst string, rotation int) error {
	img, release, err := decodeImageFile(ctx, src)
	if err != nil {
		return err
	}
	defer release()
	thumb := imaging.Fit(rotateCW(img, rotation), 400, 400, imaging.Lanczos)
	return SaveImage(thumb, dst, thumbQualityFor(dst))
}

// renderRotatedFile writes a full-size, rotated display copy of an original.
// The original itself is never modified.
func renderRotatedFile(ctx context.Context, src, dst string, rotation int) error {
	img, release, err := decodeImageFile(ctx, src)
	if err != nil {
		return err
	}
	defer release()
	return SaveImage(rotateCW(img, rotation), dst, 92)
}

// transcodeToJPEG decodes an upload (HEIC/HEIF) inside the decode budget and
// returns it as JPEG bytes.
func transcodeToJPEG(ctx context.Context, data []byte, pixels int64) ([]byte, int, int, error) {
	release, err := acquireDecode(ctx, pixels)
	if err != nil {
		return nil, 0, 0, err
	}
	defer release()
	img, err := imaging.Decode(bytes.NewReader(data), imaging.AutoOrientation(true))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("decode: %w", err)
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		return nil, 0, 0, fmt.Errorf("encode: %w", err)
	}
	b := img.Bounds()
	return buf.Bytes(), b.Dx(), b.Dy(), nil
}

// ─── Writing files ───────────────────────────────────────────────

// writeFileAtomic writes data to a temp file in the destination directory and
// renames it into place, so readers never see a half-written file.
func writeFileAtomic(path string, write func(f *os.File) error) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp: %w", err)
	}
	tmpName := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			tmp.Close()
			os.Remove(tmpName)
		}
	}()
	if err := write(tmp); err != nil {
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	ok = true
	return nil
}

// SaveImage writes an image to disk as JPEG or PNG based on the extension.
func SaveImage(img image.Image, path string, quality int) error {
	return writeFileAtomic(path, func(f *os.File) error {
		if strings.ToLower(filepath.Ext(path)) == ".png" {
			return png.Encode(f, img)
		}
		if quality <= 0 {
			quality = 85
		}
		return jpeg.Encode(f, img, &jpeg.Options{Quality: quality})
	})
}

// SaveRaw writes the upload byte-for-byte.
func SaveRaw(data []byte, path string) error {
	return writeFileAtomic(path, func(f *os.File) error {
		_, err := f.Write(data)
		return err
	})
}

// safeJoin joins elements under base and refuses anything that would land
// outside it (e.g. a project slug containing "..").
func safeJoin(base string, elems ...string) (string, error) {
	p := filepath.Join(append([]string{base}, elems...)...)
	rel, err := filepath.Rel(base, p)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes storage root")
	}
	return p, nil
}

// rotatedPath is where the full-size display copy of a rotated photo lives:
// next to its thumbnail, named by the rotation, so the original is untouched.
func rotatedPath(thumbPath string, rotation int) string {
	ext := filepath.Ext(thumbPath)
	return fmt.Sprintf("%s.r%d%s", thumbPath, rotation, ext)
}
