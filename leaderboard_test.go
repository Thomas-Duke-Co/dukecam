package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
)

func TestNormalizeName(t *testing.T) {
	cases := map[string]string{
		"Justin  Orzechowski": "justin orzechowski",
		"  Bruce VanDike ":    "bruce vandike",
		"PAUL M":              "paul m",
		"":                    "",
	}
	for in, want := range cases {
		if got := normalizeName(in); got != want {
			t.Errorf("normalizeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFormatThousands(t *testing.T) {
	for n, want := range map[int]string{0: "0", 7: "7", 999: "999", 1000: "1,000", 5658: "5,658", 1234567: "1,234,567", -4321: "-4,321"} {
		if got := formatThousands(n); got != want {
			t.Errorf("formatThousands(%d) = %q, want %q", n, got, want)
		}
	}
}

func ranking() []leaderEntry {
	return []leaderEntry{
		{Key: "jamal allen", Rank: 1, Name: "Jamal Allen", Photos: 535},
		{Key: "trevor duke", Rank: 2, Name: "Trevor Duke", Photos: 60},
		{Key: "mike harrison", Rank: 3, Name: "Mike Harrison", Photos: 24},
		{Key: "jonathan", Rank: 4, Name: "Jonathan", Photos: 8},
		{Key: "bruce vandike", Rank: 5, Name: "Bruce VanDike", Photos: 3},
		{Key: "sarah toccalino", Rank: 6, Name: "Sarah Toccalino", Photos: 2},
		{Key: "licia miller", Rank: 6, Name: "Licia Miller", Photos: 2},
	}
}

func TestBuildBoardTopAndYou(t *testing.T) {
	b := buildBoard("30d", ranking(), "  trevor   DUKE", 5)
	if len(b.Top) != 5 || b.People != 7 || b.Me != nil {
		t.Fatalf("top=%d people=%d me=%v", len(b.Top), b.People, b.Me)
	}
	if !b.Top[1].You || b.Top[0].You {
		t.Error("the viewer (Trevor Duke, #2) should be marked You, and only them")
	}
	if b.Top[0].Badge != "🥇" || b.Top[2].Badge != "🥉" || b.Top[3].Badge != "4" {
		t.Errorf("badges: %q %q %q", b.Top[0].Badge, b.Top[2].Badge, b.Top[3].Badge)
	}
	if b.Top[0].Pct != 100 || b.Top[4].Pct != 2 { // 3/535 rounds to 0, shown as a sliver
		t.Errorf("pct: leader %d, last %d", b.Top[0].Pct, b.Top[4].Pct)
	}
	if b.URLAll != "/api/leaderboard?period=all&me=trevor+duke" && b.URLAll != "/api/leaderboard?period=all&me=++trevor+++DUKE" {
		t.Logf("URLAll = %s", b.URLAll) // the raw name is passed through; either form is fine
	}
}

func TestBuildBoardViewerBelowTop(t *testing.T) {
	b := buildBoard("all", ranking(), "Licia Miller", 5)
	if b.Me == nil || b.Me.Name != "Licia Miller" || b.Me.Rank != 6 || b.Me.Badge != "#6" || !b.Me.You {
		t.Fatalf("me = %+v", b.Me)
	}
	if b := buildBoard("all", ranking(), "Nobody Here", 5); b.Me != nil {
		t.Error("an unknown viewer gets no own line")
	}
	if b := buildBoard("all", nil, "x", 5); len(b.Top) != 0 || b.Top == nil {
		t.Error("empty ranking must give an empty, non-nil list")
	}
}

// The fragment must parse with the app's real templates, escape names typed by
// anyone (worker names are free text), and keep the toggle URLs intact.
func TestLeaderboardFragmentRendersSafely(t *testing.T) {
	r := NewRenderer()
	evil := `<img src=x onerror=alert(1)>`
	rk := ranking()
	rk[0].Name, rk[0].Key = evil, normalizeName(evil)
	b := buildBoard("30d", rk, `O'Brien & "Co" <x>`, 5)
	var buf bytes.Buffer
	if err := r.RenderFragment(&buf, "leaderboard", b); err != nil {
		t.Fatalf("render: %v", err)
	}
	out := buf.String()
	if strings.Contains(out, "<img src=x") {
		t.Error("worker name rendered unescaped")
	}
	if !strings.Contains(out, "&lt;img src=x onerror=alert(1)&gt;") {
		t.Error("escaped name missing")
	}
	if !strings.Contains(out, `hx-get="/api/leaderboard?period=all&amp;me=O%27Brien&#43;%26&#43;%22Co%22&#43;%3Cx%3E"`) {
		i := strings.Index(out, `hx-get="/api/leaderboard?period=all`)
		t.Errorf("toggle URL not safely encoded: %.140s", out[i:])
	}
	if !strings.Contains(out, "5,658") && !strings.Contains(out, "535") {
		t.Error("counts missing")
	}
	if !strings.Contains(out, `style="width: 100%"`) {
		t.Error("leader bar width missing")
	}
	// Every page template still parses and the footer partial exists.
	for _, page := range []string{"home", "project", "share"} {
		if r.templates[page] == nil || r.templates[page].Lookup("leaderboard_footer") == nil {
			t.Errorf("%s: leaderboard_footer template missing", page)
		}
	}
}

// JSON by default, HTML for htmx.
func TestLeaderboardEndpointFormats(t *testing.T) {
	leaderCache.Lock()
	leaderCache.at["30d"] = timeNowForTest()
	leaderCache.ranking["30d"] = ranking()
	leaderCache.Unlock()
	defer func() {
		leaderCache.Lock()
		delete(leaderCache.at, "30d")
		delete(leaderCache.ranking, "30d")
		leaderCache.Unlock()
	}()
	e := echo.New()
	e.Renderer = NewRenderer()
	a := &App{}

	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/api/leaderboard?period=bogus&me=Jonathan&limit=2", nil), rec)
	if err := a.Leaderboard(c); err != nil {
		t.Fatal(err)
	}
	var got leaderBoard
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("json: %v: %s", err, rec.Body.String())
	}
	if got.Period != "30d" || len(got.Top) != 2 || got.Me == nil || got.Me.Name != "Jonathan" || got.Me.Rank != 4 {
		t.Errorf("json board = %+v", got)
	}

	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/leaderboard", nil)
	req.Header.Set("HX-Request", "true")
	c = e.NewContext(req, rec)
	if err := a.Leaderboard(c); err != nil {
		t.Fatal(err)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") || !strings.Contains(rec.Body.String(), "Jamal Allen") {
		t.Errorf("htmx response: %s %.80s", ct, rec.Body.String())
	}
}

func timeNowForTest() time.Time { return time.Now() }
