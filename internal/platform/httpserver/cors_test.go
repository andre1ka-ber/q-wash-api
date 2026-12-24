package httpserver

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The web apps call PUT /me/push-subscriptions cross-origin; a preflight for
// it must be allowed.
func TestPreflightAllowsPut(t *testing.T) {
	router, _ := NewRouter(nil, []string{"https://cabinet.example"}, "", false, false)
	req := httptest.NewRequest(http.MethodOptions, "/api/v1/me/push-subscriptions", nil)
	req.Header.Set("Origin", "https://cabinet.example")
	req.Header.Set("Access-Control-Request-Method", http.MethodPut)
	req.Header.Set("Access-Control-Request-Headers", "authorization,content-type")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://cabinet.example" {
		t.Fatalf("Access-Control-Allow-Origin = %q, want the origin", got)
	}
}
