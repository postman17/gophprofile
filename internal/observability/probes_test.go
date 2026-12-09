package observability

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestWorkerProbesSeparateLivenessAndReadiness(t *testing.T) {
	var ready atomic.Bool
	handler := MetricsHandler(ready.Load)
	for _, test := range []struct {
		ready  bool
		path   string
		status int
	}{
		{false, "/livez", 200}, {false, "/readyz", 503},
		{true, "/livez", 200}, {true, "/readyz", 200},
		{false, "/readyz", 503},
	} {
		ready.Store(test.ready)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, test.path, nil))
		if response.Code != test.status {
			t.Fatalf("%s ready=%v: got %d, want %d", test.path, test.ready, response.Code, test.status)
		}
	}
}
