package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	for _, test := range []struct {
		name, category string
		err            error
	}{
		{"unavailable", "unavailable", errors.New("password=secret-token")},
		{"timeout", "timeout", fmt.Errorf("password=secret-token: %w", context.DeadlineExceeded)},
		{"canceled", "canceled", fmt.Errorf("password=secret-token: %w", context.Canceled)},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			health := NewHealthHandler(map[string]Checker{"database": func(context.Context) error { return test.err }})
			e := echo.New()
			e.GET("/health", health.Health)
			response := httptest.NewRecorder()
			e.ServeHTTP(response, httptest.NewRequest("GET", "/health", nil))
			if response.Code != 503 || strings.Contains(response.Body.String(), "secret-token") {
				t.Fatalf("unsafe health response: %s", response.Body.String())
			}
			if strings.Contains(logs.String(), "secret-token") || strings.Contains(logs.String(), "password") {
				t.Fatalf("health error leaked into logs: %s", logs.String())
			}
			var record map[string]any
			if err := json.Unmarshal(logs.Bytes(), &record); err != nil {
				t.Fatal(err)
			}
			if record["dependency"] != "database" || record["category"] != test.category {
				t.Fatalf("missing safe diagnostic fields: %v", record)
			}
			if _, ok := record["error"]; ok {
				t.Fatal("health log contains raw error field")
			}
		})
	}
}
