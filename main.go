package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
)

// Config holds all application configuration from environment variables.
type Config struct {
	DatabaseURL     string
	StoragePath     string
	ThumbPath       string
	BaseURL         string
	MaxUploadMB     int
	Port            int
	FyxtURL         string
	FyxtAPIKey      string
	FyxtSchema      string
	PropertyOSURL   string
	PropertyOSToken string
	IngestToken     string // shared bearer for the PropertyOS ingest routes
	POSDatabaseURL  string // read-only DSN to the PropertyOS DB (units for the capture picker)

	// Staff sign-in (Cloudflare Access). See staff.go.
	CFAccessTeamDomain string   // e.g. myteam.cloudflareaccess.com
	CFAccessAUD        []string // Access application AUD tag(s)
	CFAccessCertsURL   string   // JWKS override (tests only)
	StaffEmails        []string // optional allowlist: emails or @domains
	DisableStaffAuth   bool     // DISABLE_STAFF_AUTH=true: everyone is staff (local dev only)

	TrustedProxies    string   // peers whose CF-Connecting-IP header is trusted (tunnel host)
	CSPExtraOrigins   []string // extra script/connect origins, e.g. an analytics host your CDN injects
	UploadConcurrency int      // uploads processed at once (each may hold a 50 MB file)
	DecodeBudgetMP    int64    // megapixels decoded at once across the process
	ThumbWorkers      int
}

// App is the main application container.
type App struct {
	config     Config
	db         *DB
	fyxt       *FyxtClient
	fyxtApp    *fyxtAppClient
	propertyOS *PropertyOSClient
	posDB      *POSDB
	thumbs     *ThumbQueue
	staff      *StaffAuth
	uploads    uploadSlots
}

func loadConfig() Config {
	port := 4010
	if p := os.Getenv("PORT"); p != "" {
		v, err := strconv.Atoi(p)
		if err != nil || v < 1 || v > 65535 {
			log.Fatalf("invalid PORT %q: must be an integer in 1..65535", p)
		}
		port = v
	}
	maxMB := 50
	if m := os.Getenv("MAX_UPLOAD_MB"); m != "" {
		v, err := strconv.Atoi(m)
		if err != nil || v < 1 {
			log.Fatalf("invalid MAX_UPLOAD_MB %q: must be a positive integer", m)
		}
		maxMB = v
	}
	return Config{
		DatabaseURL:     getEnv("DATABASE_URL", "postgres://trevor@localhost:5432/dukecam"),
		StoragePath:     getEnv("STORAGE_PATH", "/data/photos"),
		ThumbPath:       getEnv("THUMB_PATH", "/data/thumbs"),
		BaseURL:         getEnv("BASE_URL", "https://dukecam.thomasduke.io"),
		MaxUploadMB:     maxMB,
		Port:            port,
		FyxtURL:         getEnv("FYXT_URL", "https://open.apifyxt.com"),
		FyxtAPIKey:      getEnv("FYXT_API_KEY", ""),
		FyxtSchema:      getEnv("FYXT_SCHEMA", "thomasduke"),
		PropertyOSURL:   getEnv("PROPERTYOS_URL", ""),
		PropertyOSToken: getEnv("PROPERTYOS_TOKEN", ""),
		IngestToken:     getEnv("DUKECAM_INGEST_TOKEN", ""),
		POSDatabaseURL:  getEnv("POS_DB_URL", ""),

		CFAccessTeamDomain: getEnv("CF_ACCESS_TEAM_DOMAIN", ""),
		CFAccessAUD:        splitList(getEnv("CF_ACCESS_AUD", "")),
		CFAccessCertsURL:   getEnv("CF_ACCESS_CERTS_URL", ""),
		StaffEmails:        splitList(getEnv("STAFF_EMAILS", "")),
		DisableStaffAuth:   strings.EqualFold(getEnv("DISABLE_STAFF_AUTH", ""), "true"),

		TrustedProxies:    getEnv("TRUSTED_PROXIES", ""),
		CSPExtraOrigins:   splitList(getEnv("CSP_EXTRA_ORIGINS", "")),
		UploadConcurrency: envInt("UPLOAD_CONCURRENCY", 4),
		DecodeBudgetMP:    int64(envInt("DECODE_BUDGET_MP", 64)),
		ThumbWorkers:      envInt("THUMB_WORKERS", 2),
	}
}

func splitList(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			log.Fatalf("invalid %s %q: must be a positive integer", key, v)
		}
		return n
	}
	return fallback
}

func getEnv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func (a *App) registerRoutes(e *echo.Echo) {
	// Per-IP limits on top of the global write limit (see main): the costly
	// endpoints get their own, tighter budgets.
	syncLimit := rateLimit(30, 10)   // offline inspection sync (large JSON bodies)
	rotateLimit := rateLimit(30, 10) // each rotate re-renders a thumbnail
	lookupLimit := rateLimit(90, 30) // PropertyOS DB / FYXT lookups
	upload := a.uploads.limit        // bounded concurrent upload processing
	staffDelete := a.requireStaff("Deleting")
	staffAdmin := a.requireStaff("Admin")

	// Health check (used by offline sync heartbeat)
	e.GET("/api/health", func(c echo.Context) error {
		return c.NoContent(204)
	})
	e.HEAD("/api/health", func(c echo.Context) error {
		return c.NoContent(204)
	})

	// Staff sign-in. /staff is behind Cloudflare Access; /api/session is public.
	e.GET("/api/session", a.SessionInfo)
	e.GET("/staff/login", a.StaffLogin)
	e.GET("/staff/logout", a.StaffLogout)

	// Pages
	e.GET("/", a.HomePage)
	e.GET("/p/:slug", a.ProjectPage)
	e.GET("/share/:slug", a.SharePage)
	e.GET("/admin", a.AdminPage, staffAdmin)
	e.GET("/why", a.WhyPage)
	e.GET("/why/:filename", a.WhyAssets)
	e.GET("/offline", a.OfflinePage)

	// API — upload returns JSON (for JS engine), admin returns HTML fragments (HTMX)
	e.POST("/api/upload", a.UploadPhoto, upload)
	e.GET("/api/photos/:slug", a.GetPhotos)
	e.GET("/api/leaderboard", a.Leaderboard)
	e.PATCH("/api/photo/:id", a.UpdatePhoto)
	e.POST("/api/photo/:id/rotate", a.RotatePhoto, rotateLimit)
	e.DELETE("/api/photo/:id", a.DeletePhoto, staffDelete)

	// PropertyOS ingest (claudecode-u61f) — server-to-server, bearer-token gated.
	// Consumed by PropertyOS's /api/buildings/[id]/photos proxy.
	e.POST("/api/propertyos/photos", a.PropertyOSIngestPhoto, a.ingestAuth, upload)
	e.GET("/api/propertyos/photos", a.PropertyOSBuildingPhotos, a.ingestAuth)

	// Worker self-registration (called from project page when user types a custom name)
	e.POST("/api/workers/register", a.RegisterWorker)

	// Capture property/unit picker (reads PropertyOS DB directly)
	e.GET("/api/capture/properties", a.CaptureProperties, lookupLimit)
	e.GET("/api/capture/units/:bid", a.CaptureUnits, lookupLimit)

	// Admin API (HTMX) — staff only (also behind Cloudflare Access at the edge)
	admin := e.Group("/api/admin", staffAdmin)
	admin.POST("/project", a.CreateProject)
	admin.POST("/worker", a.CreateWorker)
	admin.POST("/project/:id/toggle", a.ToggleProject)
	admin.POST("/worker/:id/toggle", a.ToggleWorker)
	admin.GET("/project/:id/qr", a.ProjectQR)

	// Media
	e.GET("/media/photo/:slug/:filename", a.ServePhoto)
	e.GET("/media/thumb/:slug/:filename", a.ServeThumb)

	// Inspection Flow — Pages
	e.GET("/inspections/new", a.NewInspectionPage)
	e.GET("/inspection/:id", a.InspectionConductPage)
	e.GET("/inspection/:id/print", a.PrintInspectionPage)
	e.GET("/share/inspection/:token", a.ShareInspectionPage)

	// Inspection Conduct API (HTMX — checklist status updates)
	e.POST("/api/inspections/create", a.CreateInspectionHandler)
	e.POST("/api/inspections/:id/share", a.GenerateShareLink)
	e.POST("/api/inspections/submit", a.SubmitInspectionHandler, syncLimit) // JSON — offline sync single submission
	e.POST("/api/inspections/sync", a.BatchSyncHandler, syncLimit, upload)  // JSON — offline sync batch (idempotent)
	e.POST("/api/inspections/:id/item/:itemId/status", a.UpdateItemStatusHandler)
	e.POST("/api/inspections/:id/complete", a.CompleteInspectionHandler)
	e.POST("/api/inspections/:id/reopen", a.ReopenInspectionHandler)
	e.POST("/api/inspections/:id/work-order", a.CreateFyxtWorkOrderHandler, a.requireStaff("Creating work orders"))

	// Ad-hoc Items API (HTMX — add/update/delete items during inspection)
	e.POST("/api/inspections/:id/quick-bucket", a.QuickBucketHandler)
	e.POST("/api/inspections/:id/adhoc", a.CreateAdhocItemHandler)
	e.POST("/api/inspections/:id/adhoc/:adhocId/status", a.UpdateAdhocItemStatusHandler)
	e.POST("/api/inspections/:id/adhoc/:adhocId/photo", a.UploadAdhocItemPhotoHTMX, upload)
	e.GET("/api/inspections/:id/adhoc/:adhocId/photos", a.GetAdhocItemPhotosHTML)
	e.DELETE("/api/inspections/:id/adhoc/:adhocId", a.DeleteAdhocItemHandler, staffDelete)

	// Inspection Photos — HTMX (per-item upload/delete returns HTML gallery fragment)
	e.POST("/api/inspections/:id/item/:itemId/photo", a.UploadInspectionItemPhotoHTMX, upload)
	e.DELETE("/api/inspections/:id/photo/:photoId", a.DeleteInspectionItemPhotoHTMX, staffDelete)
	e.GET("/api/inspections/:id/item/:itemId/photos", a.GetItemPhotosHTML)

	// Inspection Photos — JSON API (general upload + serve + delete)
	e.POST("/api/inspections/:id/items/:itemId/photos", a.UploadInspectionItemPhoto, upload)
	e.GET("/api/inspections/:id/items/:itemId/photos", a.GetInspectionItemPhotos)
	e.POST("/api/inspections/:id/photos", a.UploadInspectionPhoto, upload)
	e.DELETE("/api/inspections/:id/photos/:photoId", a.DeleteInspectionPhotoHandler, staffDelete)
	e.GET("/api/inspections/photos/:id", a.ServeInspectionPhoto)
	e.GET("/api/inspections/photos/:id/thumb", a.ServeInspectionPhotoThumb)

	// Inspection Flow API (JSON — for inspector UI + IndexedDB offline cache)
	e.GET("/api/inspections/filter", a.FilterInspectionsHTML) // HTMX — filter inspection list by property
	e.GET("/api/inspections/properties", a.ListProperties)
	e.GET("/api/inspections/properties/search", a.SearchPropertiesHTML)                               // HTMX — returns HTML fragment
	e.GET("/api/inspections/properties/:id", a.GetPropertyDetail, a.requireStaff("Property details")) // raw PropertyOS building incl. rent roll
	e.GET("/api/inspections/properties/:id/units", a.GetPropertyUnitsHTML, lookupLimit)               // HTMX — returns HTML <option> fragment
	e.GET("/api/inspections/templates", a.ListAvailableTemplates)
	e.GET("/api/inspections/templates/:id", a.GetTemplateChecklist)
	e.GET("/api/inspections/templates/:id/preview", a.GetTemplatePreviewHTML) // HTMX — template section/item preview
	e.GET("/api/inspections/inspectors", a.ListInspectors, lookupLimit)
	e.GET("/api/inspections/inspectors/search", a.SearchInspectors, lookupLimit) // HTMX — returns HTML fragment

	// Inspection Admin Pages — staff only
	e.GET("/admin/inspections", a.InspectionTemplatesPage, staffAdmin)
	e.GET("/admin/inspections/:id", a.InspectionTemplateDetailPage, staffAdmin)

	// Inspection Admin API (HTMX — returns HTML fragments), under /api/admin
	admin.POST("/inspection-template", a.CreateInspectionTemplate)
	admin.PUT("/inspection-template/:id", a.UpdateInspectionTemplate)
	admin.POST("/inspection-template/:id/toggle", a.ToggleInspectionTemplate)
	admin.POST("/inspection-template/:id/duplicate", a.DuplicateInspectionTemplate)
	admin.DELETE("/inspection-template/:id", a.DeleteInspectionTemplate)
	admin.POST("/inspection-template/:id/category", a.CreateTemplateCategory)
	admin.PUT("/inspection-category/:id", a.UpdateTemplateCategory)
	admin.DELETE("/inspection-category/:id", a.DeleteTemplateCategory)
	admin.POST("/inspection-category/:id/item", a.CreateTemplateItem)
	admin.PUT("/inspection-item/:id", a.UpdateTemplateItem)
	admin.DELETE("/inspection-item/:id", a.DeleteTemplateItem)
}

func main() {
	cfg := loadConfig()

	// Database
	db, err := NewDB(context.Background(), cfg.DatabaseURL)
	if err != nil {
		log.Fatalf("database connection failed: %v", err)
	}
	defer db.Close()

	if err := db.CreateTables(context.Background()); err != nil {
		log.Fatalf("table creation failed: %v", err)
	}
	if err := db.CreateInspectionTables(context.Background()); err != nil {
		log.Fatalf("inspection table creation failed: %v", err)
	}
	if err := db.CreateInspectionRuntimeTables(context.Background()); err != nil {
		log.Fatalf("inspection runtime table creation failed: %v", err)
	}
	if err := db.CreateAdhocItemsTables(context.Background()); err != nil {
		log.Fatalf("adhoc items table creation failed: %v", err)
	}
	if err := db.CreateInspectionPhotosTables(context.Background()); err != nil {
		log.Fatalf("inspection photos table creation failed: %v", err)
	}
	if err := db.CreateSyncTables(context.Background()); err != nil {
		log.Fatalf("sync tables creation failed: %v", err)
	}
	if err := db.SeedDefaultInspectionTemplates(context.Background()); err != nil {
		log.Fatalf("inspection template seeding failed: %v", err)
	}
	// Migrations (idempotent column additions)
	if err := db.AddShareTokenColumn(context.Background()); err != nil {
		log.Printf("share_token migration warning: %v", err)
	}
	if err := db.ApplyHardeningMigrations(context.Background()); err != nil {
		log.Fatalf("hardening migrations failed: %v", err)
	}

	// Ensure storage directories
	os.MkdirAll(cfg.StoragePath, 0755)
	os.MkdirAll(cfg.ThumbPath, 0755)

	// PropertyOS API client (optional — gracefully degrades if not configured)
	pos := NewPropertyOSClient(PropertyOSConfig{
		BaseURL: cfg.PropertyOSURL,
		Token:   cfg.PropertyOSToken,
	})
	if !pos.IsConfigured() {
		log.Println("WARNING: PROPERTYOS_URL not set — property list will be unavailable")
	} else {
		log.Printf("PropertyOS client configured: %s", cfg.PropertyOSURL)
	}

	// Fyxt API client (optional — gracefully degrades if not configured)
	fyxt := NewFyxtClient(cfg.FyxtURL, cfg.FyxtAPIKey, cfg.FyxtSchema)
	if !fyxt.IsConfigured() {
		log.Println("WARNING: FYXT_API_KEY not set — inspector list will be unavailable")
	}
	fyxtApp := newFyxtAppFromEnv()
	if !fyxtApp.enabled() {
		log.Println("WARNING: FYXT_WEB_USER not set — creating work orders is disabled")
	} else {
		log.Println("FYXT app API configured for work orders (open API writes are not used)")
	}

	// PropertyOS DB (read-only) for the capture-page property/unit picker.
	posDB, err := NewPOSDB(context.Background(), cfg.POSDatabaseURL)
	if err != nil {
		log.Printf("WARNING: POS_DB_URL set but connection failed (%v) — unit picker disabled", err)
		posDB = nil
	} else if posDB == nil {
		log.Println("WARNING: POS_DB_URL not set — capture property/unit picker disabled")
	} else {
		log.Println("PropertyOS DB connected — capture property/unit picker enabled")
		defer posDB.Close()
	}

	// Memory: the decode budget bounds how many megapixels are decoded at once
	// (thumbnails, HEIC conversion, rotated copies); upload slots bound how many
	// upload bodies are held at once. Together they keep the process inside the
	// container's memory limit under any upload burst.
	setDecodeBudgetMP(cfg.DecodeBudgetMP)
	setTrustedProxies(cfg.TrustedProxies)

	// A couple of workers on a busy shared host: enough to keep up with burst
	// uploads without starving request handling.
	thumbs := NewThumbQueue(cfg.ThumbWorkers, 1024)

	staff := NewStaffAuth(cfg.CFAccessTeamDomain, cfg.CFAccessAUD, cfg.StaffEmails, cfg.CFAccessCertsURL, cfg.DisableStaffAuth)

	app := &App{config: cfg, db: db, fyxt: fyxt, fyxtApp: fyxtApp, propertyOS: pos, posDB: posDB, thumbs: thumbs,
		staff: staff, uploads: newUploadSlots(cfg.UploadConcurrency)}

	logEffectiveConfig(cfg, staff)

	bgCtx, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	go app.runThumbBackfill(bgCtx, 6*time.Hour)

	// Echo
	e := echo.New()
	e.HideBanner = true
	e.Renderer = NewRenderer()
	e.IPExtractor = clientIP

	e.Use(middleware.RequestLoggerWithConfig(middleware.RequestLoggerConfig{
		LogRemoteIP: true, LogMethod: true, LogURI: true, LogStatus: true, LogLatency: true, LogError: true,
		HandleError: true,
		// The container health check hits /api/health every 30 s; keep it out of the log.
		Skipper: func(c echo.Context) bool { return c.Request().URL.Path == "/api/health" },
		LogValuesFunc: func(c echo.Context, v middleware.RequestLoggerValues) error {
			fmt.Printf("%s %s %s %s %d %s\n", v.StartTime.UTC().Format(time.RFC3339), v.RemoteIP, v.Method, v.URI, v.Status, v.Latency.Round(time.Microsecond))
			return nil
		},
	}))
	e.Use(middleware.Recover())
	e.Use(securityHeaders(cfg.CSPExtraOrigins))
	e.Use(middleware.BodyLimit(fmt.Sprintf("%dM", cfg.MaxUploadMB)))
	// Every state-changing request, per client IP. PropertyOS's server-to-server
	// ingest is token-gated and exempt.
	e.Use(writesOnly(rateLimit(180, 90)))

	e.Static("/static", "static")

	// Service worker must be served from root for proper scope.
	// Disable caching: a stale /sw.js at any edge means PWAs can't see
	// new SW versions, which means they can't flush their precache.
	e.GET("/sw.js", func(c echo.Context) error {
		c.Response().Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
		c.Response().Header().Set("Pragma", "no-cache")
		c.Response().Header().Set("Expires", "0")
		return c.File("static/sw.js")
	})

	app.registerRoutes(e)

	// Timeouts: header reads are short (slowloris), bodies get long enough for a
	// 50 MB upload over a weak cell signal.
	e.Server.ReadHeaderTimeout = 20 * time.Second
	e.Server.ReadTimeout = 15 * time.Minute
	e.Server.WriteTimeout = 15 * time.Minute
	e.Server.IdleTimeout = 2 * time.Minute

	// Graceful start + shutdown. A real bind failure (port in use, permission)
	// must crash the process — otherwise it stays alive with no listener and
	// the container looks "up" while serving nothing. ErrServerClosed is the
	// expected signal from e.Shutdown below, so it is not fatal.
	go func() {
		addr := fmt.Sprintf(":%d", cfg.Port)
		log.Printf("DukeCam starting on %s", addr)
		if err := e.Start(addr); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server failed to start: %v", err)
		}
	}()

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit
	log.Println("shutting down...")

	// Finish in-flight requests, then let queued thumbnails render; whatever is
	// left is picked up by the next backfill. docker-compose gives us 60 s.
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := e.Shutdown(ctx); err != nil {
		log.Printf("http shutdown: %v", err)
	}
	stopBackground()
	tctx, tcancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer tcancel()
	thumbs.Shutdown(tctx)
	log.Println("stopped")
}

// logEffectiveConfig prints what the process is actually running with, secrets
// redacted, so a silently-defaulted setting is visible in the startup log.
func logEffectiveConfig(cfg Config, staff *StaffAuth) {
	set := func(v string) string {
		if v == "" {
			return "unset"
		}
		return "set"
	}
	log.Printf("config: base_url=%s storage=%s thumbs=%s max_upload_mb=%d port=%d",
		cfg.BaseURL, cfg.StoragePath, cfg.ThumbPath, cfg.MaxUploadMB, cfg.Port)
	log.Printf("config: propertyos_url=%q propertyos_token=%s pos_db=%s ingest_token=%s fyxt_api_key=%s",
		cfg.PropertyOSURL, set(cfg.PropertyOSToken), set(cfg.POSDatabaseURL), set(cfg.IngestToken), set(cfg.FyxtAPIKey))
	log.Printf("config: staff_signin=%v team=%q auds=%d allowlist=%d trusted_proxies=%q upload_slots=%d decode_budget_mp=%d thumb_workers=%d csp_extra=%q",
		staff.Configured(), cfg.CFAccessTeamDomain, len(cfg.CFAccessAUD), len(cfg.StaffEmails),
		cfg.TrustedProxies, cfg.UploadConcurrency, cfg.DecodeBudgetMP, cfg.ThumbWorkers, strings.Join(cfg.CSPExtraOrigins, " "))
}
