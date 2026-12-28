// Package main is the meetup server: audience interaction (live polls, Q&A,
// word clouds), end-of-event feedback, presentation uploads and an admin
// console, all in a single binary with an embedded vanilla-JS frontend.
package main

// @title Meetup API
// @version 1.0
// @description Audience interaction API for meetups: live questions, Q&A board, word clouds, feedback, presentations, QR codes and admin console. Audience requests get an anonymous participant cookie automatically.
// @BasePath /
// @securityDefinitions.apikey CookieAuth
// @in header
// @name Cookie
// @description Admin session cookie (meetup_session) issued by POST /api/auth/login or the OIDC flow.

import (
	"context"
	"embed"
	"errors"
	"io/fs"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	httpSwagger "github.com/swaggo/http-swagger/v2"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"

	"meetup/db"
	_ "meetup/docs"
	"meetup/handlers"
)

//go:embed static/*
var staticFiles embed.FS

// Version is bumped by semantic-release.
var Version = "1.5.0"

func main() {
	port := getEnv("PORT", "6280")
	dbPath := getEnv("DB_PATH", "./meetup.db")
	handlers.MediaDir = getEnv("MEDIA_DIR", "./media")

	if err := os.MkdirAll(handlers.MediaDir, 0o755); err != nil {
		log.Fatalf("create media dir: %v", err)
	}
	if err := db.Init(dbPath); err != nil {
		log.Fatalf("init database: %v", err)
	}
	defer db.Close()
	if err := db.DeleteExpiredSessions(); err != nil {
		log.Printf("cleanup sessions: %v", err)
	}

	mux := http.NewServeMux()

	// ── Setup + auth (no session required) ──
	mux.HandleFunc("GET /api/setup/status", handlers.SetupStatus)
	mux.HandleFunc("POST /api/setup", handlers.Setup)
	mux.HandleFunc("POST /api/auth/login", handlers.Login)
	mux.HandleFunc("POST /api/auth/logout", handlers.Logout)
	mux.Handle("GET /api/auth/me", handlers.AuthMiddleware(http.HandlerFunc(handlers.Me)))
	mux.HandleFunc("GET /api/auth/oidc/status", handlers.OIDCStatus)
	mux.HandleFunc("GET /api/auth/oidc/login", handlers.OIDCLogin)
	mux.HandleFunc("GET /api/auth/oidc/callback", handlers.OIDCCallback)
	mux.HandleFunc("GET /api/auth/oidc/logout", handlers.OIDCLogout)
	mux.HandleFunc("POST /api/auth/forgot", handlers.ForgotPassword)
	mux.HandleFunc("POST /api/auth/reset", handlers.ResetPassword)
	mux.HandleFunc("GET /api/auth/reset/validate", handlers.ValidateResetToken)

	// ── Public audience API (anonymous participant cookie) ──
	mux.HandleFunc("GET /api/events/{code}", handlers.GetEvent)
	mux.HandleFunc("GET /api/events/{code}/state", handlers.GetEventState)
	mux.HandleFunc("GET /api/events/{code}/stream", handlers.EventStream)
	mux.HandleFunc("POST /api/events/{code}/answers", handlers.SubmitAnswer)
	mux.HandleFunc("GET /api/events/{code}/qa", handlers.ListPublicQA)
	mux.HandleFunc("POST /api/events/{code}/qa", handlers.CreateQA)
	mux.HandleFunc("POST /api/events/{code}/qa/{id}/vote", handlers.VoteQA)
	mux.HandleFunc("GET /api/events/{code}/presentations", handlers.ListPublicPresentations)
	mux.HandleFunc("GET /api/events/{code}/presentations/{id}/download", handlers.DownloadPresentation)
	mux.HandleFunc("GET /api/events/{code}/qr.png", handlers.EventQR)
	mux.HandleFunc("GET /api/settings/analytics", handlers.PublicGetAnalyticsSettings)

	// ── Read-only MCP server (Streamable HTTP, JSON-RPC 2.0, POST only) ──
	// Machine-to-machine traffic authenticated by the MEETUP_MCP_TOKEN bearer
	// token; it never accepts the admin session cookie and is not CSRF-guarded.
	// The handler itself answers non-POST methods with 405 + Allow: POST.
	// Register method-specific patterns so the route does not conflict with
	// "GET /" in Go 1.22+ ServeMux (a methodless "/api/mcp" overlaps it on GET
	// with neither pattern more specific).
	mcpHandler := handlers.MCPAuth(http.HandlerFunc(handlers.MCP))
	for _, method := range []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
		http.MethodOptions,
	} {
		mux.Handle(method+" /api/mcp", mcpHandler)
	}

	// ── Uploaded question media (public inline, UUID file names) ──
	mux.HandleFunc("GET /media/{name}", handlers.ServeMedia)

	// ── Admin API (session required) ──
	adminMux := http.NewServeMux()
	adminMux.HandleFunc("GET /api/admin/events", handlers.AdminListEvents)
	adminMux.HandleFunc("POST /api/admin/events", handlers.AdminCreateEvent)
	adminMux.HandleFunc("PATCH /api/admin/events/{id}", handlers.AdminUpdateEvent)
	adminMux.HandleFunc("DELETE /api/admin/events/{id}", handlers.AdminDeleteEvent)
	adminMux.HandleFunc("GET /api/admin/events/{id}/questions", handlers.AdminListQuestions)
	adminMux.HandleFunc("POST /api/admin/events/{id}/questions", handlers.AdminCreateQuestion)
	adminMux.HandleFunc("POST /api/admin/events/{id}/questions/media", handlers.AdminUploadQuestionMedia)
	adminMux.HandleFunc("PATCH /api/admin/events/{id}/questions/{qid}", handlers.AdminUpdateQuestion)
	adminMux.HandleFunc("DELETE /api/admin/events/{id}/questions/{qid}", handlers.AdminDeleteQuestion)
	adminMux.HandleFunc("POST /api/admin/events/{id}/questions/{qid}/activate", handlers.AdminActivateQuestion)
	adminMux.HandleFunc("POST /api/admin/events/{id}/questions/{qid}/close", handlers.AdminCloseQuestion)
	adminMux.HandleFunc("GET /api/admin/events/{id}/qa", handlers.AdminListQA)
	adminMux.HandleFunc("PATCH /api/admin/events/{id}/qa/{qid}", handlers.AdminUpdateQA)
	adminMux.HandleFunc("DELETE /api/admin/events/{id}/qa/{qid}", handlers.AdminDeleteQA)
	adminMux.HandleFunc("GET /api/admin/events/{id}/presentations", handlers.AdminListPresentations)
	adminMux.HandleFunc("POST /api/admin/events/{id}/presentations", handlers.AdminUploadPresentation)
	adminMux.HandleFunc("DELETE /api/admin/events/{id}/presentations/{pid}", handlers.AdminDeletePresentation)
	adminMux.HandleFunc("GET /api/admin/events/{id}/export.csv", handlers.AdminExportCSV)
	adminMux.HandleFunc("GET /api/admin/stats", handlers.AdminGetStats)
	adminMux.HandleFunc("GET /api/admin/events/{id}/stats", handlers.AdminGetEventStats)
	adminMux.HandleFunc("GET /api/admin/events/{id}/stats/stream", handlers.AdminStreamEventStats)
	adminMux.HandleFunc("GET /api/admin/settings/analytics", handlers.AdminGetAnalyticsSettings)
	adminMux.HandleFunc("PUT /api/admin/settings/analytics", handlers.AdminUpdateAnalyticsSettings)
	adminMux.HandleFunc("GET /api/admin/settings/branding", handlers.AdminGetBranding)
	adminMux.HandleFunc("PUT /api/admin/settings/branding", handlers.AdminUpdateBranding)
	adminMux.HandleFunc("GET /api/admin/otel/status", handlers.AdminOTelStatus)
	adminMux.HandleFunc("GET /api/admin/settings/email", handlers.AdminGetEmailSettings)
	adminMux.HandleFunc("PUT /api/admin/settings/email", handlers.AdminUpdateEmailSettings)
	adminMux.HandleFunc("POST /api/admin/settings/email/test", handlers.AdminTestEmailSettings)
	adminMux.HandleFunc("GET /api/admin/audit", handlers.AdminListAudit)
	adminMux.HandleFunc("GET /api/admin/settings/otel", handlers.AdminGetOTelSettings)
	adminMux.HandleFunc("PUT /api/admin/settings/otel", handlers.AdminUpdateOTelSettings)
	for _, method := range []string{"GET", "POST", "PATCH", "DELETE", "PUT"} {
		mux.Handle(method+" /api/admin/", handlers.AdminAuth(adminMux))
	}

	// ── Swagger UI (offline, assets embedded in the binary) ──
	mux.Handle("GET /swagger/", httpSwagger.Handler(httpSwagger.URL("/swagger/doc.json")))

	// ── Embedded SPA ──
	staticSub, err := fs.Sub(staticFiles, "static")
	if err != nil {
		log.Fatalf("static files: %v", err)
	}
	staticHandler := http.FileServer(http.FS(staticSub))
	page := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			r.URL.Path = "/" + name
			staticHandler.ServeHTTP(w, r)
		}
	}
	mux.HandleFunc("GET /e/{code}", page("audience.html"))
	mux.HandleFunc("GET /live/{code}", page("live.html"))
	mux.HandleFunc("GET /admin", page("admin.html"))
	mux.HandleFunc("GET /reset-password", page("reset-password.html"))
	mux.Handle("GET /", staticHandler)

	// OpenTelemetry: opt-in via OTEL_* env vars, no-op otherwise. The handler
	// is always wrapped so spans/metrics appear as soon as an endpoint is set.
	shutdownOTel, err := setupOTel(context.Background())
	if err != nil {
		log.Printf("OpenTelemetry setup failed, continuing without it: %v", err)
	}
	defer func() {
		flushCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownOTel(flushCtx); err != nil {
			log.Printf("OpenTelemetry shutdown: %v", err)
		}
	}()

	handler := otelhttp.NewHandler(withMiddleware(handlers.AuditMiddleware(mux)), otelServiceName(),
		otelhttp.WithServerName(otelServiceName()))

	// Drain in-flight requests and flush telemetry on SIGINT/SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv := &http.Server{Addr: ":" + port, Handler: handler}
	go func() {
		log.Printf("meetup starting on :%s", port)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Fatalf("server failed: %v", err)
		}
	}()

	<-ctx.Done()
	log.Printf("meetup shutting down")
	handlers.Broker.Close()
	shutCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutCtx); err != nil {
		log.Printf("http server shutdown: %v", err)
	}
}

func sameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		origin = r.Header.Get("Referer")
	}
	if origin == "" {
		// Non-browser clients (curl, device agents) do not send either header.
		return true
	}
	if origin == "null" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" {
		return false
	}
	host := r.Host
	if forwarded := r.Header.Get("X-Forwarded-Host"); forwarded != "" {
		host = strings.TrimSpace(strings.Split(forwarded, ",")[0])
	}
	return strings.EqualFold(u.Host, host)
}

func withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "same-origin")
		switch r.Method {
		case http.MethodGet, http.MethodHead, http.MethodOptions:
		default:
			// /api/mcp is bearer-only machine traffic with no ambient cookie
			// credentials, so the browser CSRF origin check does not apply.
			if r.URL.Path != "/api/mcp" && !sameOrigin(r) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":"cross-origin request rejected"}`))
				return
			}
		}
		log.Printf("%s %s", r.Method, r.URL.Path)
		next.ServeHTTP(w, r)
	})
}

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}
