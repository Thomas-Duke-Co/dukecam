package main

import (
	"context"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
)

// ─── Leaderboard ─────────────────────────────────────────────────
//
// Who uploads the most photos: project photos plus inspection photos, by
// person. Shown in the footer of the home and project pages, never on the
// client-facing share pages.
//
// Who counts:
//   - Project photos count for the worker who took them. A typed-in name only
//     counts if it matches someone on the Workers list, so test uploads,
//     service accounts and made-up names never reach the board.
//   - Inspection photos count for the inspection's inspector, except the
//     generic "Inspector" the server fills in when nobody was picked.
//   - Deactivating a worker in Admin hides that name from the board.
//
// Names are matched ignoring case and repeated spaces.

const (
	leaderboardTop      = 5
	leaderboardMaxLimit = 25
	leaderboardTTL      = time.Minute
)

// leaderPeriods are rolling windows (no time-zone month boundary to get wrong),
// plus all time.
var leaderPeriods = map[string]time.Duration{"30d": 30 * 24 * time.Hour, "all": 0}

// leaderEntry is one person's total for a period.
type leaderEntry struct {
	Key    string     `json:"-"`
	Rank   int        `json:"rank"`
	Name   string     `json:"name"`
	Photos int        `json:"photos"`
	Last   *time.Time `json:"last_upload,omitempty"`
}

const leaderboardSQL = `
WITH worker_names AS (
	SELECT DISTINCT ON (k) k, name, active
	FROM (SELECT lower(regexp_replace(btrim(name), '\s+', ' ', 'g')) AS k,
	             regexp_replace(btrim(name), '\s+', ' ', 'g') AS name, active, id
	      FROM workers) w
	ORDER BY k, active DESC, id
),
uploads AS (
	SELECT regexp_replace(btrim(COALESCE(w.name, ph.worker_name_override)), '\s+', ' ', 'g') AS name,
	       ph.uploaded_at AS at, true AS project
	FROM photos ph
	LEFT JOIN workers w ON w.id = ph.worker_id
	WHERE $1::timestamptz IS NULL OR ph.uploaded_at >= $1::timestamptz
	UNION ALL
	SELECT regexp_replace(btrim(i.inspector_name), '\s+', ' ', 'g'), ip.created_at, false
	FROM inspection_photos ip
	JOIN inspections i ON i.id = ip.inspection_id
	WHERE $1::timestamptz IS NULL OR ip.created_at >= $1::timestamptz
)
SELECT lower(u.name) AS k,
       COALESCE(max(wn.name), mode() WITHIN GROUP (ORDER BY u.name)) AS name,
       count(*) AS photos,
       max(u.at) AS last
FROM uploads u
LEFT JOIN worker_names wn ON wn.k = lower(u.name)
WHERE u.name <> ''
  AND lower(u.name) <> 'inspector'
  AND (wn.k IS NOT NULL OR NOT u.project)
  AND COALESCE(wn.active, true)
GROUP BY lower(u.name)
ORDER BY photos DESC, last DESC NULLS LAST, name`

// LeaderboardRanking returns everyone who counts, best first. Ties share a rank.
func (db *DB) LeaderboardRanking(ctx context.Context, since *time.Time) ([]leaderEntry, error) {
	rows, err := db.pool.Query(ctx, leaderboardSQL, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []leaderEntry
	for rows.Next() {
		var e leaderEntry
		var photos int64
		if err := rows.Scan(&e.Key, &e.Name, &photos, &e.Last); err != nil {
			return nil, err
		}
		e.Photos = int(photos)
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		if i > 0 && out[i].Photos == out[i-1].Photos {
			out[i].Rank = out[i-1].Rank
		} else {
			out[i].Rank = i + 1
		}
	}
	return out, nil
}

// ─── Cache ───────────────────────────────────────────────────────

// The board is on every home and project page; a minute of staleness keeps
// page loads from running the query each time.
var leaderCache = struct {
	sync.Mutex
	at      map[string]time.Time
	ranking map[string][]leaderEntry
}{at: map[string]time.Time{}, ranking: map[string][]leaderEntry{}}

func (a *App) leaderboardRanking(ctx context.Context, period string) ([]leaderEntry, error) {
	leaderCache.Lock()
	if t, ok := leaderCache.at[period]; ok && time.Since(t) < leaderboardTTL {
		r := leaderCache.ranking[period]
		leaderCache.Unlock()
		return r, nil
	}
	leaderCache.Unlock()

	var since *time.Time
	if d := leaderPeriods[period]; d > 0 {
		t := time.Now().Add(-d)
		since = &t
	}
	ranking, err := a.db.LeaderboardRanking(ctx, since)
	if err != nil {
		return nil, err
	}
	leaderCache.Lock()
	leaderCache.at[period] = time.Now()
	leaderCache.ranking[period] = ranking
	leaderCache.Unlock()
	return ranking, nil
}

// ─── Board ───────────────────────────────────────────────────────

// leaderRow is one line on the board.
type leaderRow struct {
	leaderEntry
	You   bool   `json:"you,omitempty"`
	Badge string `json:"-"` // medal for the top three, otherwise the rank
	Pct   int    `json:"-"` // bar width, relative to the leader
}

// leaderBoard is what the endpoint returns and the fragment renders.
type leaderBoard struct {
	Period string      `json:"period"`
	People int         `json:"people"`
	Top    []leaderRow `json:"top"`
	Me     *leaderRow  `json:"me,omitempty"` // the viewer, when not already in Top
	URL30d string      `json:"-"`
	URLAll string      `json:"-"`
}

// normalizeName matches names the way the SQL does: case- and space-insensitive.
func normalizeName(s string) string {
	return strings.Join(strings.Fields(strings.ToLower(s)), " ")
}

func leaderBadge(rank int) string {
	switch rank {
	case 1:
		return "🥇"
	case 2:
		return "🥈"
	case 3:
		return "🥉"
	}
	return strconv.Itoa(rank)
}

func leaderboardURL(period, me string) string {
	u := "/api/leaderboard?period=" + period
	if me != "" {
		u += "&me=" + url.QueryEscape(me)
	}
	return u
}

// buildBoard takes the top `limit` people and, when the viewer (`me`) ranks
// below them, adds the viewer's own line.
func buildBoard(period string, ranking []leaderEntry, me string, limit int) leaderBoard {
	b := leaderBoard{
		Period: period,
		People: len(ranking),
		Top:    []leaderRow{},
		URL30d: leaderboardURL("30d", me),
		URLAll: leaderboardURL("all", me),
	}
	meKey := normalizeName(me)
	leader := 1
	if len(ranking) > 0 && ranking[0].Photos > 0 {
		leader = ranking[0].Photos
	}
	row := func(e leaderEntry) leaderRow {
		pct := e.Photos * 100 / leader
		if pct < 2 {
			pct = 2
		}
		return leaderRow{leaderEntry: e, You: meKey != "" && e.Key == meKey, Badge: leaderBadge(e.Rank), Pct: pct}
	}
	for i, e := range ranking {
		if i < limit {
			b.Top = append(b.Top, row(e))
			continue
		}
		if meKey != "" && e.Key == meKey {
			r := row(e)
			r.Badge = "#" + strconv.Itoa(e.Rank)
			b.Me = &r
			break
		}
	}
	return b
}

// GET /api/leaderboard?period=30d|all&me=<name>&limit=N
// JSON by default; htmx (the page footer) gets an HTML fragment.
func (a *App) Leaderboard(c echo.Context) error {
	period := c.QueryParam("period")
	if _, ok := leaderPeriods[period]; !ok {
		period = "30d"
	}
	limit := leaderboardTop
	if n, err := strconv.Atoi(c.QueryParam("limit")); err == nil && n > 0 {
		limit = n
		if limit > leaderboardMaxLimit {
			limit = leaderboardMaxLimit
		}
	}
	me := truncate(strings.TrimSpace(c.QueryParam("me")), 200)

	ranking, err := a.leaderboardRanking(c.Request().Context(), period)
	if err != nil {
		log.Printf("leaderboard: %v", err)
		return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "leaderboard unavailable"})
	}
	board := buildBoard(period, ranking, me, limit)
	c.Response().Header().Set("Cache-Control", "private, max-age=60")
	if c.Request().Header.Get("HX-Request") != "" {
		return renderFragment(c, "leaderboard", board)
	}
	return c.JSON(http.StatusOK, board)
}
