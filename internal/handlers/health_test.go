package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
)

func TestDependencyFailureDoesNotFailLiveness(t *testing.T) {
	calls := 0
	health := NewHealthHandler(map[string]Checker{"database": func(context.Context) error { calls++; return errors.New("database offline") }})
	e := echo.New()
	e.GET("/livez", health.Live)
	e.GET("/readyz", health.Health)
	for _, test := range []struct {
		path   string
		status int
	}{{"/livez", 200}, {"/readyz", 503}} {
		response := httptest.NewRecorder()
		e.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != test.status {
			t.Fatalf("%s status = %d", test.path, response.Code)
		}
	}
	if calls != 1 {
		t.Fatalf("liveness probed dependency: %d calls", calls)
	}
}

func TestHealthDoesNotExposeDependencyErrorDetails(t *testing.T) {
	health := NewHealthHandler(map[string]Checker{"database": func(context.Context) error { return errors.New("password=secret-token") }})
	e := echo.New()
	e.GET("/health", health.Health)
	response := httptest.NewRecorder()
	e.ServeHTTP(response, httptest.NewRequest("GET", "/health", nil))
	if response.Code != 503 || strings.Contains(response.Body.String(), "secret-token") {
		t.Fatalf("unsafe health response: %s", response.Body.String())
	}
}
