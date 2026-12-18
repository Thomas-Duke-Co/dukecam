package main

import (
	"context"
	"log"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
	"golang.org/x/time/rate"
)

// ─── Client IP ───────────────────────────────────────────────────

// trustedProxies are peers allowed to tell us the real client IP via
// CF-Connecting-IP (the cloudflared tunnel host). Anything else is taken at its
// socket address, so a LAN client can't spoof its way past the rate limits.
var trustedProxies = map[string]bool{"127.0.0.1": true, "::1": true}

func setTrustedProxies(list string) {
	for _, p := range strings.Split(list, ",") {
		if p = strings.TrimSpace(p); p != "" {
			trustedProxies[p] = true
		}
	}
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	if trustedProxies[host] {
		if cf := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); cf != "" && net.ParseIP(cf) != nil {
			return cf
		}
	}
	return host
}

// ─── Security headers ────────────────────────────────────────────

// pageCSP is the policy for pages. Everything is served from this origin, but
// the templates use inline <script>/on* handlers and htmx needs eval. It still
// blocks loading or sending data anywhere else, framing by other sites, <base>
// hijacks and plugins. extra (CSP_EXTRA_ORIGINS) is added to script-src and
// connect-src: for a script your CDN injects, such as a self-hosted analytics
// tracker, which loads from and reports to its own origin.
func pageCSP(extra []string) string {
	add := ""
	for _, o := range extra {
		add += " " + o
	}
	return "default-src 'self'; script-src 'self' 'unsafe-inline' 'unsafe-eval'" + add + "; " +
		"style-src 'self' 'unsafe-inline'; img-src 'self' data: blob:; media-src 'self' blob:; " +
		"font-src 'self' data:; connect-src 'self'" + add + "; worker-src 'self'; manifest-src 'self'; " +
		"frame-ancestors 'self'; base-uri 'self'; form-action 'self'; object-src 'none'"
}

var cspOriginPattern = regexp.MustCompile(`^https://[A-Za-z0-9.-]+(:[0-9]{1,5})?$`)

// cleanCSPOrigins keeps well-formed https origins (scheme + host [+ port]) and
// drops anything else, so a typo can't widen or break the policy.
func cleanCSPOrigins(list []string) []string {
	var out []string
	for _, o := range list {
		o = strings.TrimSuffix(strings.TrimSpace(o), "/")
		if cspOriginPattern.MatchString(o) {
			out = append(out, o)
		} else if o != "" {
			log.Printf("WARNING: ignoring CSP_EXTRA_ORIGINS entry %q (expected https://host)", o)
		}
	}
	return out
}

// mediaCSP is for photo bytes: even if a browser were tricked into treating a
// file as a document, it gets no scripts, no plugins and an opaque origin.
const mediaCSP = "default-src 'none'; img-src 'self'; style-src 'unsafe-inline'; sandbox"

// securityHeaders sets the headers every response carries. Pages and photos
// are also marked noindex: galleries and inspections are open to anyone with
// the link, but they don't belong in search results.
func securityHeaders(extraOrigins []string) echo.MiddlewareFunc {
	csp := pageCSP(cleanCSPOrigins(extraOrigins))
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			h := c.Response().Header()
			h.Set("X-Content-Type-Options", "nosniff")
			h.Set("Referrer-Policy", "strict-origin-when-cross-origin")
			h.Set("X-Frame-Options", "SAMEORIGIN")
			h.Set("Permissions-Policy", "camera=(self), geolocation=(self), microphone=(), payment=(), usb=()")
			h.Set("Content-Security-Policy", csp)
			h.Set("X-Robots-Tag", "noindex, nofollow")
			return next(c)
		}
	}
}

// setMediaHeaders marks a response as inert image bytes.
func setMediaHeaders(c echo.Context, contentType string) {
	h := c.Response().Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Security-Policy", mediaCSP)
	h.Set("Cache-Control", "public, max-age=300")
	h.Set("Cross-Origin-Resource-Policy", "same-site")
}

// ─── Rate limiting ───────────────────────────────────────────────

// rateLimit allows perMinute requests per client IP with the given burst, and
// answers 429 with Retry-After beyond that. Echo's memory store expires idle
// visitors on its own.
func rateLimit(perMinute float64, burst int) echo.MiddlewareFunc {
	store := middleware.NewRateLimiterMemoryStoreWithConfig(middleware.RateLimiterMemoryStoreConfig{
		Rate:      rate.Limit(perMinute / 60.0),
		Burst:     burst,
		ExpiresIn: 10 * time.Minute,
	})
	retryAfter := strconv.Itoa(int(60.0/perMinute*float64(minInt(burst, 5))) + 1)
	return middleware.RateLimiterWithConfig(middleware.RateLimiterConfig{
		Store: store,
		IdentifierExtractor: func(c echo.Context) (string, error) {
			return clientIP(c.Request()), nil
		},
		ErrorHandler: func(c echo.Context, err error) error {
			return c.JSON(http.StatusForbidden, map[string]string{"error": "cannot identify client"})
		},
		DenyHandler: func(c echo.Context, id string, err error) error {
			c.Response().Header().Set("Retry-After", retryAfter)
			return c.JSON(http.StatusTooManyRequests, map[string]string{"error": "too many requests — slow down and retry shortly"})
		},
	})
}

// writesOnly applies m to state-changing requests and lets reads through.
// PropertyOS's server-to-server ingest is token-gated and exempt.
func writesOnly(m echo.MiddlewareFunc) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		limited := m(next)
		return func(c echo.Context) error {
			switch c.Request().Method {
			case http.MethodGet, http.MethodHead, http.MethodOptions:
				return next(c)
			}
			if strings.HasPrefix(c.Request().URL.Path, "/api/propertyos/") {
				return next(c)
			}
			return limited(c)
		}
	}
}

// ─── Upload concurrency ──────────────────────────────────────────

// uploadSlots bounds how many uploads are processed at once. Each one can hold
// a 50 MB file in memory (plus a HEIC decode), so this is what keeps a burst of
// uploads inside the container's memory limit.
type uploadSlots chan struct{}

func newUploadSlots(n int) uploadSlots {
	if n < 1 {
		n = 1
	}
	return make(uploadSlots, n)
}

// limit waits up to 30s for a free slot, then answers 503 + Retry-After so
// clients back off instead of piling more bodies into memory.
func (s uploadSlots) limit(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		ctx, cancel := context.WithTimeout(c.Request().Context(), 30*time.Second)
		defer cancel()
		select {
		case s <- struct{}{}:
			defer func() { <-s }()
			return next(c)
		case <-ctx.Done():
			c.Response().Header().Set("Retry-After", "10")
			return c.JSON(http.StatusServiceUnavailable, map[string]string{"error": "server busy — retry shortly"})
		}
	}
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
