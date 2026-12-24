package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSameOrigin(t *testing.T) {
	cases := []struct {
		name   string
		origin string
		host   string
		want   bool
	}{
		{"no header", "", "meetup.example", true},
		{"same origin", "https://meetup.example", "meetup.example", true},
		{"cross origin", "https://evil.example", "meetup.example", false},
		{"null origin", "null", "meetup.example", false},
		{"malformed", "not-a-url", "meetup.example", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "http://"+tc.host+"/api/events/x/answers", nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if got := sameOrigin(req); got != tc.want {
				t.Fatalf("sameOrigin = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestSameOriginHonoursForwardedHost(t *testing.T) {
	req := httptest.NewRequest("POST", "http://internal:8080/api/events/x/answers", nil)
	req.Host = "internal:8080"
	req.Header.Set("X-Forwarded-Host", "meetup.example")
	req.Header.Set("Origin", "https://meetup.example")
	if !sameOrigin(req) {
		t.Fatal("expected forwarded host to match the browser origin")
	}
}

func TestWithMiddlewareSkipsOriginCheckForBearerOnlyMCP(t *testing.T) {
	ok := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	handler := withMiddleware(ok)

	// The MCP endpoint is bearer-only machine traffic, not cookie-authenticated
	// browser traffic, so a cross-origin Origin header must not block it.
	req := httptest.NewRequest("POST", "http://meetup.example/api/mcp", nil)
	req.Header.Set("Origin", "https://mcp-client.example")
	req.Header.Set("Authorization", "Bearer token")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("/api/mcp cross-origin: expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	// Every other non-safe method keeps the CSRF origin check.
	req = httptest.NewRequest("POST", "http://meetup.example/api/events/demo/answers", nil)
	req.Header.Set("Origin", "https://evil.example")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin event write: expected 403, got %d", rec.Code)
	}
}
