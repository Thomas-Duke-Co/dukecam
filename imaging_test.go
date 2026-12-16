package main

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// makeJPEG builds an in-memory JPEG of the given size.
func makeJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 92}); err != nil {
		t.Fatalf("encode fixture: %v", err)
	}
	return buf.Bytes()
}

// inspectImage must report correct dimensions from the header alone, and must
// not ask for a transcode on ordinary JPEG.
func TestInspectImageReadsHeaderOnly(t *testing.T) {
	data := makeJPEG(t, 640, 480)
	info, uerr := inspectImage(data, 50<<20)
	if uerr != nil {
		t.Fatalf("inspectImage: %v", uerr)
	}
	if info.NeedsTranscode {
		t.Error("JPEG should not need transcoding")
	}
	if info.Width != 640 || info.Height != 480 || info.Ext != ".jpg" || info.Format != "jpeg" {
		t.Errorf("got %dx%d ext=%s format=%s, want 640x480 .jpg jpeg", info.Width, info.Height, info.Ext, info.Format)
	}
}

// Storing the upload verbatim must preserve every byte — this is the property
// that makes stored photos true originals.
func TestSaveRawPreservesBytesExactly(t *testing.T) {
	data := makeJPEG(t, 320, 240)
	path := filepath.Join(t.TempDir(), "sub", "orig.jpg")

	if err := SaveRaw(data, path); err != nil {
		t.Fatalf("SaveRaw: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Errorf("stored bytes differ from upload: got %d bytes, want %d", len(got), len(data))
	}
	// Atomic write: no temp files left behind.
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("expected only the stored file in the directory, found %d entries", len(entries))
	}
}

func thumbDims(t *testing.T, path string) (int, int) {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open thumb: %v", err)
	}
	defer f.Close()
	cfg, _, err := image.DecodeConfig(f)
	if err != nil {
		t.Fatalf("decode thumb: %v", err)
	}
	return cfg.Width, cfg.Height
}

// The thumbnail is bounded to 400x400 with aspect preserved, and a stored
// rotation is applied to it without touching the original.
func TestRenderThumbFileWithRotation(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "orig.jpg")
	data := makeJPEG(t, 1200, 600)
	if err := SaveRaw(data, src); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "thumbs", "t.jpg")
	if err := renderThumbFile(context.Background(), src, dst, 0); err != nil {
		t.Fatalf("renderThumbFile: %v", err)
	}
	if w, h := thumbDims(t, dst); w != 400 || h != 200 {
		t.Errorf("thumb = %dx%d, want 400x200", w, h)
	}
	if err := renderThumbFile(context.Background(), src, dst, 90); err != nil {
		t.Fatalf("renderThumbFile rotated: %v", err)
	}
	if w, h := thumbDims(t, dst); w != 200 || h != 400 {
		t.Errorf("rotated thumb = %dx%d, want 200x400", w, h)
	}
	got, _ := os.ReadFile(src)
	if !bytes.Equal(got, data) {
		t.Error("the original must never be modified by rotation")
	}
}

// Enqueue renders from files on disk; Shutdown waits for queued work.
func TestThumbQueueRendersFromDisk(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "orig.jpg")
	if err := SaveRaw(makeJPEG(t, 800, 800), src); err != nil {
		t.Fatal(err)
	}
	q := NewThumbQueue(2, 64)
	paths := make([]string, 12)
	for i := range paths {
		paths[i] = filepath.Join(dir, "t", string(rune('a'+i))+".jpg")
		if !q.Enqueue(src, paths[i], 0) {
			t.Fatalf("enqueue %d refused", i)
		}
	}
	q.Shutdown(context.Background())
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("thumbnail missing for %s: %v", filepath.Base(p), err)
		}
	}
}

// Empty paths are refused; a full queue refuses instead of blocking.
func TestThumbQueueRefusesEmptyAndFull(t *testing.T) {
	q := NewThumbQueue(1, 1)
	defer q.Shutdown(context.Background())
	if q.Enqueue("", "x.jpg", 0) || q.Enqueue("x.jpg", "", 0) {
		t.Error("empty paths must be refused")
	}
	// The source doesn't exist, so the worker finishes each job immediately; the
	// point is that Enqueue never blocks no matter how many are offered.
	done := make(chan struct{})
	go func() {
		for i := 0; i < 500; i++ {
			q.Enqueue("/nonexistent/src.jpg", filepath.Join(t.TempDir(), string(rune('a'+i%26))+".jpg"), 0)
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Enqueue blocked")
	}
}

// LooksLikeImage must accept real image signatures (incl. HEIC) and reject the
// 9-byte "undefined" that the old service-worker sync posted as a photo.
func TestLooksLikeImage(t *testing.T) {
	jpg := makeJPEG(t, 16, 16)
	heic := append([]byte{0, 0, 0, 0x18}, []byte("ftypheic\x00\x00\x00\x00mif1heic")...)
	png := []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00")
	cases := []struct {
		name string
		data []byte
		want bool
	}{
		{"jpeg", jpg, true},
		{"png", png, true},
		{"heic", heic, true},
		{"undefined text", []byte("undefined"), false},
		{"empty", nil, false},
		{"pdf", []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n1 0 obj"), false},
		{"html", []byte("<!doctype html><html><body>oops</body></html>"), false},
	}
	for _, c := range cases {
		if got := LooksLikeImage(c.data); got != c.want {
			t.Errorf("%s: LooksLikeImage = %v, want %v", c.name, got, c.want)
		}
	}
}
