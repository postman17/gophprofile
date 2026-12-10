package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v5"
)

func TestRateLimitProtectsBusinessRoutesAndExemptsProbes(t *testing.T) {
	e := echo.New()
	e.Use(RateLimit(.001, 1))
	for _, path := range []string{"/api/v1/avatars", "/web/upload", "/livez", "/readyz", "/health", "/openapi.yaml"} {
		e.GET(path, func(c *echo.Context) error { return c.NoContent(http.StatusOK) })
	}
	for _, test := range []struct {
		path   string
		status int
	}{
		{"/api/v1/avatars", 200}, {"/web/upload", 429}, {"/api/v1/avatars", 429},
		{"/livez", 200}, {"/readyz", 200}, {"/health", 200}, {"/openapi.yaml", 200},
	} {
		response := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, test.path, nil)
		req.Header.Set("X-Forwarded-For", "198.51.100.25")
		e.ServeHTTP(response, req)
		if response.Code != test.status {
			t.Fatalf("%s: status=%d", test.path, response.Code)
		}
		if test.status == 429 && (response.Header().Get("Retry-After") == "" || response.Header().Get("Content-Type") != "application/json") {
			t.Fatalf("missing throttle response: %v", response.Header())
		}
	}
}

func TestRateLimitCanBeDisabled(t *testing.T) {
	e := echo.New()
	e.Use(RateLimit(0, 1))
	e.GET("/api/v1/avatars", func(c *echo.Context) error { return c.NoContent(200) })
	for i := 0; i < 5; i++ {
		response := httptest.NewRecorder()
		e.ServeHTTP(response, httptest.NewRequest("GET", "/api/v1/avatars", nil))
		if response.Code != 200 {
			t.Fatal(response.Code)
		}
	}
}
