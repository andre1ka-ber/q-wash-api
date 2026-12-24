// Package httpserver builds the chi router and top-level middleware stack.
package httpserver

import (
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"
	"gorm.io/gorm"

	"q-wash-api/internal/platform/clientinfo"
	"q-wash-api/internal/platform/monitoring"
)

// NewRouter builds the root router with top-level middleware and /health,
// and returns the "/api/v1" sub-router so main.go can mount each feature's
// routes onto it (auth, users, washing points, services, cars, queue,
// notifications, ...) without this package needing to know about any of
// them.
//
// corsAllowedOrigins lets a separately-hosted frontend call this API from a
// browser; pass []string{"*"} to allow any origin (fine for local dev).
//
// sentryDSN wires monitoring.Middleware right after Recoverer (so it sees
// the panic while chi.Recoverer, the outer middleware, still sends the 500
// response) — empty means Sentry is disabled and the middleware is a
// passthrough.
//
// trustProxyHeaders installs proxyClientIP, which rewrites RemoteAddr from
// the forwarded headers of the one reverse proxy in front of the API (see
// clientip.go). Off, RemoteAddr stays the TCP peer, so a client cannot choose
// its own IP and dodge the per-IP rate limits.
//
// production turns on Strict-Transport-Security and leaves out GET /docs: the
// Swagger UI page pulls its scripts from a public CDN, which is not something
// to serve from the production API origin. GET /openapi.yaml stays.
func NewRouter(database *gorm.DB, corsAllowedOrigins []string, sentryDSN string, trustProxyHeaders, production bool) (*chi.Mux, chi.Router) {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	if trustProxyHeaders {
		r.Use(proxyClientIP)
	}
	r.Use(securityHeaders(production))
	r.Use(middleware.Logger)
	r.Use(middleware.Recoverer)
	r.Use(clientinfo.Middleware)
	r.Use(monitoring.Middleware(sentryDSN))
	r.Use(skipTimeoutForSSE(30 * time.Second))
	r.Use(cors.Handler(cors.Options{
		AllowedOrigins:   corsAllowedOrigins,
		AllowedMethods:   []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"},
		AllowedHeaders:   []string{"Authorization", "Content-Type", clientinfo.HeaderPlatform, clientinfo.HeaderVersion},
		AllowCredentials: false, // auth is a Bearer token, not cookies
		MaxAge:           300,
	}))

	r.Get("/health", healthHandler(database))
	r.Get("/openapi.yaml", openapiSpecHandler)
	if !production {
		r.Get("/docs", swaggerUIHandler)
	}

	v1 := chi.NewRouter()
	r.Mount("/api/v1", v1)

	return r, v1
}

// skipTimeoutForSSE applies middleware.Timeout to every request except
// SSE streams (identified by a path ending in "/events"), which are
// intentionally long-lived. middleware.Timeout's wrapped ResponseWriter
// doesn't implement http.Flusher, so a streaming handler bypasses it
// entirely rather than just getting a longer duration.
func skipTimeoutForSSE(d time.Duration) func(http.Handler) http.Handler {
	timeoutMW := middleware.Timeout(d)
	return func(next http.Handler) http.Handler {
		wrapped := timeoutMW(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/events") {
				next.ServeHTTP(w, r)
				return
			}
			wrapped.ServeHTTP(w, r)
		})
	}
}

func healthHandler(database *gorm.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		status := "ok"
		code := http.StatusOK

		sqlDB, err := database.DB()
		if err != nil || sqlDB.PingContext(r.Context()) != nil {
			status = "degraded"
			code = http.StatusServiceUnavailable
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"status": status})
	}
}
