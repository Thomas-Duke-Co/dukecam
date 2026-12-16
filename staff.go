package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/labstack/echo/v4"
)

// ─── Staff sign-in (Cloudflare Access) ──────────────────────────
//
// DukeCam stays open for contributing: anyone can upload, run inspections,
// edit captions and rotate photos. Deleting, admin pages and creating FYXT
// work orders need a staff sign-in.
//
// Sign-in is a Cloudflare Access application that covers /admin, /api/admin
// and /staff on the public hostname. After signing in, the browser holds a
// CF_Authorization cookie for the hostname, and Access adds a
// Cf-Access-Jwt-Assertion header on the paths it protects. Both carry the same
// RS256-signed JWT. This file verifies that JWT against the team's public keys
// and the application's audience tag, so a request that skips Cloudflare (for
// example straight to the LAN port) cannot pretend to be staff.

const (
	cfAccessHeader = "Cf-Access-Jwt-Assertion"
	cfAccessCookie = "CF_Authorization"
	staffEmailKey  = "staff_email"
)

// StaffAuth verifies Cloudflare Access JWTs.
type StaffAuth struct {
	verifier *oidc.IDTokenVerifier
	auds     map[string]bool
	allow    []string // optional extra allowlist: exact emails or "@domain"
	disabled bool     // DISABLE_STAFF_AUTH=true: everyone is staff (local dev only)
}

// NewStaffAuth builds the verifier. teamDomain is e.g. "myteam.cloudflareaccess.com";
// auds is the Access application's AUD tag(s). certsURL may override the JWKS URL
// (tests). With no team domain or audience configured, nobody is staff.
func NewStaffAuth(teamDomain string, auds []string, allow []string, certsURL string, disabled bool) *StaffAuth {
	s := &StaffAuth{auds: map[string]bool{}, allow: allow, disabled: disabled}
	if disabled {
		log.Println("WARNING: DISABLE_STAFF_AUTH=true — every visitor can delete and use admin. Local development only.")
		return s
	}
	for _, a := range auds {
		if a = strings.TrimSpace(a); a != "" {
			s.auds[a] = true
		}
	}
	teamDomain = strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(teamDomain), "https://"), "/")
	if teamDomain == "" || len(s.auds) == 0 {
		log.Println("WARNING: CF_ACCESS_TEAM_DOMAIN / CF_ACCESS_AUD not set — staff actions (delete, admin, work orders) are refused for everyone")
		return s
	}
	issuer := "https://" + teamDomain
	if certsURL == "" {
		certsURL = issuer + "/cdn-cgi/access/certs"
	}
	keys := oidc.NewRemoteKeySet(context.Background(), certsURL)
	s.verifier = oidc.NewVerifier(issuer, keys, &oidc.Config{
		SkipClientIDCheck:    true, // audience is checked below against the allowed set
		SupportedSigningAlgs: []string{oidc.RS256},
	})
	log.Printf("staff sign-in: Cloudflare Access team %s, %d audience tag(s)", teamDomain, len(s.auds))
	return s
}

// Configured reports whether staff checks can ever succeed.
func (s *StaffAuth) Configured() bool { return s.disabled || s.verifier != nil }

// Identify returns the signed-in staff email for a request, if any.
func (s *StaffAuth) Identify(r *http.Request) (string, bool) {
	if s.disabled {
		return "dev@localhost", true
	}
	if s.verifier == nil {
		return "", false
	}
	for _, raw := range accessTokens(r) {
		if email, ok := s.verify(r.Context(), raw); ok {
			return email, true
		}
	}
	return "", false
}

func accessTokens(r *http.Request) []string {
	var out []string
	if h := strings.TrimSpace(r.Header.Get(cfAccessHeader)); h != "" {
		out = append(out, h)
	}
	if ck, err := r.Cookie(cfAccessCookie); err == nil && ck.Value != "" && ck.Value != r.Header.Get(cfAccessHeader) {
		out = append(out, ck.Value)
	}
	return out
}

func (s *StaffAuth) verify(ctx context.Context, raw string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second) // bounds a JWKS refresh
	defer cancel()
	tok, err := s.verifier.Verify(ctx, raw)
	if err != nil {
		return "", false
	}
	audOK := false
	for _, a := range tok.Audience {
		if s.auds[a] {
			audOK = true
			break
		}
	}
	if !audOK {
		return "", false
	}
	var claims struct {
		Email string `json:"email"`
	}
	if err := tok.Claims(&claims); err != nil {
		return "", false
	}
	email := strings.ToLower(strings.TrimSpace(claims.Email))
	if email == "" { // service tokens carry no email; they are not staff
		return "", false
	}
	if len(s.allow) > 0 && !emailAllowed(email, s.allow) {
		return "", false
	}
	return email, true
}

func emailAllowed(email string, allow []string) bool {
	for _, a := range allow {
		a = strings.ToLower(strings.TrimSpace(a))
		switch {
		case a == "":
		case strings.HasPrefix(a, "@") && strings.HasSuffix(email, a):
			return true
		case a == email:
			return true
		}
	}
	return false
}

// staffEmail returns the email requireStaff stored on the context ("" if none).
func staffEmail(c echo.Context) string {
	if v, ok := c.Get(staffEmailKey).(string); ok {
		return v
	}
	return ""
}

// requireStaff guards a route. what names the action for the refusal message,
// e.g. "Deleting photos".
func (a *App) requireStaff(what string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if email, ok := a.staff.Identify(c.Request()); ok {
				c.Set(staffEmailKey, email)
				return next(c)
			}
			return a.refuseNonStaff(c, what)
		}
	}
}

// refuseNonStaff answers a request that needs staff. Page loads are redirected
// to the sign-in; API and htmx calls get a 403 that clients turn into a prompt.
func (a *App) refuseNonStaff(c echo.Context, what string) error {
	req := c.Request()
	msg := what + " needs a Thomas Duke staff sign-in."
	isPage := req.Method == http.MethodGet && req.Header.Get("HX-Request") == "" &&
		strings.Contains(req.Header.Get("Accept"), "text/html")
	if isPage {
		return c.Redirect(http.StatusFound, staffLoginURL(req.URL.RequestURI()))
	}
	next := "/"
	if ref, err := url.Parse(req.Referer()); err == nil && ref.Path != "" && (ref.Host == "" || ref.Host == req.Host) {
		next = ref.RequestURI()
	}
	login := staffLoginURL(next)
	c.Response().Header().Set("X-Staff-Login", login)
	c.Response().Header().Set("Cache-Control", "no-store")
	if req.Header.Get("HX-Request") != "" {
		return c.String(http.StatusForbidden, msg)
	}
	return c.JSON(http.StatusForbidden, map[string]string{
		"error":     "staff_login_required",
		"message":   msg,
		"login_url": login,
	})
}

func staffLoginURL(next string) string {
	return "/staff/login?next=" + url.QueryEscape(safeNext(next))
}

// safeNext keeps redirects on this site: only "/path" (not "//host", not "/\host").
func safeNext(next string) string {
	if next == "" || !strings.HasPrefix(next, "/") || strings.HasPrefix(next, "//") ||
		strings.HasPrefix(next, "/\\") || strings.ContainsAny(next, "\r\n") {
		return "/"
	}
	return next
}

// GET /api/session — who is signed in. Public; never cached.
func (a *App) SessionInfo(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if email, ok := a.staff.Identify(c.Request()); ok {
		return c.JSON(http.StatusOK, map[string]interface{}{"staff": true, "email": email})
	}
	return c.JSON(http.StatusOK, map[string]interface{}{"staff": false})
}

// GET /staff/login?next=/p/foo — Cloudflare Access protects /staff, so by the
// time this runs the visitor has signed in. Send them back where they were.
func (a *App) StaffLogin(c echo.Context) error {
	next := safeNext(c.QueryParam("next"))
	c.Response().Header().Set("Cache-Control", "no-store")
	if email, ok := a.staff.Identify(c.Request()); ok {
		log.Printf("staff sign-in: %s", email)
		return c.Redirect(http.StatusFound, next)
	}
	// Reached without a valid sign-in: the request skipped Cloudflare (LAN port)
	// or staff sign-in isn't configured. Point at the public sign-in page.
	public := strings.TrimSuffix(a.config.BaseURL, "/") + staffLoginURL(next)
	body := fmt.Sprintf(`<!doctype html><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Staff sign-in</title>
<body style="font-family:system-ui;max-width:32rem;margin:3rem auto;padding:0 1rem;line-height:1.5">
<h1 style="font-size:1.25rem">Staff sign-in</h1>
<p>Signing in happens through the public site.</p>
<p><a href="%s">Sign in at %s</a></p>
</body>`, html.EscapeString(public), html.EscapeString(a.config.BaseURL))
	return c.HTML(http.StatusForbidden, body)
}

// GET /staff/logout — end the Cloudflare Access session for this hostname.
func (a *App) StaffLogout(c echo.Context) error {
	return c.Redirect(http.StatusFound, "/cdn-cgi/access/logout")
}

// auditLog records a staff action with who did it.
func auditLog(c echo.Context, action string, details map[string]interface{}) {
	details["by"] = staffEmail(c)
	details["ip"] = clientIP(c.Request())
	b, _ := json.Marshal(details)
	log.Printf("AUDIT %s %s", action, b)
}
