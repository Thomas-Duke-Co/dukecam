package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"hash/crc32"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/disintegration/imaging"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/go-jose/go-jose/v4/jwt"
	"github.com/labstack/echo/v4"
)

// ─── Image gate ──────────────────────────────────────────────────

func makePNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	img.Set(0, 0, color.NRGBA{R: 255, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// pixelBomb returns a valid PNG header (correct IHDR CRC) that declares
// enormous dimensions: a few hundred bytes that would need gigabytes to decode.
func pixelBomb(t *testing.T, w, h uint32) []byte {
	t.Helper()
	data := makePNG(t, 1, 1)
	// IHDR data starts after the 8-byte signature + 4-byte length + 4-byte type.
	binary.BigEndian.PutUint32(data[16:20], w)
	binary.BigEndian.PutUint32(data[20:24], h)
	crc := crc32.ChecksumIEEE(data[12:29]) // type + 13 bytes of IHDR data
	binary.BigEndian.PutUint32(data[29:33], crc)
	return data
}

func TestInspectImageGate(t *testing.T) {
	// A 1x1 lossless WebP.
	webp, _ := base64.StdEncoding.DecodeString("UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==")
	var bmp bytes.Buffer
	if err := imaging.Encode(&bmp, image.NewNRGBA(image.Rect(0, 0, 4, 4)), imaging.BMP); err != nil {
		t.Fatal(err)
	}
	var gif bytes.Buffer
	if err := imaging.Encode(&gif, image.NewNRGBA(image.Rect(0, 0, 4, 4)), imaging.GIF); err != nil {
		t.Fatal(err)
	}
	jpegThenHTML := append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0, 0x10}, []byte("JFIF\x00<html><script>alert(1)</script></html>")...)

	cases := []struct {
		name    string
		data    []byte
		status  int // 0 = accepted
		wantExt string
	}{
		{"jpeg", makeJPEG(t, 64, 48), 0, ".jpg"},
		{"png", makePNG(t, 8, 8), 0, ".png"},
		{"gif", gif.Bytes(), 0, ".gif"},
		{"webp", webp, 0, ".webp"},
		{"empty", nil, http.StatusBadRequest, ""},
		{"html", []byte("<!doctype html><html><body><script>alert(1)</script></body></html>"), http.StatusUnsupportedMediaType, ""},
		{"svg", []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg" onload="alert(1)"></svg>`), http.StatusUnsupportedMediaType, ""},
		{"pdf", []byte("%PDF-1.7\n%\xe2\xe3\xcf\xd3\n1 0 obj << >> endobj"), http.StatusUnsupportedMediaType, ""},
		{"jpeg magic wrapping html", jpegThenHTML, http.StatusUnsupportedMediaType, ""},
		{"bmp (not on the allowlist)", bmp.Bytes(), http.StatusUnsupportedMediaType, ""},
		{"pixel bomb 40000x40000", pixelBomb(t, 40000, 40000), http.StatusRequestEntityTooLarge, ""},
		{"too wide", pixelBomb(t, 31000, 10), http.StatusRequestEntityTooLarge, ""},
	}
	for _, c := range cases {
		info, uerr := inspectImage(c.data, 50<<20)
		switch {
		case c.status == 0 && uerr != nil:
			t.Errorf("%s: rejected (%d %s), want accepted", c.name, uerr.Status, uerr.Msg)
		case c.status == 0 && info.Ext != c.wantExt:
			t.Errorf("%s: ext %q, want %q", c.name, info.Ext, c.wantExt)
		case c.status != 0 && uerr == nil:
			t.Errorf("%s: accepted, want %d", c.name, c.status)
		case c.status != 0 && uerr.Status != c.status:
			t.Errorf("%s: status %d (%s), want %d", c.name, uerr.Status, uerr.Msg, c.status)
		}
	}
	if _, uerr := inspectImage(makeJPEG(t, 64, 64), 100); uerr == nil || uerr.Status != http.StatusRequestEntityTooLarge {
		t.Errorf("over the byte limit must be 413, got %v", uerr)
	}
}

// ─── Paths, slugs, redirects, upload ids ─────────────────────────

func TestSafeJoin(t *testing.T) {
	base := "/data/photos"
	ok := []string{"lakeview/2026/12/16", "Pipestone /2026/01/02", "Suite 530/2026/03/04"}
	for _, rel := range ok {
		if _, err := safeJoin(base, rel, "x.jpg"); err != nil {
			t.Errorf("safeJoin(%q) refused: %v", rel, err)
		}
	}
	bad := []string{"../app/static", "a/../../etc", "..", "../../photos2"}
	for _, rel := range bad {
		if p, err := safeJoin(base, rel, "x.jpg"); err == nil {
			t.Errorf("safeJoin(%q) = %q, want refusal", rel, p)
		}
	}
}

func TestValidSlug(t *testing.T) {
	for _, s := range []string{"lakeview-plaza", "a", "100-140-big-beaver", "2"} {
		if !validSlug(s) {
			t.Errorf("validSlug(%q) = false", s)
		}
	}
	for _, s := range []string{"", "Suite 530", "../x", "a/b", "-x", "x-", "UPPER", "a.b", strings.Repeat("a", 101)} {
		if validSlug(s) {
			t.Errorf("validSlug(%q) = true", s)
		}
	}
}

func TestSafeNext(t *testing.T) {
	cases := map[string]string{
		"/p/foo?x=1":           "/p/foo?x=1",
		"":                     "/",
		"//evil.example":       "/",
		"/\\evil.example":      "/",
		"https://evil.example": "/",
		"p/foo":                "/",
		"/ok\r\nSet-Cookie: x": "/",
	}
	for in, want := range cases {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCleanUploadID(t *testing.T) {
	if cleanUploadID("5f0c6f3e-8a4b-4c55-9b2e-0d6f2d1a7c11") == nil {
		t.Error("a UUID must be accepted")
	}
	for _, s := range []string{"", "short", "has space in it", "semi;colon-xxxxxxxx", strings.Repeat("a", 65)} {
		if cleanUploadID(s) != nil {
			t.Errorf("cleanUploadID(%q) accepted", s)
		}
	}
}

// ─── Client IP ───────────────────────────────────────────────────

func TestClientIPTrustsOnlyTheTunnel(t *testing.T) {
	setTrustedProxies("192.0.2.83")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("CF-Connecting-IP", "203.0.113.9")
	r.RemoteAddr = "192.0.2.83:5555"
	if got := clientIP(r); got != "203.0.113.9" {
		t.Errorf("via trusted tunnel: got %s, want 203.0.113.9", got)
	}
	r.RemoteAddr = "192.0.2.50:5555" // a LAN client trying to spoof
	if got := clientIP(r); got != "192.0.2.50" {
		t.Errorf("untrusted peer: got %s, want its own address", got)
	}
}

// ─── Media headers ───────────────────────────────────────────────

func TestServeMediaFileHeaders(t *testing.T) {
	dir := t.TempDir()
	jpg := filepath.Join(dir, "a.jpg")
	if err := os.WriteFile(jpg, makeJPEG(t, 8, 8), 0o644); err != nil {
		t.Fatal(err)
	}
	html := filepath.Join(dir, "evil.html")
	if err := os.WriteFile(html, []byte("<script>alert(1)</script>"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := echo.New()

	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/m", nil), rec)
	if err := serveMediaFile(c, jpg); err != nil {
		t.Fatal(err)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("Content-Type = %q, want image/jpeg", ct)
	}
	if csp := rec.Header().Get("Content-Security-Policy"); !strings.Contains(csp, "sandbox") {
		t.Errorf("media CSP must sandbox, got %q", csp)
	}

	rec = httptest.NewRecorder()
	c = e.NewContext(httptest.NewRequest(http.MethodGet, "/m", nil), rec)
	err := serveMediaFile(c, html)
	if he, ok := err.(*echo.HTTPError); !ok || he.Code != http.StatusNotFound {
		t.Errorf("non-image file must be refused with 404, got %v", err)
	}
	if rec.Body.Len() != 0 {
		t.Error("non-image file content must not be written")
	}
}

// ─── Staff sign-in ───────────────────────────────────────────────

type testIssuer struct {
	key    *rsa.PrivateKey
	server *httptest.Server
	issuer string
}

func newTestIssuer(t *testing.T) *testIssuer {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	jwks := jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &key.PublicKey, KeyID: "k1", Algorithm: "RS256", Use: "sig"}}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(jwks)
	}))
	t.Cleanup(srv.Close)
	return &testIssuer{key: key, server: srv, issuer: "https://team.cloudflareaccess.com"}
}

func (ti *testIssuer) token(t *testing.T, claims map[string]interface{}) string {
	t.Helper()
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: jose.JSONWebKey{Key: ti.key, KeyID: "k1"}},
		(&jose.SignerOptions{}).WithType("JWT"))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := jwt.Signed(signer).Claims(claims).Serialize()
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func (ti *testIssuer) claims(aud, email string, exp time.Time) map[string]interface{} {
	c := map[string]interface{}{
		"iss": ti.issuer, "aud": []string{aud}, "sub": "user-1",
		"iat": time.Now().Add(-time.Minute).Unix(), "exp": exp.Unix(),
	}
	if email != "" {
		c["email"] = email
	}
	return c
}

func TestStaffAuthVerifiesCloudflareJWT(t *testing.T) {
	ti := newTestIssuer(t)
	s := NewStaffAuth("team.cloudflareaccess.com", []string{"aud-staff"}, nil, ti.server.URL, false)
	hour := time.Now().Add(time.Hour)

	check := func(name string, setup func(r *http.Request), want bool) {
		t.Helper()
		r := httptest.NewRequest(http.MethodDelete, "/api/photo/1", nil)
		setup(r)
		email, ok := s.Identify(r)
		if ok != want {
			t.Errorf("%s: staff=%v (email %q), want %v", name, ok, email, want)
		}
	}
	good := ti.token(t, ti.claims("aud-staff", "Pat@ThomasDuke.com", hour))
	check("valid header", func(r *http.Request) { r.Header.Set(cfAccessHeader, good) }, true)
	check("valid cookie", func(r *http.Request) { r.AddCookie(&http.Cookie{Name: cfAccessCookie, Value: good}) }, true)
	check("no token", func(r *http.Request) {}, false)
	check("garbage", func(r *http.Request) { r.Header.Set(cfAccessHeader, "not.a.jwt") }, false)
	check("wrong audience", func(r *http.Request) {
		r.Header.Set(cfAccessHeader, ti.token(t, ti.claims("aud-other-app", "pat@thomasduke.com", hour)))
	}, false)
	check("expired", func(r *http.Request) {
		r.Header.Set(cfAccessHeader, ti.token(t, ti.claims("aud-staff", "pat@thomasduke.com", time.Now().Add(-time.Hour))))
	}, false)
	check("service token (no email)", func(r *http.Request) {
		r.Header.Set(cfAccessHeader, ti.token(t, ti.claims("aud-staff", "", hour)))
	}, false)
	wrongIss := ti.claims("aud-staff", "pat@thomasduke.com", hour)
	wrongIss["iss"] = "https://evil.cloudflareaccess.com"
	check("wrong issuer", func(r *http.Request) { r.Header.Set(cfAccessHeader, ti.token(t, wrongIss)) }, false)

	// Signed by a different key with the same kid: must fail.
	other := newTestIssuer(t)
	forged := other.token(t, ti.claims("aud-staff", "pat@thomasduke.com", hour))
	check("forged signature", func(r *http.Request) { r.Header.Set(cfAccessHeader, forged) }, false)

	// Optional allowlist.
	sa := NewStaffAuth("team.cloudflareaccess.com", []string{"aud-staff"}, []string{"@thomasduke.com"}, ti.server.URL, false)
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(cfAccessHeader, ti.token(t, ti.claims("aud-staff", "someone@gmail.com", hour)))
	if _, ok := sa.Identify(r); ok {
		t.Error("allowlist: outside address must not be staff")
	}

	// Not configured: nobody is staff.
	none := NewStaffAuth("", nil, nil, "", false)
	r = httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set(cfAccessHeader, good)
	if _, ok := none.Identify(r); ok {
		t.Error("unconfigured staff auth must refuse everyone")
	}
}

func TestRequireStaffResponses(t *testing.T) {
	a := &App{staff: NewStaffAuth("", nil, nil, "", false), config: Config{BaseURL: "https://example.test"}}
	e := echo.New()
	h := a.requireStaff("Deleting photos")(func(c echo.Context) error { return c.String(200, "deleted") })

	// API caller: 403 JSON with a login URL built from the Referer.
	req := httptest.NewRequest(http.MethodDelete, "/api/photo/7", nil)
	req.Header.Set("Referer", "https://example.test/p/lakeview?x=1")
	req.Host = "example.test"
	rec := httptest.NewRecorder()
	if err := h(e.NewContext(req, rec)); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want 403", rec.Code)
	}
	var body map[string]string
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if body["error"] != "staff_login_required" || !strings.HasPrefix(body["login_url"], "/staff/login?next=%2Fp%2Flakeview") {
		t.Errorf("unexpected body %v", body)
	}
	if rec.Header().Get("X-Staff-Login") == "" {
		t.Error("X-Staff-Login header missing")
	}

	// htmx caller: plain text.
	req = httptest.NewRequest(http.MethodDelete, "/api/inspections/1/photo/2", nil)
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	_ = h(e.NewContext(req, rec))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "staff sign-in") {
		t.Errorf("htmx: %d %q", rec.Code, rec.Body.String())
	}

	// A page load is redirected to the sign-in.
	req = httptest.NewRequest(http.MethodGet, "/admin", nil)
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	rec = httptest.NewRecorder()
	_ = h(e.NewContext(req, rec))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "/staff/login?next=%2Fadmin" {
		t.Errorf("page: %d Location=%q", rec.Code, rec.Header().Get("Location"))
	}
}

// ─── Rotation helpers ────────────────────────────────────────────

func TestRotateCW(t *testing.T) {
	img := image.NewNRGBA(image.Rect(0, 0, 30, 10))
	for deg, want := range map[int][2]int{0: {30, 10}, 90: {10, 30}, 180: {30, 10}, 270: {10, 30}, 360: {30, 10}} {
		b := rotateCW(img, deg).Bounds()
		if b.Dx() != want[0] || b.Dy() != want[1] {
			t.Errorf("rotateCW(%d) = %dx%d, want %dx%d", deg, b.Dx(), b.Dy(), want[0], want[1])
		}
	}
	if got := rotatedPath("/t/a.jpg", 90); got != "/t/a.jpg.r90.jpg" {
		t.Errorf("rotatedPath = %s", got)
	}
}

// The decode budget never deadlocks on an image bigger than the whole budget.
func TestAcquireDecodeCapsToBudget(t *testing.T) {
	setDecodeBudgetMP(8)
	defer setDecodeBudgetMP(64)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	release, err := acquireDecode(ctx, 90_000_000)
	if err != nil {
		t.Fatalf("acquire: %v", err)
	}
	release()
}

// ─── HEIC ────────────────────────────────────────────────────────

// iPhone photos arrive as HEIC with EXIF orientation, GPS and capture time.
// The EXIF readers don't understand HEIC containers, so this checks the HEIC
// path keeps all three: the converted JPEG is upright, carries the GPS and
// time, and has its orientation reset so viewers don't rotate it again.
func TestHEICKeepsEXIFAndOrientation(t *testing.T) {
	data, err := os.ReadFile("testdata/orient6.heic") // 300x200 stored, EXIF orientation 6, GPS 40N 75W
	if err != nil {
		t.Fatal(err)
	}
	info, uerr := inspectImage(data, 50<<20)
	if uerr != nil {
		t.Fatalf("inspectImage: %v", uerr)
	}
	if !info.NeedsTranscode || info.Ext != ".jpg" || info.Orientation != 6 {
		t.Fatalf("got transcode=%v ext=%s orientation=%d", info.NeedsTranscode, info.Ext, info.Orientation)
	}
	if info.Width != 200 || info.Height != 300 {
		t.Errorf("displayed dims %dx%d, want 200x300", info.Width, info.Height)
	}
	if info.EXIF.Lat == nil || info.EXIF.Lng == nil || info.EXIF.TakenAt == nil {
		t.Fatal("GPS / capture time missing from HEIC EXIF")
	}
	if *info.EXIF.Lat < 39.99 || *info.EXIF.Lat > 40.01 || *info.EXIF.Lng > -74.99 || *info.EXIF.Lng < -75.01 {
		t.Errorf("GPS = %v,%v", *info.EXIF.Lat, *info.EXIF.Lng)
	}

	jpg, w, h, err := transcodeToJPEG(context.Background(), data, info)
	if err != nil {
		t.Fatalf("transcode: %v", err)
	}
	if w != 200 || h != 300 {
		t.Errorf("converted %dx%d, want 200x300 (upright)", w, h)
	}
	img, format, err := image.Decode(bytes.NewReader(jpg))
	if err != nil || format != "jpeg" {
		t.Fatalf("converted file doesn't decode as JPEG: %v %s", err, format)
	}
	// The red block was top-left in the stored pixels; a clockwise turn puts it top-right.
	r, g, b, _ := img.At(190, 10).RGBA()
	if r>>8 < 200 || g>>8 > 80 || b>>8 > 80 {
		t.Errorf("pixel (190,10) = %d,%d,%d, want red (image not rotated clockwise)", r>>8, g>>8, b>>8)
	}
	x := decodeEXIF(jpg)
	if x == nil {
		t.Fatal("converted JPEG has no EXIF")
	}
	if o := exifOrientationOf(x); o != 1 {
		t.Errorf("converted JPEG orientation %d, want 1", o)
	}
	if e := exifData(x); e.Lat == nil || e.TakenAt == nil {
		t.Error("converted JPEG lost GPS / capture time")
	}
}

// ─── Page headers ────────────────────────────────────────────────

// Extra origins (an analytics script the CDN injects) are allowed to load and
// report; malformed entries can't widen or break the policy.
func TestSecurityHeadersCSPAndNoindex(t *testing.T) {
	mw := securityHeaders([]string{"https://analytics.example.com/", "javascript:alert(1)",
		"https://evil.example; script-src *", "http://plain.example", " "})
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	if err := mw(func(c echo.Context) error { return c.NoContent(204) })(c); err != nil {
		t.Fatal(err)
	}
	csp := rec.Header().Get("Content-Security-Policy")
	for _, want := range []string{
		"script-src 'self' 'unsafe-inline' 'unsafe-eval' https://analytics.example.com;",
		"connect-src 'self' https://analytics.example.com;",
		"frame-ancestors 'self'",
	} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP missing %q:\n%s", want, csp)
		}
	}
	for _, bad := range []string{"javascript:", "evil.example", "plain.example", "script-src *"} {
		if strings.Contains(csp, bad) {
			t.Errorf("CSP must not contain %q:\n%s", bad, csp)
		}
	}
	if got := rec.Header().Get("X-Robots-Tag"); got != "noindex, nofollow" {
		t.Errorf("X-Robots-Tag = %q", got)
	}
	if plain := pageCSP(nil); !strings.Contains(plain, "script-src 'self' 'unsafe-inline' 'unsafe-eval';") {
		t.Errorf("default CSP changed: %s", plain)
	}
}

// A stored file in a format outside the allowlist (a TIFF named .jpg, from
// before the upload gate) is never handed to a decoder.
func TestStoredTIFFIsNotDecoded(t *testing.T) {
	dir := t.TempDir()
	var tif bytes.Buffer
	if err := imaging.Encode(&tif, image.NewNRGBA(image.Rect(0, 0, 8, 8)), imaging.TIFF); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(dir, "old-upload.jpg")
	if err := os.WriteFile(src, tif.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	err := renderThumbFile(context.Background(), src, filepath.Join(dir, "t.jpg"), 0)
	if err == nil || !strings.Contains(err.Error(), "unsupported stored format") {
		t.Fatalf("want unsupported-format error, got %v", err)
	}
	if _, uerr := inspectImage(tif.Bytes(), 50<<20); uerr == nil || uerr.Status != http.StatusUnsupportedMediaType {
		t.Errorf("TIFF upload must be refused with 415, got %v", uerr)
	}
}
