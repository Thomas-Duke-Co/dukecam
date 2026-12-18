package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"net/http"
	"os"
	"path/filepath"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/adrium/goheif" // also registers the HEIC/HEIF decoder via image.RegisterFormat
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

// ExtractEXIF reads GPS and DateTime from a JPEG/TIFF upload's EXIF.
func ExtractEXIF(data []byte) EXIFData {
	return exifData(decodeEXIF(data))
}

// decodeEXIF parses the EXIF in a JPEG or TIFF (or a bare TIFF-format EXIF block).
func decodeEXIF(src []byte) *exif.Exif {
	if len(src) == 0 {
		return nil
	}
	x, err := exif.Decode(bytes.NewReader(src))
	if err != nil {
		return nil
	}
	return x
}

func exifData(x *exif.Exif) EXIFData {
	result := EXIFData{}
	if x == nil {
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

func exifOrientationOf(x *exif.Exif) int {
	if x == nil {
		return 1
	}
	t, err := x.Get(exif.Orientation)
	if err != nil {
		return 1
	}
	v, err := t.Int(0)
	if err != nil || v < 1 || v > 8 {
		return 1
	}
	return v
}

// heicEXIF returns the TIFF-format EXIF block a HEIC/HEIF file carries (the
// EXIF readers only understand JPEG/TIFF containers), or nil.
func heicEXIF(data []byte) []byte {
	b, err := goheif.ExtractExif(bytes.NewReader(data))
	if err != nil || len(b) < 8 {
		return nil
	}
	if i := bytes.Index(b[:min(len(b), 16)], []byte("Exif\x00\x00")); i >= 0 {
		b = b[i+6:]
	}
	if !bytes.HasPrefix(b, []byte("II")) && !bytes.HasPrefix(b, []byte("MM")) {
		return nil
	}
	return b
}

// uploadEXIF parses an upload's EXIF for its format.
func uploadEXIF(data []byte, format string) (*exif.Exif, []byte) {
	if format == "heic" || format == "heif" {
		tiff := heicEXIF(data)
		return decodeEXIF(tiff), tiff
	}
	return decodeEXIF(data), nil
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

func init() {
	// goheif's default returns single-image HEICs as a view into libde265's C
	// buffers, which are freed before Decode returns: a use-after-free that can
	// crash the process or leak freed memory into the image. SafeEncoding copies
	// the planes into Go memory. (Grid HEICs, the usual iPhone kind, were
	// already copied, which is why this went unnoticed.)
	goheif.SafeEncoding = true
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
	Orientation    int    // EXIF orientation (1-8)
	rawEXIF        []byte // HEIC only: its TIFF-format EXIF block, carried into the JPEG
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
	x, rawEXIF := uploadEXIF(data, format)
	orientation := exifOrientationOf(x)
	w, h := cfg.Width, cfg.Height
	// EXIF orientations 5-8 transpose the image, so the displayed dimensions
	// are the reverse of the stored ones.
	if orientation >= 5 {
		w, h = h, w
	}
	return &imageInfo{
		Format:         format,
		Ext:            ext,
		Width:          w,
		Height:         h,
		Pixels:         pixels,
		NeedsTranscode: format == "heic" || format == "heif",
		EXIF:           exifData(x),
		Orientation:    orientation,
		rawEXIF:        rawEXIF,
	}, nil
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
	return func() {
		decodeBudget.Release(mp)
		releaseMemorySoon(pixels)
	}, nil
}

var (
	memReleaseMu    sync.Mutex
	memReleaseTimer *time.Timer
)

// releaseMemorySoon hands memory back to the OS 3 s after the last very large
// decode. Go keeps freed heap for reuse, so a few 100 MP images would otherwise
// leave the process holding close to GOMEMLIMIT on a shared host.
func releaseMemorySoon(pixels int64) {
	if pixels < 32_000_000 {
		return
	}
	memReleaseMu.Lock()
	defer memReleaseMu.Unlock()
	if memReleaseTimer != nil {
		memReleaseTimer.Stop()
	}
	memReleaseTimer = time.AfterFunc(3*time.Second, debug.FreeOSMemory)
}

// decodeImageFile decodes a stored image with EXIF orientation applied, inside
// the decode budget. The caller must call release once done with the image.
func decodeImageFile(ctx context.Context, path string) (image.Image, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	cfg, format, err := image.DecodeConfig(f)
	if err != nil {
		return nil, nil, fmt.Errorf("read header: %w", err)
	}
	// Only the allowlisted formats reach a decoder. Uploads can't store anything
	// else, but files from before the upload gate could be, e.g. a TIFF named
	// .jpg (imaging panics on crafted TIFFs: GHSA-q7pp-wcgr-pffx).
	if _, ok := imageFormats[format]; !ok {
		return nil, nil, fmt.Errorf("unsupported stored format %q", format)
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

// transcodeToJPEG converts a HEIC/HEIF upload to JPEG inside the decode
// budget. The image decoder doesn't read HEIC orientation, so it is applied
// here from the file's EXIF; the EXIF block (GPS, capture time, camera) is
// carried into the JPEG with its orientation reset, since the pixels are now
// upright.
func transcodeToJPEG(ctx context.Context, data []byte, info *imageInfo) ([]byte, int, int, error) {
	release, err := acquireDecode(ctx, info.Pixels)
	if err != nil {
		return nil, 0, 0, err
	}
	defer release()
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, 0, 0, fmt.Errorf("decode: %w", err)
	}
	img = applyOrientation(img, info.Orientation)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		return nil, 0, 0, fmt.Errorf("encode: %w", err)
	}
	b := img.Bounds()
	return withEXIF(buf.Bytes(), info.rawEXIF), b.Dx(), b.Dy(), nil
}

// applyOrientation turns stored pixels upright per an EXIF orientation value.
func applyOrientation(img image.Image, o int) image.Image {
	switch o {
	case 2:
		return imaging.FlipH(img)
	case 3:
		return imaging.Rotate180(img)
	case 4:
		return imaging.FlipV(img)
	case 5:
		return imaging.Transpose(img)
	case 6:
		return imaging.Rotate270(img)
	case 7:
		return imaging.Transverse(img)
	case 8:
		return imaging.Rotate90(img)
	}
	return img
}

// withEXIF inserts a TIFF-format EXIF block into a JPEG as an APP1 segment,
// with the orientation set to 1. Returns jpg unchanged if it can't.
func withEXIF(jpg, tiff []byte) []byte {
	if len(tiff) < 8 || len(tiff)+8 > 0xFFFF || len(jpg) < 2 || jpg[0] != 0xFF || jpg[1] != 0xD8 {
		return jpg
	}
	t := append([]byte(nil), tiff...)
	resetEXIFOrientation(t)
	segLen := 2 + 6 + len(t)
	out := make([]byte, 0, len(jpg)+segLen+2)
	out = append(out, 0xFF, 0xD8, 0xFF, 0xE1, byte(segLen>>8), byte(segLen))
	out = append(out, "Exif\x00\x00"...)
	out = append(out, t...)
	return append(out, jpg[2:]...)
}

// resetEXIFOrientation sets the Orientation tag in IFD0 of a TIFF block to 1.
func resetEXIFOrientation(t []byte) {
	var bo binary.ByteOrder
	switch {
	case bytes.HasPrefix(t, []byte("II")):
		bo = binary.LittleEndian
	case bytes.HasPrefix(t, []byte("MM")):
		bo = binary.BigEndian
	default:
		return
	}
	off := int(bo.Uint32(t[4:8]))
	if off < 8 || off+2 > len(t) {
		return
	}
	n := int(bo.Uint16(t[off:]))
	for i := 0; i < n; i++ {
		e := off + 2 + i*12
		if e+12 > len(t) {
			return
		}
		if bo.Uint16(t[e:]) == 0x0112 { // Orientation (SHORT, value inline)
			bo.PutUint16(t[e+8:], 1)
			return
		}
	}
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
